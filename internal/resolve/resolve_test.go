package resolve

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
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

func TestResolverTTLStartsAfterLookup(t *testing.T) {
	const ttl = 200 * time.Millisecond
	entered := make(chan struct{})
	release := make(chan struct{})
	var lookupReturned time.Time
	r := &Resolver{
		TTL: ttl,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			close(entered)
			<-release
			lookupReturned = time.Now()
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
		},
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.Resolve(context.Background(), "example.test", "ipv4")
		done <- err
	}()
	<-entered
	time.Sleep(150 * time.Millisecond)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	entry := r.cache["example.test\x00ipv4"]
	r.mu.Unlock()
	if entry == nil {
		t.Fatal("cache entry missing")
	}
	if remaining := entry.expires.Sub(lookupReturned); remaining < ttl/2 {
		t.Fatalf("cache TTL started before lookup finished: expires %s after lookup, want about %s", remaining, ttl)
	}
}

func TestResolverCoalescesConcurrentMisses(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			calls.Add(1)
			once.Do(func() { close(entered) })
			<-release
			return []net.IPAddr{
				{IP: net.ParseIP("192.0.2.1")},
				{IP: net.ParseIP("192.0.2.2")},
			}, nil
		},
	}
	const n = 16
	results := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			_, err := r.Resolve(context.Background(), "example.test", "ipv4")
			results <- err
		}()
	}
	<-entered
	time.Sleep(50 * time.Millisecond)
	close(release)
	for i := 0; i < n; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent resolve: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}
}

func TestResolverFailureKeepsConcurrentFreshEntry(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			if calls.Add(1) == 1 {
				close(started)
				<-release
				return nil, errors.New("dns failed")
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.9")}}, nil
		},
	}
	key := "example.test\x00ipv4"
	stale := &cacheEntry{
		addrs:   []Address{{IP: net.ParseIP("192.0.2.1")}},
		expires: time.Now().Add(-time.Second),
	}
	fresh := &cacheEntry{
		addrs:   []Address{{IP: net.ParseIP("192.0.2.9")}},
		expires: time.Now().Add(time.Minute),
	}
	r.cache = map[string]*cacheEntry{key: stale}
	errCh := make(chan error, 1)
	go func() {
		_, err := r.Resolve(context.Background(), "example.test", "ipv4")
		errCh <- err
	}()
	<-started
	r.mu.Lock()
	r.cache[key] = fresh
	r.mu.Unlock()
	close(release)
	if err := <-errCh; err == nil {
		t.Fatal("expected lookup failure")
	}
	r.mu.Lock()
	got := r.cache[key]
	r.mu.Unlock()
	if got != fresh {
		t.Fatal("failed refresh evicted a concurrently written fresh cache entry")
	}
	addr, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || addr.IP.String() != "192.0.2.9" {
		t.Fatalf("fresh entry should be served from cache: %+v err=%v", addr, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected extra lookup, calls = %d", calls.Load())
	}
}

func TestResolverIPv4MappedLiteralMatchesDNS(t *testing.T) {
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			t.Fatal("literal IP must not call DNS")
			return nil, nil
		},
	}
	for _, family := range []string{"auto", "ipv4"} {
		got, err := r.Resolve(context.Background(), "::ffff:192.0.2.1", family)
		if err != nil || got.IP.String() != "192.0.2.1" || got.V6 {
			t.Fatalf("mapped literal family=%s: %+v err=%v", family, got, err)
		}
	}
	if _, err := r.Resolve(context.Background(), "::ffff:192.0.2.1", "ipv6"); err == nil {
		t.Fatal("IPv4-mapped literal must not satisfy family=ipv6")
	}

	dns := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{{IP: net.ParseIP("::ffff:192.0.2.5")}}, nil
		},
	}
	got, err := dns.Resolve(context.Background(), "example.test", "auto")
	if err != nil || got.IP.String() != "192.0.2.5" || got.V6 {
		t.Fatalf("mapped DNS result: %+v err=%v", got, err)
	}
}

func TestResolverMappedLiteralWithZoneDropsZone(t *testing.T) {
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			t.Fatal("literal IP must not call DNS")
			return nil, nil
		},
	}
	got, err := r.Resolve(context.Background(), "::ffff:127.0.0.1%lo", "auto")
	if err != nil {
		t.Fatal(err)
	}
	if got.IP.String() != "127.0.0.1" || got.V6 || got.Zone != "" || got.String() != "127.0.0.1" {
		t.Fatalf("mapped literal with zone = %+v (string %q)", got, got.String())
	}
}

