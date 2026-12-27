package server

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
)

func alertKeepSets(rt *config.Runtime) (rules, series map[string]bool) {
	rules = make(map[string]bool, len(rt.Alerts))
	for i := range rt.Alerts {
		rules[rt.Alerts[i].Name] = true
	}
	series = make(map[string]bool, len(rt.Assignments))
	for i := range rt.Assignments {
		series[rt.Assignments[i].SeriesKey] = true
	}
	return rules, series
}

func (a *App) updateSchedule(ctx context.Context, assignments []model.Assignment) error {
	if a.hooks.scheduleUpdate != nil {
		return a.hooks.scheduleUpdate(ctx, assignments)
	}
	return a.scheduler.Update(ctx, assignments)
}

func (a *App) registerSeries(ctx context.Context, assignments []model.Assignment) error {
	if a.hooks.registerSeries != nil {
		return a.hooks.registerSeries(ctx, assignments)
	}
	return a.store.RegisterAssignments(ctx, assignments)
}

func (a *App) pruneAlertStates(ctx context.Context, keepRules, keepSeries map[string]bool) (int64, error) {
	if a.hooks.pruneAlertStates != nil {
		return a.hooks.pruneAlertStates(ctx, keepRules, keepSeries)
	}
	return a.store.PruneAlertStates(ctx, keepRules, keepSeries)
}

// Reload parses a new configuration atomically. Listener, data directory,
// worker count, TLS, and retention changes are rejected because they require
// a process restart.
func (a *App) Reload(ctx context.Context) error {
	return a.runtime.reload(ctx)
}

func (a *App) retryAlertPrune(ctx context.Context) {
	a.runtime.retryAlertPrune(ctx)
}

// retryAlertPrune repeats a prune that failed after an otherwise successful
// reload. The prune is idempotent, so retrying with the current runtime is safe.
func (m *runtimeManager) retryAlertPrune(ctx context.Context) {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	if !m.pruneRetry.Load() {
		return
	}
	if ctx.Err() != nil {
		return
	}
	n, err := m.pruneAlertStateCurrent(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.logger.Error("retry prune obsolete alert state", "err", err)
		}
		return
	}
	m.pruneRetry.Store(false)
	if n > 0 {
		m.logger.Info("pruned obsolete alert state", "removed", n)
	}
}

// pruneAlertStateCurrent prunes obsolete alert state against the currently
// active runtime while the caller holds reloadMu, so a concurrent reload
// cannot change the keep set or pruneRetry flag underneath it. The ingest lock
// is taken before the eval lock, matching ingestion's own lock order.
func (m *runtimeManager) pruneAlertStateCurrent(ctx context.Context) (int64, error) {
	keepRules, keepSeries := alertKeepSets(m.currentRuntime())
	m.ingestMu.Lock()
	m.evalMu.Lock()
	n, err := m.pruneAlertStates(ctx, keepRules, keepSeries)
	m.evalMu.Unlock()
	m.ingestMu.Unlock()
	return n, err
}

// reload applies a configuration change under reloadMu. Registration and the
// scheduler update happen before the state pointer swap, so readers keep the
// old runtime until the new one is fully applied.
func (m *runtimeManager) reload(ctx context.Context) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	old := m.currentRuntime()
	rt, err := config.LoadFile(m.cfgPath, config.ModeServer)
	if err != nil {
		return err
	}
	if !config.ReloadSafe(old, rt) {
		return errors.New("configuration changes to listener, data_dir, workers, TLS, or retention require a restart")
	}
	if len(rt.Assignments) == 0 {
		return errors.New("configuration contains no measurement assignments")
	}
	if err := config.ValidateRuntime(rt, true); err != nil {
		return err
	}
	if err := m.registerSeries(ctx, rt.Assignments); err != nil {
		return fmt.Errorf("register reloaded series: %w", err)
	}
	if err := m.updateSchedule(ctx, rt.ActiveAssignments("")); err != nil {
		// Restore database registration that reflects the still-active
		// runtime. The failed update did not change the scheduler set.
		restoreCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		restoreErr := m.registerSeries(restoreCtx, old.Assignments)
		cancel()
		if restoreErr != nil {
			m.logger.Error("reload rollback failed; series registration is inconsistent",
				"scheduler_err", err, "restore_err", restoreErr)
			return errors.Join(
				fmt.Errorf("apply reloaded schedule: %w", err),
				fmt.Errorf("restore series registration after failed reload: %w", restoreErr),
			)
		}
		return fmt.Errorf("apply reloaded schedule: %w", err)
	}
	m.state.Store(newRuntimeState(rt))
	n, pruneErr := m.pruneAlertStateCurrent(ctx)
	if pruneErr != nil {
		m.pruneRetry.Store(true)
		m.logger.Error("prune obsolete alert state after reload", "err", pruneErr)
		return &ReloadPruneError{Err: pruneErr}
	}
	m.pruneRetry.Store(false)
	if n > 0 {
		m.logger.Info("pruned obsolete alert state", "removed", n)
	}
	m.logger.Info("configuration reloaded", "config_version", rt.Version,
		"targets", len(rt.Targets), "series", len(rt.Assignments), "alerts", len(rt.Alerts))
	return nil
}
