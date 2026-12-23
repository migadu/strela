package delivery

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"strela/internal/config"

	"golang.org/x/net/dns/dnsmessage"
)

var (
	errHelloNotFound = &net.DNSError{Err: "no such host", IsNotFound: true}
	errHelloServfail = &net.DNSError{Err: "server misbehaving", IsTemporary: true}
)

// fakeHelloResolver answers PTR lookups by IP and address lookups by
// "network name", e.g. "ip4 out-1.example.com.". Unknown names are not found.
type fakeHelloResolver struct {
	mu      sync.Mutex
	ptr     map[string][]string
	addrs   map[string][]string
	errs    map[string]error // by the same keys as ptr and addrs
	queries []string
}

func (f *fakeHelloResolver) lookup(key string, records map[string][]string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries = append(f.queries, key)
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	if r, ok := records[key]; ok {
		return slices.Clone(r), nil
	}
	return nil, errHelloNotFound
}

func (f *fakeHelloResolver) LookupAddr(_ context.Context, ip string) ([]string, error) {
	return f.lookup(ip, f.ptr)
}

func (f *fakeHelloResolver) LookupIP(_ context.Context, network, host string) ([]net.IP, error) {
	addrs, err := f.lookup(network+" "+host, f.addrs)
	var ips []net.IP
	for _, a := range addrs {
		ips = append(ips, net.ParseIP(a))
	}
	return ips, err
}

func (f *fakeHelloResolver) setErr(key string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.errs == nil {
		f.errs = make(map[string]error)
	}
	f.errs[key] = err
}

