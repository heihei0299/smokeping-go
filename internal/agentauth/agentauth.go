// Package agentauth implements per-agent Ed25519 request signing, replay
// protection, and key storage for the agent sync protocol.
package agentauth

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// AuthProtocolVersion selects request-signature authentication. It travels
	// in ProtocolHeader and is independent of the JSON body wire protocol
	// version (agentproto.WireProtocolVersion).
	AuthProtocolVersion = "2"
	// ProtocolVersion is the historical name of AuthProtocolVersion, kept as
	// an alias so existing callers keep compiling. New code should use
	// AuthProtocolVersion.
	ProtocolVersion   = AuthProtocolVersion
	ProtocolHeader    = "X-Agent-Protocol"
	IDHeader          = "X-Agent-Id"
	TimestampHeader   = "X-Agent-Timestamp"
	NonceHeader       = "X-Agent-Nonce"
	SignatureHeader   = "X-Agent-Signature"
	SessionHeader     = "X-Agent-Session"
	AttestationHeader = "X-Agent-Attestation"
	// TimeHintHeader carries the server clock on authentication failures so
	// agents with skewed clocks can be diagnosed.
	TimeHintHeader = "X-Agent-Time"

	canonicalPrefix = "smokeping-agent-v2"

	// SyncPath is the API route bound into signatures. It is independent of
	// any deployment prefix in the configured server URL.
	SyncPath = "/api/v1/agent/sync"
	// EnrollPath and RenewPath are bound into signatures for credential
	// issuance and renewal requests.
	EnrollPath = "/api/v1/agent/enroll"
	RenewPath  = "/api/v1/agent/renew"

	NonceBytes = 16
)

// Key is one agent's Ed25519 signing key.
type Key struct {
	Private ed25519.PrivateKey
}

// Public returns the verification half of the key.
func (k *Key) Public() ed25519.PublicKey {
	if k == nil || len(k.Private) != ed25519.PrivateKeySize {
		return nil
	}
	pub, _ := k.Private.Public().(ed25519.PublicKey)
	return pub
}

// GenerateKey creates a new agent signing key.
func GenerateKey() (*Key, error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("agentauth: generate key: %w", err)
	}
	return &Key{Private: priv}, nil
}

// SaveKey writes the private key seed in base64 to path with mode 0600 and
// creates the parent directory with mode 0700. It refuses to overwrite an
// existing file so a key is never silently replaced.
func SaveKey(path string, k *Key) error {
	if k == nil || len(k.Private) != ed25519.PrivateKeySize {
		return errors.New("agentauth: invalid key")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("agentauth: create key directory: %w", err)
	}
	data := base64.StdEncoding.EncodeToString(k.Private.Seed()) + "\n"
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("agentauth: save key: %w", err)
	}
	if _, werr := f.WriteString(data); werr != nil {
		f.Close()
		_ = os.Remove(path)
		return fmt.Errorf("agentauth: save key: %w", werr)
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(path)
		return fmt.Errorf("agentauth: save key: %w", cerr)
	}
	return nil
}

// LoadKey reads a key written by SaveKey. A key file that is readable or
// writable by group or others is rejected rather than silently hardened.
func LoadKey(path string) (*Key, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("agentauth: stat key: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("agentauth: key file %s is not a regular file", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return nil, fmt.Errorf("agentauth: key file %s has permissions %04o; require 0600", path, perm)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("agentauth: read key: %w", err)
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(data)))
	if err != nil {
		return nil, fmt.Errorf("agentauth: decode key: %w", err)
	}
	switch len(raw) {
	case ed25519.SeedSize:
		return &Key{Private: ed25519.NewKeyFromSeed(raw)}, nil
	case ed25519.PrivateKeySize:
		return &Key{Private: ed25519.PrivateKey(raw)}, nil
	default:
		return nil, fmt.Errorf("agentauth: key file has %d bytes; want %d or %d", len(raw), ed25519.SeedSize, ed25519.PrivateKeySize)
	}
}

