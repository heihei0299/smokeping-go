package api

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

var updateGolden = flag.Bool("update", false, "rewrite testdata/*.golden.json snapshots")

// goldenBase is a fixed instant in the past. Every fixture timestamp derives
// from it, so "stale" decisions and relative ages are identical on every run
// regardless of the wall clock.
var goldenBase = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)

// goldenClock replaces the response timestamp fields that handlers fill from
// time.Now. The pattern only rewrites the value of these two top-level keys,
// so field order and formatting are compared verbatim.
var goldenVolatileTimes = regexp.MustCompile(`"(generated_at|server_time)":"[^"]*"`)

func normalizeGoldenTimes(body []byte) []byte {
	return goldenVolatileTimes.ReplaceAll(body, []byte(`"${1}":"2000-01-01T00:00:00Z"`))
}

type goldenFixture struct {
	rt        *contract.Snapshot
	keyICMP   string
	keyHTTPS  string
	keyUDP    string
	metaICMP  model.SeriesMeta
	metaHTTPS model.SeriesMeta
	metaUDP   model.SeriesMeta
}

func newGoldenFixture() *goldenFixture {
	base := goldenBase
	probeICMP := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute, PayloadSize: 56}
	probeHTTPS := model.ProbeSpec{Name: "https", Type: model.ProbeTCP, Family: model.FamilyIPv4, Samples: 3, Interval: 30 * time.Second, Port: 443}
	probeUDP := model.ProbeSpec{Name: "udp-dns", Type: model.ProbeUDP, Family: model.FamilyIPv6, Samples: 3, Interval: 30 * time.Second, Port: 53, PayloadSize: 32, Mode: model.UDPClosed}
	alpha := model.TargetSpec{ID: "alpha", Title: "Alpha Router", Group: "Backbone", Host: "192.0.2.1", Probes: []string{"icmp", "https"}}
	beta := model.TargetSpec{ID: "beta", Title: "Beta & DNS", Group: "Edge", Host: "2001:db8::1", Agent: "agent-1", Probes: []string{"udp-dns"}}
	assignments := []model.Assignment{
		model.AssignmentFor(alpha, probeICMP),
		model.AssignmentFor(alpha, probeHTTPS),
		model.AssignmentFor(beta, probeUDP),
	}
	f := &goldenFixture{
		rt: &contract.Snapshot{
			Version:      "cfg-golden",
			Server:       settings.ServerConfig{Freshness: 5 * time.Minute},
			Storage:      settings.StorageConfig{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour},
			Presentation: settings.DefaultPresentation(),
			Probes:       map[string]model.ProbeSpec{"icmp": probeICMP, "https": probeHTTPS, "udp-dns": probeUDP},
			Targets:      []model.TargetSpec{alpha, beta},
			Assignments:  assignments,
		},
		keyICMP:  assignments[0].SeriesKey,
		keyHTTPS: assignments[1].SeriesKey,
		keyUDP:   assignments[2].SeriesKey,
	}
	created := base.Add(-24 * time.Hour)
	f.metaICMP = model.SeriesMeta{
		Key: f.keyICMP, TargetID: "alpha", ProbeName: "icmp", Host: "192.0.2.1",
		ProbeType: model.ProbePing, Family: model.FamilyIPv4,
		TargetTitle: "Alpha Router", Group: "Backbone", CreatedAt: created,
	}
	f.metaHTTPS = model.SeriesMeta{
		Key: f.keyHTTPS, TargetID: "alpha", ProbeName: "https", Host: "192.0.2.1",
		ProbeType: model.ProbeTCP, Port: 443, Family: model.FamilyIPv4,
		TargetTitle: "Alpha Router", Group: "Backbone", CreatedAt: created,
	}
	f.metaUDP = model.SeriesMeta{
		Key: f.keyUDP, TargetID: "beta", ProbeName: "udp-dns", AgentID: "agent-1",
		Host: "2001:db8::1", ProbeType: model.ProbeUDP, Port: 53, Mode: model.UDPClosed,
		Family: model.FamilyIPv6, TargetTitle: "Beta & DNS", Group: "Edge", CreatedAt: created,
	}
	return f
}

