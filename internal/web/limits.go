package web

import (
	"math"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

type clientIdentity struct {
	key            string
	sharedLoopback bool
	forwarded      bool
}

// clientIdentity derives a rate-limit key from the direct peer. Forwarded
// headers are trusted only when the immediate peer is loopback, which matches
// the documented local reverse-proxy deployment. All X-Forwarded-For header
// lines are merged and read from the right because the nearest trusted proxy
// appends the real client address there; any attacker-supplied values are to
// its left. X-Real-IP is not trusted: a proxy may forward a client-supplied
// value in that header, and its trust boundary is not established here.
func clientIdentityFor(r *http.Request) clientIdentity {
	peer, ok := parseRemoteAddr(r.RemoteAddr)
	fallback := "unknown"
	if ok {
		fallback = peer.String()
	}
	if !ok || !peer.IsLoopback() {
		return clientIdentity{key: fallback}
	}
	if values := r.Header.Values("X-Forwarded-For"); len(values) > 0 {
		parts := strings.Split(strings.Join(values, ","), ",")
		if key, valid := normalizeIP(parts[len(parts)-1]); valid {
			return clientIdentity{key: key, forwarded: true}
		}
		// A malformed rightmost entry means the trusted proxy chain cannot be
		// established. Do not fall back to a spoofable value on the left.
		return clientIdentity{key: fallback, sharedLoopback: true}
	}
	return clientIdentity{key: fallback, sharedLoopback: true}
}

// noteLoopbackProxy warns once when an agent sync request arrives through a
// loopback proxy without a usable client address, which makes every agent
// share the loopback rate-limit and authentication-backoff bucket. Only the
// agent sync path calls this, so ordinary local UI reads neither trigger nor
// consume the one-time warning.
func (s *Server) noteLoopbackProxy(r *http.Request, id clientIdentity) {
	if !id.sharedLoopback {
		return
	}
	if s.loopbackWarn.CompareAndSwap(false, true) {
		s.deps.Logger.Warn("loopback proxy request has no usable X-Forwarded-For; configure the proxy to overwrite or append X-Forwarded-For with the client address so rate limits and authentication backoff do not share the loopback bucket",
			"remote", r.RemoteAddr)
	}
}

func clientKey(r *http.Request) string {
	return clientIdentityFor(r).key
}

func normalizeIP(raw string) (string, bool) {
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

func parseRemoteAddr(raw string) (netip.Addr, bool) {
	host, ok := normalizeIP(raw)
	if !ok {
		return netip.Addr{}, false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return addr, true
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// keyedLimiter is a small token bucket map with lazy expiration. It bounds
// both request rate and memory for an unbounded stream of client keys.
type keyedLimiter struct {
	mu       sync.Mutex
	rate     float64
	burst    float64
	buckets  map[string]*tokenBucket
	now      func() time.Time
	maxKeys  int
	idleTTL  time.Duration
	lastScan time.Time
}

func newKeyedLimiter(ratePerSecond float64, burst int) *keyedLimiter {
	if ratePerSecond <= 0 {
		ratePerSecond = 1
	}
	if burst < 1 {
		burst = 1
	}
	return &keyedLimiter{
		rate: ratePerSecond, burst: float64(burst),
		buckets: make(map[string]*tokenBucket),
		now:     time.Now, maxKeys: 4096, idleTTL: 10 * time.Minute,
	}
}

func (l *keyedLimiter) allow(key string) (bool, time.Duration) {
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

func (l *keyedLimiter) pruneLocked(now time.Time) {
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

// authFailureTracker applies per-key exponential backoff after repeated
// authentication failures. A successful authentication clears the key.
type authFailureTracker struct {
	mu        sync.Mutex
	threshold int
	base      time.Duration
	max       time.Duration
	states    map[string]*failureState
	now       func() time.Time
	maxKeys   int
	idleTTL   time.Duration
	lastScan  time.Time
}

func newAuthFailureTracker(threshold int, base, max time.Duration) *authFailureTracker {
	if threshold < 1 {
		threshold = 1
	}
	if base <= 0 {
		base = time.Second
	}
	if max < base {
		max = base
	}
	return &authFailureTracker{
		threshold: threshold, base: base, max: max,
		states: make(map[string]*failureState),
		now:    time.Now, maxKeys: 4096, idleTTL: 30 * time.Minute,
	}
}

func (t *authFailureTracker) allow(key string) (bool, time.Duration) {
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

func (t *authFailureTracker) fail(key string) time.Duration {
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

func (t *authFailureTracker) success(key string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.states, key)
}

func (t *authFailureTracker) pruneLocked(now time.Time) {
	t.lastScan = now
	for key, st := range t.states {
		if now.Sub(st.last) > t.idleTTL && now.After(st.next) {
			delete(t.states, key)
		}
	}
}

func retryAfterSeconds(d time.Duration) string {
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

// maxSmokeValues caps the total number of per-rank smoke values returned by
// one API response. With the existing 2000 point limit and the 100 sample
// limit the worst case would be 200000 values, so responses that exceed this
// budget degrade by omitting smoke_us for every point (the other point fields
// stay intact). The front end treats omitted smoke as unknown and falls back
// to its [min,max] band.
const maxSmokeValues = 60000

// normalizeSmoke pads or truncates each point's smoke array to the probe's
// sample count. Points without smoke (nil/omitted) stay omitted. A zero
// sample count (retired series) keeps the stored array length unchanged.
func normalizeSmoke(points []model.Point, samples int) {
	if samples <= 0 {
		return
	}
	for i := range points {
		p := &points[i]
		if len(p.SmokeUS) == 0 {
			continue
		}
		if len(p.SmokeUS) > samples {
			p.SmokeUS = p.SmokeUS[:samples]
		}
		for len(p.SmokeUS) < samples {
			p.SmokeUS = append(p.SmokeUS, nil)
		}
	}
}

func countSmoke(points []model.Point) int {
	n := 0
	for i := range points {
		n += len(points[i].SmokeUS)
	}
	return n
}

func clearSmoke(points []model.Point) {
	for i := range points {
		points[i].SmokeUS = nil
	}
}
