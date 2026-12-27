package agentapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

var testNonceCounter atomic.Int64

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testRuntime() *Config {
	return &Config{
		Version: "cfg-v1",
		Server: settings.ServerConfig{
			AllowInsecureAgents: true,
			Freshness:           time.Minute,
		},
	}
}

func agentRuntime(token string) *Config {
	rt := testRuntime()
	rt.Agents = map[string]settings.AgentRegistration{
		"edge1": {TokenHash: sha256.Sum256([]byte(token))},
	}
	return rt
}

func newTestServer(rt *Config, syncFn func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error)) *Server {
	return New(Deps{
		Config: func() *Config { return rt },
		Sync:   syncFn,
		Logger: testLogger(),
	})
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

func doAgentRequest(s *Server, remote, xff, xreal, authorization string, body []byte) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, agentroutes.SyncPath, bytes.NewReader(body))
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

func signedRuntime(t *testing.T, key *agentauth.Key, host string) *Config {
	t.Helper()
	rt := testRuntime()
	rt.Agents = map[string]settings.AgentRegistration{
		"edge1": {PublicKey: key.Public(), Host: host},
	}
	rt.AgentAuth = settings.AgentAuthConfig{
		ClockSkew:        5 * time.Minute,
		MaxNoncePerAgent: 64,
		RevokedHosts:     map[string]bool{},
	}
	return rt
}

func signedSyncRequest(key *agentauth.Key, agentID string, body []byte, ts int64, nonce string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, agentroutes.SyncPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(agentauth.ProtocolHeader, agentauth.AuthProtocolVersion)
	req.Header.Set(agentauth.IDHeader, agentID)
	req.Header.Set(agentauth.TimestampHeader, strconv.FormatInt(ts, 10))
	req.Header.Set(agentauth.NonceHeader, nonce)
	canonical := agentauth.Canonical(http.MethodPost, agentroutes.SyncPath, agentID, ts, nonce, body)
	req.Header.Set(agentauth.SignatureHeader, agentauth.Sign(key, canonical))
	return req
}

func nextNonce() string {
	return "test-nonce-" + strconv.FormatInt(testNonceCounter.Add(1), 10)
}

func syncBody(agentID string) []byte {
	return []byte(`{"protocol":1,"agent_id":"` + agentID + `","results":[]}`)
}

func serveSigned(s *Server, req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func TestAgentSyncV2Signed(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	var gotAgent string
	s := newTestServer(signedRuntime(t, key, "host1"), func(_ context.Context, agentID string, _ agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		gotAgent = agentID
		return agentproto.SyncResponse{}, nil
	})
	body := syncBody("edge1")
	rec := serveSigned(s, signedSyncRequest(key, "edge1", body, time.Now().Unix(), nextNonce()))
	if rec.Code != http.StatusOK {
		t.Fatalf("signed sync status = %d, body=%s", rec.Code, rec.Body.String())
	}
	if gotAgent != "edge1" {
		t.Fatalf("Sync agent = %q, want edge1", gotAgent)
	}
}

func TestAgentSyncV2RejectsBadSignature(t *testing.T) {
	key, _ := agentauth.GenerateKey()
	other, _ := agentauth.GenerateKey()
	s := newTestServer(signedRuntime(t, key, "host1"), func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	req := signedSyncRequest(other, "edge1", syncBody("edge1"), time.Now().Unix(), nextNonce())
	rec := serveSigned(s, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key status = %d, want 401", rec.Code)
	}
	if rec.Header().Get(agentauth.TimeHintHeader) == "" {
		t.Fatal("authentication failure must include the server time hint header")
	}
	// A bearer token must not bypass the public key once one is registered.
	rec = doRequest(s, http.MethodPost, agentroutes.SyncPath, syncBody("edge1"), "application/json", "Bearer any-token", false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bearer request against keyed agent status = %d, want 401", rec.Code)
	}
}

func TestAgentSyncV2RejectsTimestampSkew(t *testing.T) {
	key, _ := agentauth.GenerateKey()
	s := newTestServer(signedRuntime(t, key, "host1"), func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	old := time.Now().Add(-10 * time.Minute).Unix()
	rec := serveSigned(s, signedSyncRequest(key, "edge1", syncBody("edge1"), old, nextNonce()))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale timestamp status = %d, want 401", rec.Code)
	}
	future := time.Now().Add(10 * time.Minute).Unix()
	rec = serveSigned(s, signedSyncRequest(key, "edge1", syncBody("edge1"), future, nextNonce()))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("future timestamp status = %d, want 401", rec.Code)
	}
}

func TestAgentSyncV2RejectsReplayedNonce(t *testing.T) {
	key, _ := agentauth.GenerateKey()
	s := newTestServer(signedRuntime(t, key, "host1"), func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	ts := time.Now().Unix()
	nonce := nextNonce()
	body := syncBody("edge1")
	if rec := serveSigned(s, signedSyncRequest(key, "edge1", body, ts, nonce)); rec.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", rec.Code)
	}
	rec := serveSigned(s, signedSyncRequest(key, "edge1", body, ts, nonce))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed nonce status = %d, want 401", rec.Code)
	}
}