func (f *fakeHelloResolver) takeQueries() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	q := f.queries
	f.queries = nil
	return q
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func waitForHello(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestLookupHelloName(t *testing.T) {
	const ip = "192.0.2.1"
	tests := []struct {
		name     string
		sourceIP string
		current  string
		resolver *fakeHelloResolver
		want     string
		wantErr  bool
	}{
		{
			name:     "forward-confirmed",
			sourceIP: ip,
			resolver: &fakeHelloResolver{
				ptr:   map[string][]string{ip: {"Out-1.Example.com."}},
				addrs: map[string][]string{"ip4 out-1.example.com.": {"192.0.2.9", ip}},
			},
			want: "out-1.example.com",
		},
		{
			name:     "IPv6 in non-canonical notation",
			sourceIP: "2001:db8:0:0::00e6",
			resolver: &fakeHelloResolver{
				ptr:   map[string][]string{"2001:db8:0:0::00e6": {"out-1.example.com."}},
				addrs: map[string][]string{"ip6 out-1.example.com.": {"2001:db8::e6"}},
			},
			want: "out-1.example.com",
		},
		{
			name:     "resolves to another IP",
			sourceIP: ip,
			resolver: &fakeHelloResolver{
				ptr:   map[string][]string{ip: {"out-1.example.com."}},
				addrs: map[string][]string{"ip4 out-1.example.com.": {"192.0.2.9"}},
			},
		},
		{
			name:     "name does not resolve",
			sourceIP: ip,
			resolver: &fakeHelloResolver{ptr: map[string][]string{ip: {"out-1.example.com."}}},
		},
		{
			name:     "no PTR record",
			sourceIP: ip,
			resolver: &fakeHelloResolver{},
		},
		{
			name:     "PTR lookup fails",
			sourceIP: ip,
			resolver: &fakeHelloResolver{errs: map[string]error{ip: errHelloServfail}},
			wantErr:  true,
		},
		{
			name:     "address lookup fails",
			sourceIP: ip,
			resolver: &fakeHelloResolver{
				ptr:  map[string][]string{ip: {"out-1.example.com."}},
				errs: map[string]error{"ip4 out-1.example.com.": errHelloServfail},
			},
			wantErr: true,
		},
		{
			name:     "several names, independent of answer order",
			sourceIP: ip,
			resolver: &fakeHelloResolver{
				ptr: map[string][]string{ip: {"c.example.com.", "b.example.com.", "a.example.com."}},
				addrs: map[string][]string{
					"ip4 b.example.com.": {ip},
					"ip4 c.example.com.": {ip},
				},
			},
			want: "b.example.com",
		},
		{
			name:     "several names, current one preferred",
			sourceIP: ip,
			current:  "c.example.com",
			resolver: &fakeHelloResolver{
				ptr: map[string][]string{ip: {"b.example.com.", "c.example.com."}},
				addrs: map[string][]string{
					"ip4 b.example.com.": {ip},
					"ip4 c.example.com.": {ip},
				},
			},
			want: "c.example.com",
		},
		{
			name:     "current name fails transiently, no switch to another one",
			sourceIP: ip,
			current:  "c.example.com",
			resolver: &fakeHelloResolver{
				ptr:   map[string][]string{ip: {"b.example.com.", "c.example.com."}},
				addrs: map[string][]string{"ip4 b.example.com.": {ip}},
				errs:  map[string]error{"ip4 c.example.com.": errHelloServfail},
			},
			want:    "c.example.com",
			wantErr: true,
		},
		{
			name:     "current name no longer published",
			sourceIP: ip,
			current:  "old.example.com",
			resolver: &fakeHelloResolver{
				ptr: map[string][]string{ip: {"new.example.com."}},
				addrs: map[string][]string{
					"ip4 new.example.com.": {ip},
					"ip4 old.example.com.": {ip},
				},
			},
			want: "new.example.com",
		},
		{
			name:     "invalid hostname in PTR",
			sourceIP: ip,
			resolver: &fakeHelloResolver{
				ptr:   map[string][]string{ip: {"bad_name.example.com."}},
				addrs: map[string][]string{"ip4 bad_name.example.com.": {ip}},
			},
		},
		{
			name:     "private source IP",
			sourceIP: "10.0.0.1",
			resolver: &fakeHelloResolver{
				ptr:   map[string][]string{"10.0.0.1": {"mta.corp.example.com."}},
				addrs: map[string][]string{"ip4 mta.corp.example.com.": {"10.0.0.1"}},
			},
		},
		{
			name:     "invalid source IP",
			sourceIP: "not-an-ip",
			resolver: &fakeHelloResolver{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := lookupHelloName(t.Context(), tt.resolver, tt.sourceIP, tt.current)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, want error: %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("name = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestNormalizeHelloName(t *testing.T) {
	for ptr, want := range map[string]string{
		"out-230.mta1.example.com.":            "out-230.mta1.example.com",
		"MTA.Example.COM":                      "mta.example.com",
		"localhost.":                           "", // not fully qualified
		"":                                     "",
		".":                                    "",
		"a..example.com.":                      "",
		"-a.example.com.":                      "",
		"a-.example.com.":                      "",
		"a_b.example.com.":                     "",
		"192.0.2.1.":                           "", // address, not a name
		"a.example.com\r\nMAIL FROM:<x@y.zz>.": "",
		strings.Repeat("a", 64) + ".com.":      "",
		strings.Repeat("a.", 127) + "com.":     "",
	} {
		got, ok := normalizeHelloName(ptr)
		if got != want || ok != (want != "") {
			t.Errorf("normalizeHelloName(%q) = %q, %v, want %q", ptr, got, ok, want)
		}
	}
}

// TestHelloNamesRefresh verifies what each lookup outcome does to a name already
// in use: only a definite DNS answer may change or remove it.
func TestHelloNamesRefresh(t *testing.T) {
	const ip = "192.0.2.1"
	r := &fakeHelloResolver{
		ptr:   map[string][]string{ip: {"out-1.example.com."}},
		addrs: map[string][]string{"ip4 out-1.example.com.": {ip}},
	}
	h := newHelloNames([]string{ip}, discardLogger())
	t.Cleanup(h.stop)
	ctx := t.Context()

	if failed := h.refresh(ctx, r, h.sourceIPs); len(failed) != 0 || h.get(ip) != "out-1.example.com" {
		t.Fatalf("after success: name = %q, failed = %v", h.get(ip), failed)
	}

	r.setErr(ip, errHelloServfail)
	if failed := h.refresh(ctx, r, h.sourceIPs); !reflect.DeepEqual(failed, []string{ip}) || h.get(ip) != "out-1.example.com" {
		t.Errorf("after PTR failure: name = %q, failed = %v, want the name kept and %s failed", h.get(ip), failed, ip)
	}

	r.setErr(ip, nil)
	r.setErr("ip4 out-1.example.com.", errors.New("network is unreachable"))
	if failed := h.refresh(ctx, r, h.sourceIPs); !reflect.DeepEqual(failed, []string{ip}) || h.get(ip) != "out-1.example.com" {
		t.Errorf("after address failure: name = %q, failed = %v, want the name kept and %s failed", h.get(ip), failed, ip)
	}

	r.setErr("ip4 out-1.example.com.", errHelloNotFound)
	if failed := h.refresh(ctx, r, h.sourceIPs); len(failed) != 0 || h.get(ip) != "" {
		t.Errorf("after name was removed from DNS: name = %q, failed = %v, want no name", h.get(ip), failed)
	}
}

func TestHelloNamesRetryAfterInvalidation(t *testing.T) {
	const ip = "192.0.2.1"
	for _, tt := range []struct {
		name string
		ptrs []string
	}{
		{"PTR removed", []string{"new.example.com."}},
		{"old name resolves elsewhere", []string{"old.example.com.", "new.example.com."}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := &fakeHelloResolver{
				ptr:   map[string][]string{ip: tt.ptrs},
				addrs: map[string][]string{"ip4 old.example.com.": {"192.0.2.2"}, "ip4 new.example.com.": {ip}},
				errs:  map[string]error{"ip4 new.example.com.": errHelloServfail},
			}
			h := newHelloNames([]string{ip}, discardLogger())
			t.Cleanup(h.stop)
			ctx := t.Context()
			h.set(ctx, ip, "old.example.com")
			failed := h.refresh(ctx, r, h.sourceIPs)
			if got := h.get(ip); got != "" || !slices.Equal(failed, []string{ip}) {
				t.Errorf("after invalidation: name = %q, failed = %v, want fallback and retry", got, failed)
			}
			r.setErr("ip4 new.example.com.", nil)
			h.refresh(ctx, r, failed)
			if got := h.get(ip); got != "new.example.com" {
				t.Errorf("after retry: name = %q, want new.example.com", got)
			}
		})
	}
}

// TestHelloNamesRetriesOnlyFailed verifies the background loop: one lookup of all
// source IPs when enabled, then quick retries of just those that failed.
func TestHelloNamesRetriesOnlyFailed(t *testing.T) {
	const good, bad = "192.0.2.1", "192.0.2.2"
	r := &fakeHelloResolver{
		ptr: map[string][]string{good: {"out-1.example.com."}, bad: {"out-2.example.com."}},
		addrs: map[string][]string{
			"ip4 out-1.example.com.": {good},
			"ip4 out-2.example.com.": {bad},
		},
		errs: map[string]error{bad: errHelloServfail},
	}
	h := newHelloNames([]string{good, bad}, discardLogger())
	t.Cleanup(h.stop)
	h.retryInterval = 20 * time.Millisecond

	h.enable(r)
	h.waitFirst(5 * time.Second)
	if g, b := h.get(good), h.get(bad); g != "out-1.example.com" || b != "" {
		t.Fatalf("after first refresh: %q and %q, want out-1.example.com and none", g, b)
	}

	r.setErr(bad, nil)
	waitForHello(t, "the failed source IP to be retried", func() bool { return h.get(bad) == "out-2.example.com" })

	count := 0
	for _, q := range r.takeQueries() {
		if q == good {
			count++
		}
	}
	if count != 1 {
		t.Errorf("source IP that succeeded was looked up %d times, want 1", count)
	}

	// Nothing failed anymore: no lookups until the next full refresh.
	time.Sleep(5 * h.retryInterval)
	if q := r.takeQueries(); len(q) != 0 {
		t.Errorf("unexpected lookups after all succeeded: %v", q)
	}
}

// A PTR socket read can remain blocked until its deadline even after cancellation.
type blockedHelloResolver struct {
	fakeHelloResolver
	started chan context.Context
	release chan struct{}
}

func (r *blockedHelloResolver) LookupAddr(ctx context.Context, ip string) ([]string, error) {
	r.started <- ctx
	<-r.release
	return r.fakeHelloResolver.LookupAddr(ctx, ip)
}

func TestHelloNamesReloadDuringRefresh(t *testing.T) {
	const ip = "192.0.2.1"
	old := &blockedHelloResolver{
		started: make(chan context.Context, 1),
		release: make(chan struct{}),
	}
	defer close(old.release)
	h := newHelloNames([]string{ip}, discardLogger())
	t.Cleanup(h.stop)
	h.enable(old)

	var oldCtx context.Context
	select {
	case oldCtx = <-old.started:
	case <-time.After(5 * time.Second):
		t.Fatal("old resolver did not start")
	}

	// The replacement must finish before the old PTR lookup returns.
	go h.enable(&fakeHelloResolver{
		ptr:   map[string][]string{ip: {"new.example.com."}},
		addrs: map[string][]string{"ip4 new.example.com.": {ip}},
	})
	select {
	case <-h.firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("new refresh blocked by old PTR lookup")
	}
	if got := h.get(ip); got != "new.example.com" {
		t.Fatalf("after reload: name = %q, want new.example.com", got)
	}
	if oldCtx.Err() == nil {
		t.Error("reload did not cancel the old lookup")
	}
	// A late result from the replaced resolver cannot overwrite the new name.
	h.set(oldCtx, ip, "stale.example.com")
	if got := h.get(ip); got != "new.example.com" {
		t.Errorf("stale result stored: %q", got)
	}
}

// Each reload leaves one uncooperative lookup behind. All refreshes must
// share the worker budget, including those whose contexts were canceled.
func TestHelloNamesRepeatedReloadsBoundLookups(t *testing.T) {
	const ip = "192.0.2.1"
	old := &blockedHelloResolver{
		started: make(chan context.Context, 1),
		release: make(chan struct{}),
	}
	defer close(old.release)
	h := newHelloNames([]string{ip}, discardLogger())
	t.Cleanup(h.stop)
	for i := range helloLookupWorkers {
		h.enable(old)
		select {
		case <-old.started:
		case <-time.After(5 * time.Second):
			t.Fatalf("lookup %d failed to start", i+1)
		}
	}

	// With all slots occupied, a canceled waiter must exit without querying.
	waiter := &fakeHelloResolver{}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		h.refresh(ctx, waiter, h.sourceIPs)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled refresh still waiting for a slot")
	}
	if q := waiter.takeQueries(); len(q) != 0 {
		t.Fatalf("exceeded the limit of %d blocked lookups: %v", helloLookupWorkers, q)
	}

	// Just one free slot must suffice for the latest refresh to make progress.
	h.enable(&fakeHelloResolver{
		ptr:   map[string][]string{ip: {"new.example.com."}},
		addrs: map[string][]string{"ip4 new.example.com.": {ip}},
	})
	old.release <- struct{}{}
	waitForHello(t, "the latest refresh after freeing one worker", func() bool {
		return h.get(ip) == "new.example.com"
	})
}

// Even with every worker waiting on a silent DNS server, reloading with a
// working resolver must not have to wait for the old socket deadlines.
func TestHelloNamesReloadWithAllWorkersBlocked(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	var ips []string
	for i := range helloLookupWorkers {
		ips = append(ips, netip.AddrFrom4([4]byte{192, 0, 2, byte(i + 1)}).String())
	}
	h := newHelloNames(ips, discardLogger())
	t.Cleanup(h.stop)
	h.enable(NewDNSResolver(&config.DNSConfig{
		Resolvers: []string{pc.LocalAddr().String()}, TimeoutSeconds: 30,
	}, discardLogger()))
	pc.SetReadDeadline(time.Now().Add(3 * time.Second))
	buf := make([]byte, 4096)
	for i := range ips {
		if _, _, err := pc.ReadFrom(buf); err != nil {
			t.Fatalf("waiting for PTR query %d: %v", i+1, err)
		}
	}
	h.enable(&fakeHelloResolver{
		ptr:   map[string][]string{ips[0]: {"new.example.com."}},
		addrs: map[string][]string{"ip4 new.example.com.": {ips[0]}},
	})
	select {
	case <-h.firstDone:
		if got := h.get(ips[0]); got != "new.example.com" {
			t.Fatalf("after reload: name = %q, want new.example.com", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("old DNS reads still occupy all workers")
	}
	waitForHello(t, "all DNS workers to exit", func() bool { return len(h.slots) == 0 })
}

func TestHelloNetResolverRespectsSystemPreference(t *testing.T) {
	system := NewDNSResolver(&config.DNSConfig{}, discardLogger())
	r := system.helloNetResolver(t.Context(), "out.example.com.")
	if r.PreferGo != net.DefaultResolver.PreferGo || r.StrictErrors != net.DefaultResolver.StrictErrors {
		t.Fatalf("system DNS settings overridden: PreferGo=%v, StrictErrors=%v", r.PreferGo, r.StrictErrors)
	}
	if r == net.DefaultResolver || r.Dial == nil {
		t.Fatal("Go DNS queries must still use private, cancelable sockets")
	}
	custom := NewDNSResolver(&config.DNSConfig{Resolvers: []string{"127.0.0.1:53"}}, discardLogger())
	if !custom.helloNetResolver(t.Context(), "out.example.com.").PreferGo {
		t.Fatal("custom DNS must use the configured dialer")
	}
}

// Simulate native queries that keep running after each reload.
func blockHelloSystemLookups(t *testing.T, timeout time.Duration) chan struct{} {
	t.Helper()
	started := make(chan context.Context, 1)
	release := make(chan struct{})
	t.Cleanup(func() {
		close(release)
		waitForHello(t, "native calls to release their slots", func() bool { return len(helloSystemSlots) == 0 })
	})
	blocked := func(ctx context.Context, _ *net.Resolver) (string, error) {
		started <- ctx
		<-release
		return "stale.example.com", nil
	}

	for i := range helloLookupWorkers {
		ctx, cancel := context.WithCancel(t.Context())
		d := NewDNSResolver(&config.DNSConfig{TimeoutSeconds: 5}, discardLogger())
		d.timeout = timeout
		done := make(chan error, 1)
		go func() {
			_, err := lookupHelloDNS(ctx, d, "192.0.2.1", blocked)
			done <- err
		}()
		select {
		case inner := <-started:
			cancel()
			if inner.Done() != nil {
				t.Fatal("canceling the caller could release a native slot before the call returns")
			}
		case <-time.After(2 * time.Second):
			cancel()
			t.Fatalf("native lookup %d did not start", i+1)
		}
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled caller returned %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("caller still waiting on native lookup after reload")
		}
	}

	return release
}

func TestHelloSystemLookupsStayBoundedAcrossReloads(t *testing.T) {
	release := blockHelloSystemLookups(t, 5*time.Second)
	system := NewDNSResolver(&config.DNSConfig{TimeoutSeconds: 5}, discardLogger())
	if system.forHelloCheck() != system {
		t.Fatal("switched away from native DNS before the blocked queries exceeded their timeouts")
	}
	system.timeout = 50 * time.Millisecond
	if _, err := system.LookupAddr(t.Context(), "127.0.0.1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("PTR lookup should time out waiting for a native slot, got %v", err)
	}
	if _, err := system.LookupIP(t.Context(), "ip4", "127.0.0.1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("forward lookup should time out waiting for a native slot, got %v", err)
	}

	// Explicit DNS servers are independent of blocked OS calls.
	srv := &fakeDNSServer{records: map[string][]dnsmessage.ResourceBody{
		"new.strela-test.invalid.": {&dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}},
	}}
	srv.start(t)
	custom := newTXTTestResolver(srv.addr)
	if ips, err := custom.LookupIP(t.Context(), "ip4", "new.strela-test.invalid."); err != nil || len(ips) != 1 {
		t.Fatalf("custom resolver blocked by native calls: %v, %v", ips, err)
	}

	release <- struct{}{}
	system.timeout = 2 * time.Second
	if ips, err := system.LookupIP(t.Context(), "ip4", "127.0.0.1"); err != nil || len(ips) != 1 {
		t.Fatalf("system lookup did not recover after a slot opened: %v, %v", ips, err)
	}
}

func TestHelloRefreshWithStuckSystemResolver(t *testing.T) {
	const ip = "192.0.2.1"
	srv := &fakeDNSServer{records: map[string][]dnsmessage.ResourceBody{
		mustReverseName(t, ip):     {&dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("new.strela-test.invalid.")}},
		"new.strela-test.invalid.": {&dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}},
	}}
	srv.start(t)
	release := blockHelloSystemLookups(t, 100*time.Millisecond)
	resolver := NewDNSResolver(&config.DNSConfig{TimeoutSeconds: 1}, discardLogger())
	resolver.system = &net.Resolver{Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, srv.addr)
	}}
	h := newHelloNames([]string{ip}, discardLogger())
	t.Cleanup(h.stop)
	h.set(t.Context(), ip, "old.example.com")
	waitForHello(t, "all native calls to exceed their timeouts", func() bool { return resolver.forHelloCheck() != resolver })
	if failed := h.refresh(t.Context(), resolver, h.sourceIPs); len(failed) != 0 || h.get(ip) != "new.strela-test.invalid" {
		t.Fatalf("stuck native calls blocked refresh: name = %q, failed = %v", h.get(ip), failed)
	}
	if n := srv.udpQueries.Load() + srv.tcpQueries.Load(); n != 2 {
		t.Errorf("expected PTR and forward lookup, got %d queries", n)
	}
	if n := len(helloSystemSlots); n != helloLookupWorkers {
		t.Fatalf("lost track of stuck calls: got %d, want %d", n, helloLookupWorkers)
	}
	custom := newTXTTestResolver(srv.addr)
	if custom.forHelloCheck() != custom {
		t.Fatal("native exhaustion overrode the configured DNS servers")
	}
	release <- struct{}{}
	waitForHello(t, "one native slot to open", func() bool { return len(helloSystemSlots) < helloLookupWorkers })
	if resolver.forHelloCheck() != resolver {
		t.Fatal("failed to return to native DNS when a slot opened")
	}
}

