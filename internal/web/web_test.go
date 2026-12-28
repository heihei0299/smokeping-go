package web

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentapi"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestServer(rt *contract.Snapshot) *Server {
	return New(Deps{
		Config:  func() *contract.Snapshot { return rt },
		Version: "test",
		Logger:  testLogger(),
	})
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

func doRequest(s *Server, method, target string, body []byte, contentType, authorization string, withTLS bool) *httptest.ResponseRecorder {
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
	s.ServeHTTP(rec, req)
	return rec
}

func TestStaticWhitelistCacheHeadersAndHSTS(t *testing.T) {
	s := newTestServer(testRuntime())
	if rec := doRequest(s, http.MethodGet, "/static/", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("static directory listing status = %d", rec.Code)
	}
	if rec := doRequest(s, http.MethodGet, "/static/app.css", nil, "", "", false); rec.Code != http.StatusOK {
		t.Fatalf("app.css status = %d", rec.Code)
	} else {
		if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
			t.Fatalf("unversioned asset cache-control = %q", cc)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "css") {
			t.Fatalf("app.css content-type = %q", ct)
		}
	}
	if rec := doRequest(s, http.MethodGet, "/static/app.css?v=abc123", nil, "", "", false); rec.Code != http.StatusOK {
		t.Fatalf("versioned app.css status = %d", rec.Code)
	} else if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("versioned asset cache-control = %q", cc)
	}
	if rec := doRequest(s, http.MethodGet, "/static/missing.js?v=abc", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("missing asset status = %d", rec.Code)
	} else if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("404 cache-control = %q", cc)
	}
	rec := doRequest(s, http.MethodGet, "/static/app.css?unexpected=1", nil, "", "", false)
	if cc := rec.Header().Get("Cache-Control"); strings.Contains(cc, "immutable") {
		t.Fatalf("unversioned asset got immutable cache-control: %q", cc)
	}

	plain := doRequest(s, http.MethodGet, "/healthz", nil, "", "", false)
	if h := plain.Header().Get("Strict-Transport-Security"); h != "" {
		t.Fatalf("HSTS set on plain HTTP: %q", h)
	}
	secure := doRequest(s, http.MethodGet, "/healthz", nil, "", "", true)
	if h := secure.Header().Get("Strict-Transport-Security"); h != "max-age=31536000; includeSubDomains" {
		t.Fatalf("HSTS = %q", h)
	}
}

func TestOriginalProjectIconsAreServedAndReferenced(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "web-icons.db"), storage.Retention{
		Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := New(Deps{
		Store:   store,
		Config:  func() *contract.Snapshot { return testRuntime() },
		Version: "test",
		Logger:  testLogger(),
	})
	for _, name := range []string{"favicon.png", "smokeping.png", "rrdtool.png"} {
		rec := doRequest(s, http.MethodGet, "/static/"+name, nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", name, rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/png") {
			t.Fatalf("%s content-type = %q", name, ct)
		}
		if rec.Body.Len() == 0 {
			t.Fatalf("%s returned an empty body", name)
		}
	}
	home := doRequest(s, http.MethodGet, "/", nil, "", "", false)
	if home.Code != http.StatusOK {
		t.Fatalf("home status = %d", home.Code)
	}
	body := home.Body.String()
	for _, want := range []string{
		`rel="icon"`,
		`/static/favicon.png`,
		`/static/smokeping.png`,
		`/static/rrdtool.png`,
		`https://oss.oetiker.ch/smokeping/`,
		`https://oss.oetiker.ch/rrdtool/`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("home page missing %q", want)
		}
	}
}

func TestReadAPIRateLimit(t *testing.T) {
	s := newTestServer(testRuntime())
	s.readLimiter = httplimit.NewKeyedLimiter(1, 1)
	if rec := doRequest(s, http.MethodGet, "/api/v1/missing", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("first request status = %d", rec.Code)
	}
	rec := doRequest(s, http.MethodGet, "/api/v1/missing", nil, "", "", false)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("limited request status = %d", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("rate-limited response missing Retry-After")
	}
}

