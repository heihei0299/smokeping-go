package httplimit

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientKeyNormalizationAndForwardedTrust(t *testing.T) {
	cases := []struct {
		name           string
		remote         string
		xff            string
		xreal          string
		want           string
		sharedLoopback bool
	}{
		{
			name: "left spoof ignored", remote: "127.0.0.1:4000",
			xff: "203.0.113.7, 198.51.100.9", want: "198.51.100.9",
		},
		{
			name: "rightmost with port", remote: "127.0.0.1:4000",
			xff: "203.0.113.7, [2001:db8::1]:443", want: "2001:db8::1",
		},
		{
			name: "invalid rightmost falls back to peer", remote: "127.0.0.1:4000",
			xff: "203.0.113.7, not-an-ip", want: "127.0.0.1", sharedLoopback: true,
		},
		{
			name: "ipv6 compressed", remote: "127.0.0.1:4000",
			xff: "2001:0db8:0:0:0:0:0:1", want: "2001:db8::1",
		},
		{
			name: "ipv6 zone and port removed", remote: "127.0.0.1:4000",
			xff: "[fe80::1%25eth0]:443", want: "fe80::1",
		},
		{
			name: "ipv4 mapped normalized", remote: "127.0.0.1:4000",
			xff: "::ffff:192.0.2.10", want: "192.0.2.10",
		},
		{
			name: "remote peer cannot spoof", remote: "198.51.100.20:5555",
			xff: "203.0.113.7", xreal: "203.0.113.8", want: "198.51.100.20",
		},
		{
			name: "remote ipv6 normalized", remote: "[2001:0db8::1]:5555",
			xff: "203.0.113.7", want: "2001:db8::1",
		},
		{
			name: "loopback without headers is shared", remote: "127.0.0.1:4000",
			want: "127.0.0.1", sharedLoopback: true,
		},
		{
			name: "x-real-ip ignored", remote: "127.0.0.1:4000",
			xreal: "2001:db8::2", want: "127.0.0.1", sharedLoopback: true,
		},
		{
			name: "invalid remote uses unknown", remote: "not-an-address",
			want: "unknown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = tc.remote
			if tc.xff != "" {
				req.Header.Set("X-Forwarded-For", tc.xff)
			}
			if tc.xreal != "" {
				req.Header.Set("X-Real-IP", tc.xreal)
			}
			id := ClientIdentityFor(req)
			if id.Key != tc.want {
				t.Fatalf("client key = %q, want %q", id.Key, tc.want)
			}
			if id.SharedLoopback != tc.sharedLoopback {
				t.Fatalf("sharedLoopback = %v, want %v", id.SharedLoopback, tc.sharedLoopback)
			}
		})
	}
}

func TestClientIdentityCombinesMultipleXFFHeaders(t *testing.T) {
	cases := []struct {
		name    string
		headers []string
		want    string
		shared  bool
	}{
		{
			name:    "appended header line wins over spoofed left line",
			headers: []string{"203.0.113.7", "198.51.100.9"},
			want:    "198.51.100.9",
		},
		{
			name:    "rightmost entry of last header wins across comma lists",
			headers: []string{"203.0.113.1, 203.0.113.2", "2001:0db8:0:0:0:0:0:1"},
			want:    "2001:db8::1",
		},
		{
			name:    "mapped ipv4 normalized in last header",
			headers: []string{"203.0.113.7", "::ffff:192.0.2.10"},
			want:    "192.0.2.10",
		},
		{
			name:    "malformed rightmost in last header falls back to peer",
			headers: []string{"203.0.113.7", "not-an-ip"},
			want:    "127.0.0.1", shared: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = "127.0.0.1:4000"
			for _, h := range tc.headers {
				req.Header.Add("X-Forwarded-For", h)
			}
			id := ClientIdentityFor(req)
			if id.Key != tc.want || id.SharedLoopback != tc.shared {
				t.Fatalf("client identity = %+v, want key=%q sharedLoopback=%v", id, tc.want, tc.shared)
			}
		})
	}
}

func TestKeyedLimiterBoundsRate(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	l := NewKeyedLimiter(1, 1)
	l.Now = func() time.Time { return now }
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("first request must be allowed")
	}
	if ok, wait := l.Allow("k"); ok || wait <= 0 {
		t.Fatalf("second request = (%v, %v), want denied with positive wait", ok, wait)
	}
	now = now.Add(time.Second)
	if ok, _ := l.Allow("k"); !ok {
		t.Fatal("request after refill must be allowed")
	}
}

func TestAuthFailureTrackerBackoff(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	tr := NewAuthFailureTracker(2, time.Minute, 5*time.Minute)
	tr.Now = func() time.Time { return now }
	for i := 0; i < 2; i++ {
		if ok, _ := tr.Allow("k"); !ok {
			t.Fatalf("failure %d must be allowed before threshold", i)
		}
		if delay := tr.Fail("k"); i == 0 && delay != 0 {
			t.Fatalf("first failure delay = %v, want 0", delay)
		}
	}
	if ok, _ := tr.Allow("k"); ok {
		t.Fatal("key must be blocked at threshold")
	}
	now = now.Add(2 * time.Minute)
	if ok, _ := tr.Allow("k"); !ok {
		t.Fatal("key must be allowed after backoff")
	}
	tr.Success("k")
	if ok, _ := tr.Allow("k"); !ok {
		t.Fatal("success must clear failure state")
	}
}

func TestRetryAfterSecondsRoundsUp(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{0, "1"},
		{time.Millisecond, "1"},
		{time.Second, "1"},
		{time.Second + time.Millisecond, "2"},
		{1500 * time.Millisecond, "2"},
	}
	for _, tc := range cases {
		if got := RetryAfterSeconds(tc.in); got != tc.want {
			t.Fatalf("RetryAfterSeconds(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
