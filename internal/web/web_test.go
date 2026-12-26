package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestServer(rt *config.Runtime, syncFn func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error)) *Server {
	return New(Deps{
		Config:    func() *config.Runtime { return rt },
		SyncAgent: syncFn,
		Version:   "test",
		Logger:    testLogger(),
	})
}

func testRuntime() *config.Runtime {
	return &config.Runtime{
		Version: "cfg-v1",
		Server: config.ServerConfig{
			AllowInsecureAgents: true,
			Freshness:           time.Minute,
		},
	}
}

func agentRuntime(token string) *config.Runtime {
	rt := testRuntime()
	rt.Agents = map[string]config.AgentRegistration{
		"edge1": {TokenHash: sha256.Sum256([]byte(token))},
	}
	return rt
}

func doRequest(s *Server, method, target string, body []byte, contentType, authorization string, withTLS bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if withTLS {
		req.TLS = &tls.ConnectionState{}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestStaticWhitelistCacheHeadersAndHSTS(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	if rec := doRequest(s, http.MethodGet, "/static/", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("static directory listing status = %d", rec.Code)
	}
	if rec := doRequest(s, http.MethodGet, "/static/app.css", nil, "", "", false); rec.Code != http.StatusOK {
		t.Fatalf("app.css status = %d", rec.Code)
	} else {
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("unversioned asset cache-control = %q", cc)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "css") {
			t.Fatalf("app.css content-type = %q", ct)
		}
	}
	if rec := doRequest(s, http.MethodGet, "/static/app.css?v=abc123", nil, "", "", false); rec.Code != http.StatusOK {
		t.Fatalf("versioned app.css status = %d", rec.Code)
	} else if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("versioned asset cache-control = %q", cc)
	}
	if rec := doRequest(s, http.MethodGet, "/static/missing.js?v=abc", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset status = %d", rec.Code)
	} else if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("404 cache-control = %q", cc)
	}
	rec := doRequest(s, http.MethodGet, "/static/app.css?unexpected=1", nil, "", "", false)
	if cc := rec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("unversioned asset got immutable cache-control: %q", cc)
	}

	plain := doRequest(s, http.MethodGet, "/healthz", nil, "", "", false)
	if h := plain.Header().Get("Strict-Transport-Security"); h != "" {
		t.Fatalf("HSTS set on plain HTTP: %q", h)
	}
	secure := doRequest(s, http.MethodGet, "/healthz", nil, "", "", true)
	if h := secure.Header().Get("Strict-Transport-Security"); h != "max-age=31536000; includeSubDomains" {
		t.Fatalf("HSTS = %q", h)
	}
}

func TestOriginalProjectIconsAreServedAndReferenced(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "web-icons.db"), storage.Retention{
		Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := New(Deps{
		Store:   store,
		Config:  func() *config.Runtime { return testRuntime() },
		Version: "test",
		Logger:  testLogger(),
	})
	for _, name := range []string{"favicon.png", "smokeping.png", "rrdtool.png"} {
		rec := doRequest(s, http.MethodGet, "/static/"+name, nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", name, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/png") {
			t.Fatalf("%s content-type = %q", name, ct)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("%s returned an empty body", name)
		}
	}
	home := doRequest(s, http.MethodGet, "/", nil, "", "", false)
	if home.Code != http.StatusOK {
		t.Fatalf("home status = %d", home.Code)
	}
	body := home.Body.String()
	for _, want := range []string{
		`rel="icon"`,
		`/static/favicon.png`,
		`/static/smokeping.png`,
		`/static/rrdtool.png`,
		`https://oss.oetiker.ch/smokeping/`,
		`https://oss.oetiker.ch/rrdtool/`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("home page missing %q", want)
		}
	}
}

func TestReadAPIRateLimit(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	s.readLimiter = newKeyedLimiter(1, 1)
	if rec := doRequest(s, http.MethodGet, "/api/v1/missing", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("first request status = %d", rec.Code)
	}
	rec := doRequest(s, http.MethodGet, "/api/v1/missing", nil, "", "", false)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("limited request status = %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("rate-limited response missing Retry-After")
	}
}

