package resolve

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestResolverCachesRotatesAndNeverServesStaleAfterFailure(t *testing.T) {
	calls := 0
	fail := false
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			calls++
			if fail {
				return nil, errors.New("dns failed")
			}
			return []net.IPAddr{
				{IP: net.ParseIP("192.0.2.1")},
				{IP: net.ParseIP("192.0.2.2")},
				{IP: net.ParseIP("2001:db8::1")},
			}, nil
		},
	}
	first, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || first.IP.String() != "192.0.2.1" {
		t.Fatalf("first resolve = %+v, err=%v", first, err)
	}
	second, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || second.IP.String() != "192.0.2.2" {
		t.Fatalf("second resolve = %+v, err=%v", second, err)
	}
	third, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || third.IP.String() != "192.0.2.1" {
		t.Fatalf("third resolve should rotate back: %+v err=%v", third, err)
	}
	if calls != 1 {
		t.Fatalf("expected one cached lookup, got %d", calls)
	}

	// Force expiry; a failed refresh must return an error instead of a stale
	// address, and must evict the cache entry.
	r.mu.Lock()
	for _, entry := range r.cache {
		entry.expires = time.Now().Add(-time.Second)
	}
	r.mu.Unlock()
	fail = true
	if _, err := r.Resolve(context.Background(), "example.test", "ipv4"); err == nil {
		t.Fatal("expected DNS failure")
	}
	fail = false
	got, err := r.Resolve(context.Background(), "example.test", "ipv6")
	if err != nil || got.IP.String() != "2001:db8::1" || !got.V6 {
		t.Fatalf("ipv6 resolve = %+v err=%v", got, err)
	}
	if calls != 3 {
		t.Fatalf("expected two failed/success refresh lookups, total calls=%d", calls)
	}
}

func TestResolverLiteralAndFamilyRules(t *testing.T) {
	r := &Resolver{Lookup: func(context.Context, string) ([]net.IPAddr, error) {
		t.Fatal("literal IP must not call DNS")
		return nil, nil
	}}
	v4, err := r.Resolve(context.Background(), "127.0.0.1", "ipv4")
	if err != nil || v4.IP.String() != "127.0.0.1" || v4.V6 {
		t.Fatalf("literal v4 = %+v err=%v", v4, err)
	}
	if _, err := r.Resolve(context.Background(), "127.0.0.1", "ipv6"); err == nil {
		t.Fatal("family mismatch should fail")
	}
	v6, err := r.Resolve(context.Background(), "2001:db8::1", "auto")
	if err != nil || v6.IP.String() != "2001:db8::1" || !v6.V6 {
		t.Fatalf("literal v6 = %+v err=%v", v6, err)
	}
}
