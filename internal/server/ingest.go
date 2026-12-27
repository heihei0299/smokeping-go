package server

import (
	"context"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// Round implements scheduler.Handler for local measurement rounds.
func (a *App) Round(ctx context.Context, asg model.Assignment, round model.Round) {
	if round.SeriesKey == "" {
		round.SeriesKey = asg.SeriesKey
	}
	if err := a.batcher.submit(ctx, round, true); err != nil && ctx.Err() == nil {
		a.logger.Error("ingest local round", "series", asg.SeriesKey, "err", err)
	}
}

// Infra implements scheduler.Handler. Collector failures are logged and
// counted but intentionally never stored as target packet loss.
func (a *App) Infra(ctx context.Context, asg model.Assignment, at time.Time, detail string) {
	a.probeInfrastructure.Add(1)
	if ctx.Err() != nil {
		return
	}
	a.logger.Warn("probe infrastructure failure", "series", asg.SeriesKey,
		"target", asg.TargetID, "probe", asg.ProbeName, "at", at.UTC(), "detail", detail)
}

func (a *App) ingest(ctx context.Context, rounds []model.Round) (storage.IngestResult, error) {
	return a.ingestRounds(ctx, rounds, true)
}

// ingestRounds serializes writes and optionally evaluates alerts inline.
// Scheduler batches use evaluateAlerts=false and wake the durable alert queue
// worker instead, so a slow alert pass cannot delay measurement persistence.
func (a *App) ingestRounds(ctx context.Context, rounds []model.Round, evaluateAlerts bool) (storage.IngestResult, error) {
	a.runtime.ingestMu.Lock()
	defer a.runtime.ingestMu.Unlock()
	opts := storage.IngestOptions{}
	queueAlerts := true
	if rt := a.currentRuntime(); rt != nil {
		opts.AlertFreshness = rt.Server.Freshness
		// With no configured rules the durable evaluation queue cannot
		// produce alerts, so skip admission and its retry bookkeeping.
		opts.SkipAlertQueue = len(rt.Alerts) == 0
		queueAlerts = !opts.SkipAlertQueue
	}
	res, err := a.store.IngestRoundsWithOptions(ctx, rounds, opts)
	if err != nil {
		return res, err
	}
	a.roundsInserted.Add(uint64(len(res.Inserted)))
	a.roundsDuplicate.Add(uint64(res.Duplicates))
	a.roundsRejected.Add(uint64(len(res.Rejected)))
	if evaluateAlerts && queueAlerts {
		// Alert evaluation is driven by the durable pending queue written in
		// the ingest transaction, not only by res.Inserted. Duplicates
		// therefore still complete an evaluation that previously failed, and
		// the request context cannot cancel it halfway.
		evalCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		a.processPendingAlerts(evalCtx)
		cancel()
	} else if queueAlerts {
		a.wakeAlerts()
	}
	return res, nil
}