func TestAgentSyncValidationFixedErrorsAndServerTime(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var callStart time.Time
	syncFn := func(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		callStart = time.Now().UTC()
		time.Sleep(60 * time.Millisecond)
		return agentproto.SyncResponse{Accepted: len(req.Results)}, nil
	}
	s := newTestServer(rt, syncFn)
	auth := "Bearer " + token
	valid := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	before := time.Now().UTC()
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", valid, "application/json", auth, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Protocol != agentproto.ProtocolVersion || resp.ConfigVersion != "cfg-v1" {
		t.Fatalf("unexpected sync response: %+v", resp)
	}
	if resp.ServerReceivedAt.IsZero() || resp.ServerReceivedAt.After(callStart) || resp.ServerReceivedAt.Before(before.Add(-time.Millisecond)) {
		t.Fatalf("server_received_at=%v not captured at handler arrival (before=%v call=%v)", resp.ServerReceivedAt, before, callStart)
	}
	if resp.ServerTime.IsZero() || !resp.ServerTime.Equal(resp.ServerSentAt) {
		t.Fatalf("legacy server_time=%v does not match completion server_sent_at=%v", resp.ServerTime, resp.ServerSentAt)
	}
	if resp.ServerSentAt.Before(callStart) || resp.ServerSentAt.Sub(resp.ServerReceivedAt) < 50*time.Millisecond {
		t.Fatalf("server_sent_at=%v was not sampled after handler work (received=%v call=%v)",
			resp.ServerSentAt, resp.ServerReceivedAt, callStart)
	}

	cases := []struct {
		name        string
		body        []byte
		contentType string
		auth        string
		wantStatus  int
		wantBody    string
	}{
		{"malformed", []byte(`{"protocol":1,`), "application/json", auth, http.StatusBadRequest, "invalid JSON request"},
		{"unknown field", []byte(`{"protocol":1,"agent_id":"edge1","bogus":1}`), "application/json", auth, http.StatusBadRequest, "invalid JSON request"},
		{"missing content type", valid, "", auth, http.StatusBadRequest, "Content-Type must be application/json"},
		{"wrong content type", valid, "text/plain", auth, http.StatusBadRequest, "Content-Type must be application/json"},
		{"results not array", []byte(`{"protocol":1,"agent_id":"edge1","results":{}}`), "application/json", auth, http.StatusBadRequest, "invalid JSON request"},
		{"overlong token", valid, "application/json", "Bearer " + strings.Repeat("a", 5000), http.StatusUnauthorized, "invalid agent token"},
		{"body too large", bytes.Repeat([]byte(" "), agentproto.MaxBodyBytes+16), "application/json", auth, http.StatusRequestEntityTooLarge, "request body is too large"},
	}
	tooMany := append([]byte(`{"protocol":1,"agent_id":"edge1","results":[`), []byte(strings.Repeat("{},", agentproto.MaxRoundsPerSync))...)
	tooMany = append(tooMany, []byte("{}]}")...)
	cases = append(cases, struct {
		name        string
		body        []byte
		contentType string
		auth        string
		wantStatus  int
		wantBody    string
	}{"too many results", tooMany, "application/json", auth, http.StatusRequestEntityTooLarge, "too many results in one sync"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", tc.body, tc.contentType, tc.auth, false)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d body=%s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Fatalf("body = %s, want %q", rec.Body.String(), tc.wantBody)
			}
			for _, leaked := range []string{"unexpected EOF", "cannot unmarshal", "invalid character", "MaxBytesError"} {
				if strings.Contains(rec.Body.String(), leaked) {
					t.Fatalf("decoder internals leaked in body: %s", rec.Body.String())
				}
			}
		})
	}
}

func TestAgentAuthFailureBackoffByIP(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	syncFn := func(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	}
	s := newTestServer(rt, syncFn)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s.authFailures = newAuthFailureTracker(2, time.Minute, 5*time.Minute)
	s.authFailures.now = func() time.Time { return now }
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	for i := 0; i < 2; i++ {
		if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer wrong", false); rec.Code != http.StatusUnauthorized {
			t.Fatalf("failure %d status = %d", i, rec.Code)
		}
	}
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer wrong", false)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("backoff status=%d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	// Even the valid token is blocked during the per-IP backoff window.
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("valid token during backoff status = %d", rec.Code)
	}
	now = now.Add(2 * time.Minute)
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false); rec.Code != http.StatusOK {
		t.Fatalf("valid token after backoff status = %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer wrong", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("failure state not reset after success: status = %d", rec.Code)
	}
}

func doAgentRequest(s *Server, remote, xff, xreal, authorization string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", bytes.NewReader(body))
	req.RemoteAddr = remote
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", authorization)
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	if xreal != "" {
		req.Header.Set("X-Real-IP", xreal)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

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
			id := clientIdentityFor(req)
			if id.key != tc.want {
				t.Fatalf("client key = %q, want %q", id.key, tc.want)
			}
			if id.sharedLoopback != tc.sharedLoopback {
				t.Fatalf("sharedLoopback = %v, want %v", id.sharedLoopback, tc.sharedLoopback)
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
			id := clientIdentityFor(req)
			if id.key != tc.want || id.sharedLoopback != tc.shared {
				t.Fatalf("client identity = %+v, want key=%q sharedLoopback=%v", id, tc.want, tc.shared)
			}
		})
	}
}

