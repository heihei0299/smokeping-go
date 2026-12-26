// Package resolve caches target name resolution outside the measured RTT and
// rotates across all usable addresses returned for the selected family.
package resolve

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"
)

// defaultLookupTimeout bounds a shared lookup that is detached from any
// individual caller's context, so cancelling one waiter cannot fail the
// others. Callers still stop waiting at their own context deadline.
const defaultLookupTimeout = 5 * time.Second

// maxLookupRetries bounds how many fresh shared lookups one caller may start
// after the shared lookup itself expired. Lookup implementations that return a
// context error on their own are propagated immediately and never consume
// retries; this cap only protects callers from retrying shared timeouts
// forever.
const maxLookupRetries = 2

// ErrSharedLookupTimeout identifies a shared lookup that exhausted its own
// timeout and retries. It deliberately does not wrap context.DeadlineExceeded
// so callers do not confuse it with their own context expiring.
var ErrSharedLookupTimeout = errors.New("shared lookup timed out")

// Address is one resolved target address.
type Address struct {
	IP   net.IP
	Zone string
	V6   bool
}

// String returns the address, including an IPv6 zone when present.
func (a Address) String() string {
	s := a.IP.String()
	if a.V6 && a.Zone != "" {
		s += "%" + a.Zone
	}
	return s
}

type cacheEntry struct {
	addrs   []Address
	expires time.Time
	next    int
}

type inflight struct {
	done          chan struct{}
	err           error
	sharedExpired bool // the shared lookup context itself expired or was canceled
	waiters       int
	cancel        context.CancelFunc
}

// Resolver resolves hostnames with a small TTL cache. It never falls back to
// stale addresses after a failed refresh, because that would hide DNS failures.
type Resolver struct {
	TTL time.Duration
	// LookupTimeout bounds the shared lookup for one coalesced flight. Zero
	// uses defaultLookupTimeout. It is intentionally independent of caller
	// contexts.
	LookupTimeout time.Duration
	Lookup        func(context.Context, string) ([]net.IPAddr, error)

	mu      sync.Mutex
	cache   map[string]*cacheEntry
	flights map[string]*inflight
}

// New creates a resolver with the given cache TTL.
func New(ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	return &Resolver{
		TTL:     ttl,
		cache:   make(map[string]*cacheEntry),
		flights: make(map[string]*inflight),
		Lookup:  net.DefaultResolver.LookupIPAddr,
	}
}

// Resolve returns the next address for host and family ("auto", "ipv4",
// "ipv6"). Literal IPs bypass the lookup and cache.
func (r *Resolver) Resolve(ctx context.Context, host, family string) (Address, error) {
	family = normalizeFamily(family)
	if addr, ok, err := literalAddress(host, family); ok || err != nil {
		return addr, err
	}
	key := host + "\x00" + family
	addrs, err := r.get(ctx, host, family, key, true)
	if err != nil {
		return Address{}, err
	}
	return addrs[0], nil
}

// Set returns every currently usable address for host and family ("auto",
// "ipv4", "ipv6"), sorted and deduplicated. Unlike Resolve it does not
// advance the round-robin rotation cursor. Literal IPs bypass the lookup and
// cache, like Resolve.
func (r *Resolver) Set(ctx context.Context, host, family string) ([]Address, error) {
	family = normalizeFamily(family)
	if addr, ok, err := literalAddress(host, family); ok || err != nil {
		if err != nil {
			return nil, err
		}
		return []Address{addr}, nil
	}
	key := host + "\x00" + family
	addrs, err := r.get(ctx, host, family, key, false)
	if err != nil {
		return nil, err
	}
	return sortedAddresses(addrs), nil
}

func normalizeFamily(family string) string {
	if family == "" {
		return "auto"
	}
	return family
}

func literalAddress(host, family string) (Address, bool, error) {
	addr, ok, err := literal(host)
	if err != nil || !ok {
		return Address{}, ok, err
	}
	if family == "ipv4" && addr.V6 {
		return Address{}, true, fmt.Errorf("target %q is IPv6 but probe family is ipv4", host)
	}
	if family == "ipv6" && !addr.V6 {
		return Address{}, true, fmt.Errorf("target %q is IPv4 but probe family is ipv6", host)
	}
	return addr, true, nil
}

