package agentapi

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

const defaultAgentClockSkew = 5 * time.Minute

const maxAgentTokenBytes = 4096

// AgentAuditEvent is one authentication/enrollment outcome reported to the
// app for structured logging and metrics.
type AgentAuditEvent struct {
	Operation      string
	Outcome        string
	AgentID        string
	Host           string
	KeyFingerprint string
	RequestID      string
	Reason         string
}

type agentTokenEntry struct {
	id   string
	hash [32]byte
}

// agentProtocolVersion returns the request authentication protocol selected
// by the X-Agent-Protocol header. An empty header or "1" selects the legacy
// bearer-token protocol.
func agentProtocolVersion(r *http.Request) (string, bool) {
	v := strings.TrimSpace(r.Header.Get(agentauth.ProtocolHeader))
	switch v {
	case "", "1":
		return "1", true
	case agentauth.AuthProtocolVersion:
		return v, true
	default:
		return v, false
	}
}

func (s *Server) agentClockSkew(rt *Config) time.Duration {
	if rt.AgentAuth.ClockSkew > 0 {
		return rt.AgentAuth.ClockSkew
	}
	return defaultAgentClockSkew
}

// agentTokensFor caches the immutable hash list for one configuration
// snapshot. Reloads publish a new Config pointer, so the cache invalidates
// naturally.
func (s *Server) agentTokensFor(rt *Config) []agentTokenEntry {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authRT == rt {
		return s.authTokens
	}
	tokens := make([]agentTokenEntry, 0, len(rt.Agents))
	for id, reg := range rt.Agents {
		if agentRequiresSignedAuth(reg) {
			continue
		}
		tokens = append(tokens, agentTokenEntry{id: id, hash: reg.TokenHash})
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].id < tokens[j].id })
	s.authRT = rt
	s.authTokens = tokens
	return tokens
}

func (s *Server) authenticateAgent(rt *Config, header string) (string, bool) {
	return authenticateTokens(s.agentTokensFor(rt), header)
}

// authenticateTokens compares the bearer token against all registered agents
// without short-circuiting on a match.
func authenticateTokens(tokens []agentTokenEntry, header string) (string, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return "", false
	}
	token := strings.TrimPrefix(header, prefix)
	if token == "" || len(token) > maxAgentTokenBytes {
		return "", false
	}
	sum := sha256.Sum256([]byte(token))
	matched := ""
	found := 0
	for _, entry := range tokens {
		if subtle.ConstantTimeCompare(sum[:], entry.hash[:]) == 1 {
			matched = entry.id
			found = 1
		}
	}
	return matched, found == 1
}

func agentTransportAllowed(r *http.Request, rt *Config) bool {
	if r.TLS != nil || rt.Server.AllowInsecureAgents || httplimit.RemoteIsLoopback(r.RemoteAddr) {
		return true
	}
	return false
}

// nonceCacheFor returns the process-wide replay cache, updating its TTL and
// per-agent limit from the current configuration. The cache survives config
// reloads so a captured request cannot be replayed across a SIGHUP.
func (s *Server) nonceCacheFor(rt *Config) *agentauth.NonceCache {
	ttl := 2 * s.agentClockSkew(rt)
	maxPer := rt.AgentAuth.MaxNoncePerAgent
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.nonceCache == nil {
		s.nonceCache = agentauth.NewNonceCacheLimit(ttl, maxPer)
	} else {
		s.nonceCache.SetPolicy(ttl, maxPer)
	}
	return s.nonceCache
}

// agentSigner returns the server signing key for session credentials and
// assignment signatures. Nil disables both features.
func (s *Server) agentSigner() *agentauth.Key {
	k := s.deps.Signer
	if k == nil || len(k.Private) != ed25519.PrivateKeySize {
		return nil
	}
	return k
}

// agentIdentity is the server-side view of one authenticated agent. Credential
// is non-nil for agents bound through the enrollment flow.
type agentIdentity struct {
	ID         string
	PublicKey  ed25519.PublicKey
	Host       string
	Credential *storage.AgentCredential
}

// loadAgentIdentity resolves an agent's verification key and host from the
// configuration and the enrolled credential store. Agents absent from the
// configuration, revoked, or on a revoked host are rejected.
func (s *Server) loadAgentIdentity(ctx context.Context, rt *Config, agentID string) (agentIdentity, bool) {
	id := agentIdentity{ID: agentID}
	reg, configured := rt.Agents[agentID]
	if !configured {
		return id, false
	}
	var cred *storage.AgentCredential
	if s.deps.Store != nil {
		c, ok, err := s.deps.Store.AgentCredential(ctx, agentID)
		if err != nil {
			if s.deps.Logger != nil {
				s.deps.Logger.Error("agent credential lookup", "agent", agentID, "err", err)
			}
			return id, false
		}
		if ok {
			cred = &c
			id.Credential = cred
		}
	}
	if cred != nil && !cred.RevokedAt.IsZero() {
		return id, false
	}
	switch {
	case len(reg.PublicKey) == ed25519.PublicKeySize:
		id.PublicKey = reg.PublicKey
	case cred != nil && len(cred.PublicKey) == ed25519.PublicKeySize:
		id.PublicKey = ed25519.PublicKey(cred.PublicKey)
	default:
		return id, false
	}
	if reg.Host != "" {
		id.Host = reg.Host
	} else if cred != nil {
		id.Host = cred.Host
	}
	if id.Host != "" && rt.AgentAuth.RevokedHosts[id.Host] {
		return id, false
	}
	return id, true
}

