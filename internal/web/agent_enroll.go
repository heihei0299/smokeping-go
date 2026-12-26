package web

import (
	"bytes"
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
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

const maxEnrollBodyBytes = 64 << 10

var agentIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// attestationFor returns a verifier for the current configuration, rebuilding
// it when a reload changed the attestation settings. Nil means attestation is
// disabled.
func (s *Server) attestationFor(rt *config.Runtime) (agentauth.AttestationVerifier, error) {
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
	if !agentTransportAllowed(r, rt) {
		writeAPIError(w, http.StatusForbidden, "agent API requires HTTPS or an explicit server.allow_insecure_agents setting")
		return
	}
	identity := clientIdentityFor(r)
	ipKey := "ip:" + identity.key
	if allowed, wait := s.agentIPLimit.allow(ipKey); !allowed {
		w.Header().Set("Retry-After", retryAfterSeconds(wait))
		writeAPIError(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	perIPBackoff := !identity.sharedLoopback
	if perIPBackoff {
		if allowed, wait := s.authFailures.allow(ipKey); !allowed {
			w.Header().Set("Retry-After", retryAfterSeconds(wait))
			writeAPIError(w, http.StatusTooManyRequests, "too many authentication failures")
			return
		}
	}
	enrollAgentID := ""
	reject := func(status int, msg, reason string) {
		if perIPBackoff {
			if delay := s.authFailures.fail(ipKey); delay > 0 {
				w.Header().Set("Retry-After", retryAfterSeconds(delay))
			}
		}
		s.auditAgentAuth("enroll", "unauthorized", agentIdentity{ID: enrollAgentID}, enrollAgentID, requestID, reason)
		writeAPIError(w, status, msg)
	}
	signer := s.agentSigner()
	if s.deps.Store == nil || signer == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "agent enrollment is not available")
		return
	}
	body, err := readEnrollBody(w, r)
	if err != nil {
		if errors.Is(err, errSyncBodyTooLarge) {
			writeAPIError(w, http.StatusRequestEntityTooLarge, "request body is too large")
			return
		}
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return
	}
	var req agentproto.EnrollRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return
	}
	if err := ensureSingleJSONDocument(dec); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return
	}
	if !agentIDPattern.MatchString(req.AgentID) {
		writeAPIError(w, http.StatusBadRequest, "invalid agent id")
		return
	}
	enrollAgentID = req.AgentID
	reg, configured := rt.Agents[req.AgentID]
	if !configured || !reg.Enrollment {
		reject(http.StatusUnauthorized, "agent enrollment is not allowed", "agent is not enrollment-enabled")
		return
	}
	if s.requestRequiresClientCert(rt) && !clientCertMatchesAgent(r, req.AgentID) {
		reject(http.StatusUnauthorized, "invalid agent enrollment", "client certificate missing or mismatched")
		return
	}
	pub, err := agentauth.ParsePublicKey(req.PublicKey)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid public key")
		return
	}
	host := reg.Host
	if host == "" {
		host = req.Host
	}
	if host != "" && !agentIDPattern.MatchString(host) {
		writeAPIError(w, http.StatusBadRequest, "invalid host")
		return
	}
	if host != "" && rt.AgentAuth.RevokedHosts[host] {
		reject(http.StatusUnauthorized, "invalid agent enrollment", "host is revoked")
		return
	}
	token := bearerToken(r.Header.Get("Authorization"))
	if token == "" || len(token) > 4096 {
		reject(http.StatusUnauthorized, "invalid join token", "missing join token")
		return
	}
	verifier, err := s.attestationFor(rt)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "agent attestation is unavailable")
		return
	}
	if verifier != nil {
		att := strings.TrimSpace(r.Header.Get(agentauth.AttestationHeader))
		if att == "" {
			att = req.Attestation
		}
		if verifier.Verify(r.Context(), req.AgentID, pub, att) != nil {
			reject(http.StatusUnauthorized, "invalid agent enrollment", "attestation rejected")
			return
		}
	}
	now := time.Now()
	sessionID, err := agentauth.NewSessionID()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	expires := now.Add(rt.AgentAuth.SessionTTL)
	tokenHash := sha256.Sum256([]byte(token))
	err = s.deps.Store.EnrollAgentCredential(r.Context(), storage.AgentEnrollment{
		TokenHash: tokenHash, AgentID: req.AgentID, PublicKey: pub, Host: host,
		SessionID: sessionID, SessionExpiresAt: expires, Now: now,
	})
	if err != nil {
		if errors.Is(err, storage.ErrJoinTokenRejected) || errors.Is(err, storage.ErrAgentRevoked) {
			reject(http.StatusUnauthorized, "invalid join token", "join token rejected")
			return
		}
		if errors.Is(err, storage.ErrAgentAlreadyEnrolled) {
			reject(http.StatusConflict, "agent is already enrolled", "agent already enrolled")
			return
		}
		writeAPIError(w, http.StatusInternalServerError, "failed to enroll agent")
		return
	}
	claims := agentauth.SessionClaims{
		Version: agentauth.SessionTokenVersion, AgentID: req.AgentID, Host: host,
		KeyFingerprint: agentauth.Fingerprint(pub), SessionID: sessionID,
		IssuedAt: now.Unix(), ExpiresAt: expires.Unix(),
	}
	session, err := agentauth.IssueSession(signer, claims)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	if perIPBackoff {
		s.authFailures.success(ipKey)
	}
	id := agentIdentity{ID: req.AgentID, PublicKey: pub, Host: host}
	s.auditAgentAuth("enroll", "ok", id, req.AgentID, requestID, "")
	writeJSON(w, http.StatusOK, agentproto.CredentialResponse{
		Protocol: agentproto.ProtocolVersion, AgentID: req.AgentID, Session: session,
		ExpiresAt: expires.UTC(), SessionTTLSeconds: int64(rt.AgentAuth.SessionTTL / time.Second),
		ServerPublicKey: agentauth.EncodePublicKey(signer.Public()),
	})
}