func TestLoopbackWithoutForwardedHeaderWarnsOnce(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	s := New(Deps{
		Config: func() *config.Runtime { return rt },
		SyncAgent: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
		},
		Version: "test",
		Logger:  logger,
	})
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	for i := 0; i < 3; i++ {
		rec := doAgentRequest(s, "127.0.0.1:4000", "", "203.0.113.7", "Bearer "+token, body)
		if rec.Code != http.StatusOK {
			t.Fatalf("request %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if got := strings.Count(logs.String(), "loopback proxy request has no usable X-Forwarded-For"); got != 1 {
		t.Fatalf("shared loopback warning count = %d, logs=%s", got, logs.String())
	}
	if got := strings.Count(logs.String(), "X-Real-IP"); got != 0 {
		t.Fatalf("unexpected X-Real-IP trust warning: %s", logs.String())
	}
}

func TestOrdinaryLocalReadDoesNotConsumeLoopbackWarning(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	s := New(Deps{
		Config: func() *config.Runtime { return rt },
		SyncAgent: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
		},
		Version: "test",
		Logger:  logger,
	})

	// A normal local read of the API is not an agent proxy request: it must
	// neither warn nor consume the one-time warning flag.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/missing", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("local read status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(logs.String(), "loopback proxy request has no usable X-Forwarded-For") {
		t.Fatalf("ordinary local read logged a loopback proxy warning: %s", logs.String())
	}
	if s.loopbackWarn.Load() {
		t.Fatal("ordinary local read consumed the loopback warning flag")
	}

	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	for i := 0; i < 2; i++ {
		if rec := doAgentRequest(s, "127.0.0.1:4000", "", "", "Bearer "+token, body); rec.Code != http.StatusOK {
			t.Fatalf("agent sync %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if got := strings.Count(logs.String(), "loopback proxy request has no usable X-Forwarded-For"); got != 1 {
		t.Fatalf("agent sync warnings = %d, want 1, logs=%s", got, logs.String())
	}
}

func TestLoopbackAgentSyncWithValidXFFDoesNotWarn(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	s := New(Deps{
		Config: func() *config.Runtime { return rt },
		SyncAgent: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
		},
		Version: "test",
		Logger:  logger,
	})
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	if rec := doAgentRequest(s, "127.0.0.1:4000", "203.0.113.7", "203.0.113.8", "Bearer "+token, body); rec.Code != http.StatusOK {
		t.Fatalf("agent sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Add("X-Forwarded-For", "203.0.113.7")
	req.Header.Add("X-Forwarded-For", "198.51.100.9")
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("multi-header agent sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(logs.String(), "loopback proxy request has no usable X-Forwarded-For") {
		t.Fatalf("valid XFF logged a loopback proxy warning: %s", logs.String())
	}
	if s.loopbackWarn.Load() {
		t.Fatal("valid XFF set the loopback warning flag")
	}
}

func TestLegacyAgentFormulaGetsServerCompletionTime(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		time.Sleep(60 * time.Millisecond)
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	started := time.Now().UTC()
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", []byte(`{"protocol":1,"agent_id":"edge1"}`), "application/json", "Bearer "+token, false)
	finished := time.Now().UTC()
	if rec.Code != http.StatusOK {
		t.Fatalf("sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.ServerTime.Equal(resp.ServerSentAt) {
		t.Fatalf("legacy server_time=%v, server_sent_at=%v", resp.ServerTime, resp.ServerSentAt)
	}
	// An old agent combines server_time with its local round-trip midpoint.
	// The server must return its completion time there so processing delay
	// does not bias the estimate negative.
	mid := started.Add(finished.Sub(started) / 2)
	if legacyOffset := resp.ServerTime.Sub(mid); legacyOffset <= 0 {
		t.Fatalf("legacy offset = %v, want positive completion-time bias (started=%v finished=%v server_time=%v)",
			legacyOffset, started, finished, resp.ServerTime)
	}
	// New agents use the four-timestamp NTP estimate, where processing cancels.
	ntpOffset := (resp.ServerReceivedAt.Sub(started) + resp.ServerSentAt.Sub(finished)) / 2
	if ntpOffset < -25*time.Millisecond || ntpOffset > 25*time.Millisecond {
		t.Fatalf("NTP offset = %v, want near zero despite 60ms server processing", ntpOffset)
	}
}

func TestAgentSyncLargeConfigStampsAfterEncoding(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	const count = 3000
	assignments := make([]model.Assignment, count)
	for i := range assignments {
		assignments[i] = model.Assignment{
			SeriesKey: strings.Repeat("s", 96), TargetID: "t", ProbeName: "p",
			Host: "example.test", AgentID: "edge1",
		}
	}
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		time.Sleep(20 * time.Millisecond)
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1", Config: assignments}, nil
	})
	started := time.Now().UTC()
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", []byte(`{"protocol":1,"agent_id":"edge1"}`), "application/json", "Bearer "+token, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Config) != count {
		t.Fatalf("config len = %d, want %d", len(resp.Config), count)
	}
	if !resp.ServerTime.Equal(resp.ServerSentAt) {
		t.Fatalf("server_time=%v != server_sent_at=%v", resp.ServerTime, resp.ServerSentAt)
	}
	if resp.ServerSentAt.Before(started) || resp.ServerSentAt.Before(resp.ServerReceivedAt) {
		t.Fatalf("large response sent_at=%v not after start=%v received=%v",
			resp.ServerSentAt, started, resp.ServerReceivedAt)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(syncTimeSentinel.Format(syncTimeLayout))) {
		t.Fatal("response leaked timestamp sentinel")
	}

	// Stamping accepts an explicit send time after encoding, proving serialization
	// time can be excluded from the server_sent_at sample.
	body, err := encodeAgentSyncResponse(agentproto.SyncResponse{
		Protocol: agentproto.ProtocolVersion, ServerReceivedAt: started,
		ConfigVersion: "cfg-v1", Config: assignments,
	})
	if err != nil {
		t.Fatal(err)
	}
	sentAt := time.Date(2026, 1, 1, 12, 0, 0, 987654321, time.UTC)
	body, err = stampAgentSyncTimes(body, sentAt)
	if err != nil {
		t.Fatalf("stampAgentSyncTimes: %v", err)
	}
	var stamped agentproto.SyncResponse
	if err := json.Unmarshal(body, &stamped); err != nil {
		t.Fatalf("stamped response is invalid JSON: %v", err)
	}
	if !stamped.ServerTime.Equal(sentAt) || !stamped.ServerSentAt.Equal(sentAt) {
		t.Fatalf("stamped times = %v / %v, want %v", stamped.ServerTime, stamped.ServerSentAt, sentAt)
	}
}

func TestAgentSyncResponseProcessingFailuresReturnFixed500AndReleaseSlot(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	auth := "Bearer " + token
	cases := []struct {
		name  string
		seam  func(s *Server, called *bool)
		label string
	}{
		{
			name: "encode failure",
			seam: func(s *Server, called *bool) {
				s.encodeAgentSyncFn = func(agentproto.SyncResponse) ([]byte, error) {
					*called = true
					return []byte(`{"partial":`), errors.New("encode boom")
				}
			},
			label: "encode",
		},
		{
			name: "stamp failure",
			seam: func(s *Server, called *bool) {
				s.stampAgentSyncFn = func([]byte, time.Time) ([]byte, error) {
					*called = true
					return []byte(`{"partial":`), errors.New("stamp boom")
				}
			},
			label: "stamp",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := agentRuntime(token)
			s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
				return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
			})
			s.syncSem = make(chan struct{}, 1)
			called := false
			tc.seam(s, &called)

			rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
			if !called {
				t.Fatalf("%s seam was not called", tc.label)
			}
			if rec.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500; body=%s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
				t.Fatalf("Content-Type = %q, want application/json; charset=utf-8", got)
			}
			if got := rec.Body.String(); got != "{\"error\":\"failed to process agent sync\"}\n" {
				t.Fatalf("body = %q, want fixed error without partial response data", got)
			}
			if len(s.syncSem) != 0 {
				t.Fatalf("sync semaphore still held after %s failure: len=%d", tc.label, len(s.syncSem))
			}

			s.encodeAgentSyncFn = nil
			s.stampAgentSyncFn = nil
			next := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
			if next.Code != http.StatusOK {
				t.Fatalf("follow-up sync status = %d, want 200; body=%s", next.Code, next.Body.String())
			}
		})
	}
}