// LookupIP can return on cancellation while a background read is still
// blocked. Observe the socket from the server side for both query types.
func TestHelloDNSCancellationClosesTCP(t *testing.T) {
	for _, kind := range []string{"PTR", "A"} {
		t.Run(kind, func(t *testing.T) {
			started := make(chan struct{}, 1)
			closed := make(chan error, 1)
			srv := &fakeDNSServer{truncateUDP: true, onTCPQuery: func(conn net.Conn) {
				started <- struct{}{}
				_, err := conn.Read(make([]byte, 1))
				closed <- err
			}}
			srv.start(t)
			resolver := newTXTTestResolver(srv.addr)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			go func() {
				if kind == "PTR" {
					resolver.LookupAddr(ctx, "192.0.2.1")
				} else {
					resolver.LookupIP(ctx, "ip4", "out.strela-test.invalid.")
				}
			}()
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("resolver did not retry truncated UDP query over TCP")
			}
			cancel()
			select {
			case err := <-closed:
				if !errors.Is(err, io.EOF) {
					t.Fatalf("expected client to close DNS socket, got %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("DNS socket still open after cancellation")
			}
		})
	}
}

func TestHelloNamesWaitFirstIsBounded(t *testing.T) {
	h := newHelloNames([]string{"192.0.2.1"}, discardLogger())
	t.Cleanup(h.stop)

	start := time.Now()
	h.waitFirst(20 * time.Millisecond) // never enabled, so nothing ever finishes
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("waitFirst blocked for %v", elapsed)
	}
}

