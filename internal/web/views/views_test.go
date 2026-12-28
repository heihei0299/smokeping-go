package views

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

type fakeStore struct {
	mu             sync.Mutex
	statuses       []model.SeriesStatus
	targetStatuses map[string][]model.SeriesStatus
	alerts         []model.AlertState
	outbox         []model.OutboxRecord

	statusCalls       int
	alertCalls        int
	targetStatusCalls int
	seriesAlertCalls  int
}

func (f *fakeStore) ListAlertStates(ctx context.Context) ([]model.AlertState, error) {
	f.mu.Lock()
	f.alertCalls++
	f.mu.Unlock()
	return f.alerts, nil
}

func (f *fakeStore) ListAlertStatesForSeries(ctx context.Context, keys []string) ([]model.AlertState, error) {
	f.mu.Lock()
	f.seriesAlertCalls++
	f.mu.Unlock()
	want := make(map[string]bool, len(keys))
	for _, key := range keys {
		want[key] = true
	}
	out := make([]model.AlertState, 0, len(f.alerts))
	for _, st := range f.alerts {
		if want[st.SeriesKey] {
			out = append(out, st)
		}
	}
	return out, nil
}

func (f *fakeStore) ListSeriesStatuses(ctx context.Context, includeRetired bool) ([]model.SeriesStatus, error) {
	f.mu.Lock()
	f.statusCalls++
	f.mu.Unlock()
	return f.statuses, nil
}

func (f *fakeStore) ListSeriesStatusesForTarget(ctx context.Context, targetID string, includeRetired bool) ([]model.SeriesStatus, error) {
	f.mu.Lock()
	f.targetStatusCalls++
	f.mu.Unlock()
	return f.targetStatuses[targetID], nil
}

func (f *fakeStore) QueryPointsForSeries(ctx context.Context, meta model.SeriesMeta, from, to time.Time, step time.Duration, opts model.PointQueryOptions) (model.PointResult, error) {
	return model.PointResult{}, nil
}

func (f *fakeStore) LookupSeries(ctx context.Context, key string) (model.SeriesMeta, error) {
	return model.SeriesMeta{}, nil
}

func (f *fakeStore) LookupSeriesMany(ctx context.Context, keys []string) (map[string]model.SeriesMeta, error) {
	return map[string]model.SeriesMeta{}, nil
}

func (f *fakeStore) ListOutbox(ctx context.Context, limit int) ([]model.OutboxRecord, error) {
	return f.outbox, nil
}

func (f *fakeStore) PingContext(ctx context.Context) error { return nil }

func TestProbeDescription(t *testing.T) {
	cases := []struct {
		name string
		spec model.ProbeSpec
		want string
	}{
		{"ping", model.ProbeSpec{Type: model.ProbePing, PayloadSize: 56}, "ICMP Echo Pings (56 Bytes)"},
		{"ping without payload", model.ProbeSpec{Type: model.ProbePing}, "ICMP Echo Pings"},
		{"tcping", model.ProbeSpec{Type: model.ProbeTCP, Port: 443, PayloadSize: 56}, "TCP Connect"},
		{"udping echo", model.ProbeSpec{Type: model.ProbeUDP, Mode: model.UDPReply, PayloadSize: 32}, "UDP Echo Pings (32 Bytes)"},
		{"udping empty mode is echo", model.ProbeSpec{Type: model.ProbeUDP, PayloadSize: 32}, "UDP Echo Pings (32 Bytes)"},
		{"udping closed", model.ProbeSpec{Type: model.ProbeUDP, Mode: model.UDPClosed, PayloadSize: 48}, "UDP Closed Port (48 Bytes)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ProbeDescription(tc.spec); got != tc.want {
				t.Fatalf("ProbeDescription = %q, want %q", got, tc.want)
			}
		})
	}
}

func testSnapshot() *contract.Snapshot {
	icmp := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Samples: 5, Interval: time.Minute, Port: 0}
	return &contract.Snapshot{
		Version: "cfg-v1",
		Server:  settings.ServerConfig{Freshness: time.Minute},
		Probes:  map[string]model.ProbeSpec{"icmp": icmp},
		Targets: []model.TargetSpec{
			{ID: "alpha", Title: "Alpha", Group: "B-group", Host: "192.0.2.1", Probes: []string{"icmp", "missing"}},
			{ID: "beta", Title: "Beta", Group: "A-group", Host: "192.0.2.2", Probes: []string{"icmp"}},
		},
	}
}

