// Package server wires the configuration, scheduler, native probes, storage,
// alert engine, notification outbox, HTTP API, and agent endpoint into one
// long-running process.
package server

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/alert"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/notify"
	"github.com/heihei0299/smokeping-go/internal/probe"
	"github.com/heihei0299/smokeping-go/internal/resolve"
	"github.com/heihei0299/smokeping-go/internal/scheduler"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web"
)

// App owns the process-wide runtime and its background workers.
type App struct {
	cfgPath string
	version string
	logger  *slog.Logger

	store       *storage.Store
	resolver    *resolve.Resolver
	scheduler   *scheduler.Scheduler
	alerts      *alert.Engine
	dispatcher  *notify.Dispatcher
	ingestMu    sync.Mutex
	startedAt   time.Time
	storeClosed atomic.Bool

	rt atomic.Pointer[config.Runtime]

	roundsInserted       atomic.Uint64
	roundsDuplicate      atomic.Uint64
	roundsRejected       atomic.Uint64
	probeInfrastructure  atomic.Uint64
	agentSyncRequests    atomic.Uint64
	agentResultsRejected atomic.Uint64
}

// ValidateRuntime checks probe requirements that depend on the type and the
// current operating system. If localOnly is true, probes assigned to remote
// agents are skipped because those execute on the agent's platform.
func ValidateRuntime(rt *config.Runtime, localOnly bool) error {
	if rt == nil {
		return errors.New("nil configuration")
	}
	if localOnly {
		for i := range rt.Assignments {
			a := &rt.Assignments[i]
			if a.AgentID != "" {
				continue
			}
			if err := probe.ValidateSpec(a.Probe); err != nil {
				return err
			}
		}
		return nil
	}
	for _, p := range rt.Probes {
		if err := probe.ValidateSpec(p); err != nil {
			return err
		}
	}
	return nil
}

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
	if err := ValidateRuntime(rt, true); err != nil {
		return nil, fmt.Errorf("server: %w", err)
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
	app := &App{
		cfgPath:   cfgPath,
		version:   version,
		logger:    logger,
		store:     store,
		resolver:  resolver,
		startedAt: time.Now().UTC(),
	}
	app.rt.Store(rt)
	app.alerts = alert.New(store, logger)
	app.scheduler = scheduler.New(rt.Server.Workers, "", resolver, app, logger)
	app.dispatcher = notify.New(store, func() map[string]config.Notifier {
		return app.currentRuntime().Notifiers
	}, logger)
	return app, nil
}

func (a *App) currentRuntime() *config.Runtime {
	return a.rt.Load()
}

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

// Close closes the store. Run closes it on return; tests that construct an
// App without Run must call Close.
func (a *App) Close() error {
	if a.storeClosed.Swap(true) {
		return nil
	}
	return a.store.Close()
}

// Handler builds the complete HTTP handler (UI, API, health, agent sync).
func (a *App) Handler() http.Handler {
	return web.New(web.Deps{
		Store:     a.store,
		Config:    a.currentRuntime,
		SyncAgent: a.SyncAgent,
		Stats:     a.Stats,
		Version:   a.version,
		Logger:    a.logger,
	})
}

// Stats returns process counters for health/status/metrics endpoints.
func (a *App) Stats() web.Stats {
	sc := a.scheduler.Stats()
	delivered, failed := a.dispatcher.Stats()
	return web.Stats{
		SchedulerDispatched:     sc.Dispatched,
		SchedulerCompleted:      sc.Completed,
		SchedulerInfrastructure: sc.Infrastructure,
		SchedulerSkippedOverlap: sc.SkippedOverlap,
		SchedulerHandlerErrors:  sc.HandlerErrors,
		StartedAt:               a.startedAt,
		Counters: web.Counters{
			RoundsInserted:         a.roundsInserted.Load(),
			RoundsDuplicate:        a.roundsDuplicate.Load(),
			RoundsRejected:         a.roundsRejected.Load(),
			ProbeInfrastructure:    a.probeInfrastructure.Load(),
			AgentSyncRequests:      a.agentSyncRequests.Load(),
			AgentResultsRejected:   a.agentResultsRejected.Load(),
			NotificationsDelivered: delivered,
			NotificationsFailed:    failed,
		},
	}
}

