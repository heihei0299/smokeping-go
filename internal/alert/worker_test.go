package alert

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

type evaluatorFunc func(ctx context.Context, cfg Config, meta model.SeriesMeta, round model.Round) error

func (f evaluatorFunc) Evaluate(ctx context.Context, cfg Config, meta model.SeriesMeta, round model.Round) error {
	return f(ctx, cfg, meta, round)
}

type fakeQueueStore struct {
	pending      []model.PendingAlertRound
	pendingOnce  bool
	pendingErr   error
	pendingCalls int

	meta        model.SeriesMeta
	lookupErr   error
	lookupCalls int

	completeOutcome storage.AlertRoundOutcome
	completeErr     error
	completeCalls   int

	deferApplied      bool
	deferErr          error
	deferCalls        int
	lastDeferSeries   string
	lastDeferAt       time.Time
	lastDeferGen      int64
	lastDeferAttempts int
	lastDeferNext     time.Time
	lastDeferMsg      string
}

type fakeBatchQueueStore struct {
	fakeQueueStore
	batchCalls    int
	batchErr      error
	batchOutcomes []storage.AlertRoundOutcome
	batchRounds   []model.PendingAlertRef
}

type fakeBatchLookupStore struct {
	fakeBatchQueueStore
	metas           map[string]model.SeriesMeta
	lookupManyCalls int
	lookupManyErr   error
}

func (f *fakeBatchLookupStore) LookupSeriesMany(_ context.Context, keys []string) (map[string]model.SeriesMeta, error) {
	f.lookupManyCalls++
	if f.lookupManyErr != nil {
		return nil, f.lookupManyErr
	}
	out := make(map[string]model.SeriesMeta, len(keys))
	for _, key := range keys {
		if meta, ok := f.metas[key]; ok {
			out[key] = meta
		}
	}
	return out, nil
}

func (f *fakeBatchQueueStore) CompleteAlertRoundsOutcome(_ context.Context, rounds []model.PendingAlertRef) ([]storage.AlertRoundOutcome, error) {
	f.batchCalls++
	f.batchRounds = append([]model.PendingAlertRef(nil), rounds...)
	if f.batchErr != nil {
		return nil, f.batchErr
	}
	if f.batchOutcomes != nil {
		return f.batchOutcomes, nil
	}
	out := make([]storage.AlertRoundOutcome, len(rounds))
	for i := range out {
		out[i] = storage.AlertRoundCompleted
	}
	return out, nil
}

func (f *fakeQueueStore) PendingAlertRounds(_ context.Context, _ time.Time, _ int) ([]model.PendingAlertRound, error) {
	f.pendingCalls++
	if f.pendingErr != nil {
		return nil, f.pendingErr
	}
	if f.pendingOnce && f.pendingCalls > 1 {
		return nil, nil
	}
	return f.pending, nil
}

func (f *fakeQueueStore) LookupSeries(_ context.Context, _ string) (model.SeriesMeta, error) {
	f.lookupCalls++
	return f.meta, f.lookupErr
}

func (f *fakeQueueStore) CompleteAlertRoundOutcome(_ context.Context, _ string, _ time.Time, _ int64) (storage.AlertRoundOutcome, error) {
	f.completeCalls++
	if f.completeErr != nil {
		return 0, f.completeErr
	}
	return f.completeOutcome, nil
}

func (f *fakeQueueStore) DeferAlertRound(_ context.Context, seriesKey string, scheduledAt time.Time, generation int64, attempts int, next time.Time, errMsg string) (bool, error) {
	f.deferCalls++
	f.lastDeferSeries = seriesKey
	f.lastDeferAt = scheduledAt
	f.lastDeferGen = generation
	f.lastDeferAttempts = attempts
	f.lastDeferNext = next
	f.lastDeferMsg = errMsg
	if f.deferErr != nil {
		return false, f.deferErr
	}
	return f.deferApplied, nil
}

func captureLogs() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewTextHandler(&buf, nil)), &buf
}

func workerLossRule() []settings.AlertRule {
	return []settings.AlertRule{{
		Name:       "loss-high",
		Conditions: []settings.Condition{{Field: "loss_pct", Op: "gte", Value: 50}},
		For:        1,
		ClearFor:   1,
		Repeat:     time.Hour,
		Notify:     []string{"hook"},
	}}
}

