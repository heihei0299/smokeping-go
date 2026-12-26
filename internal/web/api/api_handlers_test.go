package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

type stubStore struct {
	alerts   []storage.AlertState
	statuses []storage.SeriesStatus
	outbox   []storage.OutboxRecord
}

func (s *stubStore) ListAlertStates(ctx context.Context) ([]storage.AlertState, error) {
	return s.alerts, nil
}

func (s *stubStore) ListAlertStatesForSeries(ctx context.Context, keys []string) ([]storage.AlertState, error) {
	return s.alerts, nil
}

func (s *stubStore) ListSeriesStatuses(ctx context.Context, includeRetired bool) ([]storage.SeriesStatus, error) {
	return s.statuses, nil
}

func (s *stubStore) ListSeriesStatusesForTarget(ctx context.Context, targetID string, includeRetired bool) ([]storage.SeriesStatus, error) {
	return s.statuses, nil
}

func (s *stubStore) QueryPointsForSeries(ctx context.Context, meta model.SeriesMeta, from, to time.Time, step time.Duration, opts storage.PointQueryOptions) (storage.PointResult, error) {
	return storage.PointResult{From: from, To: to, Step: step}, nil
}

func (s *stubStore) LookupSeries(ctx context.Context, key string) (model.SeriesMeta, error) {
	return model.SeriesMeta{Key: key}, nil
}

func (s *stubStore) LookupSeriesMany(ctx context.Context, keys []string) (map[string]model.SeriesMeta, error) {
	out := make(map[string]model.SeriesMeta, len(keys))
	for _, key := range keys {
		out[key] = model.SeriesMeta{Key: key}
	}
	return out, nil
}

func (s *stubStore) ListOutbox(ctx context.Context, limit int) ([]storage.OutboxRecord, error) {
	return s.outbox, nil
}

func (s *stubStore) PingContext(ctx context.Context) error { return nil }