func TestStampAgentSyncTimesRejectsMissingOrDuplicatePlaceholders(t *testing.T) {
	sentAt := time.Date(2026, 1, 1, 12, 0, 0, 987654321, time.UTC)
	sentinel, err := json.Marshal(syncTimeSentinel)
	if err != nil {
		t.Fatal(err)
	}
	placeholder := func(field string) string {
		return `"` + field + `":` + string(sentinel)
	}
	cases := []struct {
		name string
		body []byte
	}{
		{"missing both timestamp fields", []byte(`{"protocol":1}`)},
		{"missing server_time field", []byte(`{"protocol":1,` + placeholder("server_sent_at") + `}`)},
		{"missing server_sent_at field", []byte(`{"protocol":1,` + placeholder("server_time") + `}`)},
		{"server_time is not a placeholder", []byte(`{"protocol":1,"server_time":"2026-01-01T00:00:00.000000000Z",` + placeholder("server_sent_at") + `}`)},
		{"duplicate server_time placeholder", []byte(`{` + placeholder("server_time") + `,` + placeholder("server_time") + `,` + placeholder("server_sent_at") + `}`)},
		{"duplicate server_sent_at placeholder", []byte(`{` + placeholder("server_time") + `,` + placeholder("server_sent_at") + `,` + placeholder("server_sent_at") + `}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := stampAgentSyncTimes(tc.body, sentAt)
			if err == nil {
				t.Fatalf("stampAgentSyncTimes succeeded for invalid body: %s", out)
			}
			if !errors.Is(err, errSyncTimePlaceholders) {
				t.Fatalf("error = %v, want errSyncTimePlaceholders", err)
			}
			if out != nil {
				t.Fatalf("output = %q, want nil on error", out)
			}
		})
	}

	body, err := encodeAgentSyncResponse(agentproto.SyncResponse{
		Protocol: agentproto.ProtocolVersion, ConfigVersion: "cfg-v1",
	})
	if err != nil {
		t.Fatal(err)
	}
	stamped, err := stampAgentSyncTimes(body, sentAt)
	if err != nil {
		t.Fatalf("stampAgentSyncTimes: %v", err)
	}
	var resp agentproto.SyncResponse
	if err := json.Unmarshal(stamped, &resp); err != nil {
		t.Fatalf("stamped response is invalid JSON: %v", err)
	}
	if !resp.ServerTime.Equal(sentAt) || !resp.ServerSentAt.Equal(sentAt) {
		t.Fatalf("stamped times = %v / %v, want %v", resp.ServerTime, resp.ServerSentAt, sentAt)
	}
	if bytes.Contains(stamped, []byte(syncTimeSentinel.Format(syncTimeLayout))) {
		t.Fatal("stamped response still contains the sentinel")
	}
}

func TestLoopbackSharedAuthFailuresDoNotBlockAllAgents(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	s.authFailures = newAuthFailureTracker(2, time.Minute, 5*time.Minute)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	for i := 0; i < 5; i++ {
		rec := doAgentRequest(s, "127.0.0.1:4000", "", "", "Bearer wrong", body)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("shared loopback failure %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doAgentRequest(s, "127.0.0.1:4000", "", "", "Bearer "+token, body); rec.Code != http.StatusOK {
		t.Fatalf("valid agent blocked by shared loopback failures: status=%d body=%s", rec.Code, rec.Body.String())
	}

	// A proxy-provided client identity still gets per-IP backoff, and changing
	// the attacker-controlled left side of XFF does not create a new bucket.
	for i := 0; i < 2; i++ {
		xff := "203.0.113.50, 198.51.100.9"
		if i == 1 {
			xff = "203.0.113.51, 198.51.100.9"
		}
		if rec := doAgentRequest(s, "127.0.0.1:4000", xff, "", "Bearer wrong", body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("forwarded failure %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec := doAgentRequest(s, "127.0.0.1:4000", "203.0.113.52, 198.51.100.9", "", "Bearer wrong", body)
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("forwarded identity backoff status=%d retry=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestHSTSOnlyFromLoopbackHTTPSProxy(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	cases := []struct {
		name   string
		remote string
		proto  string
		want   bool
	}{
		{name: "loopback proxy https", remote: "127.0.0.1:4000", proto: "https", want: true},
		{name: "loopback proxy http", remote: "127.0.0.1:4000", proto: "http", want: false},
		{name: "loopback no header", remote: "127.0.0.1:4000", want: false},
		{name: "remote spoof https", remote: "198.51.100.20:5555", proto: "https", want: false},
		{name: "left proto spoof ignored", remote: "127.0.0.1:4000", proto: "https, http", want: false},
		{name: "rightmost https", remote: "127.0.0.1:4000", proto: "http, https", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = tc.remote
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			got := rec.Header().Get("Strict-Transport-Security")
			if tc.want && got != "max-age=31536000; includeSubDomains" {
				t.Fatalf("HSTS = %q, want set", got)
			}
			if !tc.want && got != "" {
				t.Fatalf("HSTS = %q, want empty", got)
			}
		})
	}
}

func TestHSTSForwardedProtoMultipleHeaders(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	cases := []struct {
		name    string
		remote  string
		headers []string
		want    bool
	}{
		{name: "client http then proxy appends https", remote: "127.0.0.1:4000", headers: []string{"http", "https"}, want: true},
		{name: "client https then proxy appends http", remote: "127.0.0.1:4000", headers: []string{"https", "http"}, want: false},
		{name: "combined lines rightmost https", remote: "127.0.0.1:4000", headers: []string{"https", "http, https"}, want: true},
		{name: "invalid rightmost entry", remote: "127.0.0.1:4000", headers: []string{"https", "bogus"}, want: false},
		{name: "empty rightmost entry", remote: "127.0.0.1:4000", headers: []string{"https", ""}, want: false},
		{name: "remote spoof with multiple headers", remote: "198.51.100.20:5555", headers: []string{"http", "https"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = tc.remote
			for _, h := range tc.headers {
				req.Header.Add("X-Forwarded-Proto", h)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			got := rec.Header().Get("Strict-Transport-Security")
			if tc.want && got != "max-age=31536000; includeSubDomains" {
				t.Fatalf("HSTS = %q, want set", got)
			}
			if !tc.want && got != "" {
				t.Fatalf("HSTS = %q, want empty", got)
			}
		})
	}
}

func TestAgentSyncConcurrencyLimit(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	syncFn := func(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	}
	s := newTestServer(rt, syncFn)
	s.syncSem = make(chan struct{}, 1)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	auth := "Bearer " + token
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("first sync did not reach handler")
	}
	busy := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", auth, false)
	if busy.Code != http.StatusServiceUnavailable || !strings.Contains(busy.Body.String(), "agent sync is busy") {
		t.Fatalf("concurrent request status=%d body=%s", busy.Code, busy.Body.String())
	}
	close(release)
	select {
	case rec := <-done:
		if rec.Code != http.StatusOK {
			t.Fatalf("first sync status = %d body=%s", rec.Code, rec.Body.String())
		}
	case <-time.After(time.Second):
		t.Fatal("first sync did not finish")
	}
}

type gateReader struct {
	data    []byte
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGateReader(data []byte) *gateReader {
	return &gateReader{data: data, started: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateReader) Read(p []byte) (int, error) {
	g.once.Do(func() {
		close(g.started)
		<-g.release
	})
	if len(g.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, g.data)
	g.data = g.data[n:]
	return n, nil
}

func TestSlowUploadDoesNotHoldSyncSlot(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	s.syncSem = make(chan struct{}, 1)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	gate := newGateReader(body)
	slowReq := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", gate)
	slowReq.RemoteAddr = "127.0.0.1:4000"
	slowReq.Header.Set("Content-Type", "application/json")
	slowReq.Header.Set("Authorization", "Bearer "+token)
	slowRec := httptest.NewRecorder()
	slowDone := make(chan struct{})
	go func() {
		s.ServeHTTP(slowRec, slowReq)
		close(slowDone)
	}()
	select {
	case <-gate.started:
	case <-time.After(time.Second):
		t.Fatal("slow upload did not reach body read")
	}

	// The blocked upload must not own the only DB slot.
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("fast request during slow upload status=%d body=%s", rec.Code, rec.Body.String())
	}

	close(gate.release)
	select {
	case <-slowDone:
	case <-time.After(time.Second):
		t.Fatal("slow upload did not finish")
	}
	if slowRec.Code != http.StatusOK {
		t.Fatalf("slow upload status=%d body=%s", slowRec.Code, slowRec.Body.String())
	}
}

type blockingResponseWriter struct {
	header  http.Header
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func newBlockingResponseWriter() *blockingResponseWriter {
	return &blockingResponseWriter{
		header:  make(http.Header),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }

func (w *blockingResponseWriter) WriteHeader(int) {}

func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		close(w.started)
		<-w.release
	})
	return len(p), nil
}

func TestResponseWriteDoesNotHoldSyncSlot(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := agentRuntime(token)
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
	})
	s.syncSem = make(chan struct{}, 1)
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", bytes.NewReader(body))
	req.RemoteAddr = "127.0.0.1:4000"
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	w := newBlockingResponseWriter()
	done := make(chan struct{})
	go func() {
		s.ServeHTTP(w, req)
		close(done)
	}()
	select {
	case <-w.started:
	case <-time.After(time.Second):
		t.Fatal("first response did not block in Write")
	}

	// The DB slot was released before response serialization/write.
	rec := doRequest(s, http.MethodPost, "/api/v1/agent/sync", body, "application/json", "Bearer "+token, false)
	if rec.Code != http.StatusOK {
		t.Fatalf("request during blocked response status=%d body=%s", rec.Code, rec.Body.String())
	}
	close(w.release)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked response did not finish")
	}
}

func TestAutoStepAlignsWithStorageSourceAndStepRules(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	configs := []config.StorageConfig{
		{Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour},
		{Raw: 7 * 24 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour},
		{Raw: 48 * time.Hour, Rollup5m: 72 * time.Hour, Rollup1h: 365 * 24 * time.Hour},
	}
	offsets := []time.Duration{
		-time.Hour, -10 * time.Minute, -5 * time.Minute, -time.Second,
		0, time.Second, 5 * time.Minute, 10 * time.Minute, time.Hour,
	}
	for _, st := range configs {
		for _, boundary := range []time.Time{now.Add(-st.Raw), now.Add(-st.Rollup5m)} {
			for _, off := range offsets {
				from := boundary.Add(off)
				if !from.Before(now) {
					continue
				}
				step := autoStep(st, from, now, now)
				stepSec := int64(step / time.Second)
				if step < time.Second || stepSec*int64(time.Second) != int64(step) {
					t.Fatalf("invalid step %v for from=%v", step, from)
				}
				var minStep time.Duration
				switch {
				case !from.Before(now.Add(-st.Raw)):
					minStep = time.Second
				case !from.Before(now.Add(-st.Rollup5m)):
					minStep = 5 * time.Minute
				default:
					minStep = time.Hour
				}
				minSec := int64(minStep / time.Second)
				if stepSec < minSec || stepSec%minSec != 0 {
					t.Fatalf("step %v violates storage source min %v (raw=%v r5=%v from=%v)",
						step, minStep, st.Raw, st.Rollup5m, from)
				}
				outStart := floorUnixSec(from.Unix(), stepSec)
				toEnd := now.Unix()
				outEnd := ((toEnd + stepSec - 1) / stepSec) * stepSec
				n := (outEnd - outStart) / stepSec
				if n <= 0 || n > storage.MaxQueryPoints {
					t.Fatalf("point count %d out of bounds for step=%v from=%v", n, step, from)
				}
			}
		}
	}
}

func TestAutoStepAlignsToProbeCadence(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := config.StorageConfig{
		Raw:      48 * time.Hour,
		Rollup5m: 30 * 24 * time.Hour,
		Rollup1h: 365 * 24 * time.Hour,
	}
	cases := []struct {
		from     time.Time
		cadence  time.Duration
		wantStep time.Duration
	}{
		{from: now.Add(-3 * time.Hour), cadence: 20 * time.Second, wantStep: 20 * time.Second},
		{from: now.Add(-6 * time.Hour), cadence: 20 * time.Second, wantStep: 40 * time.Second},
		{from: now.Add(-24 * time.Hour), cadence: 20 * time.Second, wantStep: 160 * time.Second},
		{from: now.Add(-30 * 24 * time.Hour), cadence: 20 * time.Second, wantStep: 2 * time.Hour},
		{from: now.Add(-365 * 24 * time.Hour), cadence: 20 * time.Second, wantStep: 54000 * time.Second},
		{from: now.Add(-3 * time.Hour), cadence: time.Minute, wantStep: time.Minute},
	}
	for _, tc := range cases {
		got := autoStepWithCadence(st, tc.from, now, now, tc.cadence)
		if got != tc.wantStep {
			t.Fatalf("step for from=%v cadence=%v = %v, want %v", now.Sub(tc.from), tc.cadence, got, tc.wantStep)
		}
	}

	rt := &config.Runtime{Assignments: []model.Assignment{
		{SeriesKey: "a", Probe: model.ProbeSpec{Interval: 20 * time.Second}},
		{SeriesKey: "b", Probe: model.ProbeSpec{Interval: 60 * time.Second}},
		{SeriesKey: "c", Probe: model.ProbeSpec{Interval: 20 * time.Second}},
	}}
	if got := graphProbeCadence(rt, []string{"a", "b", "c"}); got != time.Minute {
		t.Fatalf("mixed probe cadence = %v, want %v", got, time.Minute)
	}
	if got := graphProbeCadence(rt, []string{"a", "c"}); got != 20*time.Second {
		t.Fatalf("same probe cadence = %v, want 20s", got)
	}
	if got := graphProbeCadence(rt, []string{"missing"}); got != 0 {
		t.Fatalf("unknown series cadence = %v, want 0", got)
	}
}

func TestGraphAPIReturnsMultipleSeriesAndStats(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	store, err := storage.Open(filepath.Join(t.TempDir(), "graph.db"), storage.Retention{
		Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})

	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	mk := func(id string) model.Assignment {
		return model.AssignmentFor(model.TargetSpec{ID: id, Title: id, Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	}
	a, b := mk("alpha"), mk("beta")
	rt.Assignments = []model.Assignment{a, b}
	if err := store.RegisterAssignments(ctx, []model.Assignment{a, b}); err != nil {
		t.Fatal(err)
	}
	rounds := []model.Round{
		{SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 4, Received: 3, RTTMinUS: 1000, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 3000, RTTStddevUS: 500, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Minute), Sent: 2, Received: 1, RTTMinUS: 4000, RTTMedianUS: 4000, RTTAvgUS: 4000, RTTMaxUS: 4000, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: b.SeriesKey, ScheduledAt: base, Sent: 2, Received: 2, RTTMinUS: 9000, RTTMedianUS: 9000, RTTAvgUS: 9000, RTTMaxUS: 9000, RTTStddevUS: 1000, DurationMS: 10, Resolved: "192.0.2.1"},
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return base.Add(3 * time.Hour) })

	from := base.Format(time.RFC3339)
	to := base.Add(5 * time.Minute).Format(time.RFC3339)
	path := "/api/v1/graph?step=5m&from=" + from + "&to=" + to + "&series_key=" + a.SeriesKey + "&series_key=" + b.SeriesKey
	rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("graph status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		StepSeconds int64 `json:"step_seconds"`
		Series      []struct {
			SeriesKey string        `json:"series_key"`
			Points    []model.Point `json:"points"`
			Stats     struct {
				AvMdMS        *float64 `json:"av_md_ms"`
				AvLsPct       *float64 `json:"av_ls_pct"`
				AvSdMS        *float64 `json:"av_sd_ms"`
				AmAs          *float64 `json:"am_as"`
				Samples       int      `json:"samples"`
				TotalSent     int64    `json:"total_sent"`
				TotalReceived int64    `json:"total_received"`
				TotalLossPct  *float64 `json:"total_loss_pct"`
			} `json:"stats"`
		} `json:"series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode graph response: %v", err)
	}
	if payload.StepSeconds != 300 || len(payload.Series) != 2 {
		t.Fatalf("unexpected graph payload: %+v", payload)
	}
	first := payload.Series[0]
	if first.SeriesKey != a.SeriesKey || len(first.Points) != 1 || first.Points[0].RTTStddev == nil || *first.Points[0].RTTStddev != 0.25 {
		t.Fatalf("unexpected first series: %+v", first)
	}
	if first.Stats.AvMdMS == nil || *first.Stats.AvMdMS != 3 {
		t.Fatalf("av md = %v, want 3", first.Stats.AvMdMS)
	}
	if first.Stats.AvSdMS == nil || *first.Stats.AvSdMS != 0.25 {
		t.Fatalf("av sd = %v, want 0.25", first.Stats.AvSdMS)
	}
	if first.Stats.AmAs == nil || *first.Stats.AmAs != 12 {
		t.Fatalf("am/as = %v, want 12", first.Stats.AmAs)
	}
	if first.Stats.TotalSent != 6 || first.Stats.TotalReceived != 4 ||
		first.Stats.TotalLossPct == nil || math.Abs(*first.Stats.TotalLossPct-100.0/3) > 1e-9 {
		t.Fatalf("first window loss = sent %d recv %d pct %v, want 6/4 and 33.33%%",
			first.Stats.TotalSent, first.Stats.TotalReceived, first.Stats.TotalLossPct)
	}
	if second := payload.Series[1]; second.SeriesKey != b.SeriesKey || second.Stats.AvMdMS == nil || *second.Stats.AvMdMS != 9 {
		t.Fatalf("unexpected second series: %+v", second)
	}

	seriesRec := doRequest(s, http.MethodGet,
		"/api/v1/series?step=5m&from="+from+"&to="+to+"&series_key="+a.SeriesKey, nil, "", "", false)
	if seriesRec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", seriesRec.Code, seriesRec.Body.String())
	}
	var seriesPayload struct {
		TotalSent     int64    `json:"total_sent"`
		TotalReceived int64    `json:"total_received"`
		TotalLossPct  *float64 `json:"total_loss_pct"`
	}
	if err := json.Unmarshal(seriesRec.Body.Bytes(), &seriesPayload); err != nil {
		t.Fatalf("decode series response: %v", err)
	}
	if seriesPayload.TotalSent != 6 || seriesPayload.TotalReceived != 4 ||
		seriesPayload.TotalLossPct == nil || math.Abs(*seriesPayload.TotalLossPct-100.0/3) > 1e-9 {
		t.Fatalf("series window loss = %+v, want 6/4 and 33.33%%", seriesPayload)
	}

	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h", nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key status = %d", rec.Code)
	}
	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=bogus&series_key=x", nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad range status = %d", rec.Code)
	}
	for _, rng := range []string{"1h", "3h", "6h", "24h", "7d", "1w", "30d", "1y"} {
		rec := doRequest(s, http.MethodGet, "/api/v1/graph?range="+rng+"&series_key="+a.SeriesKey, nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("range %s status = %d body=%s", rng, rec.Code, rec.Body.String())
		}
		var stepPayload struct {
			StepSeconds int64 `json:"step_seconds"`
			Series      []struct {
				IntervalSeconds int64 `json:"interval_seconds"`
			} `json:"series"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &stepPayload); err != nil {
			t.Fatalf("range %s decode: %v", rng, err)
		}
		if len(stepPayload.Series) != 1 || stepPayload.Series[0].IntervalSeconds != 60 ||
			stepPayload.StepSeconds%stepPayload.Series[0].IntervalSeconds != 0 {
			t.Fatalf("range %s step=%d interval=%+v, want aligned to 60s",
				rng, stepPayload.StepSeconds, stepPayload.Series)
		}
	}
	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key=nope", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown series status = %d", rec.Code)
	}
}

func TestGraphAPIOmitsSmokeAndUptimeWhenRequested(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "graph-omit.db"), ret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 2, Interval: time.Minute}
	target := model.TargetSpec{ID: "alpha", Title: "alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}
	a := model.AssignmentFor(target, probe)
	rt.Targets = []model.TargetSpec{target}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Assignments = []model.Assignment{a}
	if err := store.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IngestRounds(ctx, []model.Round{{
		SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 2, Received: 2,
		RTTMinUS: 1000, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 3000,
		RTTStddevUS: 500, DurationMS: 10, Resolved: "192.0.2.1",
		PingsUS: []uint32{1000, 3000},
	}}); err != nil {
		t.Fatal(err)
	}
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})
	from := base.Format(time.RFC3339)
	to := base.Add(time.Minute).Format(time.RFC3339)
	type payload struct {
		Series []struct {
			Points []map[string]any `json:"points"`
		} `json:"series"`
	}
	load := func(extra string) payload {
		t.Helper()
		path := "/api/v1/graph?step=1m&from=" + from + "&to=" + to + "&series_key=" + a.SeriesKey + extra
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("graph status = %d body=%s", rec.Code, rec.Body.String())
		}
		var out payload
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Series) != 1 || len(out.Series[0].Points) != 1 {
			t.Fatalf("unexpected response: %s", rec.Body.String())
		}
		return out
	}
	full := load("").Series[0].Points[0]
	if full["smoke_us"] == nil || full["uptime_s"] == nil {
		t.Fatalf("full graph point missing smoke/uptime: %+v", full)
	}
	lean := load("&smoke=0&uptime=0").Series[0].Points[0]
	if _, ok := lean["smoke_us"]; ok {
		t.Fatalf("smoke=0 still returned smoke_us: %+v", lean)
	}
	if lean["uptime_s"] != nil {
		t.Fatalf("uptime=0 still returned uptime_s: %+v", lean)
	}
	if lean["rtt_median_ms"] != full["rtt_median_ms"] {
		t.Fatalf("lean median changed: %+v vs %+v", lean, full)
	}
}

func TestGraphAPIStatsSamplesAndValidation(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "graph-stats.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})

	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	mk := func(id string) model.Assignment {
		return model.AssignmentFor(model.TargetSpec{ID: id, Title: id, Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	}
	a, b, c := mk("alpha"), mk("beta"), mk("gamma")
	if err := store.RegisterAssignments(ctx, []model.Assignment{a, b, c}); err != nil {
		t.Fatal(err)
	}
	rt.Assignments = []model.Assignment{a, b, c}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rounds := []model.Round{
		{SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5, RTTMinUS: 1500, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 2500, RTTStddevUS: 500, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Minute), Sent: 5, Received: 5, RTTMinUS: 3500, RTTMedianUS: 4000, RTTAvgUS: 4000, RTTMaxUS: 4500, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(5 * time.Minute), Sent: 5, Received: 5, RTTMinUS: 9500, RTTMedianUS: 10000, RTTAvgUS: 10000, RTTMaxUS: 10500, RTTStddevUS: 1000, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: b.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5, RTTMinUS: 1000, RTTMedianUS: 1000, RTTAvgUS: 1000, RTTMaxUS: 1000, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: c.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5, RTTMinUS: 7000, RTTMedianUS: 7000, RTTAvgUS: 7000, RTTMaxUS: 7000, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return base.Add(3 * time.Hour) })

	from := base.Format(time.RFC3339)
	to := base.Add(10 * time.Minute).Format(time.RFC3339)
	path := "/api/v1/graph?step=5m&from=" + from + "&to=" + to + "&series_key=" + a.SeriesKey + "," + b.SeriesKey
	rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("graph status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Series []struct {
			SeriesKey string `json:"series_key"`
			Samples   int    `json:"samples"`
			Stats     struct {
				AvMdMS     *float64 `json:"av_md_ms"`
				AvSdMS     *float64 `json:"av_sd_ms"`
				MedianSdMS *float64 `json:"median_sd_ms"`
				AmAs       *float64 `json:"am_as"`
			} `json:"stats"`
		} `json:"series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode graph response: %v", err)
	}
	if len(payload.Series) != 2 {
		t.Fatalf("comma-separated series_key returned %d series, want 2", len(payload.Series))
	}
	sa, sb := payload.Series[0], payload.Series[1]
	if sa.SeriesKey != a.SeriesKey || sb.SeriesKey != b.SeriesKey || sa.Samples != 5 {
		t.Fatalf("unexpected series: %+v %+v", sa, sb)
	}
	closeTo := func(got *float64, want float64) bool { return got != nil && math.Abs(*got-want) < 1e-9 }
	if !closeTo(sa.Stats.AvMdMS, 6.5) || !closeTo(sa.Stats.AvSdMS, 0.625) {
		t.Fatalf("av md/av sd = %v/%v, want 6.5/0.625", sa.Stats.AvMdMS, sa.Stats.AvSdMS)
	}
	if !closeTo(sa.Stats.MedianSdMS, 3.5) {
		t.Fatalf("median sd = %v, want 3.5", sa.Stats.MedianSdMS)
	}
	if !closeTo(sa.Stats.AmAs, 10.4) {
		t.Fatalf("am/as = %v, want 10.4", sa.Stats.AmAs)
	}
	if !closeTo(sb.Stats.AvSdMS, 0) || sb.Stats.AmAs != nil {
		t.Fatalf("zero sd must leave am/as null: av sd=%v am/as=%v", sb.Stats.AvSdMS, sb.Stats.AmAs)
	}

	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key="+a.SeriesKey+"&from="+from, nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("from without to status = %d", rec.Code)
	}
	const secretKey = "unknown-secret-series-key"
	rec = doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key="+secretKey, nil, "", "", false)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown series status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("404 response must not echo the unknown series_key: %s", rec.Body.String())
	}
	many := make([]string, 49)
	for i := range many {
		many[i] = fmt.Sprintf("key-%02d", i)
	}
	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key="+strings.Join(many, ","), nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("49 series keys status = %d, want 400", rec.Code)
	}
}

