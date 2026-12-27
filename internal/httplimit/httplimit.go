// Package httplimit holds HTTP-layer primitives shared by the web and agent
// HTTP packages: client identity derivation, keyed rate limiting,
// authentication-failure backoff, retry hints, and JSON response helpers. It
// is a leaf package that depends only on the standard library.
package httplimit

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ClientIdentity is the rate-limit identity derived from the direct peer.
type ClientIdentity struct {
	Key            string
	SharedLoopback bool
	Forwarded      bool
}

// ClientIdentityFor derives a rate-limit key from the direct peer. Forwarded
// headers are trusted only when the immediate peer is loopback, which matches
// the documented local reverse-proxy deployment. All X-Forwarded-For header
// lines are merged and read from the right because the nearest trusted proxy
// appends the real client address there; any attacker-supplied values are to
// its left. X-Real-IP is not trusted: a proxy may forward a client-supplied
// value in that header, and its trust boundary is not established here.
func ClientIdentityFor(r *http.Request) ClientIdentity {
	peer, ok := ParseRemoteAddr(r.RemoteAddr)
	fallback := "unknown"
	if ok {
		fallback = peer.String()
	}
	if !ok || !peer.IsLoopback() {
		return ClientIdentity{Key: fallback}
	}
	if values := r.Header.Values("X-Forwarded-For"); len(values) > 0 {
		parts := strings.Split(strings.Join(values, ","), ",")
		if key, valid := NormalizeIP(parts[len(parts)-1]); valid {
			return ClientIdentity{Key: key, Forwarded: true}
		}
		// A malformed rightmost entry means the trusted proxy chain cannot be
		// established. Do not fall back to a spoofable value on the left.
		return ClientIdentity{Key: fallback, SharedLoopback: true}
	}
	return ClientIdentity{Key: fallback, SharedLoopback: true}
}

// WarnLoopbackProxyOnce warns once when an agent request arrives through a
// loopback proxy without a usable client address, which makes every agent
// share the loopback rate-limit and authentication-backoff bucket. Only the
// agent API path calls this, so ordinary local UI reads neither trigger nor
// consume the one-time warning.
func WarnLoopbackProxyOnce(warn *atomic.Bool, logger *slog.Logger, r *http.Request, id ClientIdentity) {
	if !id.SharedLoopback {
		return
	}
	if warn == nil {
		return
	}
	if logger == nil {
		logger = slog.Default()
	}
	if warn.CompareAndSwap(false, true) {
		logger.Warn("loopback proxy request has no usable X-Forwarded-For; configure the proxy to overwrite or append X-Forwarded-For with the client address so rate limits and authentication backoff do not share the loopback bucket",
			"remote", r.RemoteAddr)
	}
}

func NormalizeIP(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		return canonicalAddr(addr), true
	}
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		if len(raw) > 1 && raw[0] == '[' && raw[len(raw)-1] == ']' {
			host = raw[1 : len(raw)-1]
		} else {
			return "", false
		}
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return "", false
	}
	return canonicalAddr(addr), true
}

func canonicalAddr(addr netip.Addr) string {
	addr = addr.Unmap()
	if addr.Zone() != "" {
		addr = addr.WithZone("")
	}
	return addr.String()
}

func ParseRemoteAddr(raw string) (netip.Addr, bool) {
	host, ok := NormalizeIP(raw)
	if !ok {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr, true
}

// RemoteIsLoopback reports whether addr parses to a loopback address.
func RemoteIsLoopback(addr string) bool {
	ip, ok := ParseRemoteAddr(addr)
	return ok && ip.IsLoopback()
}

// RequestIsHTTPS trusts forwarded protocol information only from a local
// reverse proxy. A remote client cannot opt itself into HSTS with a header.
func RequestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !RemoteIsLoopback(r.RemoteAddr) {
		return false
	}
	values := r.Header.Values("X-Forwarded-Proto")
	if len(values) == 0 {
		return false
	}
	// Merge all header lines and use the rightmost entry, matching
	// X-Forwarded-For: the nearest trusted proxy appends the actual scheme
	// there, while client-supplied values are to its left.
	parts := strings.Split(strings.Join(values, ","), ",")
	return strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), "https")
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// KeyedLimiter is a small token bucket map with lazy expiration. It bounds
// both request rate and memory for an unbounded stream of client keys.
type KeyedLimiter struct {
	mu       sync.Mutex
	rate     float64
	burst    float64
	buckets  map[string]*tokenBucket
	Now      func() time.Time
	maxKeys  int
	idleTTL  time.Duration
	lastScan time.Time
}

