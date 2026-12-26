package agentauth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// AttestationError classifies enrollment proof failures without leaking which
// claim was wrong to unauthenticated callers.
type AttestationError struct{ Reason string }

func (e *AttestationError) Error() string { return "agentauth: attestation rejected: " + e.Reason }

var (
	// ErrAttestationUnavailable means no attestation verifier is configured.
	ErrAttestationUnavailable = errors.New("agentauth: attestation is not configured")
)

// AttestationConfig configures platform proof verification. It mirrors the
// config package without importing it.
type AttestationConfig struct {
	Mode      string
	Issuer    string
	Audience  string
	JWKSURL   string
	JWKSFile  string
	Namespace string
	// SubjectTemplate builds the expected JWT subject from the agent id. It
	// must contain "{agent_id}". Empty selects the Kubernetes ServiceAccount
	// form when Namespace is set.
	SubjectTemplate string
	// TPMAKPublicKeyFile is a PEM-encoded RSA or ECDSA public key for the TPM
	// attestation key.
	TPMAKPublicKeyFile string
	// TPMExpectedPCRDigests are hex-encoded PCR digest values that must match
	// the quote exactly, in order.
	TPMExpectedPCRDigests []string
	HTTPClient            *http.Client
	Now                   func() time.Time
	MaxTokenSize          int
}

// AttestationVerifier verifies a platform proof for an agent identity.
type AttestationVerifier interface {
	Verify(ctx context.Context, agentID string, publicKey ed25519.PublicKey, token string) error
}

// NewAttestationVerifier builds the verifier for the configured mode. It
// returns nil for mode "" or "none".
func NewAttestationVerifier(cfg AttestationConfig) (AttestationVerifier, error) {
	switch cfg.Mode {
	case "", "none":
		return nil, nil
	case "k8s", "cloud":
		if cfg.Mode == "k8s" && (cfg.Issuer == "" || cfg.Audience == "" || cfg.Namespace == "") {
			return nil, errors.New("agentauth: k8s attestation requires issuer, audience, namespace")
		}
		if cfg.Mode == "cloud" && (cfg.Issuer == "" || cfg.Audience == "") {
			return nil, errors.New("agentauth: cloud attestation requires issuer, audience")
		}
		if (cfg.JWKSURL == "") == (cfg.JWKSFile == "") {
			return nil, errors.New("agentauth: attestation requires one JWKS source")
		}
		template := cfg.SubjectTemplate
		if template == "" {
			if cfg.Mode == "k8s" {
				template = "system:serviceaccount:" + cfg.Namespace + ":{agent_id}"
			} else {
				return nil, errors.New("agentauth: cloud attestation requires a subject template")
			}
		}
		if !strings.Contains(template, "{agent_id}") {
			return nil, errors.New("agentauth: attestation subject template must contain {agent_id}")
		}
		if cfg.HTTPClient == nil {
			cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
		}
		if cfg.Now == nil {
			cfg.Now = time.Now
		}
		if cfg.MaxTokenSize <= 0 {
			cfg.MaxTokenSize = 16 << 10
		}
		return &oidcVerifier{cfg: cfg, keys: &jwksCache{}, subjectTemplate: template}, nil
	case "tpm":
		if cfg.TPMAKPublicKeyFile == "" {
			return nil, errors.New("agentauth: tpm attestation requires an AK public key file")
		}
		if len(cfg.TPMExpectedPCRDigests) == 0 {
			return nil, errors.New("agentauth: tpm attestation requires expected PCR digests")
		}
		expected := make([][]byte, 0, len(cfg.TPMExpectedPCRDigests))
		for _, hexDigest := range cfg.TPMExpectedPCRDigests {
			raw, err := hex.DecodeString(hexDigest)
			if err != nil || len(raw) != sha256.Size {
				return nil, errors.New("agentauth: tpm expected PCR digests must be 64 hex characters")
			}
			expected = append(expected, raw)
		}
		ak, err := loadTPMAKPublicKey(cfg.TPMAKPublicKeyFile)
		if err != nil {
			return nil, err
		}
		if cfg.Now == nil {
			cfg.Now = time.Now
		}
		return &tpmVerifier{ak: ak, expectedPCRs: expected}, nil
	default:
		return nil, fmt.Errorf("agentauth: unsupported attestation mode %q", cfg.Mode)
	}
}