// Run starts the HTTP server, scheduler, notification worker, and retention
// task. It blocks until ctx is cancelled, the HTTP listener fails, or a
// shutdown timeout is exceeded.
func (a *App) Run(ctx context.Context) error {
	rt := a.currentRuntime()
	ln, err := net.Listen("tcp", rt.Server.Listen)
	if err != nil {
		a.Close()
		return fmt.Errorf("server: listen %s: %w", rt.Server.Listen, err)
	}
	srv := &http.Server{
		Handler:           a.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	if rt.Server.TLSCert != "" {
		cert, err := tls.LoadX509KeyPair(rt.Server.TLSCert, rt.Server.TLSKey)
		if err != nil {
			ln.Close()
			a.Close()
			return fmt.Errorf("server: load TLS certificate: %w", err)
		}
		srv.TLSConfig = &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
	}
	useTLS := srv.TLSConfig != nil

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		a.scheduler.Run(runCtx, rt.ActiveAssignments(""))
	}()
	go func() {
		defer wg.Done()
		a.dispatcher.Run(runCtx)
	}()
	go func() {
		defer wg.Done()
		a.maintenanceLoop(runCtx)
	}()

	serveErr := make(chan error, 1)
	go func() {
		var e error
		if useTLS {
			e = srv.ServeTLS(ln, "", "")
		} else {
			e = srv.Serve(ln)
		}
		if errors.Is(e, http.ErrServerClosed) {
			e = nil
		}
		serveErr <- e
	}()
	a.logger.Info("smokeping server started", "listen", ln.Addr().String(),
		"config_version", rt.Version, "targets", len(rt.Targets),
		"series", len(rt.Assignments), "workers", rt.Server.Workers,
		"tls", useTLS)

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-serveErr:
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	if err := srv.Shutdown(shutdownCtx); err != nil {
		a.logger.Warn("HTTP shutdown deadline exceeded; closing connections", "err", err)
		_ = srv.Close()
	}
	shutdownCancel()
	if ctx.Err() == nil && runErr != nil {
		a.logger.Error("HTTP server stopped", "err", runErr)
	}
	cancel()
	wg.Wait()
	if runErr == nil && ctx.Err() == nil {
		// Serve returned nil unexpectedly without context cancellation.
		select {
		case e := <-serveErr:
			runErr = e
		default:
		}
	}
	if err := a.Close(); err != nil {
		a.logger.Error("close storage", "err", err)
		if runErr == nil {
			runErr = err
		}
	}
	a.logger.Info("smokeping server stopped")
	return runErr
}

func (a *App) maintenanceLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		mctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		st, err := a.store.Maintain(mctx)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				a.logger.Error("retention maintenance failed", "err", err)
			}
			continue
		}
		if st.RawDeleted+st.Rollup5mDel+st.Rollup1hDel+st.SeriesDeleted > 0 {
			a.logger.Info("retention maintenance completed",
				"raw_deleted", st.RawDeleted, "rollup_5m_deleted", st.Rollup5mDel,
				"rollup_1h_deleted", st.Rollup1hDel, "series_deleted", st.SeriesDeleted)
		}
	}
}