// LoadOrCreateKey loads the key at path, generating and saving a new one when
// the file does not exist. The boolean reports whether a key was created.
func LoadOrCreateKey(path string) (*Key, bool, error) {
	k, err := LoadKey(path)
	if err == nil {
		return k, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	k, err = GenerateKey()
	if err != nil {
		return nil, false, err
	}
	if err := SaveKey(path, k); err != nil {
		return nil, false, err
	}
	return k, true, nil
}

// EncodePublicKey renders a public key for configuration files.
func EncodePublicKey(pub ed25519.PublicKey) string {
	return base64.StdEncoding.EncodeToString(pub)
}

// ParsePublicKey decodes a base64 Ed25519 public key.
func ParsePublicKey(s string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, errors.New("public_key must be base64")
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("public_key must decode to %d bytes", ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// Fingerprint returns a stable hex identifier for logs and audit records.
func Fingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// Canonical builds the bytes covered by an agent signature. The endpoint path
// is the path the server routes on (for example /api/v1/agent/sync), not the
// configured base URL prefix.
func Canonical(method, path, agentID string, ts int64, nonce string, body []byte) []byte {
	sum := sha256.Sum256(body)
	return []byte(strings.Join([]string{
		canonicalPrefix,
		method,
		path,
		agentID,
		strconv.FormatInt(ts, 10),
		nonce,
		hex.EncodeToString(sum[:]),
	}, "\n"))
}

// Sign returns the base64 signature over canonical.
func Sign(k *Key, canonical []byte) string {
	return base64.StdEncoding.EncodeToString(ed25519.Sign(k.Private, canonical))
}

// Verify reports whether sig is a valid signature by pub over canonical.
func Verify(pub ed25519.PublicKey, canonical []byte, sig string) bool {
	if len(pub) != ed25519.PublicKeySize {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(sig)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(pub, canonical, raw)
}

// NewNonce returns a fresh base64url request nonce.
func NewNonce() (string, error) {
	var buf [NonceBytes]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("agentauth: generate nonce: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf[:]), nil
}

// NonceCache remembers recently seen nonces so a captured request cannot be
// replayed inside the timestamp acceptance window.
type NonceCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	maxPer  int
	entries map[string]map[string]time.Time
}

// NewNonceCache returns a cache that keeps each nonce for ttl.
func NewNonceCache(ttl time.Duration) *NonceCache {
	return NewNonceCacheLimit(ttl, 1024)
}

// NewNonceCacheLimit returns a cache that keeps each nonce for ttl and at most
// maxPer nonces per agent.
func NewNonceCacheLimit(ttl time.Duration, maxPer int) *NonceCache {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if maxPer <= 0 {
		maxPer = 1024
	}
	return &NonceCache{
		ttl:     ttl,
		maxPer:  maxPer,
		entries: make(map[string]map[string]time.Time),
	}
}

// SetPolicy updates the retention TTL and per-agent limit without discarding
// existing entries. Entries older than the new TTL are pruned on the next
// CheckAndAdd call.
func (c *NonceCache) SetPolicy(ttl time.Duration, maxPer int) {
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	if maxPer <= 0 {
		maxPer = 1024
	}
	c.mu.Lock()
	c.ttl, c.maxPer = ttl, maxPer
	c.mu.Unlock()
}

// CheckAndAdd records nonce for agentID and returns false when it was already
// present inside the TTL window. Callers must authenticate the signature before
// calling this so unauthenticated traffic cannot grow the cache.
func (c *NonceCache) CheckAndAdd(agentID, nonce string, now time.Time) bool {
	if agentID == "" || nonce == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	agentEntries := c.entries[agentID]
	if agentEntries == nil {
		agentEntries = make(map[string]time.Time)
		c.entries[agentID] = agentEntries
	}
	cutoff := now.Add(-c.ttl)
	for seen, expiry := range agentEntries {
		if expiry.Before(cutoff) {
			delete(agentEntries, seen)
		}
	}
	if _, dup := agentEntries[nonce]; dup {
		return false
	}
	// Evict the oldest entry instead of rejecting a new nonce: a full bucket
	// must not turn a busy agent into an authentication outage.
	for len(agentEntries) >= c.maxPer {
		oldestKey := ""
		var oldest time.Time
		for seen, expiry := range agentEntries {
			if oldestKey == "" || expiry.Before(oldest) {
				oldestKey, oldest = seen, expiry
			}
		}
		delete(agentEntries, oldestKey)
	}
	agentEntries[nonce] = now
	return true
}