func pendingRound(seriesKey string, at time.Time, attempts int, generation int64) model.PendingAlertRound {
	return model.PendingAlertRound{
		Round:      model.Round{SeriesKey: seriesKey, ScheduledAt: at},
		Attempts:   attempts,
		Generation: generation,
	}
}

func TestWorkerDrainEvaluatesQueuedRoundsInOrder(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, engine, cfg, _, a := alertTestSetup(t, base, workerLossRule())
	r1 := alertRound(a, base.Add(-40*time.Second), false, 0)
	r2 := alertRound(a, base.Add(-20*time.Second), false, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{r1, r2}); err != nil {
		t.Fatal(err)
	}
	// Both rounds are outside the 30s freshness window at evaluation time.
	// Queued evaluation must still advance them, in scheduled_at order.
	cfg.Server.Freshness = 30 * time.Second
	logger, _ := captureLogs()
	calls := 0
	worker := NewWorker(s, evaluatorFunc(func(ctx context.Context, cfg Config, meta model.SeriesMeta, round model.Round) error {
		calls++
		return engine.Evaluate(ctx, cfg, meta, round)
	}), func() Config { return cfg }, logger, func() time.Time { return base })
	worker.Drain(ctx)
	if calls != 2 {
		t.Fatalf("evaluated %d rounds, want 2", calls)
	}
	st, err := s.GetAlertState(ctx, "loss-high", a.SeriesKey)
	if err != nil || st == nil || st.State != StateFiring || st.FailCount != 2 {
		t.Fatalf("expected ordered evaluation to accumulate two failures, got %+v err=%v", st, err)
	}
	if wm, err := s.GetAlertWatermark(ctx, "loss-high", a.SeriesKey); err != nil || wm != r2.ScheduledAt.Unix() {
		t.Fatalf("watermark = %d err=%v, want %d", wm, err, r2.ScheduledAt.Unix())
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("queue not drained: %+v err=%v", pending, err)
	}
	entries := outbox(t, s, ctx)
	if len(entries) != 1 {
		t.Fatalf("want 1 firing notification, got %d", len(entries))
	}
	if rule, event := outboxRuleEvent(t, entries[0]); rule != "loss-high" || event != EventFiring {
		t.Fatalf("unexpected notification %s/%s", rule, event)
	}
}

