package agentauth

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func TestSessionIssueParseAndExpiry(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	claims := SessionClaims{
		AgentID: "edge1", Host: "host1", KeyFingerprint: Fingerprint(key.Public()),
		SessionID: "sid-1", IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Hour).Unix(),
	}
	token, err := IssueSession(key, claims)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ParseSession(token, key.Public(), now)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.AgentID != "edge1" || got.SessionID != "sid-1" || got.KeyFingerprint != claims.KeyFingerprint {
		t.Fatalf("claims mismatch: %+v", got)
	}
	if !got.NeedsRenewal(now.Add(55*time.Minute), 5*time.Minute) {
		t.Fatal("session must need renewal inside the skew window")
	}
	if _, err := ParseSession(token, key.Public(), time.Unix(claims.ExpiresAt, 0)); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("expired session error = %v, want ErrSessionExpired", err)
	}
	other, _ := GenerateKey()
	if _, err := ParseSession(token, other.Public(), now); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("wrong key error = %v, want ErrSessionInvalid", err)
	}
	if _, err := ParseSession(token+"x", key.Public(), now); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("tampered session error = %v, want ErrSessionInvalid", err)
	}
}

func TestAssignmentsSignature(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	assignments := []model.Assignment{{SeriesKey: "s1", AgentID: "edge1", Host: "127.0.0.1"}}
	sig, err := SignAssignments(key, "edge1", "cfg-v1", assignments)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyAssignments(key.Public(), "edge1", "cfg-v1", assignments, sig) {
		t.Fatal("valid assignment signature rejected")
	}
	if VerifyAssignments(key.Public(), "edge2", "cfg-v1", assignments, sig) {
		t.Fatal("assignment signature accepted for another agent")
	}
	if VerifyAssignments(key.Public(), "edge1", "cfg-v2", assignments, sig) {
		t.Fatal("assignment signature accepted for another config version")
	}
	changed := []model.Assignment{{SeriesKey: "s2", AgentID: "edge1", Host: "127.0.0.1"}}
	if VerifyAssignments(key.Public(), "edge1", "cfg-v1", changed, sig) {
		t.Fatal("assignment signature accepted for changed assignments")
	}
}

func TestK8sAttestation(t *testing.T) {
	// Build an EdDSA JWKS file and a matching projected ServiceAccount token.
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	jwks := map[string]any{"keys": []map[string]string{{
		"kty": "OKP", "crv": "Ed25519", "kid": "k1", "use": "sig",
		"x": base64.RawURLEncoding.EncodeToString(pub),
	}}}
	jwksData, _ := json.Marshal(jwks)
	jwksPath := filepath.Join(t.TempDir(), "jwks.json")
	if err := os.WriteFile(jwksPath, jwksData, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1700000000, 0)
	newToken := func(claims map[string]any, kid string) string {
		header, _ := json.Marshal(map[string]string{"alg": "EdDSA", "kid": kid, "typ": "JWT"})
		payload, _ := json.Marshal(claims)
		signed := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
		sig := ed25519.Sign(priv, []byte(signed))
		return signed + "." + base64.RawURLEncoding.EncodeToString(sig)
	}
	baseClaims := func() map[string]any {
		return map[string]any{
			"iss": "https://kubernetes.default.svc",
			"sub": "system:serviceaccount:monitoring:k8s-agent",
			"aud": []string{"smokeping-agent"},
			"exp": now.Add(time.Hour).Unix(),
			"nbf": now.Add(-time.Minute).Unix(),
		}
	}
	verifier, err := NewAttestationVerifier(AttestationConfig{
		Mode: "k8s", Issuer: "https://kubernetes.default.svc", Audience: "smokeping-agent",
		JWKSFile: jwksPath, Namespace: "monitoring", Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := verifier.Verify(ctx, "k8s-agent", nil, newToken(baseClaims(), "k1")); err != nil {
		t.Fatalf("valid attestation rejected: %v", err)
	}
	if err := verifier.Verify(ctx, "other-agent", nil, newToken(baseClaims(), "k1")); err == nil {
		t.Fatal("attestation accepted for another agent")
	}
	expired := baseClaims()
	expired["exp"] = now.Add(-time.Second).Unix()
	if err := verifier.Verify(ctx, "k8s-agent", nil, newToken(expired, "k1")); err == nil {
		t.Fatal("expired attestation accepted")
	}
	badAud := baseClaims()
	badAud["aud"] = "other"
	if err := verifier.Verify(ctx, "k8s-agent", nil, newToken(badAud, "k1")); err == nil {
		t.Fatal("wrong audience accepted")
	}
	if err := verifier.Verify(ctx, "k8s-agent", nil, newToken(baseClaims(), "unknown")); err == nil {
		t.Fatal("unknown kid accepted")
	}
	// No mode configured -> nil verifier, not an error.
	v, err := NewAttestationVerifier(AttestationConfig{})
	if v != nil || err != nil {
		t.Fatalf("disabled attestation = (%v, %v), want (nil, nil)", v, err)
	}
}
