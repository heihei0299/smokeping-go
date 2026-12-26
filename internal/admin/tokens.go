package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// JoinTokenOptions holds the inputs of the `agent join-token` command.
type JoinTokenOptions struct {
	ConfigPath string
	AgentID    string
	TTL        time.Duration
}

// JoinTokenResult is the one-time enrollment token printed by the CLI.
type JoinTokenResult struct {
	AgentID   string
	Token     string
	ExpiresAt time.Time
}

// MintJoinToken mints a one-time enrollment token for an agent whose server
// registration has enrollment enabled.
func MintJoinToken(opts JoinTokenOptions) (JoinTokenResult, error) {
	rt, err := config.LoadFile(opts.ConfigPath, config.ModeServer)
	if err != nil {
		return JoinTokenResult{}, err
	}
	reg, ok := rt.Agents[opts.AgentID]
	if !ok || !reg.Enrollment {
		return JoinTokenResult{}, fmt.Errorf("agent %q is not enrollment-enabled (set agents.%s.enrollment: true)", opts.AgentID, opts.AgentID)
	}
	lifetime := opts.TTL
	if lifetime == 0 {
		lifetime = rt.AgentAuth.EnrollmentTTL
	}
	if lifetime < time.Minute || lifetime > 24*time.Hour {
		return JoinTokenResult{}, errors.New("join token ttl must be between 1m and 24h")
	}
	store, err := openServerStore(rt)
	if err != nil {
		return JoinTokenResult{}, err
	}
	defer store.Close()
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return JoinTokenResult{}, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	hash := sha256.Sum256([]byte(token))
	expires := time.Now().Add(lifetime).UTC()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := store.CreateAgentJoinToken(ctx, hash, opts.AgentID, expires); err != nil {
		return JoinTokenResult{}, err
	}
	return JoinTokenResult{AgentID: opts.AgentID, Token: token, ExpiresAt: expires}, nil
}

// RevokeResult reports whether an agent had an active credential to revoke.
type RevokeResult struct {
	AgentID string
	Revoked bool
}

// RevokeAgent revokes the active credential for one enrolled agent.
func RevokeAgent(cfgPath, agentID string) (RevokeResult, error) {
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		return RevokeResult{}, err
	}
	store, err := openServerStore(rt)
	if err != nil {
		return RevokeResult{}, err
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	revoked, err := store.RevokeAgent(ctx, agentID, time.Now())
	if err != nil {
		return RevokeResult{}, err
	}
	return RevokeResult{AgentID: agentID, Revoked: revoked}, nil
}

// RevokeHostResult is the revoked credential count printed by the CLI.
type RevokeHostResult struct {
	Host  string
	Count int64
}

// RevokeHost revokes every active credential enrolled for a host.
func RevokeHost(cfgPath, host string) (RevokeHostResult, error) {
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		return RevokeHostResult{}, err
	}
	store, err := openServerStore(rt)
	if err != nil {
		return RevokeHostResult{}, err
	}
	defer store.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	n, err := store.RevokeAgentHost(ctx, host, time.Now())
	if err != nil {
		return RevokeHostResult{}, err
	}
	return RevokeHostResult{Host: host, Count: n}, nil
}

func openServerStore(rt *config.Runtime) (*storage.Store, error) {
	return storage.Open(filepath.Join(rt.Server.DataDir, "smokeping.db"), storage.Retention{
		Raw: rt.Storage.Raw, Rollup5m: rt.Storage.Rollup5m, Rollup1h: rt.Storage.Rollup1h,
	})
}
