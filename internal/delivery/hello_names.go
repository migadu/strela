package delivery

import (
	"context"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"strela/internal/recovery"
)

const (
	// helloRefreshInterval is how often the PTR names of all source IPs are
	// looked up again.
	helloRefreshInterval = time.Hour
	// helloRetryInterval is how soon source IPs whose lookup failed transiently
	// (timeout, SERVFAIL) are retried.
	helloRetryInterval = time.Minute
	// helloStartupWait bounds how long startup waits for the first lookups, so
	// that a broken resolver delays the server but does not prevent it starting.
	helloStartupWait = 10 * time.Second
	// helloLookupWorkers limits concurrent lookups across all refreshes,
	// including canceled lookups that have not returned yet.
	helloLookupWorkers = 16
	// helloLogSampleSize limits how many source IPs a single log line lists.
	helloLogSampleSize = 10
)

// helloResolver is the part of DNSResolver needed to verify PTR names.
type helloResolver interface {
	LookupAddr(ctx context.Context, ip string) ([]string, error)
	LookupIP(ctx context.Context, network, host string) ([]net.IP, error)
}

// helloNames maps each source IP to the EHLO name taken from its PTR record
// (outbound.hello_from_ptr).
//
// A name is only used if it is forward-confirmed: it must resolve back to the
// same source IP. Lookups never happen during a delivery; they run at startup,
// on config reload and periodically in the background. A transient DNS failure
// keeps the last confirmed name unless DNS has already ruled it out.
type helloNames struct {
	logger    *slog.Logger
	sourceIPs []string
	slots     chan struct{}

	mu            sync.RWMutex // protects cancelRefresh and names
	cancelRefresh context.CancelFunc
	names         map[string]string

	refreshInterval time.Duration // helloRefreshInterval, shorter in tests
	retryInterval   time.Duration // helloRetryInterval, shorter in tests

	firstOnce sync.Once
	firstDone chan struct{} // closed when the first refresh has finished

	ctx    context.Context // cancelled by stop
	cancel context.CancelFunc
}

func newHelloNames(sourceIPs []string, logger *slog.Logger) *helloNames {
	ctx, cancel := context.WithCancel(context.Background())
	return &helloNames{
		logger:          logger,
		sourceIPs:       sourceIPs,
		slots:           make(chan struct{}, helloLookupWorkers),
		names:           make(map[string]string),
		refreshInterval: helloRefreshInterval,
		retryInterval:   helloRetryInterval,
		firstDone:       make(chan struct{}),
		ctx:             ctx,
		cancel:          cancel,
	}
}

// enable starts looking up names with the given resolver. If already enabled,
// it switches to the resolver and refreshes all names right away. It does not
// wait for the lookups; see waitFirst.
func (h *helloNames) enable(resolver helloResolver) {
	h.mu.Lock()
	if h.cancelRefresh != nil {
		h.cancelRefresh()
	}
	ctx, cancel := context.WithCancel(h.ctx)
	h.cancelRefresh = cancel
	h.mu.Unlock()

	if len(h.sourceIPs) == 0 {
		h.logger.Warn("hello_from_ptr has no effect without source_ips_v4 or source_ips_v6, using hello_hostname")
	}

	// Start immediately. If all workers are busy, wait only for a free slot.
	recovery.SafeGo(h.logger, "hello-names-refresh", func() {
		h.run(ctx, resolver)
	})
}

// disable stops the lookups and forgets all names.
func (h *helloNames) disable() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cancelRefresh != nil {
		h.cancelRefresh()
		h.cancelRefresh = nil
	}
	clear(h.names)
}

// stop terminates the background refresh.
func (h *helloNames) stop() {
	h.cancel()
}

// waitFirst blocks until the first refresh has finished or the timeout expires.
func (h *helloNames) waitFirst(timeout time.Duration) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-h.firstDone:
	case <-h.ctx.Done():
	case <-timer.C:
		h.logger.Warn("PTR lookups for source IPs still running, using hello_hostname until they finish",
			"waited", timeout.String())
	}
}

// get returns the confirmed PTR name of sourceIP, or "" if there is none.
func (h *helloNames) get(sourceIP string) string {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.names[sourceIP]
}

