package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func alertTestSetup(t *testing.T, base time.Time, rules []settings.AlertRule) (*storage.Store, *Engine, Config, model.SeriesMeta, model.Assignment) {
	t.Helper()
	s, err := storage.Open(t.TempDir()+"/alert.db", storage.Retention{
		Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetClock(func() time.Time { return base })
	target := model.TargetSpec{ID: "router", Group: "Internet/Core", Title: "Core Router", Host: "127.0.0.1", Probes: []string{"icmp"}}
	ps := model.ProbeSpec{
		Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4,
		Samples: 3, Spacing: time.Second, Timeout: 2 * time.Second,
		Interval: time.Minute, PayloadSize: 56,
	}
	a := model.AssignmentFor(target, ps)
	if err := s.RegisterAssignments(context.Background(), []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	meta, err := s.LookupSeries(context.Background(), a.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	rt := Config{
		Server: settings.ServerConfig{Freshness: 10 * time.Minute},
		Alerts: rules,
	}
	engine := New(s, nil)
	engine.SetClock(func() time.Time { return base })
	return s, engine, rt, meta, a
}

func alertRound(a model.Assignment, at time.Time, lossRTT bool, rttMS float64) model.Round {
	r := model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: at, Sent: 2, Received: 2,
		DurationMS: 20, Resolved: "127.0.0.1",
	}
	if !lossRTT {
		r.Received = 0
		return r
	}
	us := rttMS * 1000
	r.RTTMinUS, r.RTTMedianUS, r.RTTAvgUS, r.RTTMaxUS = us, us, us, us
	return r
}

func outbox(t *testing.T, s *storage.Store, ctx context.Context) []model.OutboxEntry {
	t.Helper()
	entries, err := s.PendingOutbox(ctx, time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), 100)
	if err != nil {
		t.Fatal(err)
	}
	return entries
}

func outboxRuleEvent(t *testing.T, e model.OutboxEntry) (string, string) {
	t.Helper()
	var p Payload
	if err := json.Unmarshal([]byte(e.Payload), &p); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	return p.Rule, p.Event
}

func TestAlertHysteresisHoldsAndResolves(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rules := []settings.AlertRule{
		{
			Name:       "loss-high",
			On:         settings.AlertScope{Groups: []string{"Internet/*"}},
			Conditions: []settings.Condition{{Field: "loss_pct", Op: "gte", Value: 50}},
			For:        2, ClearFor: 2, Repeat: time.Hour, Notify: []string{"hook"},
		},
		{
			Name:       "latency-high",
			On:         settings.AlertScope{Targets: []string{"router"}, Probes: []string{"icmp"}},
			Conditions: []settings.Condition{{Field: "rtt_median_ms", Op: "gt", Value: 100}},
			For:        1, ClearFor: 1, Repeat: time.Hour, Notify: []string{"hook"},
		},
	}
	s, engine, rt, meta, a := alertTestSetup(t, base, rules)

	// 100% loss: only the loss rule is evaluable. Missing RTT holds latency.
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, base, false, 0)); err != nil {
		t.Fatal(err)
	}
	st, _ := s.GetAlertState(ctx, "loss-high", a.SeriesKey)
	if st == nil || st.State != StateOK || st.FailCount != 1 {
		t.Fatalf("after first failing round: %+v", st)
	}
	if st, _ := s.GetAlertState(ctx, "latency-high", a.SeriesKey); st != nil {
		t.Fatalf("missing RTT must hold latency state, got %+v", st)
	}
	if entries := outbox(t, s, ctx); len(entries) != 0 {
		t.Fatalf("no notification expected before threshold: %+v", entries)
	}

	// Second failure crosses 'for' and emits one firing notification.
	rtime := base.Add(time.Minute)
	engine.SetClock(func() time.Time { return rtime })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, rtime, false, 0)); err != nil {
		t.Fatal(err)
	}
	st, _ = s.GetAlertState(ctx, "loss-high", a.SeriesKey)
	if st == nil || st.State != StateFiring {
		t.Fatalf("expected firing: %+v", st)
	}
	entries := outbox(t, s, ctx)
	if len(entries) != 1 {
		t.Fatalf("want 1 firing notification, got %d", len(entries))
	}
	if rule, event := outboxRuleEvent(t, entries[0]); rule != "loss-high" || event != EventFiring {
		t.Fatalf("unexpected notification %s/%s", rule, event)
	}

	// Still failing but before repeat interval: no duplicate notification.
	rtime = base.Add(5 * time.Minute)
	engine.SetClock(func() time.Time { return rtime })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, rtime, false, 0)); err != nil {
		t.Fatal(err)
	}
	if entries := outbox(t, s, ctx); len(entries) != 1 {
		t.Fatalf("repeat interval not honoured: %+v", entries)
	}

	// Recovery with high latency: loss needs two good rounds, latency is a
	// separate rule and fires immediately.
	rtime = base.Add(6 * time.Minute)
	engine.SetClock(func() time.Time { return rtime })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, rtime, true, 200)); err != nil {
		t.Fatal(err)
	}
	st, _ = s.GetAlertState(ctx, "loss-high", a.SeriesKey)
	if st.State != StateFiring || st.OKCount != 1 {
		t.Fatalf("loss rule cleared too early: %+v", st)
	}
	lat, _ := s.GetAlertState(ctx, "latency-high", a.SeriesKey)
	if lat == nil || lat.State != StateFiring {
		t.Fatalf("latency rule should fire: %+v", lat)
	}
	entries = outbox(t, s, ctx)
	if len(entries) != 2 {
		t.Fatalf("want loss firing + latency firing, got %d", len(entries))
	}

	// Second good round resolves both rules.
	rtime = base.Add(7 * time.Minute)
	engine.SetClock(func() time.Time { return rtime })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, rtime, true, 50)); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"loss-high", "latency-high"} {
		st, _ := s.GetAlertState(ctx, name, a.SeriesKey)
		if st == nil || st.State != StateOK {
			t.Fatalf("%s should be resolved: %+v", name, st)
		}
	}
	entries = outbox(t, s, ctx)
	if len(entries) != 4 {
		t.Fatalf("want 2 firing + 2 resolved notifications, got %d", len(entries))
	}
	resolved := 0
	for _, e := range entries {
		rule, event := outboxRuleEvent(t, e)
		if event == EventResolve && rule != "" {
			resolved++
		}
	}
	if resolved != 2 {
		t.Fatalf("expected two resolved events, got %d", resolved)
	}
}

