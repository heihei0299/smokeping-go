package alert

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// QueueStore is the narrow persistence surface the alert worker needs to
// drain the durable evaluation queue.
type QueueStore interface {
	PendingAlertRounds(ctx context.Context, now time.Time, limit int) ([]model.PendingAlertRound, error)
	LookupSeries(ctx context.Context, key string) (model.SeriesMeta, error)
	CompleteAlertRoundOutcome(ctx context.Context, seriesKey string, scheduledAt time.Time, generation int64) (storage.AlertRoundOutcome, error)
	DeferAlertRound(ctx context.Context, seriesKey string, scheduledAt time.Time, generation int64, attempts int, next time.Time, errMsg string) (bool, error)
}

// BatchQueueStore is an optional QueueStore extension. When a store implements
// it, Drain removes all completed rows from one pending batch in a single
// transaction instead of paying an autocommit write for every round.
type BatchQueueStore interface {
	CompleteAlertRoundsOutcome(ctx context.Context, refs []model.PendingAlertRef) ([]storage.AlertRoundOutcome, error)
}

// BatchSeriesLookupStore is an optional QueueStore extension for resolving
// every series in a pending batch with one call instead of one lookup per
// round.
type BatchSeriesLookupStore interface {
	LookupSeriesMany(ctx context.Context, keys []string) (map[string]model.SeriesMeta, error)
}

// OrderedBatchSeriesLookupStore is a cache-backed variant of
// BatchSeriesLookupStore. It returns metadata aligned with the input keys so
// the worker can avoid building and probing a map for every drain batch.
type OrderedBatchSeriesLookupStore interface {
	LookupSeriesOrdered(ctx context.Context, keys []string) []*model.SeriesMeta
}

// Evaluator evaluates an alert rule configuration against one round.
type Evaluator interface {
	Evaluate(ctx context.Context, cfg Config, meta model.SeriesMeta, round model.Round) error
}

// Worker drains pending alert evaluations from the durable queue.
//
// Drain must be called serially: the worker advances alert state in
// scheduled_at order and relies on the caller to exclude concurrent drains
// (the server serializes them on its evaluation mutex).
type Worker struct {
	store     QueueStore
	evaluator Evaluator
	config    func() Config
	logger    *slog.Logger
	now       func() time.Time
}