// Round implements scheduler.Handler for local measurement rounds.
func (a *App) Round(ctx context.Context, asg model.Assignment, round model.Round) {
	if round.SeriesKey == "" {
		round.SeriesKey = asg.SeriesKey
	}
	if _, err := a.ingest(ctx, []model.Round{round}); err != nil && ctx.Err() == nil {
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
	a.ingestMu.Lock()
	defer a.ingestMu.Unlock()
	res, err := a.store.IngestRounds(ctx, rounds)
	if err != nil {
		return res, err
	}
	a.roundsInserted.Add(uint64(len(res.Inserted)))
	a.roundsDuplicate.Add(uint64(res.Duplicates))
	a.roundsRejected.Add(uint64(len(res.Rejected)))
	if len(res.Inserted) == 0 {
		return res, nil
	}
	rt := a.currentRuntime()
	for _, r := range res.Inserted {
		meta, err := a.store.LookupSeries(ctx, r.SeriesKey)
		if err != nil {
			a.logger.Error("lookup ingested series", "series", r.SeriesKey, "err", err)
			continue
		}
		if !meta.RetiredAt.IsZero() {
			// Late results for a removed series remain queryable history but
			// must not recreate alert state after retirement.
			continue
		}
		if err := a.alerts.Evaluate(ctx, rt, meta, r); err != nil {
			if ctx.Err() == nil {
				a.logger.Error("evaluate alerts", "series", r.SeriesKey, "err", err)
			}
		}
	}
	a.dispatcher.Wake()
	return res, nil
}

// SyncAgent implements the central side of the outbound polling protocol.
func (a *App) SyncAgent(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
	var resp agentproto.SyncResponse
	a.agentSyncRequests.Add(1)
	valid := make([]model.Round, 0, len(req.Results))
	rejections := make([]agentproto.Rejection, 0)
	for _, wr := range req.Results {
		r := wr.ToModel()
		if !a.store.AgentOwnsSeries(r.SeriesKey, agentID) {
			rejections = append(rejections, agentproto.Rejection{
				SeriesKey: r.SeriesKey, ScheduledAt: r.ScheduledAt, Reason: "unknown_series",
			})
			continue
		}
		valid = append(valid, r)
	}
	res, err := a.ingest(ctx, valid)
	if err != nil {
		return resp, err
	}
	resp.Accepted = len(res.Inserted)
	resp.Duplicates = res.Duplicates
	for _, rej := range res.Rejected {
		rejections = append(rejections, agentproto.Rejection{
			SeriesKey: rej.SeriesKey, ScheduledAt: rej.ScheduledAt, Reason: rej.Reason,
		})
	}
	resp.Rejected = rejections
	a.agentResultsRejected.Add(uint64(len(rejections)))
	rt := a.currentRuntime()
	resp.Config = rt.ActiveAssignments(agentID)
	return resp, nil
}

// Reload parses a new configuration atomically. Listener, data directory,
// worker count, TLS, and retention changes are rejected because they require
// a process restart.
func (a *App) Reload(ctx context.Context) error {
	old := a.currentRuntime()
	rt, err := config.LoadFile(a.cfgPath, config.ModeServer)
	if err != nil {
		return err
	}
	if !config.ReloadSafe(old, rt) {
		return errors.New("configuration changes to listener, data_dir, workers, TLS, or retention require a restart")
	}
	if len(rt.Assignments) == 0 {
		return errors.New("configuration contains no measurement assignments")
	}
	if err := ValidateRuntime(rt, true); err != nil {
		return err
	}
	if err := a.store.RegisterAssignments(ctx, rt.Assignments); err != nil {
		return fmt.Errorf("register reloaded series: %w", err)
	}
	if err := a.scheduler.Update(ctx, rt.ActiveAssignments("")); err != nil {
		// Restore database registration that reflects the still-active
		// runtime. The failed update did not change the scheduler set.
		restoreCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = a.store.RegisterAssignments(restoreCtx, old.Assignments)
		cancel()
		return fmt.Errorf("apply reloaded schedule: %w", err)
	}
	a.rt.Store(rt)
	keepRules, keepSeries := alertKeepSets(rt)
	a.ingestMu.Lock()
	if n, err := a.store.PruneAlertStates(ctx, keepRules, keepSeries); err != nil {
		a.logger.Error("prune obsolete alert state after reload", "err", err)
	} else if n > 0 {
		a.logger.Info("pruned obsolete alert state", "removed", n)
	}
	a.ingestMu.Unlock()
	a.logger.Info("configuration reloaded", "config_version", rt.Version,
		"targets", len(rt.Targets), "series", len(rt.Assignments), "alerts", len(rt.Alerts))
	return nil
}