func TestOrdinaryLocalReadDoesNotConsumeLoopbackWarning(t *testing.T) {
	const token = "edge1-token-1234567890-abcdef"
	rt := testRuntime()
	agentCfg := &agentapi.Config{
		Server: rt.Server,
		Agents: map[string]settings.AgentRegistration{
			"edge1": {TokenHash: sha256.Sum256([]byte(token))},
		},
		AgentAuth: settings.AgentAuthConfig{
			ClockSkew: 5 * time.Minute, MaxNoncePerAgent: 64,
			RevokedHosts: map[string]bool{},
		},
		Version: rt.Version,
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	agentHandler := agentapi.New(agentapi.Deps{
		Config: func() *agentapi.Config { return agentCfg },
		Sync: func(context.Context, string, agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			return agentproto.SyncResponse{ConfigVersion: "cfg-v1"}, nil
		},
		Logger: logger,
	})
	s := New(Deps{
		Config:       func() *contract.Snapshot { return rt },
		AgentHandler: agentHandler,
		Version:      "test",
		Logger:       logger,
	})

	// A normal local read of the API is not an agent proxy request: it must
	// neither warn nor consume the one-time warning flag.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/missing", nil)
	req.RemoteAddr = "127.0.0.1:4000"
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("local read status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(logs.String(), "loopback proxy request has no usable X-Forwarded-For") {
		t.Fatalf("ordinary local read logged a loopback proxy warning: %s", logs.String())
	}

	body := []byte(`{"protocol":1,"agent_id":"edge1"}`)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/sync", bytes.NewReader(body))
		req.RemoteAddr = "127.0.0.1:4000"
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("agent sync %d status = %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	// The warning fires once on the first agent sync, proving the ordinary
	// local read neither triggered nor consumed the agent-only warning flag.
	if got := strings.Count(logs.String(), "loopback proxy request has no usable X-Forwarded-For"); got != 1 {
		t.Fatalf("agent sync warnings = %d, want 1, logs=%s", got, logs.String())
	}
}

func TestHSTSOnlyFromLoopbackHTTPSProxy(t *testing.T) {
	s := newTestServer(testRuntime())
	cases := []struct {
		name   string
		remote string
		proto  string
		want   bool
	}{
		{name: "loopback proxy https", remote: "127.0.0.1:4000", proto: "https", want: true},
		{name: "loopback proxy http", remote: "127.0.0.1:4000", proto: "http", want: false},
		{name: "loopback no header", remote: "127.0.0.1:4000", want: false},
		{name: "remote spoof https", remote: "198.51.100.20:5555", proto: "https", want: false},
		{name: "left proto spoof ignored", remote: "127.0.0.1:4000", proto: "https, http", want: false},
		{name: "rightmost https", remote: "127.0.0.1:4000", proto: "http, https", want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = tc.remote
			if tc.proto != "" {
				req.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			got := rec.Header().Get("Strict-Transport-Security")
			if tc.want && got != "max-age=31536000; includeSubDomains" {
				t.Fatalf("HSTS = %q, want set", got)
			}
			if !tc.want && got != "" {
				t.Fatalf("HSTS = %q, want empty", got)
			}
		})
	}
}

func TestHSTSForwardedProtoMultipleHeaders(t *testing.T) {
	s := newTestServer(testRuntime())
	cases := []struct {
		name    string
		remote  string
		headers []string
		want    bool
	}{
		{name: "client http then proxy appends https", remote: "127.0.0.1:4000", headers: []string{"http", "https"}, want: true},
		{name: "client https then proxy appends http", remote: "127.0.0.1:4000", headers: []string{"https", "http"}, want: false},
		{name: "combined lines rightmost https", remote: "127.0.0.1:4000", headers: []string{"https", "http, https"}, want: true},
		{name: "invalid rightmost entry", remote: "127.0.0.1:4000", headers: []string{"https", "bogus"}, want: false},
		{name: "empty rightmost entry", remote: "127.0.0.1:4000", headers: []string{"https", ""}, want: false},
		{name: "remote spoof with multiple headers", remote: "198.51.100.20:5555", headers: []string{"http", "https"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
			req.RemoteAddr = tc.remote
			for _, h := range tc.headers {
				req.Header.Add("X-Forwarded-Proto", h)
			}
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, req)
			got := rec.Header().Get("Strict-Transport-Security")
			if tc.want && got != "max-age=31536000; includeSubDomains" {
				t.Fatalf("HSTS = %q, want set", got)
			}
			if !tc.want && got != "" {
				t.Fatalf("HSTS = %q, want empty", got)
			}
		})
	}
}

func TestAgentRoutesPreserveWebMiddlewareAndRouting(t *testing.T) {
	calls := 0
	s := New(Deps{
		Config:  func() *contract.Snapshot { return testRuntime() },
		Version: "test",
		Logger:  testLogger(),
		AgentHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}),
	})
	for i, path := range []string{"/api/v1/agent/sync", "/api/v1/agent/enroll", "/api/v1/agent/renew"} {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST %s status = %d body=%s", path, rec.Code, rec.Body.String())
		}
		if calls != i+1 {
			t.Fatalf("POST %s did not reach the agent handler: calls=%d", path, calls)
		}
		for header, want := range map[string]string{
			"X-Content-Type-Options": "nosniff",
			"X-Frame-Options":        "DENY",
			"Referrer-Policy":        "no-referrer",
			"Cache-Control":          "no-store",
		} {
			if got := rec.Header().Get(header); got != want {
				t.Fatalf("POST %s %s = %q, want %q", path, header, got, want)
			}
		}
		if rec.Header().Get("Content-Security-Policy") == "" {
			t.Fatalf("POST %s missing Content-Security-Policy", path)
		}
		if enc := rec.Header().Get("Content-Encoding"); enc != "" {
			t.Fatalf("POST %s Content-Encoding = %q, want none", path, enc)
		}
	}
	rec := doRequest(s, http.MethodGet, "/api/v1/agent/sync", nil, "", "", false)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
		t.Fatalf("GET agent sync status=%d allow=%q, want 405 POST", rec.Code, rec.Header().Get("Allow"))
	}
	if calls != 3 {
		t.Fatalf("method-not-allowed request reached the agent handler: calls=%d", calls)
	}
	if rec := doRequest(s, http.MethodPost, "/api/v1/agent/unknown", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("POST unknown agent path status = %d, want 404", rec.Code)
	}
	if calls != 3 {
		t.Fatalf("unknown agent path reached the agent handler: calls=%d", calls)
	}
}