func TestWorkerDrainDefersFailedEvaluationAndRetries(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, engine, cfg, _, a := alertTestSetup(t, base, workerLossRule())
	r := alertRound(a, base, false, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{r}); err != nil {
		t.Fatal(err)
	}
	cur := base
	fail := true
	calls := 0
	logger, logs := captureLogs()
	worker := NewWorker(s, evaluatorFunc(func(ctx context.Context, cfg Config, meta model.SeriesMeta, round model.Round) error {
		calls++
		if fail {
			return errors.New("injected evaluation failure")
		}
		return engine.Evaluate(ctx, cfg, meta, round)
	}), func() Config { return cfg }, logger, func() time.Time { return cur })

	worker.Drain(ctx)
	if calls != 1 {
		t.Fatalf("first pass calls = %d, want 1", calls)
	}
	if st, err := s.GetAlertState(ctx, "loss-high", a.SeriesKey); err != nil || st != nil {
		t.Fatalf("failed evaluation persisted state: %+v err=%v", st, err)
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(4*time.Second), 10); err != nil || len(pending) != 0 {
		t.Fatalf("round retried before backoff: %+v err=%v", pending, err)
	}
	pending, err := s.PendingAlertRounds(ctx, base.Add(5*time.Second), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Attempts != 1 || !pending[0].Round.ScheduledAt.Equal(r.ScheduledAt) {
		t.Fatalf("first defer not persisted: %+v", pending)
	}
	if !strings.Contains(logs.String(), "evaluate alerts failed; will retry") || !strings.Contains(logs.String(), "attempts=1") {
		t.Fatalf("missing retry log: %s", logs.String())
	}

	// A second failure doubles the delay (5s -> 10s).
	cur = base.Add(5 * time.Second)
	worker.Drain(ctx)
	if calls != 2 {
		t.Fatalf("second pass calls = %d, want 2", calls)
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(14*time.Second), 10); err != nil || len(pending) != 0 {
		t.Fatalf("round retried before second backoff: %+v err=%v", pending, err)
	}
	pending, err = s.PendingAlertRounds(ctx, base.Add(15*time.Second), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Attempts != 2 {
		t.Fatalf("second defer not persisted: %+v", pending)
	}
	if n := strings.Count(logs.String(), "evaluate alerts failed; will retry"); n != 2 {
		t.Fatalf("retry log count = %d, want 2", n)
	}
	if !strings.Contains(logs.String(), "attempts=2") {
		t.Fatalf("missing second retry log: %s", logs.String())
	}

	fail = false
	cur = base.Add(15 * time.Second)
	worker.Drain(ctx)
	if calls != 3 {
		t.Fatalf("retry pass calls = %d, want 3", calls)
	}
	st, err := s.GetAlertState(ctx, "loss-high", a.SeriesKey)
	if err != nil || st == nil || st.State != StateFiring {
		t.Fatalf("retry did not evaluate round: %+v err=%v", st, err)
	}
	if wm, err := s.GetAlertWatermark(ctx, "loss-high", a.SeriesKey); err != nil || wm != r.ScheduledAt.Unix() {
		t.Fatalf("watermark = %d err=%v, want %d", wm, err, r.ScheduledAt.Unix())
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("queue not drained after retry: %+v err=%v", pending, err)
	}
	if entries := outbox(t, s, ctx); len(entries) != 1 {
		t.Fatalf("want 1 firing notification, got %d", len(entries))
	}
}

func TestWorkerDrainCompletesRetiredSeriesWithoutEvaluating(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, _, cfg, _, a := alertTestSetup(t, base, workerLossRule())
	r := alertRound(a, base, false, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{r}); err != nil {
		t.Fatal(err)
	}
	// Registering a different assignment set retires the original series while
	// leaving its queued round in place.
	other := a
	other.TargetID = "router-2"
	other.TargetTitle = "Other Router"
	other.SeriesKey = model.MeasurementKey(other.TargetID, other.ProbeName, other.AgentID, other.Host, other.Probe)
	if err := s.RegisterAssignments(ctx, []model.Assignment{other}); err != nil {
		t.Fatal(err)
	}
	meta, err := s.LookupSeries(ctx, a.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	if meta.RetiredAt.IsZero() {
		t.Fatalf("series was not retired: %+v", meta)
	}
	logger, _ := captureLogs()
	evalCalls := 0
	worker := NewWorker(s, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
		evalCalls++
		return nil
	}), func() Config { return cfg }, logger, func() time.Time { return base })
	worker.Drain(ctx)
	if evalCalls != 0 {
		t.Fatalf("retired series evaluated %d times, want 0", evalCalls)
	}
	if st, err := s.GetAlertState(ctx, "loss-high", a.SeriesKey); err != nil || st != nil {
		t.Fatalf("retired series recreated alert state: %+v err=%v", st, err)
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("retired series round stayed queued: %+v err=%v", pending, err)
	}
}

func TestWorkerDrainBatchesCompletions(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	first := pendingRound("k1", base, 0, 1)
	second := pendingRound("k2", base, 0, 1)
	t.Run("one completion call per pending batch", func(t *testing.T) {
		fake := &fakeBatchQueueStore{fakeQueueStore: fakeQueueStore{
			pending:     []model.PendingAlertRound{first, second},
			pendingOnce: true,
		}}
		logger, logs := captureLogs()
		evalCalls := 0
		worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
			evalCalls++
			return nil
		}), func() Config { return Config{} }, logger, func() time.Time { return base })
		worker.Drain(context.Background())
		if evalCalls != 2 {
			t.Fatalf("evaluator calls = %d, want 2", evalCalls)
		}
		if fake.batchCalls != 1 || fake.completeCalls != 0 {
			t.Fatalf("batch calls = %d single calls = %d, want 1/0", fake.batchCalls, fake.completeCalls)
		}
		if len(fake.batchRounds) != 2 || fake.batchRounds[0].SeriesKey != "k1" || fake.batchRounds[1].SeriesKey != "k2" {
			t.Fatalf("batch rounds = %+v", fake.batchRounds)
		}
		if logs.Len() != 0 {
			t.Fatalf("unexpected logs: %s", logs.String())
		}
	})

	t.Run("batch completion failure stops the pass", func(t *testing.T) {
		fake := &fakeBatchQueueStore{fakeQueueStore: fakeQueueStore{
			pending:     []model.PendingAlertRound{first, second},
			pendingOnce: true,
		}, batchErr: errors.New("batch boom")}
		logger, logs := captureLogs()
		worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
			return nil
		}), func() Config { return Config{} }, logger, func() time.Time { return base })
		worker.Drain(context.Background())
		if fake.batchCalls != 1 || fake.completeCalls != 0 {
			t.Fatalf("batch calls = %d single calls = %d, want 1/0", fake.batchCalls, fake.completeCalls)
		}
		if !strings.Contains(logs.String(), "complete alert evaluations") || !strings.Contains(logs.String(), "batch boom") {
			t.Fatalf("missing batch completion error: %s", logs.String())
		}
	})

	t.Run("one lookup call per pending batch", func(t *testing.T) {
		fake := &fakeBatchLookupStore{
			fakeBatchQueueStore: fakeBatchQueueStore{fakeQueueStore: fakeQueueStore{
				pending:     []model.PendingAlertRound{first, second},
				pendingOnce: true,
			}},
			metas: map[string]model.SeriesMeta{
				"k1": {Key: "k1"},
				"k2": {Key: "k2"},
			},
		}
		logger, _ := captureLogs()
		evalCalls := 0
		worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
			evalCalls++
			return nil
		}), func() Config { return Config{} }, logger, func() time.Time { return base })
		worker.Drain(context.Background())
		if evalCalls != 2 {
			t.Fatalf("evaluator calls = %d, want 2", evalCalls)
		}
		if fake.lookupManyCalls != 1 || fake.lookupCalls != 0 {
			t.Fatalf("batch lookups = %d single lookups = %d, want 1/0", fake.lookupManyCalls, fake.lookupCalls)
		}
		if fake.batchCalls != 1 || fake.completeCalls != 0 {
			t.Fatalf("batch calls = %d single calls = %d, want 1/0", fake.batchCalls, fake.completeCalls)
		}
	})
}

