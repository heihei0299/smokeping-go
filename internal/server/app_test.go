package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/alert"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type flakyEvaluator struct {
	inner alert.Evaluator
	fail  bool
	calls int
}

func (f *flakyEvaluator) Evaluate(ctx context.Context, cfg alert.Config, meta model.SeriesMeta, round model.Round) error {
	f.calls++
	if f.fail {
		return errors.New("injected evaluation failure")
	}
	return f.inner.Evaluate(ctx, cfg, meta, round)
}

type scheduledFailEvaluator struct {
	inner  alert.Evaluator
	mu     sync.Mutex
	failAt time.Time
	failed bool
	calls  int
}

func (f *scheduledFailEvaluator) Evaluate(ctx context.Context, cfg alert.Config, meta model.SeriesMeta, round model.Round) error {
	f.mu.Lock()
	f.calls++
	fail := !f.failed && round.ScheduledAt.Equal(f.failAt)
	if fail {
		f.failed = true
	}
	f.mu.Unlock()
	if fail {
		return errors.New("injected first-round failure")
	}
	return f.inner.Evaluate(ctx, cfg, meta, round)
}

func (f *scheduledFailEvaluator) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func testConfig(t *testing.T, dataDir, extra string) *config.Runtime {
	t.Helper()
	doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
  freshness: 10m
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 10s
`, dataDir)
	doc += extra
	rt, err := config.Parse([]byte(doc), "test.yaml", config.ModeServer)
	if err != nil {
		t.Fatalf("parse test config: %v", err)
	}
	return rt
}

func TestHTTPUIAPIAndMetrics(t *testing.T) {
	dataDir := t.TempDir()
	rt := testConfig(t, dataDir, `
  tcp:
    type: tcping
    port: 443
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 10s
targets:
  - id: edge-router
    title: Edge Router
    group: Core/Routers
    host: 192.0.2.1
    probes: [icmp, tcp]
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    on:
      groups: ["Core/*"]
    conditions:
      - {field: loss_pct, op: gte, value: 20}
    for: 1
    clear_for: 1
    notify: [hook]
`)
	app, err := New("test.yaml", rt, "test-version", testLogger())
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	a := rt.Assignments[0]
	scheduled := time.Now().UTC().Truncate(time.Second)
	app.Round(context.Background(), a, model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: scheduled, Sent: 4, Received: 3,
		RTTMinUS: 8000, RTTMedianUS: 12000, RTTAvgUS: 13000, RTTMaxUS: 18000,
		RTTStddevUS: 3000, DurationMS: 25, Resolved: "192.0.2.1",
	})

	// UI pages and embedded assets.
	home := getBody(t, ts.URL+"/", http.StatusOK)
	if !strings.Contains(home, `data-page="overview"`) || !strings.Contains(home, `type="module" src="/static/dist/assets/`) {
		t.Fatalf("home page missing Preact shell or module entry")
	}
	target := getBody(t, ts.URL+"/target/edge-router?probe=icmp", http.StatusOK)
	if !strings.Contains(target, `data-target-id="edge-router"`) || !strings.Contains(target, `data-probe="icmp"`) {
		t.Fatalf("target page missing startup parameters")
	}
	detail := getBody(t, ts.URL+"/api/v1/targets/edge-router", http.StatusOK)
	if !strings.Contains(detail, "loss-high") || !strings.Contains(detail, a.SeriesKey) {
		t.Fatalf("target API missing alert record or series data")
	}
	m := regexp.MustCompile(`src="(/static/dist/assets/[^"]+\.js)"`).FindStringSubmatch(home)
	if len(m) != 2 {
		t.Fatalf("home page missing hashed module entry: %s", home)
	}
	js := getBody(t, ts.URL+m[1], http.StatusOK)
	if len(js) < 100 {
		t.Fatal("embedded Vite entry not served")
	}
	resp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'self'") {
		t.Fatalf("missing CSP header: %q", csp)
	}

	// Health and metrics.
	if body := getBody(t, ts.URL+"/healthz", http.StatusOK); strings.TrimSpace(body) != "ok" {
		t.Fatalf("healthz = %q", body)
	}
	if body := getBody(t, ts.URL+"/readyz", http.StatusOK); strings.TrimSpace(body) != "ready" {
		t.Fatalf("readyz = %q", body)
	}
	metrics := getBody(t, ts.URL+"/metrics", http.StatusOK)
	if !strings.Contains(metrics, "smokeping_rounds_inserted_total 1") {
		t.Fatalf("metrics missing inserted counter:\n%s", metrics)
	}

	// Targets API exposes active assignments and current state.
	var targetsResp struct {
		Targets []struct {
			ID     string `json:"id"`
			Firing bool   `json:"firing"`
			Series []struct {
				SeriesKey string   `json:"series_key"`
				HasData   bool     `json:"has_data"`
				LossPct   *float64 `json:"loss_pct"`
			} `json:"series"`
		} `json:"targets"`
	}
	getJSON(t, ts.URL+"/api/v1/targets", http.StatusOK, &targetsResp)
	if len(targetsResp.Targets) != 1 || len(targetsResp.Targets[0].Series) != 2 {
		t.Fatalf("unexpected targets API: %+v", targetsResp)
	}
	if !targetsResp.Targets[0].Firing {
		t.Fatal("target should be firing from alert")
	}

	// Series API: explicit step keeps the response small and exposes no-data
	// buckets as has_data=false rather than zero latency.
	from := scheduled.Add(-3 * time.Minute)
	to := scheduled.Add(2 * time.Minute)
	url := fmt.Sprintf("%s/api/v1/series?series_key=%s&from=%s&to=%s&step=1m",
		ts.URL, a.SeriesKey, from.Format(time.RFC3339Nano), to.Format(time.RFC3339Nano))
	var seriesResp struct {
		Series struct {
			Key string `json:"series_key"`
		} `json:"series"`
		StepSeconds     int64 `json:"step_seconds"`
		IntervalSeconds int64 `json:"interval_seconds"`
		Points          []struct {
			Time      int64    `json:"t"`
			HasData   bool     `json:"has_data"`
			RTTMedian *float64 `json:"rtt_median_ms"`
			RTTAvg    *float64 `json:"rtt_avg_ms"`
			LossPct   *float64 `json:"loss_pct"`
		} `json:"points"`
	}
	getJSON(t, url, http.StatusOK, &seriesResp)
	if seriesResp.StepSeconds != 60 || seriesResp.IntervalSeconds != 10 {
		t.Fatalf("step/interval = %d/%d", seriesResp.StepSeconds, seriesResp.IntervalSeconds)
	}
	if len(seriesResp.Points) < 4 {
		t.Fatalf("not enough buckets: %d", len(seriesResp.Points))
	}
	var found bool
	var foundEmpty bool
	for _, p := range seriesResp.Points {
		if p.HasData {
			found = true
			if p.RTTMedian == nil || *p.RTTMedian != 12 || p.RTTAvg == nil || *p.RTTAvg != 13 {
				t.Fatalf("unexpected RTT point: %+v", p)
			}
			if p.LossPct == nil || *p.LossPct != 25 {
				t.Fatalf("unexpected loss point: %+v", p)
			}
		} else if p.RTTMedian != nil || p.LossPct != nil {
			t.Fatalf("gap bucket must have null metrics: %+v", p)
		} else {
			foundEmpty = true
		}
	}
	if !found || !foundEmpty {
		t.Fatalf("expected data and gap buckets: data=%v gap=%v", found, foundEmpty)
	}

	// Alerts API shows firing state and values.
	var alertsResp struct {
		Alerts []struct {
			Rule      string `json:"rule"`
			State     string `json:"state"`
			SeriesKey string `json:"series_key"`
		} `json:"alerts"`
	}
	getJSON(t, ts.URL+"/api/v1/alerts", http.StatusOK, &alertsResp)
	if len(alertsResp.Alerts) != 1 || alertsResp.Alerts[0].Rule != "loss-high" || alertsResp.Alerts[0].State != "firing" {
		t.Fatalf("unexpected alerts API: %+v", alertsResp)
	}
	var notificationsResp struct {
		Notifications []struct {
			Notifier string `json:"notifier"`
			Event    string `json:"event"`
			Status   string `json:"status"`
		} `json:"notifications"`
	}
	getJSON(t, ts.URL+"/api/v1/notifications", http.StatusOK, &notificationsResp)
	if len(notificationsResp.Notifications) != 1 ||
		notificationsResp.Notifications[0].Notifier != "hook" ||
		notificationsResp.Notifications[0].Status != "pending" ||
		notificationsResp.Notifications[0].Event != "firing" {
		t.Fatalf("unexpected notifications API: %+v", notificationsResp)
	}

	// Status API and validation errors.
	var status struct {
		RoundsInserted uint64 `json:"-"`
		Counters       struct {
			RoundsInserted uint64 `json:"rounds_inserted"`
		} `json:"counters"`
		AlertsFiring int `json:"alerts_firing"`
	}
	getJSON(t, ts.URL+"/api/v1/status", http.StatusOK, &status)
	if status.Counters.RoundsInserted != 1 || status.AlertsFiring != 1 {
		t.Fatalf("unexpected status: %+v", status)
	}
	getBody(t, ts.URL+"/api/v1/series?series_key=nope&from=2026-01-01T00:00:00Z&to=2026-01-01T01:00:00Z", http.StatusNotFound)
	getBody(t, ts.URL+"/api/v1/series", http.StatusBadRequest)
	getBody(t, ts.URL+"/target/missing", http.StatusNotFound)
}