func TestBuilderSharedViewsBuildsTargetsAndGroups(t *testing.T) {
	rt := testSnapshot()
	icmp := rt.Probes["icmp"]
	alpha := model.AssignmentFor(rt.Targets[0], icmp)
	beta := model.AssignmentFor(rt.Targets[1], icmp)
	now := time.Now().UTC()
	store := &fakeStore{
		statuses: []model.SeriesStatus{
			{Meta: model.SeriesMeta{Key: alpha.SeriesKey}, Latest: &model.Round{
				SeriesKey: alpha.SeriesKey, ScheduledAt: now.Add(-10 * time.Second),
				Sent: 5, Received: 5, RTTMedianUS: 2000, RTTAvgUS: 2500,
			}},
			{Meta: model.SeriesMeta{Key: beta.SeriesKey}, Latest: nil},
		},
		alerts: []model.AlertState{{SeriesKey: beta.SeriesKey, State: "firing"}},
	}

	targets, groups, err := New(store).SharedViews(context.Background(), rt)
	if err != nil {
		t.Fatalf("SharedViews: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("targets = %d, want 2", len(targets))
	}
	if len(groups) != 2 || groups[0].Name != "A-group" || groups[1].Name != "B-group" {
		t.Fatalf("groups = %+v", groups)
	}
	a := targets[0]
	if len(a.Series) != 1 || a.Series[0].Key != alpha.SeriesKey {
		t.Fatalf("alpha series = %+v, want only the configured probe", a.Series)
	}
	if a.Firing || a.StatusClass != "ok" {
		t.Fatalf("alpha status = %q firing=%v, want ok", a.StatusClass, a.Firing)
	}
	sv := a.Series[0]
	if !sv.HasData || sv.Stale || sv.RTTMedianMS == nil || *sv.RTTMedianMS != 2 {
		t.Fatalf("alpha series view = %+v", sv)
	}
	if sv.StatusClass != "ok" || sv.StatusLabel != "正常" {
		t.Fatalf("alpha series status = %q/%q", sv.StatusClass, sv.StatusLabel)
	}
	if sv.LastSeenAgo == "" || sv.RTTDisplay != "2.00 ms" || sv.LossDisplay != "0.0%" {
		t.Fatalf("alpha series display = %+v", sv)
	}
	if a.SeriesKeys != alpha.SeriesKey {
		t.Fatalf("SeriesKeys = %q, want %q", a.SeriesKeys, alpha.SeriesKey)
	}
	b := targets[1]
	if len(b.Series) != 1 || !b.Firing || b.StatusClass != "firing" || !b.Series[0].Stale {
		t.Fatalf("beta view = %+v", b)
	}
	if b.Series[0].StatusClass != "firing" || b.Series[0].StatusLabel != "告警" {
		t.Fatalf("beta series status = %q/%q", b.Series[0].StatusClass, b.Series[0].StatusLabel)
	}
}

func TestBuilderSharedViewsAggregateObservationIsNotARound(t *testing.T) {
	rt := testSnapshot()
	icmp := rt.Probes["icmp"]
	alpha := model.AssignmentFor(rt.Targets[0], icmp)
	beta := model.AssignmentFor(rt.Targets[1], icmp)
	now := time.Now().UTC()
	bucket := now.Add(-6 * time.Hour).Truncate(5 * time.Minute)
	store := &fakeStore{
		statuses: []model.SeriesStatus{
			{Meta: model.SeriesMeta{Key: alpha.SeriesKey}, Latest: &model.Round{
				SeriesKey: alpha.SeriesKey, ScheduledAt: now.Add(-10 * time.Second),
				Sent: 5, Received: 5, RTTMedianUS: 2000, RTTAvgUS: 2500,
			}},
			{Meta: model.SeriesMeta{Key: beta.SeriesKey}, Latest: &model.Round{
				SeriesKey: beta.SeriesKey, ScheduledAt: bucket, ReceivedAt: bucket,
				Sent: 40, Received: 38, RTTMinUS: 1000, RTTMaxUS: 9000,
				RTTMedianUS: 4000, RTTAvgUS: 4500,
			}, LatestAggregate: true},
		},
	}

	targets, _, err := New(store).SharedViews(context.Background(), rt)
	if err != nil {
		t.Fatalf("SharedViews: %v", err)
	}
	raw := targets[0].Series[0]
	if !raw.HasData || raw.Stale || raw.RTTMedianMS == nil || *raw.RTTMedianMS != 2 ||
		raw.LossPct == nil || *raw.LossPct != 0 || raw.Sent != 5 || raw.Received != 5 ||
		raw.StatusClass != "ok" || raw.StatusLabel != "正常" {
		t.Fatalf("raw series view = %+v", raw)
	}
	agg := targets[1].Series[0]
	if !agg.HasData || !agg.Stale {
		t.Fatalf("aggregate must count as data and stale: %+v", agg)
	}
	if agg.LastScheduledAt == nil || !agg.LastScheduledAt.Equal(bucket) {
		t.Fatalf("aggregate bucket timestamp = %v, want %v", agg.LastScheduledAt, bucket)
	}
	if agg.RTTMedianMS != nil || agg.RTTAvgMS != nil || agg.LossPct != nil {
		t.Fatalf("aggregate must not expose round RTT/loss: %+v", agg)
	}
	if agg.Sent != 0 || agg.Received != 0 || agg.Error != "" || agg.ErrorText != "" {
		t.Fatalf("aggregate must not expose bucket sums as one round: %+v", agg)
	}
	if agg.RTTDisplay != "—" || agg.LossDisplay != "—" || agg.LastSeenAgo != "仅汇总数据" {
		t.Fatalf("aggregate display = %+v", agg)
	}
	if agg.StatusClass != "stale" || agg.StatusLabel != "汇总数据" {
		t.Fatalf("aggregate status = %q/%q", agg.StatusClass, agg.StatusLabel)
	}
	if targets[1].Stale != true || targets[1].StatusClass != "stale" || targets[1].StatusLabel != "数据过期" {
		t.Fatalf("aggregate target status = %+v", targets[1])
	}
}

func TestBuilderTargetPageViewAlertRecordsAndNotifications(t *testing.T) {
	rt := testSnapshot()
	icmp := rt.Probes["icmp"]
	alpha := model.AssignmentFor(rt.Targets[0], icmp)
	now := time.Now().UTC()
	delivered := now.Add(-time.Minute)
	store := &fakeStore{
		statuses: []model.SeriesStatus{
			{Meta: model.SeriesMeta{Key: alpha.SeriesKey, TargetID: "alpha", TargetTitle: "Alpha", Group: "B-group", ProbeName: "icmp", Host: "192.0.2.1"}, Latest: nil},
		},
		targetStatuses: map[string][]model.SeriesStatus{
			"alpha": {{Meta: model.SeriesMeta{Key: alpha.SeriesKey, TargetID: "alpha", TargetTitle: "Alpha"}, Latest: nil}},
		},
		alerts: []model.AlertState{{
			RuleName: "loss", SeriesKey: alpha.SeriesKey, State: "firing",
			FailCount: 2, OKCount: 1, Since: now.Add(-time.Hour).Unix(),
			LastNotified: now.Add(-time.Minute).Unix(), UpdatedAt: now.Unix(),
			ValueJSON: `{"loss_pct":50}`,
		}},
		outbox: []model.OutboxRecord{
			{ID: 1, Notifier: "webhook", Event: "alert", Status: "delivered", Attempts: 1, CreatedAt: now, DeliveredAt: delivered},
			{ID: 2, Notifier: "webhook", Event: "alert", Status: "failed", Attempts: 3, LastError: "boom", CreatedAt: now},
			{ID: 3, Notifier: "webhook", Event: "alert", Status: "pending", Attempts: 0, CreatedAt: now},
		},
	}
	builder := New(store)

	records, err := builder.AlertRecords(context.Background())
	if err != nil {
		t.Fatalf("AlertRecords: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("AlertRecords = %d, want 1", len(records))
	}
	rec := records[0]
	if rec.Rule != "loss" || rec.State != "firing" || rec.TargetID != "alpha" || rec.Group != "B-group" {
		t.Fatalf("alert record = %+v", rec)
	}
	if rec.Values["loss_pct"] != 50 || rec.LastNotified == nil {
		t.Fatalf("alert record values = %+v", rec)
	}

	tv, alerts, err := builder.TargetPageView(context.Background(), rt, rt.Targets[0])
	if err != nil {
		t.Fatalf("TargetPageView: %v", err)
	}
	if len(tv.Series) != 1 || tv.Firing != true || len(alerts) != 1 {
		t.Fatalf("TargetPageView target=%+v alerts=%d", tv, len(alerts))
	}

	notes, err := builder.Notifications(context.Background())
	if err != nil {
		t.Fatalf("Notifications: %v", err)
	}
	if len(notes) != 3 {
		t.Fatalf("Notifications = %d, want 3", len(notes))
	}
	if notes[0].StatusClass != "ok" || notes[0].DeliveredAt == nil {
		t.Fatalf("delivered notification = %+v", notes[0])
	}
	if notes[1].StatusClass != "down" || notes[1].DeliveredAt != nil || notes[1].LastError != "boom" {
		t.Fatalf("failed notification = %+v", notes[1])
	}
	if notes[2].StatusClass != "degraded" {
		t.Fatalf("pending notification = %+v", notes[2])
	}
}

func TestBuilderSharedViewsReusesInFlightCall(t *testing.T) {
	rt := testSnapshot()
	store := &fakeStore{}
	builder := New(store)
	done := make(chan struct{})
	builder.flight = &viewsCall{
		rt: rt, done: done,
		targets: []TargetView{{ID: "in-flight"}},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := builder.SharedViews(ctx, rt); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting call error = %v, want context.Canceled", err)
	}
	close(done)
	targets, _, err := builder.SharedViews(context.Background(), rt)
	if err != nil {
		t.Fatalf("SharedViews: %v", err)
	}
	if len(targets) != 1 || targets[0].ID != "in-flight" {
		t.Fatalf("waiting call did not reuse the in-flight result: %+v", targets)
	}
	store.mu.Lock()
	calls := store.statusCalls
	store.mu.Unlock()
	if calls != 0 {
		t.Fatalf("coalesced call read the store %d times, want 0", calls)
	}
}

func TestBuilderSharedViewsClearsCompletedFlight(t *testing.T) {
	rt := testSnapshot()
	store := &fakeStore{}
	builder := New(store)
	for i := 0; i < 2; i++ {
		if _, _, err := builder.SharedViews(context.Background(), rt); err != nil {
			t.Fatalf("SharedViews %d: %v", i, err)
		}
	}
	store.mu.Lock()
	calls := store.statusCalls
	store.mu.Unlock()
	if calls != 2 {
		t.Fatalf("completed flight was cached: store calls = %d, want 2", calls)
	}
}

func TestDetailRangesDefaultAndConfigured(t *testing.T) {
	rt := &contract.Snapshot{}
	defaults := DetailRanges(rt)
	if len(defaults) != len(settings.DefaultPresentation().Detail.Ranges) {
		t.Fatalf("default detail ranges = %d", len(defaults))
	}
	rt.Presentation.Detail.Ranges = []settings.DetailRange{
		{Description: "Last 6 Hours", Range: 6 * time.Hour},
		{Description: "Last 45 Days", Range: 45 * 24 * time.Hour},
	}
	got := DetailRanges(rt)
	if len(got) != 2 || got[0].Description != "Last 6 Hours" || got[0].RangeSeconds != 21600 ||
		got[1].RangeSeconds != 3888000 {
		t.Fatalf("configured detail ranges = %+v", got)
	}
}

func TestPresentationJSON(t *testing.T) {
	p := settings.DefaultPresentation()
	p.Overview.Width = 640
	p.Overview.Range = 2 * time.Hour
	p.Detail.NodataColor = "AABBCC"
	p.Detail.MaxRTT = nil
	p.Detail.LossColors = []settings.ColorThreshold{{Threshold: 0, Color: "112233", Label: "zero"}}
	p.Multihost.Colors = []string{"abcdef", "123456"}
	raw := PresentationJSON(p)
	var payload struct {
		Overview struct {
			Width        int   `json:"width"`
			RangeSeconds int64 `json:"range_seconds"`
		} `json:"overview"`
		Detail struct {
			NodataColor *string `json:"nodata_color"`
			LossColors  []struct {
				Color string `json:"color"`
			} `json:"loss_colors"`
		} `json:"detail"`
		Multihost struct {
			Colors []string `json:"colors"`
		} `json:"multihost"`
	}
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode presentation: %v", err)
	}
	if payload.Overview.Width != 640 || payload.Overview.RangeSeconds != 7200 {
		t.Fatalf("overview = %+v", payload.Overview)
	}
	if payload.Detail.NodataColor == nil || *payload.Detail.NodataColor != "#aabbcc" {
		t.Fatalf("nodata color = %v", payload.Detail.NodataColor)
	}
	if len(payload.Detail.LossColors) != 1 || payload.Detail.LossColors[0].Color != "#112233" {
		t.Fatalf("loss colors = %+v", payload.Detail.LossColors)
	}
	if len(payload.Multihost.Colors) != 2 || payload.Multihost.Colors[0] != "#abcdef" || payload.Multihost.Colors[1] != "#123456" {
		t.Fatalf("multihost colors = %+v", payload.Multihost.Colors)
	}
}