// run refreshes all names immediately and every refreshInterval until the next
// config change or shutdown. In between it retries only transient failures.
func (h *helloNames) run(ctx context.Context, resolver helloResolver) {
	ips := h.sourceIPs
	nextFull := time.Now().Add(h.refreshInterval)
	for ctx.Err() == nil {
		failed := h.refresh(ctx, resolver, ips)
		if ctx.Err() != nil {
			return
		}
		h.firstOnce.Do(func() { close(h.firstDone) })

		wait := time.Until(nextFull)
		if len(failed) > 0 {
			wait = min(wait, h.retryInterval)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		ips = failed
		if now := time.Now(); !now.Before(nextFull) {
			nextFull = now.Add(h.refreshInterval)
			ips = h.sourceIPs
		}
	}
}

// refresh looks up the names of the given source IPs and returns those whose
// lookup failed transiently.
func (h *helloNames) refresh(ctx context.Context, resolver helloResolver, sourceIPs []string) []string {
	if resolver == nil || len(sourceIPs) == 0 {
		return nil
	}

	var (
		resultMu    sync.Mutex // protects the fields below
		confirmed   int
		fallbacks   int
		unconfirmed []string
		failed      []string
		lastErr     error
	)

	// One goroutine per lookup, so that a panic only loses that single result.
	var wg sync.WaitGroup
feed:
	for _, ip := range sourceIPs {
		select {
		case h.slots <- struct{}{}:
		case <-ctx.Done():
			break feed
		}
		wg.Add(1)
		recovery.SafeGo(h.logger, "hello-names-lookup", func() {
			defer func() {
				<-h.slots
				wg.Done()
			}()
			current := h.get(ip)
			if ctx.Err() != nil {
				return
			}
			checkResolver := resolver
			usedFallback := false
			if dns, ok := resolver.(*DNSResolver); ok {
				selected := dns.forHelloCheck()
				checkResolver, usedFallback = selected, selected != dns
			}
			name, err := lookupHelloName(ctx, checkResolver, ip, current)
			if name != current {
				h.set(ctx, ip, name)
			}

			resultMu.Lock()
			defer resultMu.Unlock()
			if usedFallback {
				fallbacks++
			}
			switch {
			case err != nil:
				failed = append(failed, ip)
				lastErr = err
			case name == "":
				unconfirmed = append(unconfirmed, ip)
			default:
				confirmed++
			}
		})
	}
	wg.Wait()

	if ctx.Err() != nil {
		return nil // reloaded, disabled or stopped
	}

	h.logger.Info("looked up PTR names of source IPs for EHLO",
		"confirmed", confirmed, "unconfirmed", len(unconfirmed), "failed", len(failed))
	if fallbacks > 0 {
		h.logger.Warn("all native DNS calls exceeded their timeouts, used Go DNS for EHLO",
			"source_ip_count", fallbacks)
	}
	if len(unconfirmed) > 0 {
		h.logger.Warn("source IPs without a PTR name that resolves back to them, using hello_hostname",
			"count", len(unconfirmed), "source_ips", logSample(unconfirmed))
	}
	if len(failed) > 0 {
		h.logger.Warn("could not confirm PTR names for source IPs, retrying",
			"count", len(failed), "source_ips", logSample(failed),
			"retry_in", h.retryInterval.String(), "last_error", lastErr)
	}
	return failed
}

// set stores the name or removes it when empty. Check cancellation under the
// same lock as reload so a late result cannot overwrite the new loop's work.
func (h *helloNames) set(ctx context.Context, sourceIP, name string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ctx.Err() != nil {
		return
	}

	old := h.names[sourceIP]
	if name == "" {
		delete(h.names, sourceIP)
	} else {
		h.names[sourceIP] = name
	}

	if old != "" && old != name {
		h.logger.Info("EHLO name of source IP changed", "source_ip", sourceIP, "old", old, "new", name)
	} else if old != name {
		h.logger.Debug("EHLO name of source IP set", "source_ip", sourceIP, "name", name)
	}
}

// lookupHelloName returns the name to use ("" for hello_hostname) and an error
// if the lookup needs a retry. Keep current on a transient failure unless DNS
// has already ruled it out. Prefer it when several PTR names match so that the
// choice does not depend on the order of the DNS answer.
func lookupHelloName(ctx context.Context, resolver helloResolver, sourceIP, current string) (string, error) {
	addr, err := netip.ParseAddr(sourceIP)
	if err != nil {
		return "", nil
	}
	addr = addr.Unmap()
	// Behind NAT the receiver sees another address, so the name of a private
	// source IP could never match.
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return "", nil
	}

	ptrs, err := resolver.LookupAddr(ctx, sourceIP)
	if err != nil {
		if isDNSNotFound(err) {
			return "", nil
		}
		return current, err
	}

	var candidates []string
	hasCurrent := false
	for _, ptr := range ptrs {
		name, ok := normalizeHelloName(ptr)
		switch {
		case !ok:
		case name == current:
			hasCurrent = true
		default:
			candidates = append(candidates, name)
		}
	}
	slices.Sort(candidates)
	if hasCurrent {
		candidates = slices.Insert(candidates, 0, current)
	}

	// Query only the address family of the source IP: a combined lookup hides
	// the failure of one family when the other one succeeds.
	network := "ip4"
	if addr.Is6() {
		network = "ip6"
	}

	var transientErr error
	for _, name := range candidates {
		if err := ctx.Err(); err != nil {
			return current, err
		}
		// The trailing dot keeps the resolver from applying search domains.
		ips, err := resolver.LookupIP(ctx, network, name+".")
		if err != nil {
			if isDNSNotFound(err) {
				continue
			}
			if name == current {
				return current, err
			}
			transientErr = err
			continue
		}
		for _, ip := range ips {
			if a, ok := netip.AddrFromSlice(ip); ok && a.Unmap() == addr {
				return name, nil
			}
		}
	}
	// The current name was absent or failed its forward check definitively.
	// A transient failure for another candidate only affects the retry.
	return "", transientErr
}

// normalizeHelloName converts a PTR target to the form sent in EHLO and reports
// whether it is a valid fully qualified hostname. PTR records can hold arbitrary
// bytes, so anything but letters, digits and hyphens is rejected.
func normalizeHelloName(ptr string) (string, bool) {
	name := strings.ToLower(strings.TrimSuffix(ptr, "."))
	if len(name) > 253 || !strings.Contains(name, ".") {
		return "", false
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return "", false
	}
	for label := range strings.SplitSeq(name, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		for _, c := range []byte(label) {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "", false
			}
		}
	}
	return name, true
}

// logSample returns the first few source IPs, to keep log lines short.
func logSample(ips []string) []string {
	return ips[:min(len(ips), helloLogSampleSize)]
}