type jwksCache struct {
	mu        sync.Mutex
	keys      map[string]crypto.PublicKey
	fetchedAt time.Time
}

type oidcVerifier struct {
	cfg             AttestationConfig
	keys            *jwksCache
	subjectTemplate string
}

type jwtHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

type k8sClaims struct {
	Iss string          `json:"iss"`
	Sub string          `json:"sub"`
	Aud json.RawMessage `json:"aud"`
	Exp int64           `json:"exp"`
	Nbf int64           `json:"nbf"`
	Iat int64           `json:"iat"`
}

func (v *oidcVerifier) Verify(ctx context.Context, agentID string, _ ed25519.PublicKey, token string) error {
	if token == "" {
		return &AttestationError{Reason: "missing token"}
	}
	if len(token) > v.cfg.MaxTokenSize {
		return &AttestationError{Reason: "token too large"}
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return &AttestationError{Reason: "malformed jwt"}
	}
	headerRaw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return &AttestationError{Reason: "malformed header"}
	}
	var hdr jwtHeader
	if err := json.Unmarshal(headerRaw, &hdr); err != nil {
		return &AttestationError{Reason: "malformed header"}
	}
	switch hdr.Alg {
	case "RS256", "ES256", "EdDSA":
	default:
		return &AttestationError{Reason: "unsupported alg"}
	}
	pub, err := v.key(ctx, hdr.Kid, hdr.Alg)
	if err != nil {
		return &AttestationError{Reason: "unknown key"}
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return &AttestationError{Reason: "malformed signature"}
	}
	signed := []byte(parts[0] + "." + parts[1])
	if !verifyJWT(hdr.Alg, pub, signed, sig) {
		return &AttestationError{Reason: "bad signature"}
	}
	payloadRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return &AttestationError{Reason: "malformed payload"}
	}
	var claims k8sClaims
	if err := json.Unmarshal(payloadRaw, &claims); err != nil {
		return &AttestationError{Reason: "malformed claims"}
	}
	now := v.cfg.Now().Unix()
	if claims.Iss != v.cfg.Issuer {
		return &AttestationError{Reason: "issuer mismatch"}
	}
	if !audienceContains(claims.Aud, v.cfg.Audience) {
		return &AttestationError{Reason: "audience mismatch"}
	}
	if claims.Exp <= now {
		return &AttestationError{Reason: "expired"}
	}
	if claims.Nbf > now+60 {
		return &AttestationError{Reason: "not yet valid"}
	}
	wantSub := strings.ReplaceAll(v.subjectTemplate, "{agent_id}", agentID)
	if claims.Sub != wantSub {
		return &AttestationError{Reason: "subject mismatch"}
	}
	return nil
}

func (v *oidcVerifier) key(ctx context.Context, kid, alg string) (crypto.PublicKey, error) {
	v.keys.mu.Lock()
	defer v.keys.mu.Unlock()
	if v.keys.keys == nil || time.Since(v.keys.fetchedAt) > time.Minute {
		keys, err := v.loadKeys(ctx)
		if err != nil {
			if v.keys.keys == nil {
				return nil, err
			}
		} else {
			v.keys.keys = keys
			v.keys.fetchedAt = time.Now()
		}
	}
	if kid != "" {
		if pub, ok := v.keys.keys[kid]; ok {
			return pub, nil
		}
		return nil, errors.New("unknown kid")
	}
	// No kid: accept only when exactly one key matches the algorithm family.
	var match crypto.PublicKey
	count := 0
	for _, pub := range v.keys.keys {
		if keyMatchesAlg(pub, alg) {
			match = pub
			count++
		}
	}
	if count != 1 {
		return nil, errors.New("ambiguous key")
	}
	return match, nil
}

