package agentapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func enrollRuntime() *Config {
	rt := testRuntime()
	rt.Agents = map[string]settings.AgentRegistration{
		"edge1": {Enrollment: true, Host: "host1"},
	}
	rt.AgentAuth = settings.AgentAuthConfig{
		ClockSkew:        5 * time.Minute,
		MaxNoncePerAgent: 64,
		RevokedHosts:     map[string]bool{},
		SessionTTL:       time.Hour,
		EnrollmentTTL:    10 * time.Minute,
	}
	return rt
}

func enrollTestServer(t *testing.T, rt *Config, signer *agentauth.Key) (*Server, *storage.Store) {
	t.Helper()
	store, err := storage.Open(filepath.Join(t.TempDir(), "agentapi.db"),
		storage.Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s := New(Deps{
		Config: func() *Config { return rt },
		Store:  store,
		Sync: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{}, nil
		},
		Logger: testLogger(),
		Signer: signer,
	})
	return s, store
}

func signedPathRequest(key *agentauth.Key, agentID, path string, body []byte, ts int64, nonce, session string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(agentauth.ProtocolHeader, agentauth.AuthProtocolVersion)
	req.Header.Set(agentauth.IDHeader, agentID)
	req.Header.Set(agentauth.TimestampHeader, strconv.FormatInt(ts, 10))
	req.Header.Set(agentauth.NonceHeader, nonce)
	canonical := agentauth.Canonical(http.MethodPost, path, agentID, ts, nonce, body)
	req.Header.Set(agentauth.SignatureHeader, agentauth.Sign(key, canonical))
	if session != "" {
		req.Header.Set(agentauth.SessionHeader, session)
	}
	return req
}

func enrollRequest(agentID, publicKey, joinToken string) *http.Request {
	body := []byte(`{"protocol":2,"agent_id":"` + agentID + `","public_key":"` + publicKey + `"}`)
	req := httptest.NewRequest(http.MethodPost, agentroutes.EnrollPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+joinToken)
	return req
}

func TestAgentEnrollSessionRenewAndRevocation(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	rt := enrollRuntime()
	s, store := enrollTestServer(t, rt, signer)
	joinToken := "join-token-0123456789abcdef0123456789"
	if err := store.CreateAgentJoinToken(context.Background(), sha256.Sum256([]byte(joinToken)),
		"edge1", time.Now().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, enrollRequest("edge1", agentauth.EncodePublicKey(key.Public()), joinToken))
	if rec.Code != http.StatusOK {
		t.Fatalf("enroll status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var cred agentproto.CredentialResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &cred); err != nil {
		t.Fatal(err)
	}
	if cred.Session == "" || cred.AgentID != "edge1" {
		t.Fatalf("enroll response = %+v", cred)
	}
	if cred.ServerPublicKey != agentauth.EncodePublicKey(signer.Public()) {
		t.Fatal("enroll response must expose the server signing key for pinning")
	}

	// A used join token cannot enroll again.
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, enrollRequest("edge1", agentauth.EncodePublicKey(key.Public()), joinToken))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("reused join token status = %d, want 401", rec.Code)
	}

	body := syncBody("edge1")
	// Without a session credential the enrolled agent is rejected.
	rec = serveSigned(s, signedPathRequest(key, "edge1", agentroutes.SyncPath, body, time.Now().Unix(), nextNonce(), ""))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("sync without session status = %d, want 401", rec.Code)
	}
	// With the session credential, sync succeeds and assignments are signed.
	rec = serveSigned(s, signedPathRequest(key, "edge1", agentroutes.SyncPath, body, time.Now().Unix(), nextNonce(), cred.Session))
	if rec.Code != http.StatusOK {
		t.Fatalf("sync with session status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var syncResp agentproto.SyncResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &syncResp); err != nil {
		t.Fatal(err)
	}
	if !agentauth.VerifyAssignments(signer.Public(), "edge1", syncResp.ConfigVersion, syncResp.Config, syncResp.AssignmentsSignature) {
		t.Fatal("sync response assignment signature did not verify")
	}

	// Renewal returns a new session and invalidates the old one.
	rec = serveSigned(s, signedPathRequest(key, "edge1", agentroutes.RenewPath, []byte("{}"), time.Now().Unix(), nextNonce(), cred.Session))
	if rec.Code != http.StatusOK {
		t.Fatalf("renew status = %d, body=%s", rec.Code, rec.Body.String())
	}
	var renewed agentproto.CredentialResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &renewed); err != nil {
		t.Fatal(err)
	}
	if renewed.Session == "" || renewed.Session == cred.Session {
		t.Fatal("renewal must issue a new session")
	}
	rec = serveSigned(s, signedPathRequest(key, "edge1", agentroutes.SyncPath, body, time.Now().Unix(), nextNonce(), cred.Session))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("old session status = %d, want 401", rec.Code)
	}
	rec = serveSigned(s, signedPathRequest(key, "edge1", agentroutes.SyncPath, body, time.Now().Unix(), nextNonce(), renewed.Session))
	if rec.Code != http.StatusOK {
		t.Fatalf("new session status = %d, want 200", rec.Code)
	}

	// Revoking the host disables every enrolled agent on it.
	rt.AgentAuth.RevokedHosts["host1"] = true
	rec = serveSigned(s, signedPathRequest(key, "edge1", agentroutes.SyncPath, body, time.Now().Unix(), nextNonce(), renewed.Session))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked host status = %d, want 401", rec.Code)
	}
}

