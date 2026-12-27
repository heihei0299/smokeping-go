// Package server wires the configuration, scheduler, native probes, storage,
// alert engine, notification outbox, HTTP API, and agent endpoint into one
// long-running process.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentapi"
	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/alert"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/notify"
	"github.com/heihei0299/smokeping-go/internal/resolve"
	"github.com/heihei0299/smokeping-go/internal/scheduler"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

// App owns the process-wide runtime and its background workers.
type App struct {
	cfgPath string
	version string
	logger  *slog.Logger

	store       *storage.Store
	resolver    *resolve.Resolver
	scheduler   *scheduler.Scheduler
	batcher     *roundBatcher
	alertWake   chan struct{}
	alerts      alert.Evaluator
	alertWorker *alert.Worker
	dispatcher  *notify.Dispatcher
	startedAt   time.Time
	storeClosed atomic.Bool
	now         func() time.Time

	beforeCloseMu   sync.Mutex
	beforeCloseOnce sync.Once
	beforeClose     func()

	runtime *runtimeManager

	agentAPI *agentapi.Server

	hooks appHooks

	roundsInserted       atomic.Uint64
	roundsDuplicate      atomic.Uint64
	roundsRejected       atomic.Uint64
	probeInfrastructure  atomic.Uint64
	agentSyncRequests    atomic.Uint64
	agentResultsRejected atomic.Uint64
	agentAuthSuccess     atomic.Uint64
	agentAuthFailures    atomic.Uint64
	agentEnrollments     atomic.Uint64
	agentRenewals        atomic.Uint64

	agentSigner *agentauth.Key
}

// appHooks holds test seams; a nil function falls back to the concrete
// dependency.
type appHooks struct {
	scheduleUpdate   func(context.Context, []model.Assignment) error
	registerSeries   func(context.Context, []model.Assignment) error
	pruneAlertStates func(context.Context, map[string]bool, map[string]bool) (int64, error)
}

// workerEvaluator adapts the App's configured evaluator for the alert worker.
// It resolves a.alerts on each call so tests that replace the evaluator after
// New still observe worker evaluations.
type workerEvaluator struct {
	app *App
}

func (e workerEvaluator) Evaluate(ctx context.Context, cfg alert.Config, meta model.SeriesMeta, round model.Round) error {
	return e.app.alerts.Evaluate(ctx, cfg, meta, round)
}

// Compile-time checks that the concrete store satisfies the consumer-owned
// interfaces declared by the alert and notify packages.
var (
	_ alert.Store         = (*storage.Store)(nil)
	_ alert.QueueStore    = (*storage.Store)(nil)
	_ notify.OutboxStore  = (*storage.Store)(nil)
	_ contract.QueryStore = (*storage.Store)(nil)
	_ agentapi.Store      = (*storage.Store)(nil)
)

// New opens storage, registers the active series, and prepares workers. It
// does not start listening or scheduling until Run is called.
func New(cfgPath string, rt *config.Runtime, version string, logger *slog.Logger) (*App, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if version == "" {
		version = "dev"
	}
	if rt == nil {
		return nil, errors.New("server: nil configuration")
	}
	if len(rt.Assignments) == 0 {
		return nil, errors.New("server: configuration contains no measurement assignments")
	}
	if err := config.ValidateRuntime(rt, true); err != nil {
		return nil, fmt.Errorf("server: %w", err)
	}
	if rt.Server.TLSClientCA != "" && rt.Server.TLSCert == "" {
		return nil, errors.New("server: tls_client_ca requires tls_cert and tls_key")
	}
	dbPath := filepath.Join(rt.Server.DataDir, "smokeping.db")
	store, err := storage.Open(dbPath, storage.Retention{
		Raw:      rt.Storage.Raw,
		Rollup5m: rt.Storage.Rollup5m,
		Rollup1h: rt.Storage.Rollup1h,
	})
	if err != nil {
		return nil, err
	}
	initCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := store.RegisterAssignments(initCtx, rt.Assignments); err != nil {
		store.Close()
		return nil, fmt.Errorf("server: register series: %w", err)
	}
	keepRules, keepSeries := alertKeepSets(rt)
	if _, err := store.PruneAlertStates(initCtx, keepRules, keepSeries); err != nil {
		store.Close()
		return nil, fmt.Errorf("server: prune alert state: %w", err)
	}
	resolver := resolve.New(60 * time.Second)
	signer, created, err := agentauth.LoadOrCreateKey(rt.AgentAuth.SigningKeyFile)
	if err != nil {
		store.Close()
		return nil, fmt.Errorf("server: load agent signing key: %w", err)
	}
	if created {
		logger.Info("server: generated agent signing key",
			"file", rt.AgentAuth.SigningKeyFile,
			"public_key", agentauth.EncodePublicKey(signer.Public()),
			"fingerprint", agentauth.Fingerprint(signer.Public()))
	}
	app := &App{
		cfgPath:     cfgPath,
		version:     version,
		logger:      logger,
		store:       store,
		resolver:    resolver,
		startedAt:   time.Now().UTC(),
		now:         func() time.Time { return time.Now().UTC() },
		agentSigner: signer,
	}
	app.runtime = newRuntimeManager(cfgPath, logger, rt,
		app.registerSeries, app.updateSchedule, app.pruneAlertStates)
	app.agentAPI = agentapi.New(agentapi.Deps{
		Config:      app.currentAgentConfig,
		Store:       store,
		Sync:        app.SyncAgent,
		Signer:      signer,
		RecordAudit: app.RecordAgentAuth,
		Logger:      logger,
	})
	app.alerts = alert.New(store, logger)
	app.alertWorker = alert.NewWorker(store, workerEvaluator{app: app}, app.currentAlertConfig, logger, app.clock)
	app.alertWake = make(chan struct{}, 1)
	app.batcher = newRoundBatcher(app)
	app.scheduler = scheduler.New(rt.Server.Workers, "", resolver, scheduledRoundHandler{app: app}, logger)
	app.hooks.scheduleUpdate = app.scheduler.Update
	app.hooks.registerSeries = store.RegisterAssignments
	app.hooks.pruneAlertStates = store.PruneAlertStates
	app.dispatcher = notify.New(store, func() map[string]settings.Notifier {
		return app.currentRuntime().Notifiers
	}, logger)
	return app, nil
}

