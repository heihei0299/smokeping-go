package web

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
	"github.com/heihei0299/smokeping-go/internal/web/views"
)

func TestTargetPageShellStartupParamsAndAPI(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "target-detail.db"), storage.Retention{
		Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	probe := model.ProbeSpec{
		Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4,
		Samples: 5, Interval: time.Minute, PayloadSize: 56,
	}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Targets = []model.TargetSpec{
		{ID: "alpha", Title: "Alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}},
		{ID: "empty", Title: "Empty", Group: "Test", Host: "192.0.2.2"},
	}
	assignment := model.AssignmentFor(rt.Targets[0], probe)
	rt.Assignments = []model.Assignment{assignment}
	p := settings.DefaultPresentation()
	p.Detail.UnisonTolerance = 3
	p.Detail.Ranges = []settings.DetailRange{
		{Description: "Last 6 Hours", Range: 6 * time.Hour},
		{Description: "Last 45 Days", Range: 45 * 24 * time.Hour},
	}
	rt.Presentation = p
	s := New(Deps{Store: store, Config: func() *contract.Snapshot { return rt }, Version: "test", Logger: testLogger()})
	if err := store.RegisterAssignments(t.Context(), []model.Assignment{assignment}); err != nil {
		t.Fatal(err)
	}
	scheduled := time.Now().UTC().Add(-time.Minute).Truncate(time.Minute)
	if _, err := store.IngestRounds(t.Context(), []model.Round{{
		SeriesKey: assignment.SeriesKey, ScheduledAt: scheduled,
		Sent: 5, Received: 5, RTTMinUS: 1000, RTTMedianUS: 2000,
		RTTAvgUS: 2000, RTTMaxUS: 3000, Resolved: "192.0.2.1",
	}}); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(s, http.MethodGet, "/target/alpha", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("target status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="app" data-page="target" data-target-id="alpha" data-probe="icmp"`,
		`data-series-key="` + assignment.SeriesKey + `"`,
		`data-presentation="`,
		`type="module" src="/static/dist/assets/`,
		`rel="stylesheet" href="/static/app.css`,
		`rel="modulepreload"`,
		`<link rel="preload" as="fetch" href="/api/v1/targets/alpha" crossorigin="anonymous">`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("target shell missing %q", want)
		}
	}
	for _, absent := range []string{`id="detail-ranges"`, `id="chart-panel"`, `name="probe"`, `src="/static/app.js"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("target shell still contains client markup %q", absent)
		}
	}

	for _, path := range []string{
		"/target/alpha?probe=missing",
		"/target/does-not-exist",
		"/target/empty",
	} {
		if rec := doRequest(s, http.MethodGet, path, nil, "", "", false); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
		}
	}

	apiRec := doRequest(s, http.MethodGet, "/api/v1/targets/alpha", nil, "", "", false)
	if apiRec.Code != http.StatusOK {
		t.Fatalf("target API status = %d body=%s", apiRec.Code, apiRec.Body.String())
	}
	var payload struct {
		Target struct {
			ID          string `json:"id"`
			StatusClass string `json:"status_class"`
			Series      []struct {
				SeriesKey   string `json:"series_key"`
				StatusClass string `json:"status_class"`
				Status      string `json:"status"`
			} `json:"series"`
		} `json:"target"`
		Alerts       []views.AlertRecord     `json:"alerts"`
		DetailRanges []views.DetailRangeView `json:"detail_ranges"`
		Freshness    int64                   `json:"freshness_seconds"`
		GeneratedAt  time.Time               `json:"generated_at"`
	}
	if err := json.Unmarshal(apiRec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode target API: %v", err)
	}
	if payload.Target.ID != "alpha" || payload.Target.StatusClass == "" {
		t.Fatalf("target payload = %+v", payload.Target)
	}
	if len(payload.Target.Series) != 1 || payload.Target.Series[0].SeriesKey != assignment.SeriesKey ||
		payload.Target.Series[0].StatusClass == "" || payload.Target.Series[0].Status == "" {
		t.Fatalf("target series payload = %+v", payload.Target.Series)
	}
	if len(payload.DetailRanges) != 2 || payload.DetailRanges[0].Description != "Last 6 Hours" ||
		payload.DetailRanges[0].RangeSeconds != 21600 ||
		payload.DetailRanges[1].RangeSeconds != 3888000 {
		t.Fatalf("detail ranges payload = %+v", payload.DetailRanges)
	}
	if payload.Alerts == nil {
		t.Fatal("alerts JSON is null, want an array")
	}
	if payload.Freshness <= 0 || payload.GeneratedAt.IsZero() {
		t.Fatalf("metadata freshness=%d generated_at=%v", payload.Freshness, payload.GeneratedAt)
	}

	for _, path := range []string{"/api/v1/targets/does-not-exist", "/api/v1/targets/empty"} {
		if rec := doRequest(s, http.MethodGet, path, nil, "", "", false); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
		}
	}
}

func TestTargetDetailAPIInternalErrorAndRateLimit(t *testing.T) {
	ret := storage.Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "target-detail-errors.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Targets = []model.TargetSpec{{ID: "alpha", Title: "Alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}}
	rt.Assignments = []model.Assignment{model.AssignmentFor(rt.Targets[0], probe)}
	s := New(Deps{Store: store, Config: func() *contract.Snapshot { return rt }, Version: "test", Logger: testLogger()})

	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	failed := doRequest(s, http.MethodGet, "/api/v1/targets/alpha", nil, "", "", false)
	if failed.Code != http.StatusInternalServerError {
		t.Fatalf("closed-store target API status = %d, want 500 body=%s", failed.Code, failed.Body.String())
	}

	store2, err := storage.Open(filepath.Join(t.TempDir(), "target-detail-ratelimit.db"), ret)
	if err != nil {
		t.Fatalf("open second store: %v", err)
	}
	t.Cleanup(func() { _ = store2.Close() })
	s2 := New(Deps{Store: store2, Config: func() *contract.Snapshot { return rt }, Version: "test", Logger: testLogger()})
	s2.readLimiter = httplimit.NewKeyedLimiter(1, 1)
	if rec := doRequest(s2, http.MethodGet, "/api/v1/targets/alpha", nil, "", "", false); rec.Code != http.StatusOK {
		t.Fatalf("first target API status = %d body=%s", rec.Code, rec.Body.String())
	}
	limited := doRequest(s2, http.MethodGet, "/api/v1/targets/alpha", nil, "", "", false)
	if limited.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited target API status = %d, want 429", limited.Code)
	}
	if limited.Header().Get("Retry-After") == "" {
		t.Fatal("rate-limited target API response missing Retry-After")
	}
}