// get returns the current address set for key. With take=true it consumes
// the next address for Resolve and returns a one-element slice; with
// take=false it returns the complete cached set without moving the cursor.
func (r *Resolver) get(ctx context.Context, host, family, key string, take bool) ([]Address, error) {
	retries := 0
	attempts := 0

	for {
		now := time.Now()
		r.mu.Lock()
		if e, ok := r.cache[key]; ok && now.Before(e.expires) && len(e.addrs) > 0 {
			if take {
				addr := e.addrs[e.next%len(e.addrs)]
				e.next = (e.next + 1) % len(e.addrs)
				r.mu.Unlock()
				return []Address{addr}, nil
			}
			addrs := append([]Address(nil), e.addrs...)
			r.mu.Unlock()
			return addrs, nil
		}
		if f, ok := r.flights[key]; ok {
			f.waiters++
			attempts++
			r.mu.Unlock()
			select {
			case <-f.done:
			case <-ctx.Done():
				r.leaveFlight(key, f)
				return nil, ctx.Err()
			}
			r.leaveFlight(key, f)
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if f.err != nil {
				// The shared lookup has its own timeout. A waiter whose own
				// context is still alive must not inherit that timeout as a
				// DNS failure; take a fresh flight instead.
				if f.sharedExpired && retries < maxLookupRetries {
					retries++
					continue
				}
				if f.sharedExpired {
					return nil, sharedLookupTimeoutError(host, attempts, f.err)
				}
				return nil, f.err
			}
			continue
		}
		if r.cache == nil {
			r.cache = make(map[string]*cacheEntry)
		}
		if r.flights == nil {
			r.flights = make(map[string]*inflight)
		}
		seen := r.cache[key]
		timeout := r.LookupTimeout
		if timeout <= 0 {
			timeout = defaultLookupTimeout
		}
		lookupCtx, cancel := context.WithTimeout(context.Background(), timeout)
		f := &inflight{done: make(chan struct{}), waiters: 1, cancel: cancel}
		r.flights[key] = f
		attempts++
		r.mu.Unlock()

		go r.lookupFlight(host, family, key, seen, f, lookupCtx, cancel)
		select {
		case <-f.done:
		case <-ctx.Done():
			r.leaveFlight(key, f)
			return nil, ctx.Err()
		}
		r.leaveFlight(key, f)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if f.err != nil {
			if f.sharedExpired && retries < maxLookupRetries {
				retries++
				continue
			}
			if f.sharedExpired {
				return nil, sharedLookupTimeoutError(host, attempts, f.err)
			}
			return nil, f.err
		}
		// The successful lookup has been published to the cache; loop so
		// Resolve consumes the next address there and Set returns the full
		// set without touching the rotation cursor.
	}
}

// sortedAddresses returns a sorted, deduplicated copy suitable for Set.
func sortedAddresses(addrs []Address) []Address {
	out := append([]Address(nil), addrs...)
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	dedup := out[:0]
	for _, a := range out {
		if len(dedup) > 0 && dedup[len(dedup)-1].String() == a.String() {
			continue
		}
		dedup = append(dedup, a)
	}
	return dedup
}

func sharedLookupTimeoutError(host string, attempts int, err error) error {
	return fmt.Errorf("resolve %q: %w after %d attempts: %v", host, ErrSharedLookupTimeout, attempts, err)
}

// leaveFlight unregisters one waiter. When the last waiter leaves, the shared
// lookup is canceled and removed so later callers can start a fresh flight.
func (r *Resolver) leaveFlight(key string, f *inflight) {
	var cancel context.CancelFunc
	r.mu.Lock()
	f.waiters--
	if f.waiters <= 0 && r.flights[key] == f {
		delete(r.flights, key)
		cancel = f.cancel
	}
	r.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// lookupFlight runs one shared lookup under a context independent of every
// caller. Its result is published to all waiters and the cache.
func (r *Resolver) lookupFlight(host, family, key string, seen *cacheEntry, f *inflight, ctx context.Context, cancel context.CancelFunc) {
	defer cancel()
	addrs, err := r.lookup(ctx, host, family)
	sharedExpired := err != nil && isContextError(err) && ctx.Err() != nil
	if err == nil && len(addrs) == 0 {
		err = fmt.Errorf("target %q has no %s address", host, family)
	}
	r.mu.Lock()
	// A flight that was unregistered after its last waiter left may still be
	// running a lookup that ignores cancellation. Only publish its success if
	// it is still the registered flight for this key; otherwise a newer flight
	// may already have cached a fresher result that must not be overwritten.
	current := r.flights[key] == f
	if err == nil {
		if current {
			r.cache[key] = &cacheEntry{addrs: addrs, expires: time.Now().Add(r.TTL)}
		}
	} else if cur, ok := r.cache[key]; ok && cur == seen {
		// Only evict the entry observed at miss time. A concurrent success
		// may have replaced it with a fresh entry that must be kept.
		delete(r.cache, key)
	}
	if current {
		delete(r.flights, key)
	}
	r.mu.Unlock()
	f.err = err
	f.sharedExpired = sharedExpired
	close(f.done)
}

func isContextError(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (r *Resolver) lookup(ctx context.Context, host, family string) ([]Address, error) {
	lookup := r.Lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		return nil, err
	}
	return filterAddresses(ips, family), nil
}

func literal(host string) (Address, bool, error) {
	h := host
	if i := strings.IndexByte(host, '%'); i >= 0 {
		h = host[:i]
	}
	addr, err := netip.ParseAddr(h)
	if err != nil {
		return Address{}, false, nil
	}
	if !addr.IsValid() {
		return Address{}, true, fmt.Errorf("invalid target address %q", host)
	}
	addr = addr.Unmap()
	zone := ""
	if addr.Is6() {
		zone = addr.Zone()
		if i := strings.IndexByte(host, '%'); i >= 0 {
			if zone == "" {
				zone = host[i+1:]
			}
		}
	}
	return Address{
		IP:   net.IP(addr.AsSlice()),
		Zone: zone,
		V6:   addr.Is6(),
	}, true, nil
}

func filterAddresses(ips []net.IPAddr, family string) []Address {
	seen := make(map[string]bool, len(ips))
	out := make([]Address, 0, len(ips))
	for _, ip := range ips {
		if len(ip.IP) == 0 {
			continue
		}
		v6 := ip.IP.To4() == nil
		zone := ""
		// Normalize IPv4-mapped IPv6 results to IPv4, matching net.Dial
		// behavior and avoiding a misleading IPv6 family.
		if !v6 {
			ip.IP = ip.IP.To4()
		} else {
			zone = ip.Zone
		}
		if family == "ipv4" && v6 {
			continue
		}
		if family == "ipv6" && !v6 {
			continue
		}
		a := Address{IP: append(net.IP(nil), ip.IP...), Zone: zone, V6: v6}
		key := a.String()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}