func (a *App) currentRuntime() *config.Runtime {
	return a.runtime.currentRuntime()
}

// currentSnapshot returns the read-only configuration view for the web layer.
// The pointer is stable for one runtime and changes only when a reload
// publishes a new state, which is what invalidates web caches keyed by it.
func (a *App) currentSnapshot() *contract.Snapshot {
	return a.runtime.currentSnapshot()
}

// currentAgentConfig returns the read-only configuration view for the agent
// HTTP layer. It is published with the same runtimeState as the web snapshot,
// so one runtime keeps a stable Config pointer for agent caches.
func (a *App) currentAgentConfig() *agentapi.Config {
	return a.runtime.currentAgentConfig()
}

// currentAlertConfig returns the alert engine's view of the active runtime.
func (a *App) currentAlertConfig() alert.Config {
	return a.runtime.currentAlertConfig()
}

func (a *App) clock() time.Time {
	if a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
}

// SetBeforeClose registers a hook that runs once during shutdown before Run
// waits for workers and before the store is closed. It lets the process
// lifecycle cancel and wait for operations that still use the store (such as an
// in-flight configuration reload), including operations workers may be waiting
// on, before storage is torn down. It must be set before Run starts; later
// calls are ignored for a hook that already ran.
func (a *App) SetBeforeClose(fn func()) {
	a.beforeCloseMu.Lock()
	a.beforeClose = fn
	a.beforeCloseMu.Unlock()
}

func (a *App) runBeforeClose() {
	a.beforeCloseOnce.Do(func() {
		a.beforeCloseMu.Lock()
		fn := a.beforeClose
		a.beforeCloseMu.Unlock()
		if fn != nil {
			fn()
		}
	})
}

// Close closes the store. Run closes it on return; tests that construct an
// App without Run must call Close. A registered before-close hook runs first.
func (a *App) Close() error {
	a.runBeforeClose()
	if a.batcher != nil {
		a.batcher.stopAndWait()
	}
	if a.storeClosed.Swap(true) {
		return nil
	}
	return a.store.Close()
}

// Handler builds the complete HTTP handler (UI, API, health, agent sync).
func (a *App) Handler() http.Handler {
	return web.New(web.Deps{
		Store:        a.store,
		Config:       a.currentSnapshot,
		AgentHandler: a.agentAPI,
		Stats:        a.Stats,
		Version:      a.version,
		Logger:       a.logger,
	})
}

// Stats returns process counters for health/status/metrics endpoints.
func (a *App) Stats() contract.Stats {
	sc := a.scheduler.Stats()
	delivered, failed := a.dispatcher.Stats()
	var skippedOutOfOrder uint64
	if e, ok := a.alerts.(interface{ SkippedOutOfOrder() uint64 }); ok {
		skippedOutOfOrder = e.SkippedOutOfOrder()
	}
	return contract.Stats{
		SchedulerDispatched:     sc.Dispatched,
		SchedulerCompleted:      sc.Completed,
		SchedulerInfrastructure: sc.Infrastructure,
		SchedulerSkippedOverlap: sc.SkippedOverlap,
		SchedulerHandlerErrors:  sc.HandlerErrors,
		AlertOutOfOrderSkipped:  skippedOutOfOrder,
		StartedAt:               a.startedAt,
		Counters: contract.Counters{
			RoundsInserted:         a.roundsInserted.Load(),
			RoundsDuplicate:        a.roundsDuplicate.Load(),
			RoundsRejected:         a.roundsRejected.Load(),
			ProbeInfrastructure:    a.probeInfrastructure.Load(),
			AgentSyncRequests:      a.agentSyncRequests.Load(),
			AgentResultsRejected:   a.agentResultsRejected.Load(),
			AgentAuthSuccess:       a.agentAuthSuccess.Load(),
			AgentAuthFailures:      a.agentAuthFailures.Load(),
			AgentEnrollments:       a.agentEnrollments.Load(),
			AgentRenewals:          a.agentRenewals.Load(),
			NotificationsDelivered: delivered,
			NotificationsFailed:    failed,
		},
	}
}