func TestAlertRepeatAndFreshness(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rules := []settings.AlertRule{{
		Name:       "loss-repeat",
		On:         settings.AlertScope{Groups: []string{"Internet/*"}},
		Conditions: []settings.Condition{{Field: "loss_pct", Op: "gt", Value: 0}},
		For:        1, ClearFor: 1, Repeat: 30 * time.Minute, Notify: []string{"hook"},
	}}
	s, engine, rt, meta, a := alertTestSetup(t, base, rules)
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, base, false, 0)); err != nil {
		t.Fatal(err)
	}
	// 10 minutes later still firing, below repeat threshold.
	t1 := base.Add(10 * time.Minute)
	engine.SetClock(func() time.Time { return t1 })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, t1, false, 0)); err != nil {
		t.Fatal(err)
	}
	if got := len(outbox(t, s, ctx)); got != 1 {
		t.Fatalf("want 1 notification before repeat, got %d", got)
	}
	// 40 minutes after initial notification: repeat.
	t2 := base.Add(40 * time.Minute)
	engine.SetClock(func() time.Time { return t2 })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, t2, false, 0)); err != nil {
		t.Fatal(err)
	}
	entries := outbox(t, s, ctx)
	if len(entries) != 2 {
		t.Fatalf("want repeated notification, got %d", len(entries))
	}
	// A late round older than the freshness window must not alter state or
	// create notifications, even if its metrics would resolve the alert.
	t3 := base.Add(3 * time.Hour)
	engine.SetClock(func() time.Time { return t3 })
	late := alertRound(a, base.Add(2*time.Hour+30*time.Minute), true, 10)
	if err := engine.Evaluate(ctx, rt, meta, late); err != nil {
		t.Fatal(err)
	}
	if got := len(outbox(t, s, ctx)); got != 2 {
		t.Fatalf("late round produced notifications: %d", got)
	}
	st, _ := s.GetAlertState(ctx, "loss-repeat", a.SeriesKey)
	if st == nil || st.State != StateFiring {
		t.Fatalf("late round changed alert state: %+v", st)
	}
}