func TestAgentSyncBearerDisabledForSignedAgent(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	token := "legacy-token-0123456789abcdef012345"
	rt := signedRuntime(t, key, "host1")
	reg := rt.Agents["edge1"]
	reg.TokenHash = sha256.Sum256([]byte(token))
	rt.Agents["edge1"] = reg
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	rec := doRequest(s, http.MethodPost, agentroutes.SyncPath, syncBody("edge1"), "application/json", "Bearer "+token, false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bearer request against keyed agent status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

func TestAgentNonceReplaySurvivesConfigReload(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	current := signedRuntime(t, key, "host1")
	s := New(Deps{
		Config: func() *Config { return current },
		Sync: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{}, nil
		},
		Logger: testLogger(),
	})
	req := signedSyncRequest(key, "edge1", syncBody("edge1"), time.Now().Unix(), nextNonce())
	if rec := serveSigned(s, req); rec.Code != http.StatusOK {
		t.Fatalf("first signed sync status = %d, body=%s", rec.Code, rec.Body.String())
	}
	current = signedRuntime(t, key, "host1")
	current.AgentAuth.ClockSkew = 10 * time.Minute
	if rec := serveSigned(s, req); rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed nonce after reload status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
}

func TestAgentSyncV2RejectsBodyAgentMismatch(t *testing.T) {
	key, _ := agentauth.GenerateKey()
	s := newTestServer(signedRuntime(t, key, "host1"), func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	// Signature and header claim edge1, body claims another agent.
	rec := serveSigned(s, signedSyncRequest(key, "edge1", syncBody("edge2"), time.Now().Unix(), nextNonce()))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("agent_id mismatch status = %d, want 403", rec.Code)
	}
}

func TestAgentSyncV2RevokedHost(t *testing.T) {
	key, _ := agentauth.GenerateKey()
	rt := signedRuntime(t, key, "host1")
	rt.AgentAuth.RevokedHosts = map[string]bool{"host1": true}
	s := newTestServer(rt, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	rec := serveSigned(s, signedSyncRequest(key, "edge1", syncBody("edge1"), time.Now().Unix(), nextNonce()))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked host status = %d, want 401", rec.Code)
	}

	// Another host is unaffected.
	otherKey, _ := agentauth.GenerateKey()
	rt2 := testRuntime()
	rt2.Agents = map[string]settings.AgentRegistration{
		"edge2": {PublicKey: otherKey.Public(), Host: "host2"},
	}
	rt2.AgentAuth = settings.AgentAuthConfig{
		ClockSkew: 5 * time.Minute, MaxNoncePerAgent: 64,
		RevokedHosts: map[string]bool{"host1": true},
	}
	s2 := newTestServer(rt2, func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	rec = serveSigned(s2, signedSyncRequest(otherKey, "edge2", syncBody("edge2"), time.Now().Unix(), nextNonce()))
	if rec.Code != http.StatusOK {
		t.Fatalf("non-revoked host status = %d, want 200", rec.Code)
	}
}

func TestAgentSyncUnsignedRejectsUnknownProtocol(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	req := httptest.NewRequest(http.MethodPost, agentroutes.SyncPath, bytes.NewReader(syncBody("edge1")))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(agentauth.ProtocolHeader, "99")
	rec := serveSigned(s, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown protocol status = %d, want 400", rec.Code)
	}
}

func TestAgentRoutesNotFoundAndMethodNotAllowed(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	for _, path := range []string{agentroutes.SyncPath, agentroutes.EnrollPath, agentroutes.RenewPath} {
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("GET %s status = %d, want 405", path, rec.Code)
		}
		if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
			t.Fatalf("GET %s Allow = %q, want POST", path, allow)
		}
	}
	for _, target := range []string{
		"/api/v1/agent/unknown",
		"/api/v1/agent/sync/extra",
		"/api/v1/agent/",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			rec := doRequest(s, method, target, nil, "", "", false)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s status = %d, want 404", method, target, rec.Code)
			}
		}
	}
}

func TestAgentSyncUnauthorized(t *testing.T) {
	s := newTestServer(agentRuntime("edge1-token-1234567890-abcdef"), func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
		return agentproto.SyncResponse{}, nil
	})
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	rec := doRequest(s, http.MethodPost, agentroutes.SyncPath, body, "application/json", "", false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", rec.Code)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != `Bearer realm="smokeping-agent"` {
		t.Fatalf("WWW-Authenticate = %q", got)
	}
	if got := rec.Body.String(); got != "{\"error\":\"invalid agent token\"}\n" {
		t.Fatalf("body = %q", got)
	}
	rec = doRequest(s, http.MethodPost, agentroutes.SyncPath, body, "application/json", "Bearer wrong", false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}
}