func TestWorkerDeferSchedulesBackoff(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	pr := pendingRound("k", base, 2, 7)
	fake := &fakeQueueStore{deferApplied: true}
	logger, logs := captureLogs()
	worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
		return errors.New("eval boom")
	}), func() Config { return Config{} }, logger, func() time.Time { return base })
	if ok := worker.EvaluatePending(context.Background(), Config{}, pr); !ok {
		t.Fatal("deferred evaluation should allow the pass to continue")
	}
	if fake.deferCalls != 1 {
		t.Fatalf("defer calls = %d, want 1", fake.deferCalls)
	}
	if fake.lastDeferSeries != "k" || !fake.lastDeferAt.Equal(base) || fake.lastDeferGen != 7 {
		t.Fatalf("unexpected defer identity: series=%q at=%v gen=%d", fake.lastDeferSeries, fake.lastDeferAt, fake.lastDeferGen)
	}
	if fake.lastDeferAttempts != 3 {
		t.Fatalf("defer attempts = %d, want 3", fake.lastDeferAttempts)
	}
	if want := base.Add(20 * time.Second); !fake.lastDeferNext.Equal(want) {
		t.Fatalf("defer next = %v, want %v", fake.lastDeferNext, want)
	}
	if fake.lastDeferMsg != "eval boom" {
		t.Fatalf("defer message = %q", fake.lastDeferMsg)
	}
	if !strings.Contains(logs.String(), "evaluate alerts failed; will retry") || !strings.Contains(logs.String(), "attempts=3") {
		t.Fatalf("missing retry log: %s", logs.String())
	}
}

func TestWorkerDeferNotAppliedLogsAndContinues(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	pr := pendingRound("k", base, 2, 7)
	fake := &fakeQueueStore{deferApplied: false}
	logger, logs := captureLogs()
	worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
		return errors.New("eval boom")
	}), func() Config { return Config{} }, logger, func() time.Time { return base })
	if ok := worker.EvaluatePending(context.Background(), Config{}, pr); !ok {
		t.Fatal("superseded defer should allow the pass to continue")
	}
	if fake.deferCalls != 1 {
		t.Fatalf("defer calls = %d, want 1", fake.deferCalls)
	}
	if !strings.Contains(logs.String(), "alert evaluation retry skipped: pending row removed or superseded by newer enqueue") {
		t.Fatalf("missing skipped retry log: %s", logs.String())
	}
	if !strings.Contains(logs.String(), "attempts=2") {
		t.Fatalf("skipped retry log should report the observed attempts: %s", logs.String())
	}
}

