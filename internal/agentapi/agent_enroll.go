package agentapi

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

const maxEnrollBodyBytes = 64 << 10

var agentIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// attestationFor returns a verifier for the current configuration, rebuilding
// it when a reload changed the attestation settings. Nil means attestation is
// disabled.
func (s *Server) attestationFor(rt *Config) (agentauth.AttestationVerifier, error) {
	cfg := rt.AgentAuth.Attestation
	s.attestMu.Lock()
	defer s.attestMu.Unlock()
	if s.attestRT == rt {
		return s.attestVerifier, s.attestErr
	}
	ac := agentauth.AttestationConfig{Mode: cfg.Mode}
	switch cfg.Mode {
	case "k8s":
		ac.Issuer, ac.Audience = cfg.K8sIssuer, cfg.K8sAudience
		ac.JWKSURL, ac.JWKSFile, ac.Namespace = cfg.K8sJWKSURL, cfg.K8sJWKSFile, cfg.K8sNamespace
	case "cloud":
		ac.Issuer, ac.Audience = cfg.CloudIssuer, cfg.CloudAudience
		ac.JWKSURL, ac.JWKSFile = cfg.CloudJWKSURL, cfg.CloudJWKSFile
		ac.SubjectTemplate = cfg.CloudSubject
	case "tpm":
		ac.TPMAKPublicKeyFile = cfg.TPMAKPublicKeyFile
		ac.TPMExpectedPCRDigests = cfg.TPMExpectedPCRDigests
	}
	v, err := agentauth.NewAttestationVerifier(ac)
	s.attestRT, s.attestVerifier, s.attestErr = rt, v, err
	return v, err
}

// handleAgentEnroll binds an agent's public key to its server-side identity
// using a one-time join token and issues the first short-lived session.
func (s *Server) handleAgentEnroll(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	requestID := newAgentRequestID(w, r)
	gate, ok := s.admitAgentRequest(w, r, rt, false)
	if !ok {
		return
	}
	signer := s.agentSigner()
	if s.deps.Store == nil || signer == nil {
		httplimit.WriteAPIError(w, http.StatusServiceUnavailable, "agent enrollment is not available")
		return
	}
	req, ok := decodeEnrollRequest(w, r)
	if !ok {
		return
	}
	if !agentIDPattern.MatchString(req.AgentID) {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid agent id")
		return
	}
	enrollAgentID := req.AgentID
	reg, configured := rt.Agents[req.AgentID]
	if !configured || !reg.Enrollment {
		s.rejectAgentEnroll(w, gate, requestID, enrollAgentID, http.StatusUnauthorized, "agent enrollment is not allowed", "agent is not enrollment-enabled")
		return
	}
	if s.requestRequiresClientCert(rt) && !clientCertMatchesAgent(r, req.AgentID) {
		s.rejectAgentEnroll(w, gate, requestID, enrollAgentID, http.StatusUnauthorized, "invalid agent enrollment", "client certificate missing or mismatched")
		return
	}
	pub, err := agentauth.ParsePublicKey(req.PublicKey)
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid public key")
		return
	}
	host := reg.Host
	if host == "" {
		host = req.Host
	}
	if host != "" && !agentIDPattern.MatchString(host) {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid host")
		return
	}
	if host != "" && rt.AgentAuth.RevokedHosts[host] {
		s.rejectAgentEnroll(w, gate, requestID, enrollAgentID, http.StatusUnauthorized, "invalid agent enrollment", "host is revoked")
		return
	}
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" || len(token) > 4096 {
		s.rejectAgentEnroll(w, gate, requestID, enrollAgentID, http.StatusUnauthorized, "invalid join token", "missing join token")
		return
	}
	if !s.verifyEnrollAttestation(w, r, rt, gate, requestID, req.AgentID, pub, req.Attestation) {
		return
	}
	now := time.Now()
	sessionID, expires, ok := s.enrollAgentCredential(w, r, rt, gate, requestID, req.AgentID, token, host, pub, now)
	if !ok {
		return
	}
	session, err := issueAgentSession(signer, req.AgentID, host, pub, sessionID, now, expires)
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	s.succeedAgentAuth(gate)
	id := agentIdentity{ID: req.AgentID, PublicKey: pub, Host: host}
	s.auditAgentAuth("enroll", "ok", id, req.AgentID, requestID, "")
	s.writeCredentialResponse(w, rt, signer, req.AgentID, session, expires)
}

