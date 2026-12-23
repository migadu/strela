package delivery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"reflect"
	"sync"
	"testing"

	"strela/internal/config"
)

// isDNSNotFound drives the permanent/transient split in lookupDNS: a "not found"
// result (NXDOMAIN/NODATA) is permanent, anything else (SERVFAIL, timeout,
// network) is transient and must stay retryable. Lock that classification.
func TestIsDNSNotFound(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nxdomain/nodata", &net.DNSError{Err: "no such host", IsNotFound: true}, true},
		{"wrapped not found", fmt.Errorf("MX lookup failed: %w", &net.DNSError{IsNotFound: true}), true},
		{"timeout", &net.DNSError{Err: "i/o timeout", IsTimeout: true}, false},
		{"temporary servfail", &net.DNSError{Err: "server misbehaving", IsTemporary: true}, false},
		{"dial failure (not a DNSError)", errors.New("all DNS resolvers failed"), false},
		{"wrapped transient", fmt.Errorf("address lookup failed: %w", &net.DNSError{IsTimeout: true}), false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isDNSNotFound(tc.err); got != tc.want {
				t.Fatalf("isDNSNotFound(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// A config reload (SIGHUP) swaps the DNS resolver and cache TTLs while deliveries
// are using them. Run with -race: it fails if any reader is not synchronized with
// ReloadConfig.
func TestMXLookup_ReloadConfigDuringLookups(t *testing.T) {
	const dkimName = "key1._domainkey.strela-test.invalid"
	srv := startFakeDNSServer(t, map[string][]string{
		dkimName + ".": {"v=DKIM1; k=rsa; p=abc"},
	}, false)

	d := newDialTestDeliverer(t, 25)
	t.Cleanup(d.Stop)

	dnsCfg := &config.DNSConfig{
		Resolvers:               []string{srv.addr},
		TimeoutSeconds:          5,
		CacheTTLSeconds:         60,
		CacheNegativeTTLSeconds: 60,
	}
	d.mxLookup.ReloadConfig(dnsCfg) // before the first lookup: never use the system resolver

	// Every iteration looks up another name, so none is answered from the cache.
	ctx := context.Background()
	readers := map[string]func(i int) error{
		"Lookup, MX found": func(i int) error {
			// An address literal resolves to itself without a DNS query and so
			// becomes its own implicit MX, which is cached with the positive TTL.
			records, err := d.mxLookup.Lookup(ctx, fmt.Sprintf("127.0.0.%d", i+1))
			if err == nil && len(records) != 1 {
				err = fmt.Errorf("expected 1 record, got %d", len(records))
			}
			return err
		},
		"Lookup, no MX": func(i int) error {
			_, err := d.mxLookup.Lookup(ctx, fmt.Sprintf("d%d.strela-test.invalid", i))
			if !errors.Is(err, errNoMXRecords) {
				return fmt.Errorf("expected errNoMXRecords, got: %v", err)
			}
			return nil
		},
		"resolveMXHost": func(i int) error {
			_, _, _, err := d.resolveMXHost(ctx, d.logger, fmt.Sprintf("mx%d.strela-test.invalid", i))
			if !isDNSNotFound(err) {
				return fmt.Errorf("expected a DNS not-found error, got: %v", err)
			}
			return nil
		},
		"dkimTXTResolver": func(int) error {
			_, err := d.dkimTXTResolver().LookupTXT(ctx, dkimName)
			return err
		},
	}

	var wg sync.WaitGroup
	for name, read := range readers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 20 {
				if err := read(i); err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
			}
		}()
	}
	readersDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(readersDone)
	}()

	for reloading := true; reloading; {
		d.mxLookup.ReloadConfig(dnsCfg)
		select {
		case <-readersDone:
			reloading = false
		default:
		}
	}

	// Lookups that start after a reload use the new resolver.
	reloaded := *dnsCfg
	reloaded.Resolvers = []string{"192.0.2.53:53"} // not queried
	d.mxLookup.ReloadConfig(&reloaded)
	resolver, ok := d.dkimTXTResolver().(*DNSResolver)
	if !ok {
		t.Fatalf("Expected the configured resolver, got %T", d.dkimTXTResolver())
	}
	if !reflect.DeepEqual(resolver.resolvers, reloaded.Resolvers) {
		t.Errorf("Expected resolvers %q after reload, got %q", reloaded.Resolvers, resolver.resolvers)
	}
}