func TestAgentSyncEndpointAuthIdempotencyAndOwnership(t *testing.T) {
	dataDir := t.TempDir()
	token1 := "edge1-token-1234567890-abcdef"
	token2 := "edge2-token-1234567890-abcdef"
	rt := testConfig(t, dataDir, fmt.Sprintf(`
agents:
  edge1:
    token: %q
  edge2:
    token: %q
targets:
  - id: remote-one
    title: Remote One
    host: 192.0.2.10
    probes: [icmp]
    agent: edge1
  - id: remote-two
    title: Remote Two
    host: 192.0.2.11
    probes: [icmp]
    agent: edge2
`, token1, token2))
	app, err := New("test.yaml", rt, "test-version", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	post := func(token string, body any) (*http.Response, []byte) {
		raw, _ := json.Marshal(body)
		req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agent/sync", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp, b
	}

	// Missing/bad credentials.
	resp, _ := post("", agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge1"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token status = %d", resp.StatusCode)
	}
	resp, _ = post("wrong-token", agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge1"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d", resp.StatusCode)
	}
	resp, _ = post(token1, agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge2"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("token/agent mismatch status = %d", resp.StatusCode)
	}
	resp, _ = post(token1, agentproto.SyncRequest{Protocol: 999, AgentID: "edge1"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad protocol status = %d", resp.StatusCode)
	}

	// Authorized empty sync fetches only this agent's assignment.
	resp, raw := post(token1, agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge1", Version: "test"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sync status = %d body=%s", resp.StatusCode, raw)
	}
	var syncResp agentproto.SyncResponse
	if err := json.Unmarshal(raw, &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.Protocol != agentproto.WireProtocolVersion || syncResp.ServerTime.IsZero() || len(syncResp.Config) != 1 {
		t.Fatalf("unexpected sync response: %+v", syncResp)
	}
	assignment := syncResp.Config[0]
	if assignment.AgentID != "edge1" || assignment.TargetID != "remote-one" {
		t.Fatalf("agent received unauthorized assignment: %+v", assignment)
	}

	// A valid result is accepted once, then idempotently treated as duplicate.
	scheduled := time.Now().UTC().Truncate(time.Second)
	wire := agentproto.Round{
		SeriesKey: assignment.SeriesKey, ScheduledAt: scheduled, Sent: 2, Received: 1,
		RTTMinUS: 9000, RTTMedianUS: 9000, RTTAvgUS: 9000, RTTMaxUS: 9000,
		DurationMS: 20, Resolved: "192.0.2.10",
	}
	resp, raw = post(token1, agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge1", Results: []agentproto.Round{wire}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d body=%s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.Accepted != 1 || syncResp.Duplicates != 0 || len(syncResp.Rejected) != 0 {
		t.Fatalf("first upload accounting: %+v", syncResp)
	}
	resp, raw = post(token1, agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge1", Results: []agentproto.Round{wire}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("duplicate upload status = %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.Accepted != 0 || syncResp.Duplicates != 1 {
		t.Fatalf("duplicate upload accounting: %+v", syncResp)
	}

	// Uploading another agent's series is rejected as unknown to this owner.
	var all []model.SeriesMeta
	statuses, err := app.store.ListSeriesStatuses(context.Background(), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range statuses {
		all = append(all, st.Meta)
	}
	var otherKey string
	for _, st := range statuses {
		if st.Meta.AgentID == "edge2" {
			otherKey = st.Meta.Key
		}
	}
	if otherKey == "" {
		t.Fatal("edge2 assignment not registered")
	}
	foreign := wire
	foreign.SeriesKey = otherKey
	resp, raw = post(token1, agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge1", Results: []agentproto.Round{foreign}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("foreign upload status = %d", resp.StatusCode)
	}
	if err := json.Unmarshal(raw, &syncResp); err != nil {
		t.Fatal(err)
	}
	if len(syncResp.Rejected) != 1 || syncResp.Rejected[0].Reason != "unknown_series" {
		t.Fatalf("foreign result not rejected: %+v", syncResp)
	}
	_ = all

	// Check stored latest value only belongs to edge1's series.
	latest, err := app.store.ListSeriesStatuses(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	var foundEdge1, foundEdge2 bool
	for _, st := range latest {
		if st.Meta.Key == assignment.SeriesKey {
			foundEdge1 = st.Latest != nil && st.Latest.Received == 1
		}
		if st.Meta.Key == otherKey {
			foundEdge2 = st.Latest != nil
		}
	}
	if !foundEdge1 || foundEdge2 {
		t.Fatalf("unexpected stored state: edge1=%v edge2=%v", foundEdge1, foundEdge2)
	}

	// Non-JSON content type is rejected.
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agent/sync", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer "+token1)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("wrong content-type status = %d", resp.StatusCode)
	}
}

func TestReloadAtomicAndRestartRequired(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	queryProto := `probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: loop
    title: %s
    host: 127.0.0.1
    probes: [icmp]
`
	write := func(title, extraServer string) {
		doc := fmt.Sprintf("server:\n  listen: \"127.0.0.1:0\"\n  data_dir: %q\n%s", dir, extraServer) + fmt.Sprintf(queryProto, title)
		if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("Original", "")
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- app.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if got := app.currentRuntime().Targets[0].Title; got != "Original" {
		t.Fatalf("initial title = %q", got)
	}

	write("Renamed", "")
	rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := app.Reload(rctx); err != nil {
		rcancel()
		t.Fatalf("reload: %v", err)
	}
	rcancel()
	if got := app.currentRuntime().Targets[0].Title; got != "Renamed" {
		t.Fatalf("reloaded title = %q", got)
	}
	statuses, err := app.store.ListSeriesStatuses(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Meta.TargetTitle != "Renamed" {
		t.Fatalf("series metadata not refreshed: %+v", statuses)
	}

	// Worker changes require a restart and must leave the old runtime active.
	write("Renamed", "  workers: 8\n")
	rctx, rcancel = context.WithTimeout(context.Background(), 2*time.Second)
	err = app.Reload(rctx)
	rcancel()
	if err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("expected restart-required error, got %v", err)
	}
	if errors.Is(err, ErrReloadPrunePending) {
		t.Fatalf("restart-required error misclassified as applied prune pending: %v", err)
	}
	if app.currentRuntime().Server.Workers != 64 {
		t.Fatal("failed reload changed worker count in active runtime")
	}

	// Invalid config also leaves the old snapshot untouched.
	if err := os.WriteFile(cfgPath, []byte("not: valid: yaml: ["), 0o600); err != nil {
		t.Fatal(err)
	}
	rctx, rcancel = context.WithTimeout(context.Background(), 2*time.Second)
	if err := app.Reload(rctx); err == nil {
		rcancel()
		t.Fatal("invalid YAML reload unexpectedly succeeded")
	}
	rcancel()
	if got := app.currentRuntime().Targets[0].Title; got != "Renamed" {
		t.Fatalf("failed reload changed active runtime: %q", got)
	}

	cancel()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("run returned error on graceful shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("server did not shut down gracefully")
	}
}

// TestReloadPublishesStableWebSnapshots pins the cache contract between the
// assembly root and the web layer: one runtime yields one Snapshot pointer,
// and a reload publishes a new pointer whose contents the existing handler
// serves immediately. The agent config view is published from the same state,
// so it must follow the same pointer stability rules for agent caches.
func TestReloadPublishesStableWebSnapshots(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	write := func(title string) {
		doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: loop
    title: %s
    host: 127.0.0.1
    probes: [icmp]
`, dir, title)
		if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("Original")
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- app.Run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-runDone:
			if err != nil {
				t.Errorf("run returned error on graceful shutdown: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("server did not shut down gracefully")
		}
	}()
	time.Sleep(100 * time.Millisecond)

	handler := app.Handler()
	targetTitle := func() string {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/targets", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("targets status = %d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Targets []struct {
				Title string `json:"title"`
			} `json:"targets"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode targets: %v", err)
		}
		if len(payload.Targets) != 1 {
			t.Fatalf("targets = %+v", payload.Targets)
		}
		return payload.Targets[0].Title
	}

	first := app.currentSnapshot()
	if first == nil {
		t.Fatal("initial web snapshot is nil")
	}
	if again := app.currentSnapshot(); again != first {
		t.Fatalf("snapshot pointer changed without a reload: %p != %p", again, first)
	}
	firstAgent := app.currentAgentConfig()
	if firstAgent == nil {
		t.Fatal("initial agent config is nil")
	}
	if again := app.currentAgentConfig(); again != firstAgent {
		t.Fatalf("agent config pointer changed without a reload: %p != %p", again, firstAgent)
	}
	if got := targetTitle(); got != "Original" {
		t.Fatalf("initial web title = %q", got)
	}

	write("Renamed")
	if err := app.Reload(context.Background()); err != nil {
		t.Fatalf("reload: %v", err)
	}
	second := app.currentSnapshot()
	if second == first {
		t.Fatal("reload reused the previous web snapshot pointer")
	}
	if again := app.currentSnapshot(); again != second {
		t.Fatalf("snapshot pointer changed between reload and request: %p != %p", again, second)
	}
	if second.Version == first.Version || second.Version != app.currentRuntime().Version {
		t.Fatalf("snapshot version = %q, want new runtime version %q", second.Version, app.currentRuntime().Version)
	}
	secondAgent := app.currentAgentConfig()
	if secondAgent == firstAgent {
		t.Fatal("reload reused the previous agent config pointer")
	}
	if again := app.currentAgentConfig(); again != secondAgent {
		t.Fatalf("agent config pointer changed between reload and access: %p != %p", again, secondAgent)
	}
	if secondAgent.Version != second.Version {
		t.Fatalf("agent config version = %q, want snapshot version %q", secondAgent.Version, second.Version)
	}
	if got := targetTitle(); got != "Renamed" {
		t.Fatalf("web still serves the previous configuration: %q", got)
	}
}

func TestReloadPrunesRemovedAlertStateAndIgnoresLateRetiredRounds(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	write := func(targetID string, withAlert bool) {
		doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
  freshness: 10m
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: %s
    title: %s
    host: 127.0.0.1
    probes: [icmp]
`, dir, targetID, targetID)
		if withAlert {
			doc += `
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    conditions:
      - {field: loss_pct, op: gte, value: 50}
    for: 1
    clear_for: 1
    notify: [hook]
`
		}
		if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("target-one", true)
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	time.Sleep(50 * time.Millisecond)

	first := rt.Assignments[0]
	fireRound := model.Round{
		SeriesKey: first.SeriesKey, ScheduledAt: time.Now().UTC().Truncate(time.Second),
		Sent: 2, Received: 0, DurationMS: 5,
	}
	app.Round(context.Background(), first, fireRound)
	st, err := app.store.GetAlertState(context.Background(), "loss-high", first.SeriesKey)
	if err != nil || st == nil || st.State != "firing" {
		t.Fatalf("expected initial firing state, got %+v err=%v", st, err)
	}

	// Removing the target retires its series and must prune its alert state.
	write("target-two", true)
	rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	if err := app.Reload(rctx); err != nil {
		rcancel()
		t.Fatalf("reload target: %v", err)
	}
	rcancel()
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", first.SeriesKey); st != nil {
		t.Fatalf("removed target alert state was not pruned: %+v", st)
	}
	// A late/in-flight round for the retired series is stored for history but
	// must not recreate alert state.
	app.Round(context.Background(), first, fireRound)
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", first.SeriesKey); st != nil {
		t.Fatalf("retired series late round recreated alert state: %+v", st)
	}

	// The new target can fire normally, then removing the alert rule must
	// clear that state as well.
	second := app.currentRuntime().Assignments[0]
	secondRound := fireRound
	secondRound.SeriesKey = second.SeriesKey
	secondRound.ScheduledAt = time.Now().UTC().Truncate(time.Second)
	app.Round(context.Background(), second, secondRound)
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", second.SeriesKey); st == nil || st.State != "firing" {
		t.Fatalf("expected second target firing state, got %+v", st)
	}
	write("target-two", false)
	rctx, rcancel = context.WithTimeout(context.Background(), 3*time.Second)
	if err := app.Reload(rctx); err != nil {
		rcancel()
		t.Fatalf("reload without alert: %v", err)
	}
	rcancel()
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", second.SeriesKey); st != nil {
		t.Fatalf("removed alert rule state was not pruned: %+v", st)
	}
}

func TestAlertEvaluationFailureRetriedAndDuplicateCompletes(t *testing.T) {
	dataDir := t.TempDir()
	rt := testConfig(t, dataDir, `
targets:
  - id: edge
    title: Edge
    group: Core/Routers
    host: 192.0.2.1
    probes: [icmp]
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    on:
      groups: ["Core/*"]
    conditions:
      - {field: loss_pct, op: gte, value: 50}
    for: 1
    clear_for: 1
    notify: [hook]
`)
	app, err := New("test.yaml", rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	flaky := &flakyEvaluator{inner: app.alerts, fail: true}
	app.alerts = flaky
	fixedNow := time.Now().UTC()
	app.now = func() time.Time { return fixedNow }

	a := rt.Assignments[0]
	round := model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: fixedNow.Truncate(time.Second),
		Sent: 2, Received: 0, DurationMS: 5,
	}
	res, err := app.ingest(context.Background(), []model.Round{round})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 1 {
		t.Fatalf("first ingest: %+v", res)
	}
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", a.SeriesKey); st != nil {
		t.Fatalf("failed evaluation unexpectedly persisted state: %+v", st)
	}
	pending, err := app.store.PendingAlertRounds(context.Background(), fixedNow.Add(10*time.Second), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Attempts != 1 {
		t.Fatalf("failed evaluation not queued for retry: %+v", pending)
	}

	// The agent retries after receiving 200: the round is a duplicate and
	// res.Inserted is empty, but the pending evaluation still exists.
	dup, err := app.ingest(context.Background(), []model.Round{round})
	if err != nil {
		t.Fatal(err)
	}
	if len(dup.Inserted) != 0 || dup.Duplicates != 1 {
		t.Fatalf("duplicate ingest: %+v", dup)
	}
	if flaky.calls != 2 {
		t.Fatalf("duplicate ingest did not trigger evaluation retry: calls=%d", flaky.calls)
	}

	// After the backoff elapses the compensation pass evaluates the round.
	fixedNow = fixedNow.Add(20 * time.Second)
	flaky.fail = false
	app.processPendingAlerts(context.Background())
	if flaky.calls != 3 {
		t.Fatalf("evaluation retry did not run: calls=%d", flaky.calls)
	}
	st, err := app.store.GetAlertState(context.Background(), "loss-high", a.SeriesKey)
	if err != nil || st == nil || st.State != "firing" {
		t.Fatalf("retry did not complete evaluation: %+v err=%v", st, err)
	}
	if pending, err := app.store.PendingAlertRounds(context.Background(), fixedNow.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("completed evaluation left pending row: %+v err=%v", pending, err)
	}
	entries, err := app.store.PendingOutbox(context.Background(), fixedNow.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Event != "firing" {
		t.Fatalf("missing firing notification: %+v", entries)
	}
}

func TestReloadRestoreFailureIsReported(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	write := func(title string) {
		doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
  freshness: 10m
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: loop
    title: %s
    host: 127.0.0.1
    probes: [icmp]
`, dir, title)
		if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("Original")
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	app, err := New(cfgPath, rt, "test", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	app.hooks.scheduleUpdate = func(context.Context, []model.Assignment) error {
		return errors.New("scheduler update injected failure")
	}
	realRegister := app.hooks.registerSeries
	calls := 0
	app.hooks.registerSeries = func(ctx context.Context, assignments []model.Assignment) error {
		calls++
		if calls == 2 {
			return errors.New("restore injected failure")
		}
		return realRegister(ctx, assignments)
	}
	write("Renamed")
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = app.Reload(rctx)
	cancel()
	if err == nil {
		t.Fatal("reload unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "scheduler update injected failure") ||
		!strings.Contains(err.Error(), "restore injected failure") {
		t.Fatalf("reload error did not report both failures: %v", err)
	}
	if got := app.currentRuntime().Targets[0].Title; got != "Original" {
		t.Fatalf("failed restore changed active runtime: %q", got)
	}
	if calls != 2 {
		t.Fatalf("register calls = %d, want 2 (new + restore)", calls)
	}
	if !strings.Contains(logBuf.String(), "reload rollback failed") {
		t.Fatalf("rollback failure was not logged: %s", logBuf.String())
	}
}

func TestReloadPruneFailureIsReportedAndRetried(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	write := func(targetID string) {
		doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
  freshness: 10m
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: %s
    title: %s
    host: 127.0.0.1
    probes: [icmp]
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    conditions:
      - {field: loss_pct, op: gte, value: 50}
    for: 1
    clear_for: 1
    notify: [hook]
`, dir, targetID, targetID)
		if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("target-one")
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	first := rt.Assignments[0]
	app.Round(context.Background(), first, model.Round{
		SeriesKey: first.SeriesKey, ScheduledAt: time.Now().UTC().Truncate(time.Second),
		Sent: 2, Received: 0, DurationMS: 5,
	})
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", first.SeriesKey); st == nil || st.State != "firing" {
		t.Fatalf("expected initial firing state: %+v", st)
	}
	realPrune := app.hooks.pruneAlertStates
	pruneCalls := 0
	app.hooks.pruneAlertStates = func(ctx context.Context, keepRules, keepSeries map[string]bool) (int64, error) {
		pruneCalls++
		if pruneCalls == 1 {
			return 0, errors.New("prune injected failure")
		}
		return realPrune(ctx, keepRules, keepSeries)
	}
	write("target-two")
	rctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	err = app.Reload(rctx)
	cancel()
	if err == nil || !strings.Contains(err.Error(), "prune injected failure") {
		t.Fatalf("reload prune failure not reported: %v", err)
	}
	var prunePending *ReloadPruneError
	if !errors.Is(err, ErrReloadPrunePending) || !errors.As(err, &prunePending) || prunePending.Err == nil {
		t.Fatalf("reload prune failure not classified as applied with pending retry: %v", err)
	}
	if got := app.currentRuntime().Targets[0].ID; got != "target-two" {
		t.Fatalf("reload was not applied: %q", got)
	}
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", first.SeriesKey); st == nil {
		t.Fatal("injected prune failure unexpectedly removed state")
	}
	app.retryAlertPrune(context.Background())
	if pruneCalls != 2 {
		t.Fatalf("prune retry calls = %d, want 2", pruneCalls)
	}
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", first.SeriesKey); st != nil {
		t.Fatalf("prune retry left obsolete state: %+v", st)
	}
	if app.runtime.pruneRetry.Load() {
		t.Fatal("prune retry flag was not cleared")
	}
}

func TestAlertOlderFailureBarrierPreservesAccumulation(t *testing.T) {
	dataDir := t.TempDir()
	rt := testConfig(t, dataDir, `
targets:
  - id: edge
    title: Edge
    group: Core/Routers
    host: 192.0.2.1
    probes: [icmp]
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    on:
      groups: ["Core/*"]
    conditions:
      - {field: loss_pct, op: gte, value: 50}
    for: 2
    clear_for: 1
    notify: [hook]
`)
	app, err := New("test.yaml", rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	fixedNow := time.Now().UTC().Truncate(time.Second)
	app.now = func() time.Time { return fixedNow }

	a := rt.Assignments[0]
	r1At := fixedNow.Add(-20 * time.Second)
	r2At := fixedNow.Add(-10 * time.Second)
	evaluator := &scheduledFailEvaluator{inner: app.alerts, failAt: r1At}
	app.alerts = evaluator
	r1 := model.Round{SeriesKey: a.SeriesKey, ScheduledAt: r1At, Sent: 2, Received: 0, DurationMS: 5}
	r2 := model.Round{SeriesKey: a.SeriesKey, ScheduledAt: r2At, Sent: 2, Received: 0, DurationMS: 5}
	if _, err := app.ingest(context.Background(), []model.Round{r1, r2}); err != nil {
		t.Fatal(err)
	}
	if got := evaluator.callCount(); got != 1 {
		t.Fatalf("newer round evaluated despite older round failure: calls=%d", got)
	}
	if wm, err := app.store.GetAlertWatermark(context.Background(), "loss-high", a.SeriesKey); err != nil || wm != 0 {
		t.Fatalf("watermark advanced past failed earliest round: wm=%d err=%v", wm, err)
	}
	if st, err := app.store.GetAlertState(context.Background(), "loss-high", a.SeriesKey); err != nil || st != nil {
		t.Fatalf("unexpected state before retry: %+v err=%v", st, err)
	}
	pending, err := app.store.PendingAlertRounds(context.Background(), fixedNow.Add(10*time.Second), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(r1At) || pending[0].Attempts != 1 {
		t.Fatalf("pending barrier round not preserved for retry: %+v", pending)
	}

	fixedNow = fixedNow.Add(10 * time.Second)
	app.processPendingAlerts(context.Background())
	if got := evaluator.callCount(); got != 3 {
		t.Fatalf("retry did not evaluate R1 and then R2: calls=%d", got)
	}
	st, err := app.store.GetAlertState(context.Background(), "loss-high", a.SeriesKey)
	if err != nil || st == nil || st.State != "firing" || st.FailCount != 2 {
		t.Fatalf("R1 was not accumulated with R2: %+v err=%v", st, err)
	}
	if wm, err := app.store.GetAlertWatermark(context.Background(), "loss-high", a.SeriesKey); err != nil || wm != r2At.Unix() {
		t.Fatalf("final watermark = %d err=%v, want %d", wm, err, r2At.Unix())
	}
	if pending, err := app.store.PendingAlertRounds(context.Background(), fixedNow.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("queue not drained: %+v err=%v", pending, err)
	}
	entries, err := app.store.PendingOutbox(context.Background(), fixedNow.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Event != "firing" {
		t.Fatalf("expected one firing notification: %+v", entries)
	}
}

func TestQueuedAlertRetryBypassesFreshness(t *testing.T) {
	dataDir := t.TempDir()
	rt := testConfig(t, dataDir, `
targets:
  - id: edge
    title: Edge
    group: Core/Routers
    host: 192.0.2.1
    probes: [icmp]
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    conditions:
      - {field: loss_pct, op: gte, value: 50}
    for: 1
    clear_for: 1
    notify: [hook]
`)
	rt.Server.Freshness = 30 * time.Second
	app, err := New("test.yaml", rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	fixedNow := time.Now().UTC().Truncate(time.Second)
	app.now = func() time.Time { return fixedNow }
	flaky := &flakyEvaluator{inner: app.alerts, fail: true}
	app.alerts = flaky

	a := rt.Assignments[0]
	round := model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: fixedNow, Sent: 2, Received: 0, DurationMS: 5,
	}
	if _, err := app.ingest(context.Background(), []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	if st, err := app.store.GetAlertState(context.Background(), "loss-high", a.SeriesKey); err != nil || st != nil {
		t.Fatalf("unexpected state after failed first evaluation: %+v err=%v", st, err)
	}

	// Retry a minute later, well past the 30s freshness window. The round was
	// admitted while fresh, so queue compensation must still evaluate it.
	fixedNow = fixedNow.Add(time.Minute)
	flaky.fail = false
	app.processPendingAlerts(context.Background())
	if flaky.calls != 2 {
		t.Fatalf("queued retry calls = %d, want 2", flaky.calls)
	}
	st, err := app.store.GetAlertState(context.Background(), "loss-high", a.SeriesKey)
	if err != nil || st == nil || st.State != "firing" {
		t.Fatalf("queued retry was dropped by freshness: %+v err=%v", st, err)
	}
	if pending, err := app.store.PendingAlertRounds(context.Background(), fixedNow.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("queue not drained after retry: %+v err=%v", pending, err)
	}
	entries, err := app.store.PendingOutbox(context.Background(), fixedNow.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Event != "firing" {
		t.Fatalf("missing firing notification after retry: %+v", entries)
	}
}

func TestServerIngestAdmitsOnlyFreshRoundsToAlertQueue(t *testing.T) {
	dataDir := t.TempDir()
	rt := testConfig(t, dataDir, `
targets:
  - id: edge
    title: Edge
    group: Core/Routers
    host: 192.0.2.1
    probes: [icmp]
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    conditions:
      - {field: loss_pct, op: gte, value: 50}
    for: 1
    clear_for: 1
    notify: [hook]
`)
	rt.Server.Freshness = 30 * time.Second
	app, err := New("test.yaml", rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	fixedNow := time.Now().UTC().Truncate(time.Second)
	app.now = func() time.Time { return fixedNow }
	a := rt.Assignments[0]
	stale := model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: fixedNow.Add(-90 * time.Second),
		Sent: 2, Received: 0, DurationMS: 5,
	}
	res, err := app.ingest(context.Background(), []model.Round{stale})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 1 {
		t.Fatalf("stale round should still be stored as history: %+v", res)
	}
	if st, err := app.store.GetAlertState(context.Background(), "loss-high", a.SeriesKey); err != nil || st != nil {
		t.Fatalf("stale submitted round created alert state: %+v err=%v", st, err)
	}
	if entries, err := app.store.PendingOutbox(context.Background(), fixedNow.Add(time.Hour), 10); err != nil || len(entries) != 0 {
		t.Fatalf("stale submitted round created notification: %+v err=%v", entries, err)
	}
}

func TestReloadAndPruneRetryShareLifecycleLock(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	write := func(targetID string) {
		doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
  freshness: 10m
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: %s
    title: %s
    host: 127.0.0.1
    probes: [icmp]
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:1/hook
alerts:
  - name: loss-high
    conditions:
      - {field: loss_pct, op: gte, value: 50}
    for: 1
    clear_for: 1
    notify: [hook]
`, dir, targetID, targetID)
		if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("target-one")
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	app.hooks.scheduleUpdate = func(context.Context, []model.Assignment) error { return nil }
	first := rt.Assignments[0]
	app.Round(context.Background(), first, model.Round{
		SeriesKey: first.SeriesKey, ScheduledAt: time.Now().UTC().Truncate(time.Second),
		Sent: 2, Received: 0, DurationMS: 5,
	})
	if st, _ := app.store.GetAlertState(context.Background(), "loss-high", first.SeriesKey); st == nil || st.State != "firing" {
		t.Fatalf("expected initial firing state: %+v", st)
	}

	realPrune := app.hooks.pruneAlertStates
	var mu sync.Mutex
	var pruneCalls int
	var keepCalls []map[string]bool
	retryEntered := make(chan struct{})
	releaseRetry := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseRetry) }) }
	defer release()
	app.hooks.pruneAlertStates = func(ctx context.Context, keepRules, keepSeries map[string]bool) (int64, error) {
		mu.Lock()
		pruneCalls++
		call := pruneCalls
		cp := make(map[string]bool, len(keepSeries))
		for k, v := range keepSeries {
			cp[k] = v
		}
		keepCalls = append(keepCalls, cp)
		mu.Unlock()
		switch call {
		case 1:
			return 0, errors.New("initial reload prune failure")
		case 2:
			close(retryEntered)
			<-releaseRetry
			return realPrune(ctx, keepRules, keepSeries)
		case 3:
			return 0, errors.New("second reload prune failure")
		default:
			return realPrune(ctx, keepRules, keepSeries)
		}
	}

	write("target-two")
	rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	err = app.Reload(rctx)
	cancel()
	if err == nil || !errors.Is(err, ErrReloadPrunePending) {
		t.Fatalf("reload prune failure not classified: %v", err)
	}
	var prunePending *ReloadPruneError
	if !errors.As(err, &prunePending) || prunePending.Err == nil {
		t.Fatalf("reload error is not ReloadPruneError: %v", err)
	}
	if got := app.currentRuntime().Targets[0].ID; got != "target-two" {
		t.Fatalf("reload not applied before prune failure: %q", got)
	}
	if !app.runtime.pruneRetry.Load() {
		t.Fatal("prune retry flag not set after reload prune failure")
	}
	twoKey := app.currentRuntime().Assignments[0].SeriesKey

	retryDone := make(chan struct{})
	go func() {
		app.retryAlertPrune(context.Background())
		close(retryDone)
	}()
	<-retryEntered

	realSchedule := app.hooks.scheduleUpdate
	reloadScheduled := make(chan struct{})
	var scheduleOnce sync.Once
	app.hooks.scheduleUpdate = func(ctx context.Context, assignments []model.Assignment) error {
		scheduleOnce.Do(func() { close(reloadScheduled) })
		return realSchedule(ctx, assignments)
	}
	write("target-three")
	reloadDone := make(chan error, 1)
	go func() {
		reloadDone <- app.Reload(context.Background())
	}()
	select {
	case <-reloadScheduled:
		t.Fatal("reload applied while prune retry held the lifecycle lock")
	case <-time.After(100 * time.Millisecond):
	}
	if got := app.currentRuntime().Targets[0].ID; got != "target-two" {
		t.Fatalf("runtime changed during in-flight prune retry: %q", got)
	}
	release()
	<-retryDone
	err = <-reloadDone
	if err == nil || !errors.Is(err, ErrReloadPrunePending) {
		t.Fatalf("second reload prune failure not classified: %v", err)
	}
	if got := app.currentRuntime().Targets[0].ID; got != "target-three" {
		t.Fatalf("second reload not applied: %q", got)
	}
	if !app.runtime.pruneRetry.Load() {
		t.Fatal("concurrent reload prune failure flag was lost")
	}
	threeKey := app.currentRuntime().Assignments[0].SeriesKey
	mu.Lock()
	calls := pruneCalls
	copies := append([]map[string]bool(nil), keepCalls...)
	mu.Unlock()
	if calls != 3 {
		t.Fatalf("prune calls = %d, want 3", calls)
	}
	if !copies[1][twoKey] || copies[1][threeKey] {
		t.Fatalf("prune retry used wrong keep set: %+v", copies[1])
	}
	if !copies[2][threeKey] || copies[2][twoKey] {
		t.Fatalf("second reload prune used wrong keep set: %+v", copies[2])
	}
}