func mustReverseName(t *testing.T, ip string) string {
	t.Helper()
	b := netip.MustParseAddr(ip).As4()
	slices.Reverse(b[:])
	return netip.AddrFrom4(b).String() + ".in-addr.arpa."
}

// TestDelivererHelloFromPTR covers the setting end to end against a DNS server:
// names are known once NewDeliverer returns, and a reload switches it off and on.
func TestDelivererHelloFromPTR(t *testing.T) {
	const ip, unconfirmed = "192.0.2.1", "192.0.2.2"
	srv := &fakeDNSServer{records: map[string][]dnsmessage.ResourceBody{
		mustReverseName(t, ip):          {&dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("out-1.strela-test.invalid.")}},
		mustReverseName(t, unconfirmed): {&dnsmessage.PTRResource{PTR: dnsmessage.MustNewName("out-2.strela-test.invalid.")}},
		"out-1.strela-test.invalid.":    {&dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}},
		"out-2.strela-test.invalid.":    {&dnsmessage.AResource{A: [4]byte{192, 0, 2, 99}}},
	}}
	srv.start(t)

	enabled := &config.OutboundConfig{HelloHostname: "mail.example.com", HelloFromPTR: true}
	disabled := &config.OutboundConfig{HelloHostname: "mail.example.com"}

	mxLookup := NewMXLookup(&config.DNSConfig{Resolvers: []string{srv.addr}, TimeoutSeconds: 5}, discardLogger())
	d := NewDeliverer(enabled, &config.ExpandedSourceIPs{IPv4: []string{ip, unconfirmed}}, mxLookup,
		discardLogger(), &config.ReputationConfig{}, nil, nil)
	t.Cleanup(d.Stop)

	for _, tt := range []struct {
		name, sourceIP, protocol, want string
	}{
		{"confirmed", ip, config.ProtocolSMTP, "out-1.strela-test.invalid"},
		{"unconfirmed", unconfirmed, config.ProtocolSMTP, "mail.example.com"},
		{"no source IP", "", config.ProtocolSMTP, "mail.example.com"},
		{"LMTP", ip, config.ProtocolLMTP, "mail.example.com"},
	} {
		if got := d.helloHostname(d.getConfig(), tt.sourceIP, tt.protocol); got != tt.want {
			t.Errorf("%s: EHLO name = %q, want %q", tt.name, got, tt.want)
		}
	}

	d.ReloadConfig(disabled)
	if got := d.helloHostname(d.getConfig(), ip, config.ProtocolSMTP); got != "mail.example.com" {
		t.Errorf("after disabling: EHLO name = %q, want hello_hostname", got)
	}
	d.ReloadConfig(enabled)
	waitForHello(t, "the PTR name after enabling again", func() bool {
		return d.helloHostname(d.getConfig(), ip, config.ProtocolSMTP) == "out-1.strela-test.invalid"
	})
}