func TestAlertScopeDoesNotMatchOtherGroup(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rules := []settings.AlertRule{{
		Name: "scoped", On: settings.AlertScope{Groups: []string{"Other/*"}},
		Conditions: []settings.Condition{{Field: "loss_pct", Op: "gte", Value: 1}},
		For:        1, ClearFor: 1, Notify: []string{"hook"},
	}}
	s, engine, rt, meta, a := alertTestSetup(t, base, rules)
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, base, false, 0)); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.GetAlertState(ctx, "scoped", a.SeriesKey); st != nil {
		t.Fatalf("out-of-scope series should have no state: %+v", st)
	}
}

func TestAlertIgnoresOutOfOrderLateRounds(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rules := []settings.AlertRule{{
		Name:       "loss-high",
		Conditions: []settings.Condition{{Field: "loss_pct", Op: "gte", Value: 50}},
		For:        1, ClearFor: 1, Repeat: time.Hour, Notify: []string{"hook"},
	}}
	s, engine, rt, meta, a := alertTestSetup(t, base, rules)
	fireAt := base.Add(2 * time.Minute)
	engine.SetClock(func() time.Time { return fireAt })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, fireAt, false, 0)); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.GetAlertState(ctx, "loss-high", a.SeriesKey); st == nil || st.State != StateFiring {
		t.Fatalf("expected firing: %+v", st)
	}
	if got := engine.SkippedOutOfOrder(); got != 0 {
		t.Fatalf("in-order evaluation skipped = %d, want 0", got)
	}
	// An older healthy round that arrives late must not resolve the alert.
	lateAt := base.Add(time.Minute)
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, lateAt, true, 10)); err != nil {
		t.Fatal(err)
	}
	if got := engine.SkippedOutOfOrder(); got != 1 {
		t.Fatalf("out-of-order skip count = %d, want 1", got)
	}
	if st, _ := s.GetAlertState(ctx, "loss-high", a.SeriesKey); st == nil || st.State != StateFiring {
		t.Fatalf("out-of-order round rewound state: %+v", st)
	}
	if entries := outbox(t, s, ctx); len(entries) != 1 {
		t.Fatalf("out-of-order round created notifications: %+v", entries)
	}
	nextAt := base.Add(3 * time.Minute)
	engine.SetClock(func() time.Time { return nextAt })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, nextAt, true, 10)); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.GetAlertState(ctx, "loss-high", a.SeriesKey); st == nil || st.State != StateOK {
		t.Fatalf("newer round should resolve: %+v", st)
	}
	if wm, err := s.GetAlertWatermark(ctx, "loss-high", a.SeriesKey); err != nil || wm != nextAt.Unix() {
		t.Fatalf("watermark = %d err=%v, want %d", wm, err, nextAt.Unix())
	}
	if got := engine.SkippedOutOfOrder(); got != 1 {
		t.Fatalf("newer round changed skip count to %d, want 1", got)
	}
}

