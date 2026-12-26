package agentauth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SessionTokenVersion is the only session credential format currently issued.
const SessionTokenVersion = 1

// MaxSessionTokenBytes bounds credential headers before any decoding work.
const MaxSessionTokenBytes = 4096

var (
	// ErrSessionInvalid covers malformed, wrongly signed, or mismatched tokens.
	ErrSessionInvalid = errors.New("agentauth: invalid session token")
	// ErrSessionExpired reports a structurally valid token past its expiry.
	ErrSessionExpired = errors.New("agentauth: session token expired")
)

// SessionClaims are the signed contents of a short-lived agent session
// credential issued by the central server.
type SessionClaims struct {
	Version        int    `json:"v"`
	AgentID        string `json:"agent_id"`
	Host           string `json:"host,omitempty"`
	KeyFingerprint string `json:"key_fp"`
	SessionID      string `json:"sid"`
	IssuedAt       int64  `json:"iat"`
	ExpiresAt      int64  `json:"exp"`
}

// NewSessionID returns a random session identifier.
func NewSessionID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("agentauth: generate session id: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// IssueSession signs claims with the server key.
func IssueSession(key *Key, claims SessionClaims) (string, error) {
	if key == nil || len(key.Private) != ed25519.PrivateKeySize {
		return "", errors.New("agentauth: missing session signing key")
	}
	if claims.Version == 0 {
		claims.Version = SessionTokenVersion
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("agentauth: encode session: %w", err)
	}
	sig := ed25519.Sign(key.Private, payload)
	return base64.RawURLEncoding.EncodeToString(payload) + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// ParseSession verifies a session token issued by IssueSession. It checks the
// signature before interpreting claimsection, then rejects wrong versions and
// expired credentials.
func ParseSession(token string, pub ed25519.PublicKey, now time.Time) (SessionClaims, error) {
	var claims SessionClaims
	if token == "" || len(token) > MaxSessionTokenBytes || len(pub) != ed25519.PublicKeySize {
		return claims, ErrSessionInvalid
	}
	payloadPart, sigPart, ok := strings.Cut(token, ".")
	if !ok || payloadPart == "" || sigPart == "" {
		return claims, ErrSessionInvalid
	}
	payload, err := base64.RawURLEncoding.DecodeString(payloadPart)
	if err != nil {
		return claims, ErrSessionInvalid
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigPart)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return claims, ErrSessionInvalid
	}
	if !ed25519.Verify(pub, payload, sig) {
		return claims, ErrSessionInvalid
	}
	dec := json.NewDecoder(strings.NewReader(string(payload)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&claims); err != nil {
		return SessionClaims{}, ErrSessionInvalid
	}
	if claims.Version != SessionTokenVersion || claims.AgentID == "" || claims.SessionID == "" || claims.KeyFingerprint == "" {
		return SessionClaims{}, ErrSessionInvalid
	}
	if claims.ExpiresAt <= now.Unix() {
		return claims, ErrSessionExpired
	}
	return claims, nil
}

// SessionExpired reports whether now is past exp minus skew, i.e. the agent
// should renew before sending the next request.
func (c SessionClaims) NeedsRenewal(now time.Time, skew time.Duration) bool {
	return now.Add(skew).Unix() >= c.ExpiresAt
}
