package agentauth

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSignVerifyAndTamper(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	canonical := Canonical("POST", "/api/v1/agent/sync", "edge1", 1700000000, "nonce-1", body)
	sig := Sign(key, canonical)
	if !Verify(key.Public(), canonical, sig) {
		t.Fatal("valid signature rejected")
	}
	if Verify(key.Public(), Canonical("POST", "/api/v1/agent/sync", "edge1", 1700000000, "nonce-1", []byte(`{"agent_id":"edge2"}`)), sig) {
		t.Fatal("signature accepted for tampered body")
	}
	if Verify(key.Public(), Canonical("POST", "/api/v1/agent/sync", "edge2", 1700000000, "nonce-1", body), sig) {
		t.Fatal("signature accepted for tampered agent id")
	}
	if Verify(key.Public(), canonical, "not-base64") {
		t.Fatal("malformed signature accepted")
	}
	other, _ := GenerateKey()
	if Verify(other.Public(), canonical, sig) {
		t.Fatal("signature accepted for another key")
	}
}

func TestKeyFileRoundTripAndPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "agent.key")
	key, created, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("expected a newly created key")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file permissions = %04o, want 0600", perm)
	}
	again, created, err := LoadOrCreateKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("existing key must not be replaced")
	}
	if string(key.Public()) != string(again.Public()) {
		t.Fatal("loaded key differs from saved key")
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKey(path); err == nil {
		t.Fatal("key file with open permissions must be rejected")
	}
}

func TestPublicKeyEncoding(t *testing.T) {
	key, err := GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	encoded := EncodePublicKey(key.Public())
	parsed, err := ParsePublicKey(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if string(parsed) != string(key.Public()) {
		t.Fatal("public key round trip mismatch")
	}
	if _, err := ParsePublicKey("AAAA"); err == nil {
		t.Fatal("short public key must be rejected")
	}
	if Fingerprint(parsed) == Fingerprint(key.Public()) && len(Fingerprint(parsed)) != 64 {
		t.Fatal("fingerprint must be 64 hex characters")
	}
}

func TestNonceCache(t *testing.T) {
	cache := NewNonceCache(time.Minute)
	now := time.Unix(1700000000, 0)
	if !cache.CheckAndAdd("edge1", "n1", now) {
		t.Fatal("first nonce must be accepted")
	}
	if cache.CheckAndAdd("edge1", "n1", now.Add(time.Second)) {
		t.Fatal("replayed nonce must be rejected")
	}
	if !cache.CheckAndAdd("edge2", "n1", now.Add(time.Second)) {
		t.Fatal("same nonce for another agent must be independent")
	}
	if !cache.CheckAndAdd("edge1", "n1", now.Add(2*time.Minute)) {
		t.Fatal("nonce must expire after the TTL")
	}
	if cache.CheckAndAdd("", "n2", now) || cache.CheckAndAdd("edge1", "", now) {
		t.Fatal("empty agent or nonce must be rejected")
	}
}

func TestNonceCachePolicyAndEviction(t *testing.T) {
	c := NewNonceCache(time.Minute)
	now := time.Unix(1700000000, 0)
	if !c.CheckAndAdd("edge1", "a", now.Add(0)) || !c.CheckAndAdd("edge1", "b", now.Add(time.Second)) ||
		!c.CheckAndAdd("edge1", "c", now.Add(2*time.Second)) {
		t.Fatal("initial nonces must be accepted")
	}
	c.SetPolicy(30*time.Second, 2)
	if !c.CheckAndAdd("edge1", "d", now.Add(3*time.Second)) {
		t.Fatal("new nonce must be accepted after eviction instead of rejecting")
	}
	if c.CheckAndAdd("edge1", "c", now.Add(4*time.Second)) {
		t.Fatal("recent nonce must still be rejected")
	}
	if c.CheckAndAdd("edge1", "d", now.Add(4*time.Second)) {
		t.Fatal("new nonce must be rejected on replay")
	}
	c.mu.Lock()
	n := len(c.entries["edge1"])
	c.mu.Unlock()
	if n > 2 {
		t.Fatalf("bucket size = %d, want <= 2", n)
	}
}