func TestWorkerCompletionOutcomesLog(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	pr := pendingRound("k", base, 0, 7)
	tests := []struct {
		name       string
		fake       *fakeQueueStore
		wantMsg    string
		wantFields []string
	}{
		{
			name: "removed series",
			fake: &fakeQueueStore{
				lookupErr:       storage.ErrSeriesNotFound,
				completeOutcome: storage.AlertRoundMissing,
			},
			wantMsg:    "alert evaluation completion skipped: pending row removed",
			wantFields: []string{"generation=7", "outcome=missing"},
		},
		{
			name: "retired series superseded",
			fake: &fakeQueueStore{
				meta:            model.SeriesMeta{RetiredAt: base},
				completeOutcome: storage.AlertRoundSuperseded,
			},
			wantMsg:    "alert evaluation completion superseded by newer enqueue",
			wantFields: []string{"generation=7", "outcome=superseded"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := captureLogs()
			evalCalls := 0
			worker := NewWorker(tc.fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
				evalCalls++
				return nil
			}), func() Config { return Config{} }, logger, func() time.Time { return base })
			if ok := worker.EvaluatePending(context.Background(), Config{}, pr); !ok {
				t.Fatal("completion outcome should allow the pass to continue")
			}
			if evalCalls != 0 {
				t.Fatalf("evaluator called %d times, want 0", evalCalls)
			}
			if tc.fake.completeCalls != 1 {
				t.Fatalf("complete calls = %d, want 1", tc.fake.completeCalls)
			}
			out := logs.String()
			if !strings.Contains(out, tc.wantMsg) {
				t.Fatalf("missing completion log %q: %s", tc.wantMsg, out)
			}
			for _, field := range tc.wantFields {
				if !strings.Contains(out, field) {
					t.Fatalf("missing completion log field %q: %s", field, out)
				}
			}
		})
	}
}

func TestWorkerDrainStopsOnPersistenceFailure(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	first := pendingRound("k1", base, 0, 1)
	second := pendingRound("k2", base, 0, 1)
	tests := []struct {
		name         string
		fake         *fakeQueueStore
		evalErr      error
		wantMsg      string
		wantExtra    []string
		wantPending  int
		wantEval     int
		wantDefer    int
		wantComplete int
	}{
		{
			name:        "pending list failure",
			fake:        &fakeQueueStore{pending: []model.PendingAlertRound{first}, pendingErr: errors.New("list boom")},
			wantMsg:     "list pending alert rounds",
			wantExtra:   []string{"list boom"},
			wantPending: 1,
		},
		{
			name:        "lookup failure",
			fake:        &fakeQueueStore{pending: []model.PendingAlertRound{first, second}, lookupErr: errors.New("lookup boom")},
			wantMsg:     "lookup pending alert series",
			wantExtra:   []string{"lookup boom"},
			wantPending: 1,
		},
		{
			name:         "completion failure after evaluation",
			fake:         &fakeQueueStore{pending: []model.PendingAlertRound{first, second}, completeErr: errors.New("complete boom")},
			wantMsg:      "complete alert evaluation",
			wantExtra:    []string{"complete boom"},
			wantPending:  1,
			wantEval:     1,
			wantComplete: 1,
		},
		{
			name:        "defer failure",
			fake:        &fakeQueueStore{pending: []model.PendingAlertRound{first, second}, deferErr: errors.New("defer boom")},
			evalErr:     errors.New("eval boom"),
			wantMsg:     "defer failed alert evaluation",
			wantExtra:   []string{"defer boom", "eval boom"},
			wantPending: 1,
			wantEval:    1,
			wantDefer:   1,
		},
		{
			name:         "removed series drop failure",
			fake:         &fakeQueueStore{pending: []model.PendingAlertRound{first, second}, lookupErr: storage.ErrSeriesNotFound, completeErr: errors.New("drop boom")},
			wantMsg:      "drop alert evaluation for removed series",
			wantExtra:    []string{"drop boom"},
			wantPending:  1,
			wantComplete: 1,
		},
		{
			name:         "retired series completion failure",
			fake:         &fakeQueueStore{pending: []model.PendingAlertRound{first, second}, meta: model.SeriesMeta{RetiredAt: base}, completeErr: errors.New("retire boom")},
			wantMsg:      "complete retired-series alert round",
			wantExtra:    []string{"retire boom"},
			wantPending:  1,
			wantComplete: 1,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			logger, logs := captureLogs()
			evalCalls := 0
			worker := NewWorker(tc.fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
				evalCalls++
				return tc.evalErr
			}), func() Config { return Config{} }, logger, func() time.Time { return base })
			worker.Drain(context.Background())
			if evalCalls != tc.wantEval {
				t.Fatalf("evaluator calls = %d, want %d", evalCalls, tc.wantEval)
			}
			if tc.fake.pendingCalls != tc.wantPending {
				t.Fatalf("pending calls = %d, want %d", tc.fake.pendingCalls, tc.wantPending)
			}
			if tc.fake.deferCalls != tc.wantDefer {
				t.Fatalf("defer calls = %d, want %d", tc.fake.deferCalls, tc.wantDefer)
			}
			if tc.fake.completeCalls != tc.wantComplete {
				t.Fatalf("complete calls = %d, want %d", tc.fake.completeCalls, tc.wantComplete)
			}
			out := logs.String()
			if !strings.Contains(out, tc.wantMsg) {
				t.Fatalf("missing log %q: %s", tc.wantMsg, out)
			}
			for _, extra := range tc.wantExtra {
				if !strings.Contains(out, extra) {
					t.Fatalf("missing log detail %q: %s", extra, out)
				}
			}
		})
	}
}