// handleAgentRenew issues a fresh session credential to an agent that still
// holds a valid registered signing key.
func (s *Server) handleAgentRenew(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	requestID := newAgentRequestID(w, r)
	if !agentTransportAllowed(r, rt) {
		writeAPIError(w, http.StatusForbidden, "agent API requires HTTPS or an explicit server.allow_insecure_agents setting")
		return
	}
	identity := clientIdentityFor(r)
	ipKey := "ip:" + identity.key
	if allowed, wait := s.agentIPLimit.allow(ipKey); !allowed {
		w.Header().Set("Retry-After", retryAfterSeconds(wait))
		writeAPIError(w, http.StatusTooManyRequests, "too many requests")
		return
	}
	perIPBackoff := !identity.sharedLoopback
	if perIPBackoff {
		if allowed, wait := s.authFailures.allow(ipKey); !allowed {
			w.Header().Set("Retry-After", retryAfterSeconds(wait))
			writeAPIError(w, http.StatusTooManyRequests, "too many authentication failures")
			return
		}
	}
	reject := func(reason string) {
		if perIPBackoff {
			if delay := s.authFailures.fail(ipKey); delay > 0 {
				w.Header().Set("Retry-After", retryAfterSeconds(delay))
			}
		}
		s.auditAgentAuth("renew", "unauthorized", agentIdentity{ID: r.Header.Get(agentauth.IDHeader)}, r.Header.Get(agentauth.IDHeader), requestID, reason)
		w.Header().Set("WWW-Authenticate", `Bearer realm="smokeping-agent"`)
		w.Header().Set(agentauth.TimeHintHeader, strconv.FormatInt(time.Now().Unix(), 10))
		writeAPIError(w, http.StatusUnauthorized, "invalid agent signature")
	}
	signer := s.agentSigner()
	if s.deps.Store == nil || signer == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "agent renewal is not available")
		return
	}
	body, readErr := readSyncRequestBody(w, r)
	if readErr != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid JSON request")
		return
	}
	now := time.Now()
	id, ok, reason := s.authenticateAgentV2(r.Context(), rt, r, body, agentauth.RenewPath, now, false)
	if !ok {
		reject(reason)
		return
	}
	if id.Credential == nil {
		reject("agent is not enrolled")
		return
	}
	verifier, err := s.attestationFor(rt)
	if err != nil {
		writeAPIError(w, http.StatusServiceUnavailable, "agent attestation is unavailable")
		return
	}
	if verifier != nil {
		if verifier.Verify(r.Context(), id.ID, id.PublicKey, strings.TrimSpace(r.Header.Get(agentauth.AttestationHeader))) != nil {
			s.auditAgentAuth("renew", "unauthorized", id, id.ID, requestID, "attestation rejected")
			writeAPIError(w, http.StatusUnauthorized, "invalid agent attestation")
			return
		}
	}
	sessionID, err := agentauth.NewSessionID()
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	expires := now.Add(rt.AgentAuth.SessionTTL)
	updated, err := s.deps.Store.UpdateAgentSession(r.Context(), id.ID, sessionID, expires)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to renew session")
		return
	}
	if !updated {
		reject("agent credential is not active")
		return
	}
	claims := agentauth.SessionClaims{
		Version: agentauth.SessionTokenVersion, AgentID: id.ID, Host: id.Host,
		KeyFingerprint: agentauth.Fingerprint(id.PublicKey), SessionID: sessionID,
		IssuedAt: now.Unix(), ExpiresAt: expires.Unix(),
	}
	session, err := agentauth.IssueSession(signer, claims)
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "failed to create session")
		return
	}
	if perIPBackoff {
		s.authFailures.success(ipKey)
	}
	s.auditAgentAuth("renew", "ok", id, id.ID, requestID, "")
	writeJSON(w, http.StatusOK, agentproto.CredentialResponse{
		Protocol: agentproto.ProtocolVersion, AgentID: id.ID, Session: session,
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
