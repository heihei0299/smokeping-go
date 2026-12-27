package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
)

const (
	sessionFileName    = "agent.session"
	serverKeyFileName  = "server.key"
	maxAuthBody        = 64 << 10
	authRequestTimeout = 15 * time.Second
)

// storedSession is the on-disk short-lived credential handed out by enroll or
// renew.
type storedSession struct {
	Session    string    `json:"session"`
	ExpiresAt  time.Time `json:"expires_at"`
	TTLSeconds int64     `json:"ttl_seconds,omitempty"`
}

func (c *Client) sessionPath() string   { return filepath.Join(c.cfg.StateDir, sessionFileName) }
func (c *Client) serverKeyPath() string { return filepath.Join(c.cfg.StateDir, serverKeyFileName) }

// loadAuthState restores the pinned server key and the last session credential
// from the agent state directory.
func (c *Client) loadAuthState() {
	if len(c.cfg.ServerPublicKey) == ed25519.PublicKeySize {
		c.serverPub = c.cfg.ServerPublicKey
	} else if data, err := os.ReadFile(c.serverKeyPath()); err == nil {
		if pub, err := agentauth.ParsePublicKey(string(data)); err == nil {
			c.serverPub = pub
		}
	}
	data, err := os.ReadFile(c.sessionPath())
	if err != nil {
		return
	}
	var s storedSession
	if json.Unmarshal(data, &s) != nil {
		return
	}
	c.session = s.Session
	c.sessionExpiry = s.ExpiresAt
	c.sessionTTL = time.Duration(s.TTLSeconds) * time.Second
}

func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c *Client) saveSession() error {
	data, err := json.Marshal(storedSession{
		Session: c.session, ExpiresAt: c.sessionExpiry,
		TTLSeconds: int64(c.sessionTTL / time.Second),
	})
	if err != nil {
		return err
	}
	return writePrivateFile(c.sessionPath(), data)
}