func TestWorkerDrainStopsOnCanceledContext(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	first := pendingRound("k1", base, 0, 1)
	second := pendingRound("k2", base, 0, 1)

	t.Run("before first batch", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		fake := &fakeQueueStore{pending: []model.PendingAlertRound{first}}
		logger, _ := captureLogs()
		evalCalls := 0
		worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
			evalCalls++
			return nil
		}), func() Config { return Config{} }, logger, func() time.Time { return base })
		worker.Drain(ctx)
		if fake.pendingCalls != 0 {
			t.Fatalf("pending calls = %d, want 0", fake.pendingCalls)
		}
		if evalCalls != 0 {
			t.Fatalf("evaluator calls = %d, want 0", evalCalls)
		}
	})

	t.Run("during evaluation error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fake := &fakeQueueStore{pending: []model.PendingAlertRound{first}}
		logger, logs := captureLogs()
		evalCalls := 0
		worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
			evalCalls++
			cancel()
			return ctx.Err()
		}), func() Config { return Config{} }, logger, func() time.Time { return base })
		worker.Drain(ctx)
		if evalCalls != 1 {
			t.Fatalf("evaluator calls = %d, want 1", evalCalls)
		}
		if fake.deferCalls != 0 {
			t.Fatalf("canceled evaluation deferred %d times, want 0", fake.deferCalls)
		}
		if fake.completeCalls != 0 {
			t.Fatalf("canceled evaluation completed %d times, want 0", fake.completeCalls)
		}
		if logs.Len() != 0 {
			t.Fatalf("canceled evaluation logged: %s", logs.String())
		}
	})

	t.Run("between rows", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		fake := &fakeQueueStore{
			pending:         []model.PendingAlertRound{first, second},
			completeOutcome: storage.AlertRoundCompleted,
		}
		logger, _ := captureLogs()
		evalCalls := 0
		worker := NewWorker(fake, evaluatorFunc(func(context.Context, Config, model.SeriesMeta, model.Round) error {
			evalCalls++
			cancel()
			return nil
		}), func() Config { return Config{} }, logger, func() time.Time { return base })
		worker.Drain(ctx)
		if evalCalls != 1 {
			t.Fatalf("evaluator calls = %d, want 1", evalCalls)
		}
		if fake.completeCalls != 1 {
			t.Fatalf("complete calls = %d, want 1", fake.completeCalls)
		}
		if fake.pendingCalls != 1 {
			t.Fatalf("pending calls = %d, want 1", fake.pendingCalls)
		}
	})
}

func TestAlertRetryDelay(t *testing.T) {
	tests := []struct {
		attempts int
		want     time.Duration
	}{
		{0, 5 * time.Second},
		{1, 5 * time.Second},
		{2, 10 * time.Second},
		{3, 20 * time.Second},
		{5, 80 * time.Second},
		{6, 160 * time.Second},
		{7, 5 * time.Minute},
		{8, 5 * time.Minute},
		{20, 5 * time.Minute},
	}
	for _, tc := range tests {
		if got := alertRetryDelay(tc.attempts); got != tc.want {
			t.Fatalf("alertRetryDelay(%d) = %v, want %v", tc.attempts, got, tc.want)
		}
	}
}