func TestAppRunAbnormalExitWaitsForReloadBeforeClosingStore(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	doc := fmt.Sprintf(`
server:
  listen: "not-a-valid-listen-address"
  data_dir: %q
  freshness: 10m
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: loop
    title: loop
    host: 127.0.0.1
    probes: [icmp]
`, dir)
	if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })

	pruneEntered := make(chan struct{})
	releasePrune := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releasePrune) }) }
	var pruneEnteredOnce sync.Once
	app.hooks.pruneAlertStates = func(ctx context.Context, _ map[string]bool, _ map[string]bool) (int64, error) {
		pruneEnteredOnce.Do(func() { close(pruneEntered) })
		<-ctx.Done()
		<-releasePrune
		return 0, ctx.Err()
	}

	reloadCtx, reloadCancel := context.WithCancel(context.Background())
	var reloadWG sync.WaitGroup
	// Never let a failed assertion leave the blocked reload or the app cleanup
	// waiting on the hook forever.
	defer func() {
		reloadCancel()
		release()
		reloadWG.Wait()
	}()
	reloadWG.Add(1)
	reloadDone := make(chan error, 1)
	go func() {
		defer reloadWG.Done()
		reloadDone <- app.Reload(reloadCtx)
	}()
	select {
	case <-pruneEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("reload did not reach prune")
	}

	hookEntered := make(chan struct{})
	hookStoreOpen := make(chan error, 1)
	app.SetBeforeClose(func() {
		close(hookEntered)
		reloadCancel()
		reloadWG.Wait()
		hookStoreOpen <- app.store.DB().PingContext(context.Background())
	})

	runDone := make(chan error, 1)
	go func() { runDone <- app.Run(context.Background()) }()
	select {
	case <-hookEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("App.Run did not invoke the before-close hook on listener failure")
	}
	select {
	case err := <-runDone:
		t.Fatalf("App.Run returned while reload still held the store: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := app.store.DB().PingContext(context.Background()); err != nil {
		t.Fatalf("store closed before reload finished: %v", err)
	}
	select {
	case err := <-reloadDone:
		t.Fatalf("reload finished before prune release: %v", err)
	default:
	}
	release()
	if err := <-reloadDone; err == nil {
		t.Fatal("reload should observe its canceled context")
	}
	select {
	case err := <-hookStoreOpen:
		if err != nil {
			t.Fatalf("store was already closed inside before-close hook: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("before-close hook did not finish")
	}
	select {
	case err := <-runDone:
		if err == nil {
			t.Fatal("Run unexpectedly succeeded with an invalid listen address")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("App.Run did not return after reload finished")
	}
	if err := app.store.DB().PingContext(context.Background()); err == nil {
		t.Fatal("store remained open after App.Run returned")
	}
}

func getBody(t *testing.T, url string, wantStatus int) string {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus {
		t.Fatalf("GET %s status = %d, want %d; body=%s", url, resp.StatusCode, wantStatus, string(b))
	}
	return string(b)
}

func getJSON(t *testing.T, url string, wantStatus int, dst any) {
	t.Helper()
	body := getBody(t, url, wantStatus)
	if err := json.Unmarshal([]byte(body), dst); err != nil {
		t.Fatalf("decode %s: %v; body=%s", url, err, body)
	}
}

type blockedReload struct {
	pruneEntered chan struct{}
	releaseCh    chan struct{}
	releaseOnce  sync.Once
	cancel       context.CancelFunc
	wg           sync.WaitGroup
	done         chan error
}

func (b *blockedReload) release() {
	b.releaseOnce.Do(func() { close(b.releaseCh) })
}

func (b *blockedReload) stop() {
	b.cancel()
	b.release()
	b.wg.Wait()
}

// startBlockedReload parks a Reload call in the series-registration seam
// before it takes the alert lifecycle locks, holding no store transaction but
// keeping the lifecycle lock until the context is canceled and the release
// channel is closed. It is always cleaned up before app.Close.
func startBlockedReload(t *testing.T, app *App) *blockedReload {
	t.Helper()
	b := &blockedReload{
		pruneEntered: make(chan struct{}),
		releaseCh:    make(chan struct{}),
		done:         make(chan error, 1),
	}
	var enteredOnce sync.Once
	app.hooks.registerSeries = func(ctx context.Context, _ []model.Assignment) error {
		enteredOnce.Do(func() { close(b.pruneEntered) })
		<-ctx.Done()
		<-b.releaseCh
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.done <- app.Reload(ctx)
	}()
	select {
	case <-b.pruneEntered:
	case <-time.After(3 * time.Second):
		b.stop()
		t.Fatal("reload did not reach series registration")
	}
	t.Cleanup(b.stop)
	return b
}

func TestAppRunTLSFailureWaitsForReloadBeforeClosingStore(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
  freshness: 10m
  tls_cert: %q
  tls_key: %q
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: loop
    title: loop
    host: 127.0.0.1
    probes: [icmp]
`, dir, filepath.Join(dir, "missing-cert.pem"), filepath.Join(dir, "missing-key.pem"))
	if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	reload := startBlockedReload(t, app)

	hookEntered := make(chan struct{})
	hookStoreOpen := make(chan error, 1)
	app.SetBeforeClose(func() {
		close(hookEntered)
		reload.cancel()
		reload.wg.Wait()
		hookStoreOpen <- app.store.DB().PingContext(context.Background())
	})

	runDone := make(chan error, 1)
	go func() { runDone <- app.Run(context.Background()) }()
	select {
	case <-hookEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("App.Run did not invoke the before-close hook on TLS failure")
	}
	select {
	case err := <-runDone:
		t.Fatalf("App.Run returned while reload still held the store: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := app.store.DB().PingContext(context.Background()); err != nil {
		t.Fatalf("store closed before reload finished: %v", err)
	}
	reload.release()
	select {
	case err := <-runDone:
		if err == nil || !strings.Contains(err.Error(), "load TLS certificate") {
			t.Fatalf("Run error = %v, want TLS load failure", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("App.Run did not return after TLS failure")
	}
	select {
	case err := <-hookStoreOpen:
		if err != nil {
			t.Fatalf("store was already closed inside before-close hook: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("before-close hook did not finish")
	}
	if err := app.store.DB().PingContext(context.Background()); err == nil {
		t.Fatal("store remained open after TLS startup failure")
	}
}

func TestAppRunContextCancelWaitsForReloadBeforeClosingStore(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	doc := fmt.Sprintf(`
server:
  listen: "127.0.0.1:0"
  data_dir: %q
  freshness: 10m
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 30s
targets:
  - id: loop
    title: loop
    host: 127.0.0.1
    probes: [icmp]
`, dir)
	if err := os.WriteFile(cfgPath, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	rt, err := config.LoadFile(cfgPath, config.ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(cfgPath, rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	reload := startBlockedReload(t, app)

	hookEntered := make(chan struct{})
	hookStoreOpen := make(chan error, 1)
	app.SetBeforeClose(func() {
		close(hookEntered)
		reload.cancel()
		reload.wg.Wait()
		hookStoreOpen <- app.store.DB().PingContext(context.Background())
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- app.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-hookEntered:
	case err := <-runDone:
		if err != nil {
			t.Fatalf("App.Run returned before hook with error: %v", err)
		}
		t.Fatal("App.Run returned before before-close hook")
	case <-time.After(3 * time.Second):
		t.Fatal("App.Run did not invoke the before-close hook on context cancellation")
	}
	select {
	case err := <-runDone:
		t.Fatalf("App.Run returned while reload still held the store: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := app.store.DB().PingContext(context.Background()); err != nil {
		t.Fatalf("store closed before reload finished: %v", err)
	}
	reload.release()
	select {
	case err := <-runDone:
		if err != nil {
			t.Fatalf("Run returned error on graceful shutdown: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("App.Run did not return after context cancellation")
	}
	select {
	case err := <-hookStoreOpen:
		if err != nil {
			t.Fatalf("store was already closed inside before-close hook: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("before-close hook did not finish")
	}
	if err := app.store.DB().PingContext(context.Background()); err == nil {
		t.Fatal("store remained open after graceful shutdown")
	}
}

func TestAlertCompletionLogDistinguishesMissingFromSuperseded(t *testing.T) {
	dataDir := t.TempDir()
	rt := testConfig(t, dataDir, `
targets:
  - id: edge
    title: Edge
    group: Core/Routers
    host: 192.0.2.1
    probes: [icmp]
`)
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	app, err := New("test.yaml", rt, "test", logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ctx := context.Background()
	a := rt.Assignments[0]
	at := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Second)
	round := model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: at,
		Sent: 2, Received: 0, DurationMS: 5,
	}
	if res, err := app.store.IngestRounds(ctx, []model.Round{round}); err != nil || len(res.Inserted) != 1 {
		t.Fatalf("ingest: %+v err=%v", res, err)
	}
	pending, err := app.store.PendingAlertRounds(ctx, time.Now().UTC().Add(time.Hour), 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending = %+v err=%v", pending, err)
	}
	missingPr := pending[0]
	// Simulate maintenance removing the queue row before completion.
	if applied, err := app.store.CompleteAlertRound(ctx, a.SeriesKey, at, missingPr.Generation); err != nil || !applied {
		t.Fatalf("remove pending row: applied=%v err=%v", applied, err)
	}
	logBuf.Reset()
	if !app.evaluatePendingAlertRound(ctx, app.currentAlertConfig(), missingPr) {
		t.Fatal("missing queue row must not stall alert evaluation")
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "alert evaluation completion skipped: pending row removed") {
		t.Fatalf("missing completion not logged accurately: %s", logs)
	}
	if strings.Contains(logs, "superseded by newer enqueue") {
		t.Fatalf("missing completion mislabeled as superseded: %s", logs)
	}

	supersededAt := at.Add(time.Minute)
	supersededRound := round
	supersededRound.ScheduledAt = supersededAt
	if _, err := app.store.IngestRounds(ctx, []model.Round{supersededRound}); err != nil {
		t.Fatal(err)
	}
	pending, err = app.store.PendingAlertRounds(ctx, time.Now().UTC().Add(time.Hour), 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("superseded pending = %+v err=%v", pending, err)
	}
	supersededPr := pending[0]
	// A duplicate ingest resets the row with a new generation while the older
	// evaluation still holds the generation it loaded.
	if dup, err := app.store.IngestRounds(ctx, []model.Round{supersededRound}); err != nil || dup.Duplicates != 1 {
		t.Fatalf("duplicate ingest: %+v err=%v", dup, err)
	}
	logBuf.Reset()
	if !app.evaluatePendingAlertRound(ctx, app.currentAlertConfig(), supersededPr) {
		t.Fatal("superseded queue row must not stall alert evaluation")
	}
	logs = logBuf.String()
	if !strings.Contains(logs, "alert evaluation completion superseded by newer enqueue") {
		t.Fatalf("superseded completion not logged accurately: %s", logs)
	}
	if strings.Contains(logs, "pending row removed") {
		t.Fatalf("superseded completion mislabeled as removed: %s", logs)
	}
	if pending, err := app.store.PendingAlertRounds(ctx, time.Now().UTC().Add(time.Hour), 10); err != nil || len(pending) != 1 || pending[0].Generation != supersededPr.Generation+1 {
		t.Fatalf("reset queue row was not preserved: %+v err=%v", pending, err)
	}
}

func TestServerSkipsAlertQueueWithoutRules(t *testing.T) {
	dataDir := t.TempDir()
	rt := testConfig(t, dataDir, `
targets:
  - id: edge
    title: Edge
    group: Core/Routers
    host: 192.0.2.1
    probes: [icmp]
`)
	app, err := New("test.yaml", rt, "test", testLogger())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	fixedNow := time.Now().UTC().Truncate(time.Second)
	app.now = func() time.Time { return fixedNow }
	a := rt.Assignments[0]
	round := model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: fixedNow, Sent: 2, Received: 0, DurationMS: 5,
	}
	if res, err := app.ingestRounds(context.Background(), []model.Round{round}, false); err != nil || len(res.Inserted) != 1 {
		t.Fatalf("ingest without rules: %+v err=%v", res, err)
	}
	pending, err := app.store.PendingAlertRounds(context.Background(), fixedNow.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 0 {
		t.Fatalf("rounds queued for alerts without any rules: %+v", pending)
	}
}