func TestComparePageShellAndTargetsAPI(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "compare.db"), storage.Retention{
		Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Targets = []model.TargetSpec{
		{ID: "alpha", Title: "Alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}},
		{ID: "beta", Title: "Beta", Group: "Test", Host: "192.0.2.2", Probes: []string{"icmp"}},
	}
	rt.Assignments = []model.Assignment{
		model.AssignmentFor(rt.Targets[0], probe),
		model.AssignmentFor(rt.Targets[1], probe),
	}
	key := rt.Assignments[0].SeriesKey
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})

	rec := doRequest(s, http.MethodGet, "/compare?series_key="+key, nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("compare status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"多主机对比",
		`id="app" data-page="compare"`,
		`data-presentation="`,
		`src="/static/dist/assets/compare-`,
		`rel="modulepreload"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("compare shell missing %q", want)
		}
	}
	for _, absent := range []string{`id="compare-panel"`, `name="series_key"`, `src="/static/app.js"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("compare shell still contains client markup %q", absent)
		}
	}
	targetsRec := doRequest(s, http.MethodGet, "/api/v1/targets", nil, "", "", false)
	if targetsRec.Code != http.StatusOK {
		t.Fatalf("targets API status = %d", targetsRec.Code)
	}
	var targetsPayload struct {
		Targets []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Group  string `json:"group"`
			Series []struct {
				SeriesKey string `json:"series_key"`
				ProbeName string `json:"probe_name"`
			} `json:"series"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(targetsRec.Body.Bytes(), &targetsPayload); err != nil {
		t.Fatalf("decode targets API: %v", err)
	}
	if len(targetsPayload.Targets) != 2 {
		t.Fatalf("targets API returned %d targets", len(targetsPayload.Targets))
	}
	foundKey := false
	for _, tv := range targetsPayload.Targets {
		if tv.Group != "Test" || tv.Title == "" {
			t.Fatalf("targets API option fields missing: %+v", tv)
		}
		for _, sv := range tv.Series {
			if sv.SeriesKey == key && sv.ProbeName == "icmp" {
				foundKey = true
			}
		}
	}
	if !foundKey {
		t.Fatalf("targets API missing selected series %q", key)
	}
	plain := doRequest(s, http.MethodGet, "/compare", nil, "", "", false)
	if plain.Code != http.StatusOK || !strings.Contains(plain.Body.String(), `data-page="compare"`) {
		t.Fatalf("plain compare shell status = %d body=%s", plain.Code, plain.Body.String())
	}
}
