package web

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

type smokePoint struct {
	Time    int64      `json:"t"`
	SmokeUS []*float64 `json:"smoke_us"`
	UptimeS *int64     `json:"uptime_s"`
	HasData bool       `json:"has_data"`
	LossPct *float64   `json:"loss_pct"`
}

func TestSeriesAndGraphAPIReturnSmokeAndUptime(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "smoke.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 3, Interval: time.Minute}
	a := model.AssignmentFor(model.TargetSpec{ID: "alpha", Title: "alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	rt.Assignments = []model.Assignment{a}
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})
	if err := store.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rounds := []model.Round{
		{SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 3, Received: 2, RTTMinUS: 1000, RTTMaxUS: 3000, RTTMedianUS: 2000, RTTAvgUS: 2000, PingsUS: []uint32{1000, 3000}, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Minute), Sent: 3, Received: 3, RTTMinUS: 2000, RTTMaxUS: 6000, RTTMedianUS: 4000, RTTAvgUS: 4000, PingsUS: []uint32{2000, 4000, 6000}, Resolved: "192.0.2.2"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(2 * time.Minute), Sent: 3, Received: 0, Resolved: "192.0.2.2"},
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}

	from := url.QueryEscape(base.Format(time.RFC3339))
	to := url.QueryEscape(base.Add(3 * time.Minute).Format(time.RFC3339))
	check := func(label string, points []smokePoint) {
		t.Helper()
		if len(points) != 3 {
			t.Fatalf("%s: got %d points, want 3", label, len(points))
		}
		wantSmoke := [][]*float64{
			{ptrFloat(1000), ptrFloat(3000), nil},
			{ptrFloat(2000), ptrFloat(4000), ptrFloat(6000)},
			nil,
		}
		for i := range wantSmoke {
			got := points[i].SmokeUS
			if wantSmoke[i] == nil {
				if got != nil {
					t.Fatalf("%s: point %d smoke = %v, want omitted", label, i, got)
				}
			} else {
				if len(got) != 3 {
					t.Fatalf("%s: point %d smoke = %v, want 3 ranks", label, i, got)
				}
				for j := range wantSmoke[i] {
					if wantSmoke[i][j] == nil {
						if got[j] != nil {
							t.Fatalf("%s: point %d rank %d = %v, want null", label, i, j, *got[j])
						}
						continue
					}
					if got[j] == nil || math.Abs(*got[j]-*wantSmoke[i][j]) > 1e-9 {
						t.Fatalf("%s: point %d rank %d = %v, want %v", label, i, j, got[j], *wantSmoke[i][j])
					}
				}
			}
		}
		wantUptime := []*int64{ptrInt(0), ptrInt(0), ptrInt(60)}
		for i := range wantUptime {
			if points[i].UptimeS == nil || *points[i].UptimeS != *wantUptime[i] {
				t.Fatalf("%s: point %d uptime = %v, want %d", label, i, points[i].UptimeS, *wantUptime[i])
			}
		}
	}

	seriesRec := doRequest(s, http.MethodGet, "/api/v1/series?series_key="+a.SeriesKey+"&from="+from+"&to="+to+"&step=1m", nil, "", "", false)
	if seriesRec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", seriesRec.Code, seriesRec.Body.String())
	}
	var seriesPayload struct {
		Samples int          `json:"samples"`
		Points  []smokePoint `json:"points"`
	}
	if err := json.Unmarshal(seriesRec.Body.Bytes(), &seriesPayload); err != nil {
		t.Fatalf("decode series: %v", err)
	}
	if seriesPayload.Samples != 3 {
		t.Fatalf("series samples = %d, want 3", seriesPayload.Samples)
	}
	check("series", seriesPayload.Points)

	graphRec := doRequest(s, http.MethodGet, "/api/v1/graph?series_key="+a.SeriesKey+"&from="+from+"&to="+to+"&step=1m", nil, "", "", false)
	if graphRec.Code != http.StatusOK {
		t.Fatalf("graph status = %d body=%s", graphRec.Code, graphRec.Body.String())
	}
	var graphPayload struct {
		Series []struct {
			SampleCount int          `json:"samples"`
			Points      []smokePoint `json:"points"`
		} `json:"series"`
	}
	if err := json.Unmarshal(graphRec.Body.Bytes(), &graphPayload); err != nil {
		t.Fatalf("decode graph: %v", err)
	}
	if len(graphPayload.Series) != 1 || graphPayload.Series[0].SampleCount != 3 {
		t.Fatalf("unexpected graph payload: %+v", graphPayload)
	}
	check("graph", graphPayload.Series[0].Points)
}