func NewKeyedLimiter(ratePerSecond float64, burst int) *KeyedLimiter {
	if ratePerSecond <= 0 {
		ratePerSecond = 1
	}
	if burst < 1 {
		burst = 1
	}
	return &KeyedLimiter{
		rate: ratePerSecond, burst: float64(burst),
		buckets: make(map[string]*tokenBucket),
		Now:     time.Now, maxKeys: 4096, idleTTL: 10 * time.Minute,
	}
}

func (l *KeyedLimiter) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

func (l *KeyedLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.buckets) >= l.maxKeys || now.Sub(l.lastScan) > time.Minute {
		l.pruneLocked(now)
	}
	b := l.buckets[key]
	if b == nil {
		if len(l.buckets) >= l.maxKeys {
			return false, time.Second
		}
		b = &tokenBucket{tokens: l.burst, last: now}
		l.buckets[key] = b
	} else if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = math.Min(l.burst, b.tokens+elapsed*l.rate)
		b.last = now
	} else if elapsed < 0 {
		b.last = now
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.rate * float64(time.Second))
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return false, wait
}

func (l *KeyedLimiter) pruneLocked(now time.Time) {
	l.lastScan = now
	for key, b := range l.buckets {
		if now.Sub(b.last) > l.idleTTL {
			delete(l.buckets, key)
		}
	}
}

type failureState struct {
	failures int
	last     time.Time
	next     time.Time
}

// AuthFailureTracker applies per-key exponential backoff after repeated
// authentication failures. A successful authentication clears the key.
type AuthFailureTracker struct {
	mu        sync.Mutex
	threshold int
	base      time.Duration
	max       time.Duration
	states    map[string]*failureState
	Now       func() time.Time
	maxKeys   int
	idleTTL   time.Duration
	lastScan  time.Time
}

func NewAuthFailureTracker(threshold int, base, max time.Duration) *AuthFailureTracker {
	if threshold < 1 {
		threshold = 1
	}
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}
	return &AuthFailureTracker{
		threshold: threshold, base: base, max: max,
		states: make(map[string]*failureState),
		Now:    time.Now, maxKeys: 4096, idleTTL: 30 * time.Minute,
	}
}

func (t *AuthFailureTracker) now() time.Time {
	if t.Now != nil {
		return t.Now()
	}
	return time.Now()
}

func (t *AuthFailureTracker) Allow(key string) (bool, time.Duration) {
	if t == nil {
		return true, 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if len(t.states) >= t.maxKeys || now.Sub(t.lastScan) > time.Minute {
		t.pruneLocked(now)
	}
	st := t.states[key]
	if st == nil || st.failures < t.threshold {
		return true, 0
	}
	if now.Before(st.next) {
		return false, st.next.Sub(now)
	}
	return true, 0
}

func (t *AuthFailureTracker) Fail(key string) time.Duration {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if len(t.states) >= t.maxKeys {
		t.pruneLocked(now)
	}
	st := t.states[key]
	if st == nil {
		if len(t.states) >= t.maxKeys {
			return 0
		}
		st = &failureState{}
		t.states[key] = st
	}
	st.failures++
	st.last = now
	if st.failures < t.threshold {
		st.next = time.Time{}
		return 0
	}
	shift := st.failures - t.threshold
	if shift > 20 {
		shift = 20
	}
	delay := t.base << uint(shift)
	if delay > t.max || delay <= 0 {
		delay = t.max
	}
	st.next = now.Add(delay)
	return delay
}

func (t *AuthFailureTracker) Success(key string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.states, key)
}

func (t *AuthFailureTracker) pruneLocked(now time.Time) {
	t.lastScan = now
	for key, st := range t.states {
		if now.Sub(st.last) > t.idleTTL && now.After(st.next) {
			delete(t.states, key)
		}
	}
}

// RetryAfterSeconds renders a Retry-After header value in whole seconds.
func RetryAfterSeconds(d time.Duration) string {
	sec := int64((d + time.Second - 1) / time.Second)
	if sec < 1 {
		sec = 1
	}
	return itoa64(sec)
}

func itoa64(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// WriteJSON writes one JSON response with the fixed HTTP layer encoding.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	// Streaming the v1-compatible encoding straight to the response avoids
	// buffering the complete body (often megabytes for graph batches) before
	// the first byte reaches the client. The trailing newline matches the
	// previous json.Encoder output.
	if err := jsonv2.MarshalWrite(w, v, json.DefaultOptionsV1()); err != nil {
		return
	}
	_, _ = w.Write([]byte{'\n'})
}

// WriteAPIError writes the shared {"error": "..."} JSON error body.
func WriteAPIError(w http.ResponseWriter, status int, msg string) {
	WriteJSON(w, status, map[string]string{"error": msg})
}