// handleAgentRenew issues a fresh session credential to an agent that still
// holds a valid registered signing key.
func (s *Server) handleAgentRenew(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	requestID := newAgentRequestID(w, r)
	gate, ok := s.admitAgentRequest(w, r, rt, false)
	if !ok {
		return
	}
	signer := s.agentSigner()
	if s.deps.Store == nil || signer == nil {
		httplimit.WriteAPIError(w, http.StatusServiceUnavailable, "agent renewal is not available")
		return
	}
	body, readErr := readSyncRequestBody(w, r)
	if readErr != nil {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return
	}
	now := time.Now()
	id, ok, reason := s.authenticateAgentV2(r.Context(), rt, r, body, agentroutes.RenewPath, now, false)
	if !ok {
		s.rejectAgentRenew(w, r, gate, requestID, reason)
		return
	}
	if id.Credential == nil {
		s.rejectAgentRenew(w, r, gate, requestID, "agent is not enrolled")
		return
	}
	if !s.verifyRenewAttestation(w, r, rt, requestID, id) {
		return
	}
	sessionID, expires, ok := s.rotateAgentSession(w, r, rt, gate, requestID, id, now)
	if !ok {
		return
	}
	session, err := issueAgentSession(signer, id.ID, id.Host, id.PublicKey, sessionID, now, expires)
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	s.succeedAgentAuth(gate)
	s.auditAgentAuth("renew", "ok", id, id.ID, requestID, "")
	s.writeCredentialResponse(w, rt, signer, id.ID, session, expires)
}

// rejectAgentEnroll records one failed enrollment, applies the per-IP
// authentication backoff, and writes the rejection response.
func (s *Server) rejectAgentEnroll(w http.ResponseWriter, gate agentIngress, requestID, agentID string, status int, msg, reason string) {
	s.backoffAgentAuthFailure(w, gate)
	s.auditAgentAuth("enroll", "unauthorized", agentIdentity{ID: agentID}, agentID, requestID, reason)
	httplimit.WriteAPIError(w, status, msg)
}

// rejectAgentRenew records one failed renewal, applies the per-IP
// authentication backoff, and writes the 401 response.
func (s *Server) rejectAgentRenew(w http.ResponseWriter, r *http.Request, gate agentIngress, requestID, reason string) {
	s.backoffAgentAuthFailure(w, gate)
	agentID := r.Header.Get(agentauth.IDHeader)
	s.auditAgentAuth("renew", "unauthorized", agentIdentity{ID: agentID}, agentID, requestID, reason)
	w.Header().Set("WWW-Authenticate", `Bearer realm="smokeping-agent"`)
	w.Header().Set(agentauth.TimeHintHeader, strconv.FormatInt(time.Now().Unix(), 10))
	httplimit.WriteAPIError(w, http.StatusUnauthorized, "invalid agent signature")
}

// decodeEnrollRequest bounds and decodes an enrollment request body.
func decodeEnrollRequest(w http.ResponseWriter, r *http.Request) (agentproto.EnrollRequest, bool) {
	body, err := readEnrollBody(w, r)
	if err != nil {
		if errors.Is(err, errSyncBodyTooLarge) {
			httplimit.WriteAPIError(w, http.StatusRequestEntityTooLarge, "request body is too large")
			return agentproto.EnrollRequest{}, false
		}
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return agentproto.EnrollRequest{}, false
	}
	var req agentproto.EnrollRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return req, false
	}
	if err := ensureSingleJSONDocument(dec); err != nil {
		httplimit.WriteAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return req, false
	}
	return req, true
}

// verifyEnrollAttestation verifies the enrollment attestation when the
// configuration enables an attestation verifier.
func (s *Server) verifyEnrollAttestation(w http.ResponseWriter, r *http.Request, rt *Config, gate agentIngress, requestID, agentID string, pub ed25519.PublicKey, attestation string) bool {
	verifier, err := s.attestationFor(rt)
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusServiceUnavailable, "agent attestation is unavailable")
		return false
	}
	if verifier == nil {
		return true
	}
	att := strings.TrimSpace(r.Header.Get(agentauth.AttestationHeader))
	if att == "" {
		att = attestation
	}
	if verifier.Verify(r.Context(), agentID, pub, att) != nil {
		s.rejectAgentEnroll(w, gate, requestID, agentID, http.StatusUnauthorized, "invalid agent enrollment", "attestation rejected")
		return false
	}
	return true
}