func (c *Client) attestationToken() string {
	if c.cfg.AttestationFile == "" {
		return ""
	}
	data, err := os.ReadFile(c.cfg.AttestationFile)
	if err != nil || len(data) == 0 || len(data) > 16<<10 {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (c *Client) renewSkew() time.Duration {
	if c.sessionTTL > 0 {
		if d := c.sessionTTL / 3; d < 5*time.Minute {
			return d
		}
	}
	return 5 * time.Minute
}

func (c *Client) needsSession() bool {
	if c.key == nil {
		return false
	}
	if c.session == "" {
		return true
	}
	return time.Until(c.sessionExpiry) <= c.renewSkew()
}

// ensureSession renews an expiring session or enrolls for the first time. It
// never fails the sync path: a rejected credential will surface on the next
// request and trigger recovery there.
func (c *Client) ensureSession(ctx context.Context) {
	if !c.needsSession() {
		return
	}
	sctx, cancel := context.WithTimeout(ctx, authRequestTimeout)
	defer cancel()
	if c.session != "" {
		if err := c.renew(sctx); err == nil {
			return
		} else {
			c.logger.Warn("agent session renewal failed", "agent", c.cfg.ID, "err", err)
		}
	}
	if c.cfg.EnrollmentToken != "" {
		if err := c.enroll(sctx); err != nil {
			c.logger.Warn("agent enrollment failed", "agent", c.cfg.ID, "err", err)
		} else {
			c.logger.Info("agent enrolled", "agent", c.cfg.ID)
		}
	}
}

// recoverSession drops the current session and tries renewal first, then
// enrollment with the configured one-time token.
func (c *Client) recoverSession(ctx context.Context) bool {
	if c.key == nil {
		return false
	}
	c.session = ""
	sctx, cancel := context.WithTimeout(ctx, authRequestTimeout)
	defer cancel()
	if err := c.renew(sctx); err == nil {
		return true
	}
	if c.cfg.EnrollmentToken != "" {
		if err := c.enroll(sctx); err == nil {
			return true
		}
	}
	return false
}

// setRequestHeaders applies the bearer (legacy) or v2 signature headers,
// including the session credential and platform attestation when available.
func (c *Client) setRequestHeaders(req *http.Request, path string, body []byte) error {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "smokeping-go-agent/"+c.version)
	if c.key == nil {
		if c.cfg.Token != "" {
			req.Header.Set("Authorization", "Bearer "+c.cfg.Token)
		}
		return nil
	}
	ts := time.Now().Unix()
	nonce, err := agentauth.NewNonce()
	if err != nil {
		return err
	}
	canonical := agentauth.Canonical(req.Method, path, c.cfg.ID, ts, nonce, body)
	req.Header.Set(agentauth.ProtocolHeader, agentauth.AuthProtocolVersion)
	req.Header.Set(agentauth.IDHeader, c.cfg.ID)
	req.Header.Set(agentauth.TimestampHeader, strconv.FormatInt(ts, 10))
	req.Header.Set(agentauth.NonceHeader, nonce)
	req.Header.Set(agentauth.SignatureHeader, agentauth.Sign(c.key, canonical))
	if c.session != "" {
		req.Header.Set(agentauth.SessionHeader, c.session)
	}
	if att := c.attestationToken(); att != "" {
		req.Header.Set(agentauth.AttestationHeader, att)
	}
	return nil
}

func (c *Client) enroll(ctx context.Context) error {
	if c.key == nil {
		return errors.New("agent: no signing key for enrollment")
	}
	if c.cfg.EnrollmentToken == "" {
		return errors.New("agent: no enrollment token configured")
	}
	payload, err := json.Marshal(agentproto.EnrollRequest{
		Protocol:  agentproto.WireProtocolVersion,
		AgentID:   c.cfg.ID,
		PublicKey: agentauth.EncodePublicKey(c.key.Public()),
	})
	if err != nil {
		return fmt.Errorf("agent: encode enrollment: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.cfg.ServerURL, "/")+agentroutes.EnrollPath, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("agent: build enrollment request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "smokeping-go-agent/"+c.version)
	req.Header.Set("Authorization", "Bearer "+c.cfg.EnrollmentToken)
	if att := c.attestationToken(); att != "" {
		req.Header.Set(agentauth.AttestationHeader, att)
	}
	resp, err := c.doCredentialRequest(req)
	if err != nil {
		return fmt.Errorf("agent: enrollment: %w", err)
	}
	return c.applyCredential(resp)
}

func (c *Client) renew(ctx context.Context) error {
	body := []byte("{}")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		strings.TrimRight(c.cfg.ServerURL, "/")+agentroutes.RenewPath, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("agent: build renewal request: %w", err)
	}
	if err := c.setRequestHeaders(req, agentroutes.RenewPath, body); err != nil {
		return err
	}
	resp, err := c.doCredentialRequest(req)
	if err != nil {
		return fmt.Errorf("agent: renewal: %w", err)
	}
	return c.applyCredential(resp)
}

func (c *Client) doCredentialRequest(req *http.Request) (agentproto.CredentialResponse, error) {
	var out agentproto.CredentialResponse
	res, err := c.http.Do(req)
	if err != nil {
		return out, err
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxAuthBody+1))
	if err != nil {
		return out, err
	}
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return out, fmt.Errorf("HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(raw)))
	}
	if len(raw) > maxAuthBody {
		return out, errors.New("response is too large")
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, err
	}
	return out, nil
}

// applyCredential stores a newly issued session and pins the server's signing
// key (from configuration, a previously saved file, or first enrollment).
func (c *Client) applyCredential(resp agentproto.CredentialResponse) error {
	if resp.AgentID != "" && resp.AgentID != c.cfg.ID {
		return errors.New("agent: credential response is for another agent")
	}
	if resp.Session == "" {
		return errors.New("agent: credential response has no session")
	}
	if resp.ServerPublicKey != "" {
		pub, err := agentauth.ParsePublicKey(resp.ServerPublicKey)
		if err != nil {
			return fmt.Errorf("agent: invalid server public key: %w", err)
		}
		if len(c.serverPub) == ed25519.PublicKeySize && string(pub) != string(c.serverPub) {
			return errors.New("agent: server public key does not match the pinned key")
		}
		if len(c.serverPub) != ed25519.PublicKeySize {
			c.serverPub = pub
			if err := writePrivateFile(c.serverKeyPath(), []byte(agentauth.EncodePublicKey(pub)+"\n")); err != nil {
				return fmt.Errorf("agent: persist server key: %w", err)
			}
		}
	}
	c.session = resp.Session
	c.sessionExpiry = resp.ExpiresAt
	c.sessionTTL = time.Duration(resp.SessionTTLSeconds) * time.Second
	if err := c.saveSession(); err != nil {
		return fmt.Errorf("agent: persist session: %w", err)
	}
	return nil
}
