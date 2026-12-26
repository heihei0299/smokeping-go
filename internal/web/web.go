// Package web serves the read-only SmokePing UI, JSON API, health endpoints,
// Prometheus metrics, and the authenticated agent sync endpoint.
package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// Counters are process-lifetime totals exposed through status and metrics.
type Counters struct {
	RoundsInserted         uint64
	RoundsDuplicate        uint64
	RoundsRejected         uint64
	ProbeInfrastructure    uint64
	AgentSyncRequests      uint64
	AgentResultsRejected   uint64
	NotificationsDelivered uint64
	NotificationsFailed    uint64
}

// Stats is the point-in-time operational snapshot provided by the app.
type Stats struct {
	SchedulerDispatched     int64
	SchedulerCompleted      int64
	SchedulerInfrastructure int64
	SchedulerSkippedOverlap int64
	SchedulerHandlerErrors  int64
	StartedAt               time.Time
	Counters
}

// Deps are the runtime dependencies of the HTTP layer.
type Deps struct {
	Store     *storage.Store
	Config    func() *config.Runtime
	SyncAgent func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error)
	Stats     func() Stats
	Version   string
	Logger    *slog.Logger
}

// Server implements the HTTP routes.
type Server struct {
	deps        Deps
	mux         *http.ServeMux
	homeTmpl    *template.Template
	targetTmpl  *template.Template
	compareTmpl *template.Template
	assetHash   map[string]string
	staticData  map[string][]byte
	staticGzip  map[string][]byte

	readLimiter  *keyedLimiter
	agentIPLimit *keyedLimiter
	agentIDLimit *keyedLimiter
	authFailures *authFailureTracker
	syncSem      chan struct{}
	loopbackWarn atomic.Bool

	authMu     sync.Mutex
	authRT     *config.Runtime
	authTokens []agentTokenEntry

	viewsMu     sync.Mutex
	viewsFlight *viewsCall

	// Test seams for agent sync response encoding and timestamp stamping.
	// Nil uses the real helpers.
	encodeAgentSyncFn func(agentproto.SyncResponse) ([]byte, error)
	stampAgentSyncFn  func([]byte, time.Time) ([]byte, error)
}

//go:embed templates/*.html static/*
var assets embed.FS

// New builds the HTTP handler.
func New(deps Deps) *Server {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Version == "" {
		deps.Version = "dev"
	}
	staticFS, err := fs.Sub(assets, "static")
	if err != nil {
		panic(fmt.Sprintf("web: embedded static FS: %v", err))
	}
	hashes := make(map[string]string)
	staticData := make(map[string][]byte)
	staticGzip := make(map[string][]byte)
	entries, err := fs.ReadDir(staticFS, ".")
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			b, err := fs.ReadFile(staticFS, e.Name())
			if err != nil {
				continue
			}
			staticData[e.Name()] = b
			sum := sha256.Sum256(b)
			hashes[e.Name()] = hex.EncodeToString(sum[:4])
			if compressibleContentType(mime.TypeByExtension(path.Ext(e.Name()))) {
				if gz, gerr := gzipBytes(b); gerr == nil {
					staticGzip[e.Name()] = gz
				}
			}
		}
	}
	s := &Server{
		deps: deps, mux: http.NewServeMux(), assetHash: hashes,
		staticData: staticData, staticGzip: staticGzip,
		readLimiter:  newKeyedLimiter(30, 120),
		agentIPLimit: newKeyedLimiter(20, 60),
		agentIDLimit: newKeyedLimiter(20, 60),
		authFailures: newAuthFailureTracker(5, time.Second, 5*time.Minute),
		syncSem:      make(chan struct{}, 16),
	}
	funcs := template.FuncMap{"asset": s.assetURL}
	s.homeTmpl = parseTemplates(funcs, "templates/layout.html", "templates/index.html")
	s.targetTmpl = parseTemplates(funcs, "templates/layout.html", "templates/target.html")
	s.compareTmpl = parseTemplates(funcs, "templates/layout.html", "templates/compare.html")
	s.routes()
	return s
}

func parseTemplates(funcs template.FuncMap, names ...string) *template.Template {
	var b strings.Builder
	for _, name := range names {
		data, err := assets.ReadFile(name)
		if err != nil {
			panic(fmt.Sprintf("web: read template %s: %v", name, err))
		}
		b.Write(data)
		b.WriteString("\n")
	}
	t := template.New("layout").Funcs(funcs)
	if _, err := t.Parse(b.String()); err != nil {
		panic(fmt.Sprintf("web: parse templates %v: %v", names, err))
	}
	return t
}