func TestSmokeBudgetDropsOnlySmokeWhenExceeded(t *testing.T) {
	points := make([]model.Point, 2000)
	for i := range points {
		smoke := make([]*float64, 31)
		for j := range smoke {
			smoke[j] = ptrFloat(float64(i + j))
		}
		points[i].SmokeUS = smoke
		points[i].HasData = true
		points[i].LossPct = ptrFloat(1)
	}
	if got := countSmoke(points); got != 62000 || got <= maxSmokeValues {
		t.Fatalf("countSmoke = %d, want 62000 above cap %d", got, maxSmokeValues)
	}
	// This is the exact degradation applied by both handlers after the count
	// check: only smoke is dropped; the remaining point fields are untouched.
	clearSmoke(points)
	if got := countSmoke(points); got != 0 {
		t.Fatalf("smoke values after clear = %d, want 0", got)
	}
	for i := range points {
		if !points[i].HasData || points[i].LossPct == nil {
			t.Fatalf("point %d lost non-smoke fields during degradation", i)
		}
	}
}

func TestSeriesAPISmokeBudgetDegradesWholeResponse(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "smoke-cap.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 31, Interval: time.Second}
	a := model.AssignmentFor(model.TargetSpec{ID: "alpha", Title: "alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	rt.Assignments = []model.Assignment{a}
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})
	if err := store.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	const points = 2000
	rounds := make([]model.Round, 0, points)
	pings := make([]uint32, 31)
	for i := range pings {
		pings[i] = uint32(1000 + i)
	}
	for i := 0; i < points; i++ {
		rounds = append(rounds, model.Round{
			SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Duration(i) * time.Second),
			Sent: 31, Received: 31, PingsUS: pings,
		})
	}
	// Ingest at the end of the window so no round is rejected as future.
	store.SetClock(func() time.Time { return base.Add(points * time.Second) })
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	from := url.QueryEscape(base.Format(time.RFC3339))
	to := url.QueryEscape(base.Add(points * time.Second).Format(time.RFC3339))
	rec := doRequest(s, http.MethodGet, "/api/v1/series?series_key="+a.SeriesKey+"&from="+from+"&to="+to+"&step=1s", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Points []smokePoint `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode series: %v", err)
	}
	if len(payload.Points) != points {
		t.Fatalf("points = %d, want %d", len(payload.Points), points)
	}
	for i := range payload.Points {
		p := payload.Points[i]
		if len(p.SmokeUS) != 0 {
			t.Fatalf("point %d kept %d smoke values above the budget", i, len(p.SmokeUS))
		}
		if !p.HasData || p.LossPct == nil {
			t.Fatalf("point %d lost non-smoke data during degradation", i)
		}
	}
}

func TestNormalizeSmokePadsAndTruncatesToSamples(t *testing.T) {
	short := []model.Point{{SmokeUS: []*float64{ptrFloat(1)}}, {}}
	normalizeSmoke(short, 3)
	if len(short[0].SmokeUS) != 3 || short[0].SmokeUS[0] == nil || short[0].SmokeUS[1] != nil || short[0].SmokeUS[2] != nil {
		t.Fatalf("padded smoke = %v", short[0].SmokeUS)
	}
	if short[1].SmokeUS != nil {
		t.Fatalf("unknown point gained smoke: %v", short[1].SmokeUS)
	}
	long := []model.Point{{SmokeUS: []*float64{ptrFloat(1), ptrFloat(2), ptrFloat(3)}}}
	normalizeSmoke(long, 2)
	if len(long[0].SmokeUS) != 2 {
		t.Fatalf("truncated smoke = %v", long[0].SmokeUS)
	}
	// A zero sample count (retired series) leaves the stored array alone.
	retired := []model.Point{{SmokeUS: []*float64{ptrFloat(1)}}}
	normalizeSmoke(retired, 0)
	if len(retired[0].SmokeUS) != 1 {
		t.Fatalf("retired series smoke changed: %v", retired[0].SmokeUS)
	}
}

func ptrFloat(v float64) *float64 { return &v }
func ptrInt(v int64) *int64       { return &v }