// NewWorker constructs a Worker. A nil logger defaults to slog.Default and a
// nil clock defaults to time.Now in UTC.
func NewWorker(store QueueStore, evaluator Evaluator, config func() Config, logger *slog.Logger, now func() time.Time) *Worker {
	if logger == nil {
		logger = slog.Default()
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	if config == nil {
		config = func() Config { return Config{} }
	}
	return &Worker{store: store, evaluator: evaluator, config: config, logger: logger, now: now}
}

// Drain evaluates pending alert rounds in scheduled_at order until the queue
// is empty, the context is done, or a persistence error stops the pass. It
// re-queries the queue after every batch so rounds enqueued concurrently are
// picked up by the same drain.
func (w *Worker) Drain(ctx context.Context) {
	const batch = 200
	for {
		if ctx.Err() != nil {
			return
		}
		cfg := w.config()
		pending, err := w.store.PendingAlertRounds(ctx, w.now(), batch)
		if err != nil {
			if ctx.Err() == nil {
				w.logger.Error("list pending alert rounds", "err", err)
			}
			return
		}
		if len(pending) == 0 {
			return
		}
		if batchStore, ok := w.store.(BatchQueueStore); ok {
			if !w.drainBatch(ctx, cfg, batchStore, pending) {
				return
			}
			continue
		}
		for _, pr := range pending {
			if ctx.Err() != nil {
				return
			}
			if !w.EvaluatePending(ctx, cfg, pr) {
				// A persistence error left the queue in place; stop this pass
				// and let the next tick retry instead of spinning.
				return
			}
		}
		// Every returned row was either completed, dropped for a retired
		// series, or deferred into the future. Re-querying picks up the next
		// round of each series now that its barrier round has advanced.
	}
}

// drainBatch evaluates one pending batch while collecting its completion rows.
// The pending query returns at most one round per series, so delaying the
// conditional deletes until the batch is evaluated does not let a later round
// of the same series overtake its barrier. Non-cancellation early stops flush
// already-evaluated completions; a canceled drain leaves them queued for the
// next idempotent pass.
func (w *Worker) drainBatch(ctx context.Context, cfg Config, store BatchQueueStore, pending []model.PendingAlertRound) bool {
	var metas map[string]model.SeriesMeta
	var orderedMetas []*model.SeriesMeta
	if lookuper, ok := w.store.(OrderedBatchSeriesLookupStore); ok {
		keys := make([]string, len(pending))
		for i := range pending {
			keys[i] = pending[i].Round.SeriesKey
		}
		orderedMetas = lookuper.LookupSeriesOrdered(ctx, keys)
	} else if lookuper, ok := w.store.(BatchSeriesLookupStore); ok {
		keys := make([]string, len(pending))
		for i := range pending {
			keys[i] = pending[i].Round.SeriesKey
		}
		var err error
		metas, err = lookuper.LookupSeriesMany(ctx, keys)
		if err != nil {
			w.logger.Error("lookup pending alert series", "err", err)
			return false
		}
	}
	completed := make([]model.PendingAlertRef, 0, len(pending))
	flush := func() bool {
		if len(completed) == 0 {
			return true
		}
		outcomes, err := store.CompleteAlertRoundsOutcome(ctx, completed)
		if err != nil {
			w.logger.Error("complete alert evaluations", "err", err)
			return false
		}
		if len(outcomes) != len(completed) {
			w.logger.Error("complete alert evaluations", "completed", len(completed), "outcomes", len(outcomes))
			return false
		}
		for i, ref := range completed {
			w.logRoundCompletion(ref, outcomes[i])
		}
		completed = completed[:0]
		return true
	}
	for i, pr := range pending {
		if ctx.Err() != nil {
			return false
		}
		var meta model.SeriesMeta
		if orderedMetas != nil {
			if i >= len(orderedMetas) || orderedMetas[i] == nil {
				completed = append(completed, pr.Ref())
				continue
			}
			meta = *orderedMetas[i]
		} else if metas != nil {
			var found bool
			meta, found = metas[pr.Round.SeriesKey]
			if !found {
				completed = append(completed, pr.Ref())
				continue
			}
		} else {
			var err error
			meta, err = w.store.LookupSeries(ctx, pr.Round.SeriesKey)
			if err != nil {
				if errors.Is(err, storage.ErrSeriesNotFound) {
					completed = append(completed, pr.Ref())
					continue
				}
				w.logger.Error("lookup pending alert series", "series", pr.Round.SeriesKey, "err", err)
				_ = flush()
				return false
			}
		}
		if !meta.RetiredAt.IsZero() {
			completed = append(completed, pr.Ref())
			continue
		}
		if err := w.evaluator.Evaluate(WithQueuedEvaluation(ctx), cfg, meta, pr.Round); err != nil {
			if ctx.Err() != nil {
				return false
			}
			if !flush() {
				return false
			}
			if !w.deferPending(ctx, pr, err) {
				return false
			}
			continue
		}
		completed = append(completed, pr.Ref())
	}
	return flush()
}

// EvaluatePending evaluates and dequeues one round. It reports false only when
// the queue could not be advanced, so the caller should stop.
func (w *Worker) EvaluatePending(ctx context.Context, cfg Config, pr model.PendingAlertRound) bool {
	meta, err := w.store.LookupSeries(ctx, pr.Round.SeriesKey)
	if err != nil {
		if errors.Is(err, storage.ErrSeriesNotFound) {
			outcome, derr := w.store.CompleteAlertRoundOutcome(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation)
			if derr != nil {
				w.logger.Error("drop alert evaluation for removed series", "series", pr.Round.SeriesKey, "err", derr)
				return false
			}
			w.logRoundCompletion(pr.Ref(), outcome)
			return true
		}
		w.logger.Error("lookup pending alert series", "series", pr.Round.SeriesKey, "err", err)
		return false
	}
	if !meta.RetiredAt.IsZero() {
		// Late results for a removed series remain queryable history but must
		// not recreate alert state after retirement.
		outcome, derr := w.store.CompleteAlertRoundOutcome(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation)
		if derr != nil {
			w.logger.Error("complete retired-series alert round", "series", pr.Round.SeriesKey, "err", derr)
			return false
		}
		w.logRoundCompletion(pr.Ref(), outcome)
		return true
	}
	if err := w.evaluator.Evaluate(WithQueuedEvaluation(ctx), cfg, meta, pr.Round); err != nil {
		if ctx.Err() != nil {
			// Shutdown or timeout; the pending row stays durable for retry.
			return false
		}
		return w.deferPending(ctx, pr, err)
	}
	outcome, err := w.store.CompleteAlertRoundOutcome(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation)
	if err != nil {
		// Evaluation may have committed state; the retry will advance the
		// watermark/state idempotently and complete the queue row.
		w.logger.Error("complete alert evaluation", "series", pr.Round.SeriesKey, "err", err)
		return false
	}
	// A non-completed outcome does not fail the pass: a superseded row stays
	// queued for its newer generation, and a removed row was already handled
	// by maintenance or cleanup.
	w.logRoundCompletion(pr.Ref(), outcome)
	return true
}

// logRoundCompletion records why CompleteAlertRoundOutcome did not delete a
// queue row, distinguishing a row already removed from one reset by a newer
// duplicate enqueue.
func (w *Worker) logRoundCompletion(ref model.PendingAlertRef, outcome storage.AlertRoundOutcome) {
	switch outcome {
	case storage.AlertRoundMissing:
		w.logger.Info("alert evaluation completion skipped: pending row removed",
			"series", ref.SeriesKey, "scheduled_at", ref.ScheduledAt,
			"generation", ref.Generation, "outcome", outcome.String())
	case storage.AlertRoundSuperseded:
		w.logger.Info("alert evaluation completion superseded by newer enqueue",
			"series", ref.SeriesKey, "scheduled_at", ref.ScheduledAt,
			"generation", ref.Generation, "outcome", outcome.String())
	}
}

func (w *Worker) deferPending(ctx context.Context, pr model.PendingAlertRound, evalErr error) bool {
	attempts := pr.Attempts + 1
	next := w.now().Add(alertRetryDelay(attempts))
	applied, err := w.store.DeferAlertRound(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation, attempts, next, evalErr.Error())
	if err != nil {
		w.logger.Error("defer failed alert evaluation", "series", pr.Round.SeriesKey,
			"err", err, "eval_err", evalErr)
		return false
	}
	if !applied {
		w.logger.Info("alert evaluation retry skipped: pending row removed or superseded by newer enqueue",
			"series", pr.Round.SeriesKey, "scheduled_at", pr.Round.ScheduledAt,
			"attempts", pr.Attempts, "err", evalErr)
		return true
	}
	w.logger.Error("evaluate alerts failed; will retry", "series", pr.Round.SeriesKey,
		"scheduled_at", pr.Round.ScheduledAt, "attempts", attempts,
		"next_attempt_at", next, "err", evalErr)
	return true
}

// alertRetryDelay returns the backoff before the next evaluation attempt.
func alertRetryDelay(attempts int) time.Duration {
	d := 5 * time.Second
	for i := 1; i < attempts && d < 5*time.Minute; i++ {
		d *= 2
	}
	if d > 5*time.Minute {
		d = 5 * time.Minute
	}
	return d
}

var _ Evaluator = (*Engine)(nil)