func (s *Server) assetURL(name string) string {
	if h, ok := s.assetHash[name]; ok {
		return "/static/" + name + "?v=" + h
	}
	return "/static/" + name
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /target/{id}", s.handleTarget)
	s.mux.HandleFunc("GET /compare", s.handleCompare)
	s.mux.HandleFunc("GET /api/v1/targets", s.handleAPITargets)
	s.mux.HandleFunc("GET /api/v1/series", s.handleAPISeries)
	s.mux.HandleFunc("GET /api/v1/graph", s.handleAPIGraph)
	s.mux.HandleFunc("GET /api/v1/alerts", s.handleAPIAlerts)
	s.mux.HandleFunc("GET /api/v1/notifications", s.handleAPINotifications)
	s.mux.HandleFunc("GET /api/v1/status", s.handleAPIStatus)
	s.mux.HandleFunc("POST /api/v1/agent/sync", s.handleAgentSync)
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /readyz", s.handleReady)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
	s.mux.HandleFunc("GET /static/{name}", s.handleStatic)
}

// ServeHTTP applies security headers and routes the request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	if requestIsHTTPS(r) {
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	h.Set("Cache-Control", "no-store")
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		strings.HasPrefix(r.URL.Path, "/api/v1/") {
		if ok, wait := s.readLimiter.allow(clientIdentityFor(r).key); !ok {
			h.Set("Retry-After", retryAfterSeconds(wait))
			writeAPIError(w, http.StatusTooManyRequests, "too many requests")
			return
		}
	}
	if r.Method == http.MethodGet && acceptsGzip(r) &&
		!strings.HasPrefix(r.URL.Path, "/static/") &&
		!strings.HasPrefix(r.URL.Path, "/api/v1/agent/") {
		cw := newCompressWriter(w, r)
		s.mux.ServeHTTP(cw, r)
		cw.finish()
		return
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.assetHash[name]; !ok {
		http.NotFound(w, r)
		return
	}
	data, ok := s.staticData[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("v") != "" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if gz, ok := s.staticGzip[name]; ok && acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		data = gz
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

// ServeHTTPContext is a convenience for embedding the handler.
func (s *Server) ServeHTTPContext(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	s.ServeHTTP(w, r.WithContext(ctx))
}

func (s *Server) runtime() (*config.Runtime, error) {
	if s.deps.Config == nil {
		return nil, errors.New("configuration is unavailable")
	}
	rt := s.deps.Config()
	if rt == nil {
		return nil, errors.New("configuration is not loaded")
	}
	return rt, nil
}

const maxAgentTokenBytes = 4096

type agentTokenEntry struct {
	id   string
	hash [32]byte
}

// agentTokensFor caches the immutable hash list for one runtime snapshot.
// Reloads publish a new Runtime pointer, so the cache invalidates naturally.
func (s *Server) agentTokensFor(rt *config.Runtime) []agentTokenEntry {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	if s.authRT == rt {
		return s.authTokens
	}
	tokens := make([]agentTokenEntry, 0, len(rt.Agents))
	for id, reg := range rt.Agents {
		tokens = append(tokens, agentTokenEntry{id: id, hash: reg.TokenHash})
	}
	sort.Slice(tokens, func(i, j int) bool { return tokens[i].id < tokens[j].id })
	s.authRT = rt
	s.authTokens = tokens
	return tokens
}

func (s *Server) authenticateAgent(rt *config.Runtime, header string) (string, bool) {
	return authenticateTokens(s.agentTokensFor(rt), header)
}

// authenticateAgent compares the bearer token against all registered agents
// without short-circuiting on a match.
func authenticateAgent(rt *config.Runtime, header string) (string, bool) {
	tokens := make([]agentTokenEntry, 0, len(rt.Agents))
	for id, reg := range rt.Agents {
		tokens = append(tokens, agentTokenEntry{id: id, hash: reg.TokenHash})
	}
	return authenticateTokens(tokens, header)
}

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

func remoteIsLoopback(addr string) bool {
	ip, ok := parseRemoteAddr(addr)
	return ok && ip.IsLoopback()
}

// requestIsHTTPS trusts forwarded protocol information only from a local
// reverse proxy. A remote client cannot opt itself into HSTS with a header.
func requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if !remoteIsLoopback(r.RemoteAddr) {
		return false
	}
	values := r.Header.Values("X-Forwarded-Proto")
	if len(values) == 0 {
		return false
	}
	// Merge all header lines and use the rightmost entry, matching
	// X-Forwarded-For: the nearest trusted proxy appends the actual scheme
	// there, while client-supplied values are to its left.
	parts := strings.Split(strings.Join(values, ","), ",")
	return strings.EqualFold(strings.TrimSpace(parts[len(parts)-1]), "https")
}

func agentTransportAllowed(r *http.Request, rt *config.Runtime) bool {
	if r.TLS != nil || rt.Server.AllowInsecureAgents || remoteIsLoopback(r.RemoteAddr) {
		return true
	}
	return false
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any, limit int64) error {
	ct := r.Header.Get("Content-Type")
	if ct != "" {
		media, _, err := mime.ParseMediaType(ct)
		if err != nil || media != "application/json" {
			return errors.New("Content-Type must be application/json")
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("request body must contain exactly one JSON document")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(true)
	_ = enc.Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
