package api

import (
	"bytes"
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testRuntime() *contract.Snapshot {
	return &contract.Snapshot{
		Version: "cfg-v1",
		Server: settings.ServerConfig{
			AllowInsecureAgents: true,
			Freshness:           time.Minute,
		},
	}
}

// newTestAPI wires the API handlers onto a mux with the same route patterns
// the web package registers.
func newTestAPI(rt *contract.Snapshot, store contract.QueryStore) http.Handler {
	return newTestAPIMux(New(Deps{
		Store:   store,
		Config:  func() *contract.Snapshot { return rt },
		Version: "test",
		Logger:  testLogger(),
	}))
}

func newTestAPIMux(a *API) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/targets", a.Targets)
	mux.HandleFunc("GET /api/v1/targets/{id}", a.TargetDetail)
	mux.HandleFunc("GET /api/v1/series", a.Series)
	mux.HandleFunc("GET /api/v1/graph", a.Graph)
	mux.HandleFunc("GET /api/v1/alerts", a.Alerts)
	mux.HandleFunc("GET /api/v1/notifications", a.Notifications)
	mux.HandleFunc("GET /api/v1/status", a.Status)
	return mux
}

func doRequest(h http.Handler, method, target string, body []byte, contentType, authorization string, withTLS bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if withTLS {
		req.TLS = &tls.ConnectionState{}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}