func TestComparePageShellAndTargetsAPI(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "compare.db"), storage.Retention{
		Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Targets = []model.TargetSpec{
		{ID: "alpha", Title: "Alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}},
		{ID: "beta", Title: "Beta", Group: "Test", Host: "192.0.2.2", Probes: []string{"icmp"}},
	}
	rt.Assignments = []model.Assignment{
		model.AssignmentFor(rt.Targets[0], probe),
		model.AssignmentFor(rt.Targets[1], probe),
	}
	key := rt.Assignments[0].SeriesKey
	s := New(Deps{Store: store, Config: func() *contract.Snapshot { return rt }, Version: "test", Logger: testLogger()})

	rec := doRequest(s, http.MethodGet, "/compare?series_key="+key, nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("compare status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"多主机对比",
		`id="app" data-page="compare"`,
		`data-presentation="`,
		`src="/static/dist/assets/compare-`,
		`rel="modulepreload"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("compare shell missing %q", want)
		}
	}
	for _, absent := range []string{`id="compare-panel"`, `name="series_key"`, `src="/static/app.js"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("compare shell still contains client markup %q", absent)
		}
	}
	targetsRec := doRequest(s, http.MethodGet, "/api/v1/targets", nil, "", "", false)
	if targetsRec.Code != http.StatusOK {
		t.Fatalf("targets API status = %d", targetsRec.Code)
	}
	var targetsPayload struct {
		Targets []struct {
			ID     string `json:"id"`
			Title  string `json:"title"`
			Group  string `json:"group"`
			Series []struct {
				SeriesKey string `json:"series_key"`
				ProbeName string `json:"probe_name"`
			} `json:"series"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(targetsRec.Body.Bytes(), &targetsPayload); err != nil {
		t.Fatalf("decode targets API: %v", err)
	}
	if len(targetsPayload.Targets) != 2 {
		t.Fatalf("targets API returned %d targets", len(targetsPayload.Targets))
	}
	foundKey := false
	for _, tv := range targetsPayload.Targets {
		if tv.Group != "Test" || tv.Title == "" {
			t.Fatalf("targets API option fields missing: %+v", tv)
		}
		for _, sv := range tv.Series {
			if sv.SeriesKey == key && sv.ProbeName == "icmp" {
				foundKey = true
			}
		}
	}
	if !foundKey {
		t.Fatalf("targets API missing selected series %q", key)
	}
	plain := doRequest(s, http.MethodGet, "/compare", nil, "", "", false)
	if plain.Code != http.StatusOK || !strings.Contains(plain.Body.String(), `data-page="compare"`) {
		t.Fatalf("plain compare shell status = %d body=%s", plain.Code, plain.Body.String())
	}
}

func TestStaticAssetConditionalRequestsKeepCacheHeaders(t *testing.T) {
	s := newTestServer(testRuntime())
	first := doRequest(s, http.MethodGet, "/static/app.css?v=abc123", nil, "", "", false)
	if first.Code != http.StatusOK {
		t.Fatalf("first status = %d", first.Code)
	}
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("static asset has no ETag")
	}
	req := httptest.NewRequest(http.MethodGet, "/static/app.css?v=abc123", nil)
	req.Header.Set("If-None-Match", etag)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d, want 304", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("304 body = %d bytes", rec.Body.Len())
	}
	if got := rec.Header().Get("ETag"); got != etag {
		t.Fatalf("304 ETag = %q, want %q", got, etag)
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("304 Cache-Control = %q", cc)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("304 X-Content-Type-Options = %q", got)
	}
}