func TestAPIStatusAlertsNotificationsAndTargetsOutput(t *testing.T) {
	now := time.Now().UTC()
	rt := testRuntime()
	rt.Version = "cfg-v1"
	rt.Server.Freshness = 2 * time.Minute
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Targets = []model.TargetSpec{{ID: "alpha", Title: "Alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}}
	rt.Assignments = []model.Assignment{model.AssignmentFor(rt.Targets[0], probe)}
	key := rt.Assignments[0].SeriesKey

	store := &stubStore{
		alerts: []storage.AlertState{{
			RuleName: "loss", SeriesKey: key, State: "firing",
			FailCount: 1, OKCount: 0, Since: now.Add(-time.Hour).Unix(),
			UpdatedAt: now.Unix(), ValueJSON: `{"loss_pct":100}`,
		}},
		statuses: []storage.SeriesStatus{{Meta: model.SeriesMeta{
			Key: key, TargetID: "alpha", TargetTitle: "Alpha", Group: "Test",
			ProbeName: "icmp", Host: "192.0.2.1",
		}, Latest: &model.Round{
			SeriesKey: key, ScheduledAt: now.Add(-30 * time.Second),
			Sent: 5, Received: 4, RTTMedianUS: 2000, RTTAvgUS: 2500,
		}}},
		outbox: []storage.OutboxRecord{
			{ID: 1, Notifier: "webhook", Event: "alert", Status: "delivered", Attempts: 1, CreatedAt: now, DeliveredAt: now},
			{ID: 2, Notifier: "webhook", Event: "alert", Status: "failed", Attempts: 2, LastError: "boom", CreatedAt: now},
			{ID: 3, Notifier: "webhook", Event: "alert", Status: "pending", Attempts: 0, CreatedAt: now},
		},
	}
	a := New(Deps{
		Store:  store,
		Config: func() *contract.Snapshot { return rt },
		Stats: func() contract.Stats {
			return contract.Stats{
				SchedulerDispatched: 12, SchedulerCompleted: 11,
				StartedAt: now, Counters: contract.Counters{RoundsInserted: 9},
			}
		},
		Version: "api-test",
		Logger:  testLogger(),
	})
	h := newTestAPIMux(a)

	statusRec := doRequest(h, http.MethodGet, "/api/v1/status", nil, "", "", false)
	if statusRec.Code != http.StatusOK {
		t.Fatalf("status code = %d body=%s", statusRec.Code, statusRec.Body.String())
	}
	var status struct {
		ServerTime    time.Time `json:"server_time"`
		Version       string    `json:"version"`
		ConfigVersion string    `json:"config_version"`
		StartedAt     time.Time `json:"started_at"`
		Targets       int       `json:"targets"`
		SeriesActive  int       `json:"series_active"`
		AlertsFiring  int       `json:"alerts_firing"`
		Freshness     int64     `json:"freshness_seconds"`
		Scheduler     struct {
			Dispatched  int64 `json:"dispatched"`
			Completed   int64 `json:"completed"`
			HandlerErrs int64 `json:"handler_errors"`
		} `json:"scheduler"`
		Counters map[string]uint64 `json:"counters"`
	}
	if err := json.Unmarshal(statusRec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.Version != "api-test" || status.ConfigVersion != "cfg-v1" ||
		status.Targets != 1 || status.SeriesActive != 1 || status.AlertsFiring != 1 ||
		status.Freshness != 120 || status.Scheduler.Dispatched != 12 || status.Scheduler.Completed != 11 ||
		status.Counters["rounds_inserted"] != 9 || status.ServerTime.IsZero() || status.StartedAt.IsZero() {
		t.Fatalf("status payload = %+v", status)
	}

	alertsRec := doRequest(h, http.MethodGet, "/api/v1/alerts", nil, "", "", false)
	if alertsRec.Code != http.StatusOK {
		t.Fatalf("alerts code = %d body=%s", alertsRec.Code, alertsRec.Body.String())
	}
	var alerts struct {
		GeneratedAt time.Time `json:"generated_at"`
		Alerts      []struct {
			Rule      string             `json:"rule"`
			SeriesKey string             `json:"series_key"`
			State     string             `json:"state"`
			Values    map[string]float64 `json:"values"`
			TargetID  string             `json:"target_id"`
			Group     string             `json:"group"`
		} `json:"alerts"`
	}
	if err := json.Unmarshal(alertsRec.Body.Bytes(), &alerts); err != nil {
		t.Fatalf("decode alerts: %v", err)
	}
	if len(alerts.Alerts) != 1 || alerts.Alerts[0].Rule != "loss" || alerts.Alerts[0].State != "firing" ||
		alerts.Alerts[0].Values["loss_pct"] != 100 || alerts.Alerts[0].TargetID != "alpha" ||
		alerts.Alerts[0].Group != "Test" || alerts.GeneratedAt.IsZero() {
		t.Fatalf("alerts payload = %+v", alerts)
	}

	notesRec := doRequest(h, http.MethodGet, "/api/v1/notifications", nil, "", "", false)
	if notesRec.Code != http.StatusOK {
		t.Fatalf("notifications code = %d body=%s", notesRec.Code, notesRec.Body.String())
	}
	var notes struct {
		Notifications []struct {
			ID          int64  `json:"id"`
			StatusClass string `json:"status_class"`
			StatusLabel string `json:"status_label"`
		} `json:"notifications"`
	}
	if err := json.Unmarshal(notesRec.Body.Bytes(), &notes); err != nil {
		t.Fatalf("decode notifications: %v", err)
	}
	if len(notes.Notifications) != 3 ||
		notes.Notifications[0].StatusClass != "ok" ||
		notes.Notifications[1].StatusClass != "down" ||
		notes.Notifications[2].StatusClass != "degraded" {
		t.Fatalf("notifications payload = %+v", notes)
	}

	targetsRec := doRequest(h, http.MethodGet, "/api/v1/targets", nil, "", "", false)
	if targetsRec.Code != http.StatusOK {
		t.Fatalf("targets code = %d body=%s", targetsRec.Code, targetsRec.Body.String())
	}
	var targets struct {
		GeneratedAt time.Time `json:"generated_at"`
		Freshness   int64     `json:"freshness_seconds"`
		Targets     []struct {
			ID          string `json:"id"`
			StatusClass string `json:"status_class"`
			Firing      bool   `json:"firing"`
			Series      []struct {
				SeriesKey string `json:"series_key"`
				Firing    bool   `json:"firing"`
			} `json:"series"`
		} `json:"targets"`
	}
	if err := json.Unmarshal(targetsRec.Body.Bytes(), &targets); err != nil {
		t.Fatalf("decode targets: %v", err)
	}
	if len(targets.Targets) != 1 || targets.Targets[0].ID != "alpha" || !targets.Targets[0].Firing ||
		len(targets.Targets[0].Series) != 1 || targets.Targets[0].Series[0].SeriesKey != key ||
		targets.Freshness != 120 || targets.GeneratedAt.IsZero() {
		t.Fatalf("targets payload = %+v", targets)
	}

	detailRec := doRequest(h, http.MethodGet, "/api/v1/targets/alpha", nil, "", "", false)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("target detail code = %d body=%s", detailRec.Code, detailRec.Body.String())
	}
	var detail struct {
		Target struct {
			ID     string `json:"id"`
			Firing bool   `json:"firing"`
		} `json:"target"`
		Alerts []struct {
			Rule string `json:"rule"`
		} `json:"alerts"`
		DetailRanges []struct {
			Description  string `json:"description"`
			RangeSeconds int64  `json:"range_seconds"`
		} `json:"detail_ranges"`
	}
	if err := json.Unmarshal(detailRec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode target detail: %v", err)
	}
	if detail.Target.ID != "alpha" || !detail.Target.Firing || len(detail.Alerts) != 1 || len(detail.DetailRanges) == 0 {
		t.Fatalf("target detail payload = %+v", detail)
	}

	for _, path := range []string{"/api/v1/targets/missing", "/api/v1/series", "/api/v1/graph"} {
		rec := doRequest(h, http.MethodGet, path, nil, "", "", false)
		if rec.Code == http.StatusOK {
			t.Fatalf("GET %s unexpectedly succeeded", path)
		}
		if !strings.Contains(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("GET %s error content-type = %q", path, rec.Header().Get("Content-Type"))
		}
	}

	unavailable := newTestAPIMux(New(Deps{Store: store, Config: func() *contract.Snapshot { return nil }, Version: "test", Logger: testLogger()}))
	rec := doRequest(unavailable, http.MethodGet, "/api/v1/targets", nil, "", "", false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unavailable targets code = %d body=%s", rec.Code, rec.Body.String())
	}
}