func floatPtr(v float64) *float64 { return &v }
func int64Ptr(v int64) *int64     { return &v }

// goldenPoints returns a fresh point slice for every call so the handlers'
// smoke normalization cannot leak between subtests.
func goldenPoints() []model.Point {
	return []model.Point{
		{
			Time: goldenBase.Add(-10 * time.Minute).Unix(), HasData: true,
			RTTMedian: floatPtr(20.5), RTTAvg: floatPtr(21.25),
			RTTMin: floatPtr(19.75), RTTMax: floatPtr(23), RTTStddev: floatPtr(1.5),
			LossPct: floatPtr(0), RoundCount: 5,
			SmokeUS: []*float64{floatPtr(19.5), nil, floatPtr(22)},
			UptimeS: int64Ptr(3600),
		},
		{
			Time: goldenBase.Add(-9 * time.Minute).Unix(), HasData: false,
			LossPct: floatPtr(100),
		},
	}
}

// goldenStore is the deterministic QueryStore behind the golden snapshots.
type goldenStore struct {
	fixture *goldenFixture
}

func (s *goldenStore) ListAlertStates(context.Context) ([]storage.AlertState, error) {
	return goldenAlerts(s.fixture), nil
}

func (s *goldenStore) ListAlertStatesForSeries(_ context.Context, keys []string) ([]storage.AlertState, error) {
	wanted := make(map[string]bool, len(keys))
	for _, key := range keys {
		wanted[key] = true
	}
	var out []storage.AlertState
	for _, alert := range goldenAlerts(s.fixture) {
		if wanted[alert.SeriesKey] {
			out = append(out, alert)
		}
	}
	return out, nil
}

func (s *goldenStore) ListSeriesStatuses(context.Context, bool) ([]storage.SeriesStatus, error) {
	return goldenStatuses(s.fixture), nil
}

func (s *goldenStore) ListSeriesStatusesForTarget(_ context.Context, targetID string, _ bool) ([]storage.SeriesStatus, error) {
	all := goldenStatuses(s.fixture)
	var out []storage.SeriesStatus
	for _, st := range all {
		if st.Meta.TargetID == targetID {
			out = append(out, st)
		}
	}
	return out, nil
}

func (s *goldenStore) QueryPointsForSeries(_ context.Context, meta model.SeriesMeta, from, to time.Time, step time.Duration, _ storage.PointQueryOptions) (storage.PointResult, error) {
	return storage.PointResult{
		SeriesKey: meta.Key, From: from, To: to, Step: step,
		Points: goldenPoints(), TotalSent: 10, TotalReceived: 7,
	}, nil
}

func (s *goldenStore) LookupSeries(_ context.Context, key string) (model.SeriesMeta, error) {
	meta, ok := s.metas()[key]
	if !ok {
		return model.SeriesMeta{}, storage.ErrSeriesNotFound
	}
	return meta, nil
}

func (s *goldenStore) LookupSeriesMany(_ context.Context, keys []string) (map[string]model.SeriesMeta, error) {
	all := s.metas()
	out := make(map[string]model.SeriesMeta, len(keys))
	for _, key := range keys {
		if meta, ok := all[key]; ok {
			out[key] = meta
		}
	}
	return out, nil
}

func (s *goldenStore) ListOutbox(context.Context, int) ([]storage.OutboxRecord, error) {
	base := goldenBase
	return []storage.OutboxRecord{
		{ID: 11, Notifier: "webhook", Event: "alert.firing", Status: "delivered", Attempts: 1,
			CreatedAt: base, NextAttemptAt: base.Add(30 * time.Second), DeliveredAt: base.Add(time.Minute)},
		{ID: 12, Notifier: "webhook", Event: "alert.firing", Status: "failed", Attempts: 3,
			LastError: "webhook returned 500", CreatedAt: base, NextAttemptAt: base.Add(2 * time.Minute)},
		{ID: 13, Notifier: "email", Event: "alert.resolved", Status: "pending", Attempts: 0,
			CreatedAt: base, NextAttemptAt: base.Add(3 * time.Minute)},
	}, nil
}