// enrollAgentCredential stores the agent's key binding and returns the
// session id and expiry recorded with it.
func (s *Server) enrollAgentCredential(w http.ResponseWriter, r *http.Request, rt *Config, gate agentIngress, requestID, agentID, token, host string, pub ed25519.PublicKey, now time.Time) (string, time.Time, bool) {
	sessionID, err := agentauth.NewSessionID()
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to create session")
		return "", time.Time{}, false
	}
	expires := now.Add(rt.AgentAuth.SessionTTL)
	tokenHash := sha256.Sum256([]byte(token))
	err = s.deps.Store.EnrollAgentCredential(r.Context(), storage.AgentEnrollment{
		TokenHash: tokenHash, AgentID: agentID, PublicKey: pub, Host: host,
		SessionID: sessionID, SessionExpiresAt: expires, Now: now,
	})
	if err != nil {
		if errors.Is(err, storage.ErrJoinTokenRejected) || errors.Is(err, storage.ErrAgentRevoked) {
			s.rejectAgentEnroll(w, gate, requestID, agentID, http.StatusUnauthorized, "invalid join token", "join token rejected")
			return "", time.Time{}, false
		}
		if errors.Is(err, storage.ErrAgentAlreadyEnrolled) {
			s.rejectAgentEnroll(w, gate, requestID, agentID, http.StatusConflict, "agent is already enrolled", "agent already enrolled")
			return "", time.Time{}, false
		}
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to enroll agent")
		return "", time.Time{}, false
	}
	return sessionID, expires, true
}

// verifyRenewAttestation verifies the renewal attestation when the
// configuration enables an attestation verifier.
func (s *Server) verifyRenewAttestation(w http.ResponseWriter, r *http.Request, rt *Config, requestID string, id agentIdentity) bool {
	verifier, err := s.attestationFor(rt)
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusServiceUnavailable, "agent attestation is unavailable")
		return false
	}
	if verifier != nil {
		if verifier.Verify(r.Context(), id.ID, id.PublicKey, strings.TrimSpace(r.Header.Get(agentauth.AttestationHeader))) != nil {
			s.auditAgentAuth("renew", "unauthorized", id, id.ID, requestID, "attestation rejected")
			httplimit.WriteAPIError(w, http.StatusUnauthorized, "invalid agent attestation")
			return false
		}
	}
	return true
}

// rotateAgentSession allocates a new session id and records its expiry for an
// active enrolled credential.
func (s *Server) rotateAgentSession(w http.ResponseWriter, r *http.Request, rt *Config, gate agentIngress, requestID string, id agentIdentity, now time.Time) (string, time.Time, bool) {
	sessionID, err := agentauth.NewSessionID()
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to create session")
		return "", time.Time{}, false
	}
	expires := now.Add(rt.AgentAuth.SessionTTL)
	updated, err := s.deps.Store.UpdateAgentSession(r.Context(), id.ID, sessionID, expires)
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusInternalServerError, "failed to renew session")
		return "", time.Time{}, false
	}
	if !updated {
		s.rejectAgentRenew(w, r, gate, requestID, "agent credential is not active")
		return "", time.Time{}, false
	}
	return sessionID, expires, true
}

// issueAgentSession signs the session claims for one agent identity.
func issueAgentSession(signer *agentauth.Key, agentID, host string, pub ed25519.PublicKey, sessionID string, now, expires time.Time) (string, error) {
	claims := agentauth.SessionClaims{
		Version: agentauth.SessionTokenVersion, AgentID: agentID, Host: host,
		KeyFingerprint: agentauth.Fingerprint(pub), SessionID: sessionID,
		IssuedAt: now.Unix(), ExpiresAt: expires.Unix(),
	}
	return agentauth.IssueSession(signer, claims)
}

// writeCredentialResponse writes the successful enrollment/renewal response.
func (s *Server) writeCredentialResponse(w http.ResponseWriter, rt *Config, signer *agentauth.Key, agentID, session string, expires time.Time) {
	httplimit.WriteJSON(w, http.StatusOK, agentproto.CredentialResponse{
		Protocol: agentproto.WireProtocolVersion, AgentID: agentID, Session: session,
		ExpiresAt: expires.UTC(), SessionTTLSeconds: int64(rt.AgentAuth.SessionTTL / time.Second),
		ServerPublicKey: agentauth.EncodePublicKey(signer.Public()),
	})
}

func readEnrollBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(media, "application/json") {
		return nil, errUnsupportedContentType
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEnrollBodyBytes))
	if err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			return nil, errSyncBodyTooLarge
		}
		return nil, errInvalidJSONRequest
	}
	return body, nil
}

func bearerToken(header string) string {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(header, prefix))
}