func TestDelivererHelloFromPTRDisabledDoesNoLookups(t *testing.T) {
	srv := &fakeDNSServer{}
	srv.start(t)
	mxLookup := NewMXLookup(&config.DNSConfig{Resolvers: []string{srv.addr}, TimeoutSeconds: 1}, discardLogger())
	cfg := &config.OutboundConfig{HelloHostname: "mail.example.com"}
	d := NewDeliverer(cfg, &config.ExpandedSourceIPs{IPv4: []string{"192.0.2.1"}}, mxLookup,
		discardLogger(), &config.ReputationConfig{}, nil, nil)
	t.Cleanup(d.Stop)

	d.ReloadConfig(cfg)
	time.Sleep(50 * time.Millisecond)
	if n := srv.udpQueries.Load() + srv.tcpQueries.Load(); n != 0 {
		t.Errorf("%d DNS queries although hello_from_ptr is off", n)
	}
}

// TestDNSResolver_LookupIP_ReportsFailureOfOneFamily verifies the reason LookupIP
// exists: with working A but failing AAAA records, LookupHost succeeds, which
// would make an IPv6 PTR name look unconfirmed rather than temporarily unknown.
func TestDNSResolver_LookupIP_ReportsFailureOfOneFamily(t *testing.T) {
	const name = "out-1.strela-test.invalid."
	srv := &fakeDNSServer{
		records:  map[string][]dnsmessage.ResourceBody{name: {&dnsmessage.AResource{A: [4]byte{192, 0, 2, 1}}}},
		servfail: map[dnsmessage.Type]bool{dnsmessage.TypeAAAA: true},
	}
	srv.start(t)
	resolver := newTXTTestResolver(srv.addr)

	ips, err := resolver.LookupIP(t.Context(), "ip4", name)
	if err != nil || len(ips) != 1 || ips[0].String() != "192.0.2.1" {
		t.Errorf("ip4: got %v, %v, want 192.0.2.1", ips, err)
	}
	if _, err := resolver.LookupIP(t.Context(), "ip6", name); err == nil || isDNSNotFound(err) {
		t.Errorf("ip6: error = %v, want a transient failure", err)
	}
	if _, err := resolver.LookupIP(t.Context(), "ip4", "missing.strela-test.invalid."); !isDNSNotFound(err) {
		t.Errorf("missing name: error = %v, want not found", err)
	}
}

