package storage

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openAgentTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "test.db"), Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestEnrollAgentCredentialIsSingleUse(t *testing.T) {
	s := openAgentTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	var tokenHash [32]byte
	tokenHash[0] = 1
	if err := s.CreateAgentJoinToken(ctx, tokenHash, "edge1", now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	enroll := AgentEnrollment{
		TokenHash: tokenHash, AgentID: "edge1", PublicKey: []byte("pubkey-bytes"),
		Host: "host1", SessionID: "sid1", SessionExpiresAt: now.Add(time.Hour), Now: now,
	}
	if err := s.EnrollAgentCredential(ctx, enroll); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	cred, ok, err := s.AgentCredential(ctx, "edge1")
	if err != nil || !ok {
		t.Fatalf("credential lookup = (%v, %v)", ok, err)
	}
	if string(cred.PublicKey) != "pubkey-bytes" || cred.Host != "host1" || cred.SessionID != "sid1" {
		t.Fatalf("credential = %+v", cred)
	}
	enroll.SessionID = "sid2"
	if err := s.EnrollAgentCredential(ctx, enroll); !errors.Is(err, ErrJoinTokenRejected) {
		t.Fatalf("reused join token error = %v, want ErrJoinTokenRejected", err)
	}
}

func TestEnrollRejectsExpiredToken(t *testing.T) {
	s := openAgentTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	var tokenHash [32]byte
	tokenHash[0] = 2
	if err := s.CreateAgentJoinToken(ctx, tokenHash, "edge1", now.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	err := s.EnrollAgentCredential(ctx, AgentEnrollment{
		TokenHash: tokenHash, AgentID: "edge1", PublicKey: []byte("pub"),
		SessionID: "sid", SessionExpiresAt: now.Add(time.Hour), Now: now,
	})
	if !errors.Is(err, ErrJoinTokenRejected) {
		t.Fatalf("expired token error = %v, want ErrJoinTokenRejected", err)
	}
}

func TestAgentSessionUpdateAndRevocation(t *testing.T) {
	s := openAgentTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	var tokenHash [32]byte
	tokenHash[0] = 3
	if err := s.CreateAgentJoinToken(ctx, tokenHash, "edge1", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollAgentCredential(ctx, AgentEnrollment{
		TokenHash: tokenHash, AgentID: "edge1", PublicKey: []byte("pub"),
		Host: "host1", SessionID: "sid1", SessionExpiresAt: now.Add(time.Hour), Now: now,
	}); err != nil {
		t.Fatal(err)
	}
	ok, err := s.UpdateAgentSession(ctx, "edge1", "sid2", now.Add(2*time.Hour))
	if err != nil || !ok {
		t.Fatalf("update session = (%v, %v)", ok, err)
	}
	cred, _, _ := s.AgentCredential(ctx, "edge1")
	if cred.SessionID != "sid2" {
		t.Fatalf("session id = %q, want sid2", cred.SessionID)
	}
	n, err := s.RevokeAgentHost(ctx, "host1", now.Add(3*time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("revoke host = (%d, %v)", n, err)
	}
	if ok, _ := s.UpdateAgentSession(ctx, "edge1", "sid3", now.Add(4*time.Hour)); ok {
		t.Fatal("revoked credential must not accept a renewed session")
	}
	cred, _, _ = s.AgentCredential(ctx, "edge1")
	if cred.RevokedAt.IsZero() {
		t.Fatal("credential must be marked revoked")
	}
	// Re-enrollment after revocation is refused even with a fresh token.
	tokenHash[0] = 4
	if err := s.CreateAgentJoinToken(ctx, tokenHash, "edge1", now.Add(5*time.Hour)); err != nil {
		t.Fatal(err)
	}
	err = s.EnrollAgentCredential(ctx, AgentEnrollment{
		TokenHash: tokenHash, AgentID: "edge1", PublicKey: []byte("pub2"),
		SessionID: "sid4", SessionExpiresAt: now.Add(6 * time.Hour), Now: now.Add(4 * time.Hour),
	})
	if !errors.Is(err, ErrAgentRevoked) {
		t.Fatalf("re-enroll after revoke error = %v, want ErrAgentRevoked", err)
	}
}

func TestRevokeAgent(t *testing.T) {
	s := openAgentTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	var tokenHash [32]byte
	tokenHash[0] = 5
	_ = s.CreateAgentJoinToken(ctx, tokenHash, "edge1", now.Add(time.Hour))
	_ = s.EnrollAgentCredential(ctx, AgentEnrollment{
		TokenHash: tokenHash, AgentID: "edge1", PublicKey: []byte("pub"),
		Host: "host1", SessionID: "sid", SessionExpiresAt: now.Add(time.Hour), Now: now,
	})
	ok, err := s.RevokeAgent(ctx, "edge1", now.Add(time.Minute))
	if err != nil || !ok {
		t.Fatalf("revoke agent = (%v, %v)", ok, err)
	}
	ok, err = s.RevokeAgent(ctx, "edge1", now.Add(2*time.Minute))
	if err != nil || ok {
		t.Fatalf("second revoke = (%v, %v), want (false, nil)", ok, err)
	}
}

func TestEnrollRejectsActiveCredential(t *testing.T) {
	s := openAgentTestStore(t)
	ctx := context.Background()
	now := time.Unix(1700000000, 0)
	var first, second [32]byte
	first[0], second[0] = 9, 10
	if err := s.CreateAgentJoinToken(ctx, first, "edge1", now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateAgentJoinToken(ctx, second, "edge1", now.Add(10*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := s.EnrollAgentCredential(ctx, AgentEnrollment{
		TokenHash: first, AgentID: "edge1", PublicKey: []byte("pubkey-one"),
		Host: "host1", SessionID: "sid1", SessionExpiresAt: now.Add(time.Hour), Now: now,
	}); err != nil {
		t.Fatalf("enroll: %v", err)
	}
	err := s.EnrollAgentCredential(ctx, AgentEnrollment{
		TokenHash: second, AgentID: "edge1", PublicKey: []byte("pubkey-two"),
		Host: "host2", SessionID: "sid2", SessionExpiresAt: now.Add(time.Hour), Now: now,
	})
	if !errors.Is(err, ErrAgentAlreadyEnrolled) {
		t.Fatalf("re-enroll error = %v, want ErrAgentAlreadyEnrolled", err)
	}
	cred, ok, err := s.AgentCredential(ctx, "edge1")
	if err != nil || !ok {
		t.Fatalf("credential lookup = (%v, %v)", ok, err)
	}
	if string(cred.PublicKey) != "pubkey-one" || cred.Host != "host1" || cred.SessionID != "sid1" {
		t.Fatalf("active credential was replaced: %+v", cred)
	}
}
