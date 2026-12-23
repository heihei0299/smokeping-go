// Package web serves the read-only SmokePing UI, JSON API, health endpoints,
// Prometheus metrics, and the authenticated agent sync endpoint.
package web

import (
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
	"net"
	"net/http"
	"strings"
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
	deps       Deps
	mux        *http.ServeMux
	homeTmpl   *template.Template
	targetTmpl *template.Template
	assetHash  map[string]string
	staticFS   fs.FS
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
			sum := sha256.Sum256(b)
			hashes[e.Name()] = hex.EncodeToString(sum[:4])
		}
	}
	s := &Server{deps: deps, mux: http.NewServeMux(), assetHash: hashes, staticFS: staticFS}
	funcs := template.FuncMap{"asset": s.assetURL}
	s.homeTmpl = parseTemplates(funcs, "templates/layout.html", "templates/index.html")
	s.targetTmpl = parseTemplates(funcs, "templates/layout.html", "templates/target.html")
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
	s.mux.HandleFunc("GET /api/v1/targets", s.handleAPITargets)
	s.mux.HandleFunc("GET /api/v1/series", s.handleAPISeries)
	s.mux.HandleFunc("GET /api/v1/alerts", s.handleAPIAlerts)
	s.mux.HandleFunc("GET /api/v1/notifications", s.handleAPINotifications)
	s.mux.HandleFunc("GET /api/v1/status", s.handleAPIStatus)
	s.mux.HandleFunc("POST /api/v1/agent/sync", s.handleAgentSync)
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /readyz", s.handleReady)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
	static := http.StripPrefix("/static/", http.FileServer(http.FS(s.staticFS)))
	s.mux.Handle("GET /static/", static)
}

// ServeHTTP applies security headers and routes the request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	if strings.HasPrefix(r.URL.Path, "/static/") {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		h.Set("Cache-Control", "no-store")
	}
	s.mux.ServeHTTP(w, r)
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

// authenticateAgent compares the bearer token against all registered agents
// without short-circuiting on a match.
func authenticateAgent(rt *config.Runtime, header string) (string, bool) {
	const prefix = "Bearer "
	if !strings.HasPrefix(header, prefix) {
		return "", false
	}
	token := strings.TrimPrefix(header, prefix)
	if token == "" || len(token) > 4096 {
		return "", false
	}
	sum := sha256.Sum256([]byte(token))
	matched := ""
	found := 0
	for id, reg := range rt.Agents {
		if subtle.ConstantTimeCompare(sum[:], reg.TokenHash[:]) == 1 {
			matched = id
			found = 1
		}
	}
	return matched, found == 1
}

func remoteIsLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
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