func (s *goldenStore) PingContext(context.Context) error { return nil }

func (s *goldenStore) metas() map[string]model.SeriesMeta {
	return map[string]model.SeriesMeta{
		s.fixture.keyICMP:  s.fixture.metaICMP,
		s.fixture.keyHTTPS: s.fixture.metaHTTPS,
		s.fixture.keyUDP:   s.fixture.metaUDP,
	}
}

func goldenAlerts(f *goldenFixture) []storage.AlertState {
	base := goldenBase
	return []storage.AlertState{
		{
			RuleName: "loss", SeriesKey: f.keyICMP, State: "firing", FailCount: 3, OKCount: 2,
			Since:        base.Add(-2 * time.Hour).Unix(),
			LastNotified: base.Add(-30 * time.Minute).Unix(),
			UpdatedAt:    base.Unix(),
			ValueJSON:    `{"loss_pct":20.5,"rtt_ms":21.25}`,
		},
		{
			RuleName: "timeout", SeriesKey: "ghost-series", State: "ok", FailCount: 0, OKCount: 5,
			Since: base.Add(-3 * time.Hour).Unix(), UpdatedAt: base.Unix(), ValueJSON: "not-json",
		},
	}
}

func goldenStatuses(f *goldenFixture) []storage.SeriesStatus {
	base := goldenBase
	return []storage.SeriesStatus{
		{Meta: f.metaICMP, Latest: &model.Round{
			SeriesKey: f.keyICMP, ScheduledAt: base.Add(-90 * time.Second),
			Sent: 5, Received: 4, RTTMedianUS: 20500, RTTAvgUS: 21000,
		}},
		{Meta: f.metaHTTPS},
		{Meta: f.metaUDP, Latest: &model.Round{
			SeriesKey: f.keyUDP, ScheduledAt: base,
			Sent: 3, Received: 0, Error: model.ErrorTimeout,
		}},
	}
}

func goldenStats() contract.Stats {
	base := goldenBase
	return contract.Stats{
		SchedulerDispatched:     12,
		SchedulerCompleted:      11,
		SchedulerInfrastructure: 2,
		SchedulerSkippedOverlap: 3,
		SchedulerHandlerErrors:  1,
		StartedAt:               base,
		Counters: contract.Counters{
			RoundsInserted: 100, RoundsDuplicate: 4, RoundsRejected: 1,
			ProbeInfrastructure: 2, AgentSyncRequests: 7, AgentResultsRejected: 1,
			// Not exposed by /api/v1/status; the golden pins that omission.
			AgentAuthSuccess: 999, AgentAuthFailures: 888, AgentEnrollments: 777, AgentRenewals: 666,
			NotificationsDelivered: 5, NotificationsFailed: 1,
		},
	}
}

func goldenAPI() (http.Handler, *goldenFixture) {
	f := newGoldenFixture()
	rt := f.rt
	a := New(Deps{
		Store:   &goldenStore{fixture: f},
		Config:  func() *contract.Snapshot { return rt },
		Stats:   goldenStats,
		Version: "golden-version",
		Logger:  testLogger(),
	})
	return newTestAPIMux(a), f
}

func goldenRange() (string, string) {
	return goldenBase.Add(-10 * time.Minute).Format(time.RFC3339), goldenBase.Format(time.RFC3339)
}

func goldenGraphPath(f *goldenFixture) string {
	from, to := goldenRange()
	q := url.Values{}
	q.Set("series_key", f.keyICMP)
	q.Set("from", from)
	q.Set("to", to)
	q.Set("step", "60s")
	return "/api/v1/graph?" + q.Encode()
}