// greetingServer is a fake MX/LMTP server that records the names clients greet
// it with.
type greetingServer struct {
	port        int
	tlsConfig   *tls.Config
	starttls    bool
	implicitTLS bool

	mu    sync.Mutex
	names []string
}

func (s *greetingServer) start(t *testing.T) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	s.port = ln.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
}

func (s *greetingServer) serve(conn net.Conn) {
	defer func() { conn.Close() }()
	usedTLS := s.implicitTLS
	if s.implicitTLS {
		conn = tls.Server(conn, s.tlsConfig)
	}
	reader := bufio.NewReader(conn)
	conn.Write([]byte("220 fake\r\n"))
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(strings.TrimSpace(line), " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "LHLO":
			s.mu.Lock()
			s.names = append(s.names, arg)
			s.mu.Unlock()
			if s.starttls && !usedTLS {
				conn.Write([]byte("250-fake\r\n250 STARTTLS\r\n"))
			} else {
				conn.Write([]byte("250 fake\r\n"))
			}
		case "STARTTLS":
			conn.Write([]byte("220 ready\r\n"))
			conn = tls.Server(conn, s.tlsConfig)
			reader = bufio.NewReader(conn)
			usedTLS = true
		default:
			conn.Write([]byte("250 OK\r\n"))
		}
	}
}