func TestAgentEnrollRejectsNonEnrollmentAgent(t *testing.T) {
	signer, _ := agentauth.GenerateKey()
	key, _ := agentauth.GenerateKey()
	rt := enrollRuntime()
	rt.Agents["other"] = settings.AgentRegistration{PublicKey: key.Public(), Host: "host1"}
	s, store := enrollTestServer(t, rt, signer)
	joinToken := "join-token-0123456789abcdef0123456789"
	_ = store.CreateAgentJoinToken(context.Background(), sha256.Sum256([]byte(joinToken)),
		"other", time.Now().Add(10*time.Minute))
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, enrollRequest("other", agentauth.EncodePublicKey(key.Public()), joinToken))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-enrollment agent status = %d, want 401", rec.Code)
	}
}

func TestClientCertMatchesAgent(t *testing.T) {
	leaf := &x509.Certificate{Subject: pkix.Name{CommonName: "edge1"}}
	req := httptest.NewRequest(http.MethodPost, agentroutes.SyncPath, nil)
	if clientCertMatchesAgent(req, "edge1") {
		t.Fatal("request without TLS must not match")
	}
	req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{leaf}}}
	if !clientCertMatchesAgent(req, "edge1") {
		t.Fatal("CN match must be accepted")
	}
	if clientCertMatchesAgent(req, "edge2") {
		t.Fatal("mismatched CN must be rejected")
	}
	leaf.Subject.CommonName = "other"
	leaf.URIs = []*url.URL{{Scheme: "https", Host: "evil.example", Path: "/agent/edge1"}}
	if clientCertMatchesAgent(req, "edge1") {
		t.Fatal("non-SPIFFE URI suffix must be rejected")
	}
	leaf.URIs = []*url.URL{{Scheme: "spiffe", Host: "td", Path: "/agent/edge1"}}
	if !clientCertMatchesAgent(req, "edge1") {
		t.Fatal("SPIFFE URI with exact /agent/<id> path must be accepted")
	}
}

func TestAgentEnrollRejectsActiveCredential(t *testing.T) {
	key1, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	key2, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	rt := enrollRuntime()
	s, store := enrollTestServer(t, rt, signer)
	token1 := "join-token-one-0123456789abcdef01"
	token2 := "join-token-two-0123456789abcdef02"
	if err := store.CreateAgentJoinToken(context.Background(), sha256.Sum256([]byte(token1)),
		"edge1", time.Now().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateAgentJoinToken(context.Background(), sha256.Sum256([]byte(token2)),
		"edge1", time.Now().Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, enrollRequest("edge1", agentauth.EncodePublicKey(key1.Public()), token1))
	if rec.Code != http.StatusOK {
		t.Fatalf("first enroll status = %d, body=%s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.ServeHTTP(rec, enrollRequest("edge1", agentauth.EncodePublicKey(key2.Public()), token2))
	if rec.Code != http.StatusConflict {
		t.Fatalf("re-enroll status = %d, want 409; body=%s", rec.Code, rec.Body.String())
	}
	cred, ok, err := store.AgentCredential(context.Background(), "edge1")
	if err != nil || !ok {
		t.Fatalf("credential lookup = (%v, %v)", ok, err)
	}
	if string(cred.PublicKey) != string(key1.Public()) {
		t.Fatal("active credential key was replaced by re-enrollment")
	}
}