func (v *oidcVerifier) loadKeys(ctx context.Context) (map[string]crypto.PublicKey, error) {
	var raw []byte
	if v.cfg.JWKSFile != "" {
		var err error
		raw, err = os.ReadFile(v.cfg.JWKSFile)
		if err != nil {
			return nil, err
		}
	} else {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, v.cfg.JWKSURL, nil)
		if err != nil {
			return nil, err
		}
		res, err := v.cfg.HTTPClient.Do(req)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("jwks: HTTP %d", res.StatusCode)
		}
		raw, err = io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if err != nil {
			return nil, err
		}
	}
	var doc struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	keys := make(map[string]crypto.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		pub, err := k.publicKey()
		if err == nil {
			keys[k.Kid] = pub
		}
	}
	if len(keys) == 0 {
		return nil, errors.New("jwks: no usable keys")
	}
	return keys, nil
}

type jwk struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Alg string `json:"alg"`
	Use string `json:"use"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
}

func (k jwk) publicKey() (crypto.PublicKey, error) {
	switch k.Kty {
	case "RSA":
		n, err := base64.RawURLEncoding.DecodeString(k.N)
		if err != nil {
			return nil, err
		}
		eRaw, err := base64.RawURLEncoding.DecodeString(k.E)
		if err != nil {
			return nil, err
		}
		if len(eRaw) == 0 || len(eRaw) > 4 {
			return nil, errors.New("invalid exponent")
		}
		e := 0
		for _, b := range eRaw {
			e = e<<8 | int(b)
		}
		if e < 3 {
			return nil, errors.New("invalid exponent")
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: e}, nil
	case "EC":
		if k.Crv != "P-256" {
			return nil, errors.New("unsupported curve")
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil {
			return nil, err
		}
		y, err := base64.RawURLEncoding.DecodeString(k.Y)
		if err != nil {
			return nil, err
		}
		return &ecdsa.PublicKey{Curve: elliptic.P256(), X: new(big.Int).SetBytes(x), Y: new(big.Int).SetBytes(y)}, nil
	case "OKP":
		if k.Crv != "Ed25519" {
			return nil, errors.New("unsupported curve")
		}
		x, err := base64.RawURLEncoding.DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return nil, errors.New("invalid ed25519 key")
		}
		return ed25519.PublicKey(x), nil
	default:
		return nil, errors.New("unsupported key type")
	}
}

func keyMatchesAlg(pub crypto.PublicKey, alg string) bool {
	switch alg {
	case "RS256":
		_, ok := pub.(*rsa.PublicKey)
		return ok
	case "ES256":
		_, ok := pub.(*ecdsa.PublicKey)
		return ok
	case "EdDSA":
		_, ok := pub.(ed25519.PublicKey)
		return ok
	}
	return false
}

func verifyJWT(alg string, pub crypto.PublicKey, signed, sig []byte) bool {
	switch alg {
	case "RS256":
		key, ok := pub.(*rsa.PublicKey)
		if !ok {
			return false
		}
		sum := sha256.Sum256(signed)
		return rsa.VerifyPKCS1v15(key, crypto.SHA256, sum[:], sig) == nil
	case "ES256":
		key, ok := pub.(*ecdsa.PublicKey)
		if !ok || len(sig) != 64 {
			return false
		}
		sum := sha256.Sum256(signed)
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(key, sum[:], r, s)
	case "EdDSA":
		key, ok := pub.(ed25519.PublicKey)
		if !ok {
			return false
		}
		return ed25519.Verify(key, signed, sig)
	}
	return false
}

func audienceContains(raw json.RawMessage, want string) bool {
	if len(raw) == 0 {
		return false
	}
	var single string
	if err := json.Unmarshal(raw, &single); err == nil {
		return single == want
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		for _, a := range list {
			if a == want {
				return true
			}
		}
	}
	return false
}