// TestDialAndHelloSendsPTRName verifies the name on the wire for every way a
// connection is set up. All greetings of a connection must use the same name,
// including those repeated after STARTTLS or after the plaintext reconnect.
func TestDialAndHelloSendsPTRName(t *testing.T) {
	const ptrName, fallback = "out-1.example.com", "test.example.com"
	for _, tt := range []struct {
		name      string
		server    *greetingServer
		protocol  string
		sourceIP  string
		disabled  bool
		want      string
		greetings int
	}{
		{name: "plaintext reconnect", server: &greetingServer{}, protocol: config.ProtocolSMTP, sourceIP: "127.0.0.1", want: ptrName, greetings: 2},
		{name: "STARTTLS", server: &greetingServer{starttls: true}, protocol: config.ProtocolSMTP, sourceIP: "127.0.0.1", want: ptrName, greetings: 2},
		{name: "implicit TLS", server: &greetingServer{implicitTLS: true}, protocol: config.ProtocolSMTP, sourceIP: "127.0.0.1", want: ptrName, greetings: 1},
		{name: "no source IP", server: &greetingServer{}, protocol: config.ProtocolSMTP, want: fallback, greetings: 2},
		{name: "disabled", server: &greetingServer{}, protocol: config.ProtocolSMTP, sourceIP: "127.0.0.1", disabled: true, want: fallback, greetings: 2},
		{name: "LMTP", server: &greetingServer{}, protocol: config.ProtocolLMTP, sourceIP: "127.0.0.1", want: fallback, greetings: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := tt.server
			srv.tlsConfig = &tls.Config{Certificates: []tls.Certificate{negativeSerialCertificate(t)}}
			srv.start(t)

			d := newDialTestDeliverer(t, srv.port)
			t.Cleanup(d.Stop)
			d.config.HelloFromPTR = !tt.disabled
			d.config.LMTPPort = srv.port
			d.config.SMTPImplicitTLS = srv.implicitTLS
			// Loopback addresses are never looked up, so set the name directly.
			d.helloNames.names["127.0.0.1"] = ptrName

			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			dr, _, err := d.dialAndHello(ctx, testLogger(), "trace", "127.0.0.1", []string{"127.0.0.1"},
				tt.sourceIP, false, tt.protocol, d.config)
			if err != nil {
				t.Fatal(err)
			}
			if dr.Client != nil {
				// STARTTLS defers the second greeting to the first command.
				if err := dr.Client.Noop(); err != nil {
					t.Fatal(err)
				}
				dr.Client.Close()
			} else {
				dr.Conn.Close()
			}

			srv.mu.Lock()
			defer srv.mu.Unlock()
			want := slices.Repeat([]string{tt.want}, tt.greetings)
			if !reflect.DeepEqual(srv.names, want) {
				t.Errorf("server was greeted with %q, want %q", srv.names, want)
			}
		})
	}
}