// verifyAgentSession checks the short-lived credential when the agent is
// bound through the enrolled credential store. Agents authenticated only by a
// static public_key do not need a session.
func (s *Server) verifyAgentSession(r *http.Request, id agentIdentity, now time.Time) bool {
	if id.Credential == nil {
		return true
	}
	signer := s.agentSigner()
	if signer == nil {
		return false
	}
	token := strings.TrimSpace(r.Header.Get(agentauth.SessionHeader))
	if token == "" {
		return false
	}
	claims, err := agentauth.ParseSession(token, signer.Public(), now)
	if err != nil {
		return false
	}
	if claims.AgentID != id.ID {
		return false
	}
	if claims.KeyFingerprint != agentauth.Fingerprint(id.PublicKey) {
		return false
	}
	if claims.SessionID != id.Credential.SessionID {
		return false
	}
	if !id.Credential.SessionExpiresAt.IsZero() && now.After(id.Credential.SessionExpiresAt) {
		return false
	}
	return true
}

// requestRequiresClientCert reports whether the server enforces mTLS on the
// agent API.
func (s *Server) requestRequiresClientCert(rt *Config) bool {
	return strings.TrimSpace(rt.Server.TLSClientCA) != ""
}

// agentRequiresSignedAuth reports whether the agent may only authenticate with
// protocol v2 request signatures. A static public_key or enrollment binding
// disables the legacy bearer-token path for that agent.
func agentRequiresSignedAuth(reg settings.AgentRegistration) bool {
	return len(reg.PublicKey) == ed25519.PublicKeySize || reg.Enrollment
}

// clientCertMatchesAgent requires a verified client certificate whose CN or
// DNS SAN equals the agent ID, or whose URI SAN is exactly the agent ID or a
// SPIFFE ID ending in /agent/<agentID> with an exact path.
func clientCertMatchesAgent(r *http.Request, agentID string) bool {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 {
		return false
	}
	leaf := r.TLS.VerifiedChains[0][0]
	if leaf.Subject.CommonName == agentID {
		return true
	}
	for _, u := range leaf.URIs {
		if u.String() == agentID {
			return true
		}
		if u.Scheme == "spiffe" && u.Host != "" && u.Path == "/agent/"+agentID {
			return true
		}
	}
	for _, d := range leaf.DNSNames {
		if d == agentID {
			return true
		}
	}
	return false
}

// authenticateAgentV2 verifies a signed agent request for the given API path
// and returns the resolved identity. The returned reason is for server-side
// audit logs only and is never sent to the client.
func (s *Server) authenticateAgentV2(ctx context.Context, rt *Config, r *http.Request, body []byte, path string, now time.Time, requireSession bool) (agentIdentity, bool, string) {
	var id agentIdentity
	agentID := strings.TrimSpace(r.Header.Get(agentauth.IDHeader))
	if agentID == "" {
		return id, false, "missing agent id"
	}
	id, ok := s.loadAgentIdentity(ctx, rt, agentID)
	if !ok {
		return id, false, "unknown or revoked agent"
	}
	if s.requestRequiresClientCert(rt) && !clientCertMatchesAgent(r, agentID) {
		return id, false, "client certificate missing or mismatched"
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get(agentauth.TimestampHeader)), 10, 64)
	if err != nil {
		return id, false, "missing timestamp"
	}
	if d := now.Sub(time.Unix(ts, 0)); d > s.agentClockSkew(rt) || d < -s.agentClockSkew(rt) {
		return id, false, "timestamp outside window"
	}
	nonce := strings.TrimSpace(r.Header.Get(agentauth.NonceHeader))
	sig := strings.TrimSpace(r.Header.Get(agentauth.SignatureHeader))
	if nonce == "" || sig == "" {
		return id, false, "missing nonce or signature"
	}
	canonical := agentauth.Canonical(r.Method, path, agentID, ts, nonce, body)
	if !agentauth.Verify(id.PublicKey, canonical, sig) {
		return id, false, "bad signature"
	}
	if !s.nonceCacheFor(rt).CheckAndAdd(agentID, nonce, now) {
		return id, false, "replayed nonce"
	}
	if requireSession && !s.verifyAgentSession(r, id, now) {
		return id, false, "invalid or expired session"
	}
	return id, true, ""
}

// newAgentRequestID echoes a bounded client request id or generates one, and
// returns it for audit records.
func newAgentRequestID(w http.ResponseWriter, r *http.Request) string {
	rid := strings.TrimSpace(r.Header.Get("X-Request-Id"))
	if rid == "" || len(rid) > 64 {
		var b [8]byte
		_, _ = rand.Read(b[:])
		rid = hex.EncodeToString(b[:])
	}
	w.Header().Set("X-Request-Id", rid)
	return rid
}

func (s *Server) auditAgentAuth(operation, outcome string, id agentIdentity, agentID, requestID, reason string) {
	if s.deps.RecordAudit == nil {
		return
	}
	if id.ID != "" {
		agentID = id.ID
	}
	fp := ""
	if len(id.PublicKey) == ed25519.PublicKeySize {
		fp = agentauth.Fingerprint(id.PublicKey)
	}
	s.deps.RecordAudit(AgentAuditEvent{
		Operation: operation, Outcome: outcome, AgentID: agentID, Host: id.Host,
		KeyFingerprint: fp, RequestID: requestID, Reason: reason,
	})
}
