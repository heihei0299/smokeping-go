// Package resolve caches target name resolution outside the measured RTT and
// rotates across all usable addresses returned for the selected family.
package resolve

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync"
	"time"
)

// Address is one resolved target address.
type Address struct {
	IP   net.IP
	Zone string
	V6   bool
}

// String returns the address, including an IPv6 zone when present.
func (a Address) String() string {
	s := a.IP.String()
	if a.Zone != "" {
		s += "%" + a.Zone
	}
	return s
}

type cacheEntry struct {
	addrs   []Address
	expires time.Time
	next    int
}

// Resolver resolves hostnames with a small TTL cache. It never falls back to
// stale addresses after a failed refresh, because that would hide DNS failures.
type Resolver struct {
	TTL    time.Duration
	Lookup func(context.Context, string) ([]net.IPAddr, error)

	mu    sync.Mutex
	cache map[string]*cacheEntry
}

// New creates a resolver with the given cache TTL.
func New(ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	return &Resolver{
		TTL:    ttl,
		cache:  make(map[string]*cacheEntry),
		Lookup: net.DefaultResolver.LookupIPAddr,
	}
}

// Resolve returns the next address for host and family ("auto", "ipv4",
// "ipv6"). Literal IPs bypass the lookup and cache.
func (r *Resolver) Resolve(ctx context.Context, host, family string) (Address, error) {
	if family == "" {
		family = "auto"
	}
	if addr, ok, err := literal(host); ok || err != nil {
		if err != nil {
			return Address{}, err
		}
		if family == "ipv4" && addr.V6 {
			return Address{}, fmt.Errorf("target %q is IPv6 but probe family is ipv4", host)
		}
		if family == "ipv6" && !addr.V6 {
			return Address{}, fmt.Errorf("target %q is IPv4 but probe family is ipv6", host)
		}
		return addr, nil
	}
	key := host + "\x00" + family
	now := time.Now()
	r.mu.Lock()
	if e, ok := r.cache[key]; ok && now.Before(e.expires) && len(e.addrs) > 0 {
		addr := e.addrs[e.next%len(e.addrs)]
		e.next = (e.next + 1) % len(e.addrs)
		r.mu.Unlock()
		return addr, nil
	}
	r.mu.Unlock()

	lookup := r.Lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupIPAddr
	}
	ips, err := lookup(ctx, host)
	if err != nil {
		r.mu.Lock()
		delete(r.cache, key)
		r.mu.Unlock()
		return Address{}, err
	}
	addrs := filterAddresses(ips, family)
	if len(addrs) == 0 {
		return Address{}, fmt.Errorf("target %q has no %s address", host, family)
	}
	r.mu.Lock()
	if r.cache == nil {
		r.cache = make(map[string]*cacheEntry)
	}
	r.cache[key] = &cacheEntry{addrs: addrs, expires: now.Add(r.TTL), next: 1 % len(addrs)}
	r.mu.Unlock()
	return addrs[0], nil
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
	zone := addr.Zone()
	if zone == "" {
		if i := strings.IndexByte(host, '%'); i >= 0 {
			zone = host[i+1:]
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
		// Normalize IPv4-mapped IPv6 results to IPv4, matching net.Dial
		// behavior and avoiding a misleading IPv6 family.
		if !v6 {
			ip.IP = ip.IP.To4()
		}
		if family == "ipv4" && v6 {
			continue
		}
		if family == "ipv6" && !v6 {
			continue
		}
		a := Address{IP: append(net.IP(nil), ip.IP...), Zone: ip.Zone, V6: v6}
		key := a.String()
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	return out
}
