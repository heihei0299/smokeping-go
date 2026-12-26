package server

import (
	"context"
	"time"

	"github.com/heihei0299/smokeping-go/internal/alert"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// alertLoop drains the durable alert evaluation queue and retries a deferred
// alert-state prune. It runs once at startup and then periodically, so
// evaluations lost to a crash or a transient storage error are compensated.
func (a *App) alertLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		evalCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		a.processPendingAlerts(evalCtx)
		cancel()
		a.retryAlertPrune(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-a.alertWake:
		}
	}
}

// processPendingAlerts drains queued alert evaluations in scheduled_at order.
// All callers serialize on evalMu, so state advances chronologically even when
// ingestion and the compensation loop run concurrently.
func (a *App) processPendingAlerts(ctx context.Context) {
	a.runtime.evalMu.Lock()
	defer a.runtime.evalMu.Unlock()
	defer func() {
		if a.dispatcher != nil {
			a.dispatcher.Wake()
		}
	}()
	a.alertWorker.Drain(ctx)
}

func (a *App) wakeAlerts() {
	if a.alertWake == nil {
		return
	}
	select {
	case a.alertWake <- struct{}{}:
	default:
	}
}

// evaluatePendingAlertRound evaluates and dequeues one round. It reports false
// only when the queue could not be advanced, so the caller should stop.
func (a *App) evaluatePendingAlertRound(ctx context.Context, cfg alert.Config, pr storage.PendingAlertRound) bool {
	return a.alertWorker.EvaluatePending(ctx, cfg, pr)
}