func TestAlertMissingMetricDoesNotResolveFiringRule(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rules := []settings.AlertRule{{
		Name: "loss-low-high-rtt",
		Conditions: []settings.Condition{
			{Field: "loss_pct", Op: "lt", Value: 50},
			{Field: "rtt_avg_ms", Op: "gt", Value: 100},
		},
		For: 1, ClearFor: 1, Repeat: time.Hour, Notify: []string{"hook"},
	}}
	s, engine, rt, meta, a := alertTestSetup(t, base, rules)
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, base, true, 200)); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.GetAlertState(ctx, "loss-low-high-rtt", a.SeriesKey); st == nil || st.State != StateFiring {
		t.Fatalf("expected firing: %+v", st)
	}
	// Total loss satisfies the first condition's failure but removes the RTT
	// metric referenced by the second condition. The state must be held.
	lossAt := base.Add(time.Minute)
	engine.SetClock(func() time.Time { return lossAt })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, lossAt, false, 0)); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.GetAlertState(ctx, "loss-low-high-rtt", a.SeriesKey); st == nil || st.State != StateFiring {
		t.Fatalf("missing metric caused premature recovery: %+v", st)
	}
	if entries := outbox(t, s, ctx); len(entries) != 1 {
		t.Fatalf("missing metric produced notifications: %+v", entries)
	}
	// A complete healthy round resolves after ClearFor.
	okAt := base.Add(2 * time.Minute)
	engine.SetClock(func() time.Time { return okAt })
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, okAt, true, 50)); err != nil {
		t.Fatal(err)
	}
	if st, _ := s.GetAlertState(ctx, "loss-low-high-rtt", a.SeriesKey); st == nil || st.State != StateOK {
		t.Fatalf("healthy round should resolve: %+v", st)
	}
}

func TestQueuedEvaluationBypassesFreshness(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rules := []settings.AlertRule{{
		Name:       "loss-high",
		Conditions: []settings.Condition{{Field: "loss_pct", Op: "gte", Value: 50}},
		For:        1, ClearFor: 1, Repeat: time.Hour, Notify: []string{"hook"},
	}}
	s, engine, rt, meta, a := alertTestSetup(t, base, rules)
	rt.Server.Freshness = 30 * time.Second
	retryAt := base.Add(time.Minute)
	engine.SetClock(func() time.Time { return retryAt })
	// The round is one minute old, outside the 30s freshness window, but it
	// was already admitted to the durable queue.
	if err := engine.EvaluateQueued(ctx, rt, meta, alertRound(a, base, false, 0)); err != nil {
		t.Fatal(err)
	}
	st, _ := s.GetAlertState(ctx, "loss-high", a.SeriesKey)
	if st == nil || st.State != StateFiring {
		t.Fatalf("queued evaluation was dropped by freshness: %+v", st)
	}
}

func TestAlertTransitionLogOnlyOnChange(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	rules := []settings.AlertRule{{
		Name:       "loss-high",
		On:         settings.AlertScope{Groups: []string{"Internet/*"}},
		Conditions: []settings.Condition{{Field: "loss_pct", Op: "gte", Value: 50}},
		For:        1, ClearFor: 1, Repeat: time.Hour, Notify: []string{"hook"},
	}}
	_, engine, rt, meta, a := alertTestSetup(t, base, rules)
	var logs bytes.Buffer
	engine.logger = slog.New(slog.NewTextHandler(&logs, nil))

	// Four consecutive failing rounds: only the first one changes state
	// (ok -> firing), the rest are count/value updates in the same state.
	for i := 0; i < 4; i++ {
		if err := engine.Evaluate(ctx, rt, meta, alertRound(a, base.Add(time.Duration(i)*time.Minute), false, 0)); err != nil {
			t.Fatal(err)
		}
	}
	if n := strings.Count(logs.String(), "alert state transition"); n != 1 {
		t.Fatalf("expected 1 transition log while alert stays firing, got %d:\n%s", n, logs.String())
	}
	// A real state change (resolve) must still be logged.
	if err := engine.Evaluate(ctx, rt, meta, alertRound(a, base.Add(4*time.Minute), true, 50)); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs.String(), "alert state transition"); n != 2 {
		t.Fatalf("expected resolve transition log, got %d:\n%s", n, logs.String())
	}
}
