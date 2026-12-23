package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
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
	if !strings.Contains(home, "Edge Router") || !strings.Contains(home, "监控总览") {
		t.Fatalf("home page does not contain target/group data")
	}
	if !strings.Contains(home, "最近通知投递") {
		t.Fatalf("home page should show queued alert notification state")
	}
	target := getBody(t, ts.URL+"/target/edge-router?probe=icmp", http.StatusOK)
	if !strings.Contains(target, "chart-panel") || !strings.Contains(target, "data-series-key=\""+a.SeriesKey+"\"") {
		t.Fatalf("target page missing chart data attributes")
	}
	if !strings.Contains(target, "loss-high") {
		t.Fatalf("target page missing alert record")
	}
	js := getBody(t, ts.URL+"/static/app.js", http.StatusOK)
	if !strings.Contains(js, "/api/v1/series") {
		t.Fatal("embedded app.js not served")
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
	resp, _ := post("", agentproto.SyncRequest{Protocol: agentproto.ProtocolVersion, AgentID: "edge1"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token status = %d", resp.StatusCode)
	}
	resp, _ = post("wrong-token", agentproto.SyncRequest{Protocol: agentproto.ProtocolVersion, AgentID: "edge1"})
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token status = %d", resp.StatusCode)
	}
	resp, _ = post(token1, agentproto.SyncRequest{Protocol: agentproto.ProtocolVersion, AgentID: "edge2"})
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("token/agent mismatch status = %d", resp.StatusCode)
	}
	resp, _ = post(token1, agentproto.SyncRequest{Protocol: 999, AgentID: "edge1"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad protocol status = %d", resp.StatusCode)
	}

	// Authorized empty sync fetches only this agent's assignment.
	resp, raw := post(token1, agentproto.SyncRequest{Protocol: agentproto.ProtocolVersion, AgentID: "edge1", Version: "test"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sync status = %d body=%s", resp.StatusCode, raw)
	}
	var syncResp agentproto.SyncResponse
	if err := json.Unmarshal(raw, &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.Protocol != agentproto.ProtocolVersion || syncResp.ServerTime.IsZero() || len(syncResp.Config) != 1 {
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
	resp, raw = post(token1, agentproto.SyncRequest{Protocol: agentproto.ProtocolVersion, AgentID: "edge1", Results: []agentproto.Round{wire}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("upload status = %d body=%s", resp.StatusCode, raw)
	}
	if err := json.Unmarshal(raw, &syncResp); err != nil {
		t.Fatal(err)
	}
	if syncResp.Accepted != 1 || syncResp.Duplicates != 0 || len(syncResp.Rejected) != 0 {
		t.Fatalf("first upload accounting: %+v", syncResp)
	}
	resp, raw = post(token1, agentproto.SyncRequest{Protocol: agentproto.ProtocolVersion, AgentID: "edge1", Results: []agentproto.Round{wire}})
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
	resp, raw = post(token1, agentproto.SyncRequest{Protocol: agentproto.ProtocolVersion, AgentID: "edge1", Results: []agentproto.Round{foreign}})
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