func TestFilterAddressesDropsZoneForMappedIPv4(t *testing.T) {
	got := filterAddresses([]net.IPAddr{{IP: net.ParseIP("::ffff:192.0.2.5"), Zone: "eth0"}}, "auto")
	if len(got) != 1 {
		t.Fatalf("filterAddresses returned %d results: %+v", len(got), got)
	}
	if got[0].IP.String() != "192.0.2.5" || got[0].V6 || got[0].Zone != "" || got[0].String() != "192.0.2.5" {
		t.Fatalf("mapped DNS address retained IPv6 zone: %+v (string %q)", got[0], got[0].String())
	}
}

func TestResolverLeaderCancelDoesNotFailWaiter(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	release := make(chan struct{})
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			calls.Add(1)
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
		},
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	leaderErr := make(chan error, 1)
	go func() {
		_, err := r.Resolve(leaderCtx, "example.test", "ipv4")
		leaderErr <- err
	}()
	<-entered
	waiterErr := make(chan error, 1)
	go func() {
		_, err := r.Resolve(context.Background(), "example.test", "ipv4")
		waiterErr <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the waiter join the flight
	cancelLeader()
	select {
	case err := <-leaderErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled leader error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled leader did not return promptly")
	}
	close(release)
	select {
	case err := <-waiterErr:
		if err != nil {
			t.Fatalf("healthy waiter failed after leader cancellation: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not finish")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}
}

func TestResolverShortTimeoutLeaderDoesNotFailLongWaiter(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	var once sync.Once
	release := make(chan struct{})
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			calls.Add(1)
			once.Do(func() { close(entered) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.7")}}, nil
		},
	}
	leaderCtx, cancelLeader := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancelLeader()
	leaderErr := make(chan error, 1)
	go func() {
		_, err := r.Resolve(leaderCtx, "example.test", "ipv4")
		leaderErr <- err
	}()
	<-entered
	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelWaiter()
	waiterErr := make(chan error, 1)
	go func() {
		_, err := r.Resolve(waiterCtx, "example.test", "ipv4")
		waiterErr <- err
	}()
	time.Sleep(20 * time.Millisecond) // let the waiter join the flight
	select {
	case err := <-leaderErr:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("short-timeout leader error = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("short-timeout leader did not return")
	}
	close(release)
	select {
	case err := <-waiterErr:
		if err != nil {
			t.Fatalf("long-timeout waiter failed after leader timeout: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiter did not finish")
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}
}

func TestResolverSharedLookupTimeoutRetriesLiveWaiter(t *testing.T) {
	var calls atomic.Int32
	r := &Resolver{
		TTL:           time.Minute,
		LookupTimeout: 40 * time.Millisecond,
		Lookup: func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			if calls.Add(1) == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.9")}}, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	got, err := r.Resolve(ctx, "example.test", "ipv4")
	if err != nil || got.IP.String() != "192.0.2.9" {
		t.Fatalf("live waiter did not retry after shared lookup timeout: %+v err=%v", got, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("lookup calls = %d, want 2", got)
	}
}

func TestResolverPropagatesImmediateLookupContextError(t *testing.T) {
	for _, ctxMode := range []string{"background", "deadline"} {
		for _, lookupErr := range []error{context.DeadlineExceeded, context.Canceled} {
			t.Run(ctxMode+"/"+lookupErr.Error(), func(t *testing.T) {
				var calls atomic.Int32
				r := &Resolver{
					TTL: time.Minute,
					Lookup: func(context.Context, string) ([]net.IPAddr, error) {
						calls.Add(1)
						return nil, lookupErr
					},
				}
				ctx := context.Background()
				cancel := func() {}
				if ctxMode == "deadline" {
					ctx, cancel = context.WithTimeout(context.Background(), 2*time.Second)
				}
				defer cancel()
				errCh := make(chan error, 1)
				go func() {
					_, err := r.Resolve(ctx, "example.test", "ipv4")
					errCh <- err
				}()
				select {
				case err := <-errCh:
					if !errors.Is(err, lookupErr) {
						t.Fatalf("Resolve error = %v, want %v", err, lookupErr)
					}
				case <-time.After(500 * time.Millisecond):
					t.Fatalf("Resolve did not return promptly after %d lookup calls", calls.Load())
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("lookup calls = %d, want 1 for an immediate context error from Lookup", got)
				}
			})
		}
	}
}

func TestResolverBackgroundCallerBoundsRepeatedSharedLookupTimeout(t *testing.T) {
	var calls atomic.Int32
	r := &Resolver{
		TTL:           time.Minute,
		LookupTimeout: 15 * time.Millisecond,
		Lookup: func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			calls.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	done := make(chan error, 1)
	go func() {
		_, err := r.Resolve(context.Background(), "example.test", "ipv4")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Resolve succeeded after repeated shared lookup timeouts")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shared lookup timeout leaked context.DeadlineExceeded: %v", err)
		}
		if !errors.Is(err, ErrSharedLookupTimeout) {
			t.Fatalf("Resolve error = %v, want ErrSharedLookupTimeout", err)
		}
		if !strings.Contains(err.Error(), "shared lookup timed out") ||
			!strings.Contains(err.Error(), "attempts") {
			t.Fatalf("Resolve error lacks explicit shared timeout context: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Resolve did not stop after repeated shared lookup timeouts")
	}
	if got := calls.Load(); got < 1 || got > maxLookupRetries+1 {
		t.Fatalf("lookup calls = %d, want between 1 and %d", got, maxLookupRetries+1)
	}
}

func TestResolverCanceledSoleLeaderStartsFreshFlight(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	r := &Resolver{
		TTL:           time.Minute,
		LookupTimeout: 5 * time.Second,
		Lookup: func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			if calls.Add(1) == 1 {
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.2")}}, nil
		},
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := r.Resolve(leaderCtx, "example.test", "ipv4")
		leaderErr <- err
	}()
	<-entered
	cancelLeader()
	select {
	case err := <-leaderErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled sole leader error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled sole leader did not return promptly")
	}

	key := "example.test\x00ipv4"
	r.mu.Lock()
	_, stale := r.flights[key]
	r.mu.Unlock()
	if stale {
		t.Fatal("canceled sole leader left its flight in the map")
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := r.Resolve(ctx, "example.test", "ipv4")
	if err != nil || got.IP.String() != "192.0.2.2" {
		t.Fatalf("fresh resolve after sole leader cancellation = %+v err=%v", got, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("lookup calls = %d, want 2 (fresh flight after cancellation)", calls.Load())
	}
}

func TestResolverStaleSuccessDoesNotOverwriteFreshCache(t *testing.T) {
	var calls atomic.Int32
	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			if calls.Add(1) == 1 {
				close(firstEntered)
				// Deliberately ignore cancellation so the abandoned flight
				// can finish successfully after a newer flight is cached.
				<-releaseFirst
				return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.2")}}, nil
		},
	}
	key := "example.test\x00ipv4"
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	defer cancelLeader()
	leaderErr := make(chan error, 1)
	go func() {
		_, err := r.Resolve(leaderCtx, "example.test", "ipv4")
		leaderErr <- err
	}()
	<-firstEntered
	r.mu.Lock()
	oldFlight := r.flights[key]
	r.mu.Unlock()
	if oldFlight == nil {
		t.Fatal("initial flight was not registered")
	}
	cancelLeader()
	select {
	case err := <-leaderErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled sole leader error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled sole leader did not return")
	}
	r.mu.Lock()
	_, stillRegistered := r.flights[key]
	r.mu.Unlock()
	if stillRegistered {
		t.Fatal("canceled sole leader left its flight registered")
	}

	fresh, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || fresh.IP.String() != "192.0.2.2" {
		t.Fatalf("fresh resolve = %+v err=%v, want 192.0.2.2", fresh, err)
	}
	r.mu.Lock()
	freshEntry := r.cache[key]
	r.mu.Unlock()
	if freshEntry == nil {
		t.Fatal("fresh flight did not cache its result")
	}
	freshExpires := freshEntry.expires

	close(releaseFirst)
	select {
	case <-oldFlight.done:
	case <-time.After(2 * time.Second):
		t.Fatal("abandoned lookup did not finish")
	}

	r.mu.Lock()
	cached := r.cache[key]
	r.mu.Unlock()
	if cached != freshEntry {
		t.Fatal("stale success replaced the fresh cache entry")
	}
	if !cached.expires.Equal(freshExpires) {
		t.Fatalf("stale success reset cache TTL: expires %s, want %s", cached.expires, freshExpires)
	}
	again, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || again.IP.String() != "192.0.2.2" {
		t.Fatalf("resolve after stale success = %+v err=%v, want 192.0.2.2", again, err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("lookup calls = %d, want 2", got)
	}
}

func TestResolverSharedLookupTimeoutRetriesConcurrentHealthyWaiter(t *testing.T) {
	var calls atomic.Int32
	entered := make(chan struct{})
	r := &Resolver{
		TTL:           time.Minute,
		LookupTimeout: 300 * time.Millisecond,
		Lookup: func(ctx context.Context, _ string) ([]net.IPAddr, error) {
			if calls.Add(1) == 1 {
				close(entered)
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.11")}}, nil
		},
	}
	results := make(chan error, 2)
	go func() {
		_, err := r.Resolve(context.Background(), "example.test", "ipv4")
		results <- err
	}()
	<-entered
	go func() {
		_, err := r.Resolve(context.Background(), "example.test", "ipv4")
		results <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the waiter join the first flight
	for i := 0; i < 2; i++ {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("resolve failed after shared lookup timeout: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("resolve did not finish")
		}
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("lookup calls = %d, want 2", got)
	}
}

func TestSetReturnsSortedStableSetWhileResolveRotates(t *testing.T) {
	var calls atomic.Int32
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			calls.Add(1)
			return []net.IPAddr{
				{IP: net.ParseIP("192.0.2.2")},
				{IP: net.ParseIP("192.0.2.1")},
				{IP: net.ParseIP("192.0.2.2")},
			}, nil
		},
	}
	first, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || first.IP.String() != "192.0.2.2" {
		t.Fatalf("first Resolve = %+v err=%v", first, err)
	}
	second, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || second.IP.String() != "192.0.2.1" {
		t.Fatalf("second Resolve = %+v err=%v", second, err)
	}
	for i := 0; i < 3; i++ {
		set, err := r.Set(context.Background(), "example.test", "ipv4")
		if err != nil {
			t.Fatalf("Set %d: %v", i, err)
		}
		if len(set) != 2 || set[0].IP.String() != "192.0.2.1" || set[1].IP.String() != "192.0.2.2" {
			t.Fatalf("Set %d = %+v, want sorted [192.0.2.1 192.0.2.2]", i, set)
		}
	}
	third, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || third.IP.String() != "192.0.2.2" {
		t.Fatalf("third Resolve after Set = %+v err=%v, want unchanged rotation", third, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookup calls = %d, want 1", got)
	}
}

func TestSetFirstDoesNotAdvanceCursor(t *testing.T) {
	r := &Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("192.0.2.9")},
				{IP: net.ParseIP("192.0.2.8")},
			}, nil
		},
	}
	set, err := r.Set(context.Background(), "example.test", "ipv4")
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if len(set) != 2 || set[0].IP.String() != "192.0.2.8" || set[1].IP.String() != "192.0.2.9" {
		t.Fatalf("Set = %+v, want sorted [192.0.2.8 192.0.2.9]", set)
	}
	first, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || first.IP.String() != "192.0.2.9" {
		t.Fatalf("Resolve after Set = %+v err=%v, want first lookup address", first, err)
	}
	second, err := r.Resolve(context.Background(), "example.test", "ipv4")
	if err != nil || second.IP.String() != "192.0.2.8" {
		t.Fatalf("second Resolve = %+v err=%v", second, err)
	}
}

func TestSetLiteralAndFamilyRules(t *testing.T) {
	r := &Resolver{Lookup: func(context.Context, string) ([]net.IPAddr, error) {
		t.Fatal("literal IP must not call DNS")
		return nil, nil
	}}
	set, err := r.Set(context.Background(), "127.0.0.1", "auto")
	if err != nil || len(set) != 1 || set[0].IP.String() != "127.0.0.1" || set[0].V6 {
		t.Fatalf("literal Set = %+v err=%v", set, err)
	}
	if _, err := r.Set(context.Background(), "127.0.0.1", "ipv6"); err == nil {
		t.Fatal("literal family mismatch should fail")
	}
	if _, err := r.Set(context.Background(), "2001:db8::1", "ipv4"); err == nil {
		t.Fatal("literal ipv6 family mismatch should fail")
	}
}
