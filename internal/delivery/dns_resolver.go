package delivery

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"strela/internal/config"
	"strela/internal/recovery"
)

// DNSResolver handles DNS queries with custom resolvers, round-robin distribution,
// and UDP-to-TCP fallback. It supports multiple DNS servers for redundancy and
// automatically falls back to TCP when UDP responses are truncated. The resolver
// uses an atomic counter for thread-safe round-robin selection across configured
// DNS servers.
type DNSResolver struct {
	resolvers  []string
	system     *net.Resolver // optional override for system DNS
	timeout    time.Duration
	logger     *slog.Logger
	currentIdx atomic.Uint32 // Round-robin counter for resolver selection
}

// NewDNSResolver creates a new DNS resolver with custom configuration.
// If no custom resolvers are specified in the config, the system's default resolver
// will be used. The timeout applies to individual DNS queries.
func NewDNSResolver(cfg *config.DNSConfig, logger *slog.Logger) *DNSResolver {
	return &DNSResolver{
		resolvers: cfg.Resolvers,
		timeout:   time.Duration(cfg.TimeoutSeconds) * time.Second,
		logger:    logger,
	}
}

// netResolver returns the resolver to use for a lookup of name: a Go resolver
// that dials the configured DNS servers, or the system's default resolver when
// no custom resolvers are configured.
func (d *DNSResolver) netResolver(name string) *net.Resolver {
	if len(d.resolvers) == 0 {
		if d.system != nil {
			return d.system
		}
		return net.DefaultResolver
	}
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.dialResolver(ctx, network, name)
		},
	}
}

// dialResolver connects to one of the configured DNS servers, starting from the
// round-robin position and moving on to the next server if one cannot be reached.
// UDP is tried first, with TCP as fallback if the UDP dial fails. When the Go
// resolver asks for TCP (it does so to retry a truncated UDP response), only TCP
// is dialed so the retry can fetch the full answer.
func (d *DNSResolver) dialResolver(ctx context.Context, network, name string) (net.Conn, error) {
	wantTCP := strings.HasPrefix(network, "tcp")

	// Get starting index using round-robin
	startIdx := int(d.currentIdx.Add(1) % uint32(len(d.resolvers)))

	var lastErr error
	for i := 0; i < len(d.resolvers); i++ {
		idx := (startIdx + i) % len(d.resolvers)
		customResolver := d.resolvers[idx]

		d.logger.Debug("attempting DNS resolver",
			"resolver", customResolver,
			"name", name,
			"resolver_index", idx,
			"network", network)

		dialer := &net.Dialer{
			Timeout: d.timeout,
		}

		if !wantTCP {
			// Try UDP first (faster, lower overhead)
			conn, err := dialer.DialContext(ctx, "udp", customResolver)
			if err == nil {
				d.logger.Debug("connected to DNS resolver via UDP",
					"resolver", customResolver,
					"resolver_index", idx)
				return conn, nil
			}

			d.logger.Debug("UDP DNS failed, trying TCP",
				"resolver", customResolver,
				"error", err)
		}

		conn, err := dialer.DialContext(ctx, "tcp", customResolver)
		if err != nil {
			d.logger.Warn("DNS resolver failed",
				"resolver", customResolver,
				"resolver_index", idx,
				"network", network,
				"error", err)
			lastErr = err
			continue
		}

		d.logger.Debug("connected to DNS resolver via TCP",
			"resolver", customResolver,
			"resolver_index", idx)
		return conn, nil
	}

	return nil, fmt.Errorf("all DNS resolvers failed, last error: %w", lastErr)
}

// resolverError corrects the server named in a DNS error. With custom resolvers
// the Go resolver still names a server from the system's resolv.conf in its
// errors, although the query was sent to one of the configured resolvers.
func (d *DNSResolver) resolverError(err error) error {
	var dnsErr *net.DNSError
	if len(d.resolvers) == 0 || !errors.As(err, &dnsErr) {
		return err
	}
	fixed := *dnsErr
	fixed.Server = strings.Join(d.resolvers, ",")
	return &fixed
}

// LookupMX performs MX record lookup with timeout and custom resolver support.
// It uses a round-robin strategy to distribute queries across configured DNS servers,
// trying each server with UDP first, then falling back to TCP if needed. If custom
// resolvers are not configured, it uses the system's default resolver. The method
// is context-aware and respects the configured timeout.
func (d *DNSResolver) LookupMX(ctx context.Context, domain string) ([]*net.MX, error) {
	// Create context with timeout
	timeoutCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	// Perform MX lookup
	startTime := time.Now()
	mxRecords, err := d.netResolver(domain).LookupMX(timeoutCtx, domain)
	duration := time.Since(startTime)

	if err != nil {
		err = d.resolverError(err)
		d.logger.Error("MX lookup failed",
			"domain", domain,
			"duration", duration,
			"error", err)
		return nil, fmt.Errorf("MX lookup failed: %w", err)
	}

	d.logger.Debug("MX lookup successful",
		"domain", domain,
		"records", len(mxRecords),
		"duration", duration)

	return mxRecords, nil
}

// LookupHost performs A/AAAA record lookup with timeout and custom resolver support.
// Similar to LookupMX, it uses round-robin distribution across DNS servers with UDP-to-TCP
// fallback. Returns a list of IP addresses (both IPv4 and IPv6) for the given hostname.
// This method is context-aware and respects the configured timeout.
func (d *DNSResolver) LookupHost(ctx context.Context, host string) ([]string, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	addrs, err := d.netResolver(host).LookupHost(timeoutCtx, host)
	if err != nil {
		return nil, fmt.Errorf("host lookup failed: %w", d.resolverError(err))
	}

	return addrs, nil
}

