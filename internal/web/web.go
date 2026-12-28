// Package web serves the read-only SmokePing UI, JSON API, health endpoints,
// Prometheus metrics, and the authenticated agent sync endpoint.
//
// The package is the HTTP entry point: it owns the route table, security
// middleware, templates and page handlers. Static assets live in
// internal/web/assets, SSR view models in internal/web/views, the /api/v1
// handlers in internal/web/api and the shared read-only types in
// internal/web/contract.
package web

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"

	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/web/api"
	"github.com/heihei0299/smokeping-go/internal/web/assets"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

// Deps are the runtime dependencies of the HTTP layer.
type Deps struct {
	Store        contract.QueryStore
	Config       func() *contract.Snapshot
	AgentHandler http.Handler
	Stats        func() contract.Stats
	Version      string
	Logger       *slog.Logger
}

// Server implements the HTTP routes.
type Server struct {
	deps        Deps
	mux         *http.ServeMux
	homeTmpl    *template.Template
	targetTmpl  *template.Template
	compareTmpl *template.Template
	assets      *assets.Assets
	api         *api.API
	readLimiter *httplimit.KeyedLimiter
}

//go:embed templates/*.html static/* all:static/dist
var embeddedFS embed.FS

// New builds the HTTP handler.
func New(deps Deps) *Server {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Version == "" {
		deps.Version = "dev"
	}
	staticFS, err := fs.Sub(embeddedFS, "static")
	if err != nil {
		panic(fmt.Sprintf("web: embedded static FS: %v", err))
	}
	static, err := assets.New(staticFS)
	if err != nil {
		panic(fmt.Sprintf("web: %v", err))
	}
	s := &Server{
		deps: deps, mux: http.NewServeMux(), assets: static,
		readLimiter: httplimit.NewKeyedLimiter(30, 120),
	}
	if origin := s.assets.DevOrigin(); origin != "" {
		deps.Logger.Warn("web: Vite dev server enabled", "origin", origin)
	}
	funcs := template.FuncMap{"asset": s.assets.AssetURL, "viteEntry": s.assets.ViteEntry}
	s.homeTmpl = parseTemplates(funcs, "templates/layout.html", "templates/index.html")
	s.targetTmpl = parseTemplates(funcs, "templates/layout.html", "templates/target.html")
	s.compareTmpl = parseTemplates(funcs, "templates/layout.html", "templates/compare.html")
	s.api = api.New(api.Deps{
		Store: deps.Store, Config: deps.Config, Stats: deps.Stats,
		Version: deps.Version, Logger: deps.Logger,
	})
	s.routes()
	return s
}

func parseTemplates(funcs template.FuncMap, names ...string) *template.Template {
	var b strings.Builder
	for _, name := range names {
		data, err := embeddedFS.ReadFile(name)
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

func (s *Server) routes() {
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /target/{id}", s.handleTarget)
	s.mux.HandleFunc("GET /compare", s.handleCompare)
	s.mux.HandleFunc("GET /api/v1/targets", s.api.Targets)
	s.mux.HandleFunc("GET /api/v1/targets/{id}", s.api.TargetDetail)
	s.mux.HandleFunc("GET /api/v1/series", s.api.Series)
	s.mux.HandleFunc("GET /api/v1/graph", s.api.Graph)
	s.mux.HandleFunc("GET /api/v1/alerts", s.api.Alerts)
	s.mux.HandleFunc("GET /api/v1/notifications", s.api.Notifications)
	s.mux.HandleFunc("GET /api/v1/status", s.api.Status)
	if s.deps.AgentHandler != nil {
		s.mux.Handle("POST "+agentroutes.SyncPath, s.deps.AgentHandler)
		s.mux.Handle("POST "+agentroutes.EnrollPath, s.deps.AgentHandler)
		s.mux.Handle("POST "+agentroutes.RenewPath, s.deps.AgentHandler)
	}
	s.mux.HandleFunc("GET /healthz", s.handleHealth)
	s.mux.HandleFunc("GET /readyz", s.handleReady)
	s.mux.HandleFunc("GET /metrics", s.handleMetrics)
	s.mux.HandleFunc("GET /static/{path...}", s.assets.ServeStatic)
}

// ServeHTTP applies security headers and routes the request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", s.contentSecurityPolicy())
	if httplimit.RequestIsHTTPS(r) {
		h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
	h.Set("Cache-Control", "no-store")
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		strings.HasPrefix(r.URL.Path, "/api/v1/") {
		if ok, wait := s.readLimiter.Allow(httplimit.ClientIdentityFor(r).Key); !ok {
			h.Set("Retry-After", httplimit.RetryAfterSeconds(wait))
			writeAPIError(w, http.StatusTooManyRequests, "too many requests")
			return
		}
	}
	if r.Method == http.MethodGet &&
		!strings.HasPrefix(r.URL.Path, "/static/") &&
		!strings.HasPrefix(r.URL.Path, agentroutes.Prefix) {
		if enc := assets.ParseEncodings(r); enc.AcceptsGzip() {
			cw := assets.NewCompressWriterWithEncodings(w, enc)
			s.mux.ServeHTTP(cw, r)
			cw.Finish()
			return
		}
	}
	s.mux.ServeHTTP(w, r)
}

// contentSecurityPolicy keeps production pages on same-origin scripts. The
// Vite dev server origin is added only when SMOKEPING_WEB_DEV_SERVER is set
// for local development.
func (s *Server) contentSecurityPolicy() string {
	devOrigin := s.assets.DevOrigin()
	script := "'self'"
	style := "'self' 'unsafe-inline'"
	connect := "'self'"
	img := "'self' data:"
	if devOrigin != "" {
		wsOrigin := "ws://" + strings.TrimPrefix(devOrigin, "http://")
		if strings.HasPrefix(devOrigin, "https://") {
			wsOrigin = "wss://" + strings.TrimPrefix(devOrigin, "https://")
		}
		script += " " + devOrigin
		style += " " + devOrigin
		connect += " " + devOrigin + " " + wsOrigin
		img += " " + devOrigin
	}
	return fmt.Sprintf(
		"default-src 'self'; script-src %s; style-src %s; img-src %s; connect-src %s; frame-ancestors 'none'; base-uri 'none'; form-action 'self'",
		script, style, img, connect)
}

// ServeHTTPContext is a convenience for embedding the handler.
func (s *Server) ServeHTTPContext(ctx context.Context, w http.ResponseWriter, r *http.Request) {
	s.ServeHTTP(w, r.WithContext(ctx))
}

func (s *Server) runtime() (*contract.Snapshot, error) {
	if s.deps.Config == nil {
		return nil, errors.New("configuration is unavailable")
	}
	rt := s.deps.Config()
	if rt == nil {
		return nil, errors.New("configuration is not loaded")
	}
	return rt, nil
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	httplimit.WriteAPIError(w, status, msg)
}
