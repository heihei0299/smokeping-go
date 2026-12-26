package web

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

func TestDevServerModePageAndCSP(t *testing.T) {
	t.Setenv("SMOKEPING_WEB_DEV_SERVER", "http://localhost:5173")
	dev := newTestServer(testRuntime())
	rec := doRequest(dev, http.MethodGet, "/", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("dev home status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`src="http://localhost:5173/static/dist/@vite/client"`,
		`src="http://localhost:5173/static/dist/src/entries/overview.tsx"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("dev home page missing %q", want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"script-src 'self' http://localhost:5173",
		"connect-src 'self' http://localhost:5173 ws://localhost:5173",
	} {
		if !strings.Contains(csp, want) {
			t.Fatalf("dev CSP = %q, missing %q", csp, want)
		}
	}

	t.Setenv("SMOKEPING_WEB_DEV_SERVER", "")
	prod := newTestServer(testRuntime())
	prodRec := doRequest(prod, http.MethodGet, "/", nil, "", "", false)
	prodCSP := prodRec.Header().Get("Content-Security-Policy")
	if !strings.HasPrefix(prodCSP, "default-src 'self'; script-src 'self';") || strings.Contains(prodCSP, "localhost:5173") {
		t.Fatalf("production CSP = %q", prodCSP)
	}
}

func TestStaticRoutingRejectsTraversalAndDirtyPath(t *testing.T) {
	s := newTestServer(testRuntime())
	for _, path := range []string{
		"/static/dist/.vite/manifest.json",
		"/static/dist/other.txt",
		"/static/dist/assets/..%2f..%2f.vite/manifest.json",
	} {
		if rec := doRequest(s, http.MethodGet, path, nil, "", "", false); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
		}
	}
	// Clean-path requests containing ".." are redirected by ServeMux to the
	// cleaned path; following it must still hit the 404 above.
	if rec := doRequest(s, http.MethodGet, "/static/dist/assets/../.vite/manifest.json", nil, "", "", false); rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("dirty traversal path status = %d, want 307", rec.Code)
	}
}

func TestHealthReadyAndMetrics(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "core-endpoints.db"), storage.Retention{
		Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rt := testRuntime()
	s := New(Deps{
		Store:   store,
		Config:  func() *contract.Snapshot { return rt },
		Stats:   func() contract.Stats { return contract.Stats{RoundsInserted: 7} },
		Version: "test",
		Logger:  testLogger(),
	})

	health := doRequest(s, http.MethodGet, "/healthz", nil, "", "", false)
	if health.Code != http.StatusOK || health.Body.String() != "ok\n" {
		t.Fatalf("healthz status=%d body=%q", health.Code, health.Body.String())
	}
	ready := doRequest(s, http.MethodGet, "/readyz", nil, "", "", false)
	if ready.Code != http.StatusOK || ready.Body.String() != "ready\n" {
		t.Fatalf("readyz status=%d body=%q", ready.Code, ready.Body.String())
	}
	metrics := doRequest(s, http.MethodGet, "/metrics", nil, "", "", false)
	if metrics.Code != http.StatusOK {
		t.Fatalf("metrics status = %d", metrics.Code)
	}
	if ct := metrics.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Fatalf("metrics content-type = %q", ct)
	}
	body := metrics.Body.String()
	for _, want := range []string{
		"smokeping_rounds_inserted_total 7",
		"# TYPE smokeping_rounds_inserted_total counter",
		"smokeping_agent_sync_requests_total 0",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics body missing %q", want)
		}
	}

	unavailable := New(Deps{Store: store, Config: func() *contract.Snapshot { return nil }, Version: "test", Logger: testLogger()})
	if rec := doRequest(unavailable, http.MethodGet, "/readyz", nil, "", "", false); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readyz without configuration status = %d, want 503", rec.Code)
	}
	if rec := doRequest(unavailable, http.MethodGet, "/", nil, "", "", false); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("home without configuration status = %d, want 503", rec.Code)
	}
}