func goldenSeriesPath(f *goldenFixture) string {
	from, to := goldenRange()
	q := url.Values{}
	q.Set("series_key", f.keyICMP)
	q.Set("from", from)
	q.Set("to", to)
	q.Set("step", "60s")
	return "/api/v1/series?" + q.Encode()
}

// TestGoldenAPISnapshots pins the complete JSON body of every /api/v1 endpoint
// and graph point shape. Run with -update to rewrite the snapshots after an
// intentional contract change.
func TestGoldenAPISnapshots(t *testing.T) {
	fixture := newGoldenFixture()
	graphPath := goldenGraphPath(fixture)
	cases := []struct {
		name       string
		golden     string
		path       string
		wantStatus int
	}{
		{name: "targets", golden: "targets.golden.json", path: "/api/v1/targets", wantStatus: http.StatusOK},
		{name: "target_detail", golden: "target_detail.golden.json", path: "/api/v1/targets/alpha", wantStatus: http.StatusOK},
		{name: "series", golden: "series.golden.json", path: goldenSeriesPath(fixture), wantStatus: http.StatusOK},
		{name: "graph", golden: "graph.golden.json", path: graphPath, wantStatus: http.StatusOK},
		{name: "graph_compact", golden: "graph_compact.golden.json", path: graphPath + "&compact=1", wantStatus: http.StatusOK},
		{name: "graph_overlay", golden: "graph_overlay.golden.json", path: graphPath + "&fields=overlay", wantStatus: http.StatusOK},
		{name: "alerts", golden: "alerts.golden.json", path: "/api/v1/alerts", wantStatus: http.StatusOK},
		{name: "notifications", golden: "notifications.golden.json", path: "/api/v1/notifications", wantStatus: http.StatusOK},
		{name: "status", golden: "status.golden.json", path: "/api/v1/status", wantStatus: http.StatusOK},
		{name: "error_target_not_found", golden: "error_target_not_found.golden.json", path: "/api/v1/targets/missing", wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := goldenAPI()
			rec := doRequest(h, http.MethodGet, tc.path, nil, "", "", false)
			if rec.Code != tc.wantStatus {
				t.Fatalf("GET %s status = %d, want %d; body=%s", tc.path, rec.Code, tc.wantStatus, rec.Body.String())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Fatalf("GET %s Content-Type = %q", tc.path, ct)
			}
			got := normalizeGoldenTimes(rec.Body.Bytes())
			if !json.Valid(got) {
				t.Fatalf("response is not valid JSON: %s", got)
			}
			path := filepath.Join("testdata", tc.golden)
			if *updateGolden {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
				return
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read golden %s: %v (run go test ./internal/web/api -run TestGoldenAPISnapshots -update)", path, err)
			}
			if !bytes.Equal(want, got) {
				t.Errorf("golden mismatch for %s\n%s", tc.golden, goldenDiff(want, got))
			}
		})
	}
}

// goldenDiff reports the first differing line and its neighbours so a contract
// change is readable without dumping the whole document.
func goldenDiff(want, got []byte) string {
	wantLines := strings.Split(string(want), "\n")
	gotLines := strings.Split(string(got), "\n")
	limit := len(wantLines)
	if len(gotLines) < limit {
		limit = len(gotLines)
	}
	for i := 0; i < limit; i++ {
		if wantLines[i] != gotLines[i] {
			start := i - 2
			if start < 0 {
				start = 0
			}
			end := i + 2
			var b strings.Builder
			b.WriteString("first difference at line " + strconv.Itoa(i+1) + ":\n")
			for j := start; j <= end && j < limit; j++ {
				mark := " "
				if j == i {
					mark = "!"
				}
				b.WriteString(mark + " want: " + wantLines[j] + "\n")
				b.WriteString(mark + "  got: " + gotLines[j] + "\n")
			}
			return b.String()
		}
	}
	return "line counts differ: want " + strconv.Itoa(len(wantLines)) + " lines, got " + strconv.Itoa(len(gotLines)) + " lines"
}
