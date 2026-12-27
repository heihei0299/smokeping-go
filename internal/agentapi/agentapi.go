// Package agentapi serves the authenticated agent HTTP endpoints: sync,
// enrollment, and session renewal. It owns agent authentication state,
// attestation and token caches, and rate limiting, and depends on the
// assembly root only through narrow configuration, storage, and callback
// ports.
package agentapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// Config is the read-only configuration view consumed by the agent HTTP
// layer. The assembly root builds one Config per configuration runtime and
// publishes it atomically, so a handler that holds a Config pointer sees
// immutable data and reloads invalidate caches keyed by that pointer.
type Config struct {
	Server    settings.ServerConfig
	Agents    map[string]settings.AgentRegistration
	AgentAuth settings.AgentAuthConfig
	Version   string
}

// Store is the agent credential storage surface used by the HTTP layer.
type Store interface {
	AgentCredential(ctx context.Context, agentID string) (storage.AgentCredential, bool, error)
	EnrollAgentCredential(ctx context.Context, in storage.AgentEnrollment) error
	UpdateAgentSession(ctx context.Context, agentID, sessionID string, expires time.Time) (bool, error)
}

// Deps are the runtime dependencies of the agent HTTP layer.
type Deps struct {
	Config func() *Config
	Store  Store
	Sync   func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error)
	// Signer signs session credentials and assignment responses. Nil disables
	// the enrollment/renewal endpoints and response signatures.
	Signer *agentauth.Key
	// RecordAudit receives one event per agent authentication decision.
	RecordAudit func(AgentAuditEvent)
	Logger      *slog.Logger
}

// Server implements the authenticated agent HTTP routes.
type Server struct {
	deps Deps
	mux  *http.ServeMux

	agentIPLimit *httplimit.KeyedLimiter
	agentIDLimit *httplimit.KeyedLimiter
	authFailures *httplimit.AuthFailureTracker
	syncSem      chan struct{}
	loopbackWarn atomic.Bool

	authMu     sync.Mutex
	authRT     *Config
	authTokens []agentTokenEntry
	nonceCache *agentauth.NonceCache

	attestMu       sync.Mutex
	attestRT       *Config
	attestVerifier agentauth.AttestationVerifier
	attestErr      error

	// Test seams for agent sync response encoding and timestamp stamping.
	// Nil uses the real helpers.
	encodeAgentSyncFn func(agentproto.SyncResponse) ([]byte, error)
	stampAgentSyncFn  func([]byte, time.Time) ([]byte, error)
}

// New builds the agent HTTP handler.
func New(deps Deps) *Server {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	s := &Server{
		deps:         deps,
		mux:          http.NewServeMux(),
		agentIPLimit: httplimit.NewKeyedLimiter(20, 60),
		agentIDLimit: httplimit.NewKeyedLimiter(20, 60),
		authFailures: httplimit.NewAuthFailureTracker(5, time.Second, 5*time.Minute),
		syncSem:      make(chan struct{}, 16),
	}
	s.mux.HandleFunc("POST "+agentroutes.SyncPath, s.handleAgentSync)
	s.mux.HandleFunc("POST "+agentroutes.EnrollPath, s.handleAgentEnroll)
	s.mux.HandleFunc("POST "+agentroutes.RenewPath, s.handleAgentRenew)
	return s
}

// ServeHTTP routes the three agent POST endpoints. Unknown paths return 404
// and unsupported methods return 405 from the mux.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) runtime() (*Config, error) {
	if s.deps.Config == nil {
		return nil, errors.New("agent configuration is unavailable")
	}
	rt := s.deps.Config()
	if rt == nil {
		return nil, errors.New("agent configuration is not loaded")
	}
	return rt, nil
}

// withRuntime mirrors the web layer's unavailable-configuration response.
func (s *Server) withRuntime(w http.ResponseWriter) (*Config, bool) {
	rt, err := s.runtime()
	if err != nil {
		httplimit.WriteAPIError(w, http.StatusServiceUnavailable, "configuration unavailable")
		return nil, false
	}
	return rt, true
}