// helloNetResolver preserves the system's resolver selection unless custom
// servers are configured. If Go handles the query, keep its sockets private
// so a reload can close them without interrupting unrelated lookups.
func (d *DNSResolver) helloNetResolver(ctx context.Context, name string) *net.Resolver {
	base := d.netResolver(name)
	dial := base.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return &net.Resolver{
		PreferGo:     base.PreferGo,
		StrictErrors: base.StrictErrors,
		Dial: func(dialCtx context.Context, network, server string) (net.Conn, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// The system lookup may be detached from ctx. Keep the DNS
			// attempt's deadline and also cancel a pending dial on reload.
			connectCtx, cancel := context.WithCancel(dialCtx)
			defer cancel()
			stop := context.AfterFunc(ctx, cancel)
			defer stop()
			conn, err := dial(connectCtx, network, server)
			if err != nil {
				return nil, err
			}
			// Keep the original connection so net.Resolver recognizes UDP.
			context.AfterFunc(ctx, func() { conn.Close() })
			return conn, nil
		},
	}
}

// A native resolver call can outlive its caller. Share this limit across
// resolver replacements so repeated reloads cannot accumulate blocked calls.
var helloSystemSlots = make(chan struct{}, helloLookupWorkers)
var helloSystemDeadlines sync.Map // lookup context -> time.Time, retained until the native call returns

// forHelloCheck picks one resolver for both PTR and forward confirmation.
// Only bypass the native resolver if every slot is held beyond its timeout.
// A busy batch or a reload canceling healthy calls must not change DNS views.
func (d *DNSResolver) forHelloCheck() *DNSResolver {
	if len(d.resolvers) != 0 || len(helloSystemSlots) < cap(helloSystemSlots) {
		return d
	}
	base := d.netResolver("")
	if base.PreferGo {
		return d
	}
	now := time.Now()
	overdue := 0
	helloSystemDeadlines.Range(func(_, deadline any) bool {
		if now.Before(deadline.(time.Time)) {
			return false
		}
		overdue++
		return true
	})
	if overdue < cap(helloSystemSlots) {
		return d
	}
	return &DNSResolver{
		system:  &net.Resolver{PreferGo: true, StrictErrors: base.StrictErrors, Dial: base.Dial},
		timeout: d.timeout,
		logger:  d.logger,
	}
}

// lookupHelloDNS applies one deadline to waiting for a slot and resolving.
// Only a resolver that prefers Go is guaranteed to use the cancelable dialer.
func lookupHelloDNS[T any](ctx context.Context, d *DNSResolver, name string,
	lookup func(context.Context, *net.Resolver) (T, error),
) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	r := d.helloNetResolver(ctx, name)
	if r.PreferGo {
		return lookup(ctx, r)
	}

	var zero T
	select {
	case helloSystemSlots <- struct{}{}:
	case <-ctx.Done():
		return zero, ctx.Err()
	}

	// Passing a cancelable context to a native lookup would let Go return
	// while libc is still blocked. Keep the slot until the real call ends,
	// but let the refresh stop waiting as soon as it is canceled or times out.
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	// Use the full DNS timeout even if the caller cancels early on reload.
	helloSystemDeadlines.Store(ctx, time.Now().Add(d.timeout))
	recovery.SafeGo(d.logger, "hello-system-lookup", func() {
		defer func() { <-helloSystemSlots }()
		defer helloSystemDeadlines.Delete(ctx)
		if ctx.Err() != nil {
			return
		}
		value, err := lookup(context.WithoutCancel(ctx), r)
		done <- result{value, err}
	})
	select {
	case res := <-done:
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		return res.value, res.err
	case <-ctx.Done():
		return zero, ctx.Err()
	}
}

// LookupIP performs an address lookup for one address family ("ip4" for A, "ip6"
// for AAAA) with timeout and custom resolver support. Unlike LookupHost, it does
// not hide a failed lookup in one family behind a successful one in the other.
func (d *DNSResolver) LookupIP(ctx context.Context, network, host string) ([]net.IP, error) {
	ips, err := lookupHelloDNS(ctx, d, host, func(ctx context.Context, r *net.Resolver) ([]net.IP, error) {
		return r.LookupIP(ctx, network, host)
	})
	if err != nil {
		return nil, fmt.Errorf("%s lookup failed: %w", network, d.resolverError(err))
	}

	return ips, nil
}

// LookupAddr performs a reverse (PTR) lookup for an IP address with timeout and
// custom resolver support. With system DNS the OS determines lookup order.
func (d *DNSResolver) LookupAddr(ctx context.Context, ip string) ([]string, error) {
	names, err := lookupHelloDNS(ctx, d, ip, func(ctx context.Context, r *net.Resolver) ([]string, error) {
		return r.LookupAddr(ctx, ip)
	})
	// If some of the records are malformed, the valid ones are returned along
	// with an error.
	if err != nil && len(names) == 0 {
		return nil, fmt.Errorf("PTR lookup failed: %w", d.resolverError(err))
	}

	return names, nil
}

// LookupTXT performs TXT record lookup with timeout and custom resolver support.
// Like LookupMX and LookupHost, it goes through the configured DNS servers (or the
// system's default resolver when none are configured). It is used for DKIM record
// validation so that those lookups honor the [dns] resolvers setting.
func (d *DNSResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	timeoutCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()

	records, err := d.netResolver(name).LookupTXT(timeoutCtx, name)
	if err != nil {
		return nil, fmt.Errorf("TXT lookup failed: %w", d.resolverError(err))
	}

	return records, nil
}
