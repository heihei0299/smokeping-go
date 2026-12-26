// Package server wires the configuration, scheduler, native probes, storage,
// alert engine, notification outbox, HTTP API, and agent endpoint into one
// long-running process.
package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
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
	batcher     *roundBatcher
	alertWake   chan struct{}
	alerts      alertEvaluator
	dispatcher  *notify.Dispatcher
	ingestMu    sync.Mutex
	evalMu      sync.Mutex
	reloadMu    sync.Mutex
	startedAt   time.Time
	storeClosed atomic.Bool
	pruneRetry  atomic.Bool
	now         func() time.Time

	beforeCloseMu   sync.Mutex
	beforeCloseOnce sync.Once
	beforeClose     func()

	rt atomic.Pointer[config.Runtime]

	// Test seams; nil falls back to the concrete dependency.
	scheduleUpdateFn   func(context.Context, []model.Assignment) error
	registerSeriesFn   func(context.Context, []model.Assignment) error
	pruneAlertStatesFn func(context.Context, map[string]bool, map[string]bool) (int64, error)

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

// alertEvaluator is the alert engine surface used by the server. It is an
// interface so tests can inject evaluation failures.
type alertEvaluator interface {
	Evaluate(ctx context.Context, rt *config.Runtime, meta model.SeriesMeta, round model.Round) error
}

// ErrReloadPrunePending classifies a reload that took effect but could not
// prune obsolete alert state. The prune is retried in the background with the
// then-current configuration, so callers must not report the previous
// configuration as still active.
var ErrReloadPrunePending = errors.New("reload applied but alert state prune pending retry")

// ReloadPruneError wraps a failed post-reload prune while preserving the
// underlying error and reporting the applied-but-pending classification via
// errors.Is(err, ErrReloadPrunePending) and errors.As.
type ReloadPruneError struct {
	Err error
}

func (e *ReloadPruneError) Error() string {
	return fmt.Sprintf("%s: %v", ErrReloadPrunePending, e.Err)
}

func (e *ReloadPruneError) Unwrap() error { return e.Err }

func (e *ReloadPruneError) Is(target error) bool { return target == ErrReloadPrunePending }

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
	app.rt.Store(rt)
	app.alerts = alert.New(store, logger)
	app.alertWake = make(chan struct{}, 1)
	app.batcher = newRoundBatcher(app)
	app.scheduler = scheduler.New(rt.Server.Workers, "", resolver, scheduledRoundHandler{app: app}, logger)
	app.scheduleUpdateFn = app.scheduler.Update
	app.registerSeriesFn = store.RegisterAssignments
	app.pruneAlertStatesFn = store.PruneAlertStates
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
		Store:           a.store,
		Config:          a.currentRuntime,
		SyncAgent:       a.SyncAgent,
		Stats:           a.Stats,
		Version:         a.version,
		Logger:          a.logger,
		AgentSigner:     a.agentSigner,
		RecordAgentAuth: a.RecordAgentAuth,
	})
}

// RecordAgentAuth logs one agent authentication decision with identity,
// key fingerprint, host, and request id, and updates its metric.
func (a *App) RecordAgentAuth(ev web.AgentAuditEvent) {
	attrs := []any{
		"operation", ev.Operation, "outcome", ev.Outcome,
		"agent", ev.AgentID, "host", ev.Host,
		"key_fingerprint", ev.KeyFingerprint, "request_id", ev.RequestID,
	}
	switch ev.Outcome {
	case "ok":
		a.agentAuthSuccess.Add(1)
		switch ev.Operation {
		case "enroll":
			a.agentEnrollments.Add(1)
		case "renew":
			a.agentRenewals.Add(1)
		}
		if ev.Operation == "sync" {
			a.logger.Debug("agent auth", attrs...)
		} else {
			a.logger.Info("agent auth", attrs...)
		}
	default:
		a.agentAuthFailures.Add(1)
		attrs = append(attrs, "reason", ev.Reason)
		a.logger.Warn("agent auth rejected", attrs...)
	}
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
			AgentAuthSuccess:       a.agentAuthSuccess.Load(),
			AgentAuthFailures:      a.agentAuthFailures.Load(),
			AgentEnrollments:       a.agentEnrollments.Load(),
			AgentRenewals:          a.agentRenewals.Load(),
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
		tlsCfg := &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS12,
		}
		if rt.Server.TLSClientCA != "" {
			pem, err := os.ReadFile(rt.Server.TLSClientCA)
			if err != nil {
				ln.Close()
				a.Close()
				return fmt.Errorf("server: read TLS client CA: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				ln.Close()
				a.Close()
				return errors.New("server: TLS client CA file contains no certificates")
			}
			// Client certificates are optional at the TLS layer so the web UI
			// still works; the agent API requires a verified chain itself.
			tlsCfg.ClientCAs = pool
			tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
		}
		srv.TLSConfig = tlsCfg
	}
	useTLS := srv.TLSConfig != nil

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(4)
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
	go func() {
		defer wg.Done()
		a.alertLoop(runCtx)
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
	// Run the close hook before waiting for workers: a worker may itself be
	// blocked waiting for the lifecycle lock held by an in-flight reload that
	// the hook cancels and drains. The store is still open until Close below.
	a.runBeforeClose()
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

func (a *App) clock() time.Time {
	if a.now != nil {
		return a.now().UTC()
	}
	return time.Now().UTC()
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
	a.ingestMu.Lock()
	defer a.ingestMu.Unlock()
	opts := storage.IngestOptions{}
	if rt := a.currentRuntime(); rt != nil {
		opts.AlertFreshness = rt.Server.Freshness
	}
	res, err := a.store.IngestRoundsWithOptions(ctx, rounds, opts)
	if err != nil {
		return res, err
	}
	a.roundsInserted.Add(uint64(len(res.Inserted)))
	a.roundsDuplicate.Add(uint64(res.Duplicates))
	a.roundsRejected.Add(uint64(len(res.Rejected)))
	if evaluateAlerts {
		// Alert evaluation is driven by the durable pending queue written in
		// the ingest transaction, not only by res.Inserted. Duplicates
		// therefore still complete an evaluation that previously failed, and
		// the request context cannot cancel it halfway.
		evalCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		a.processPendingAlerts(evalCtx)
		cancel()
	} else {
		a.wakeAlerts()
	}
	return res, nil
}

// processPendingAlerts drains queued alert evaluations in scheduled_at order.
// All callers serialize on evalMu, so state advances chronologically even when
// ingestion and the compensation loop run concurrently.
func (a *App) processPendingAlerts(ctx context.Context) {
	a.evalMu.Lock()
	defer a.evalMu.Unlock()
	defer func() {
		if a.dispatcher != nil {
			a.dispatcher.Wake()
		}
	}()
	const batch = 200
	for {
		if ctx.Err() != nil {
			return
		}
		rt := a.currentRuntime()
		pending, err := a.store.PendingAlertRounds(ctx, a.clock(), batch)
		if err != nil {
			if ctx.Err() == nil {
				a.logger.Error("list pending alert rounds", "err", err)
			}
			return
		}
		if len(pending) == 0 {
			return
		}
		for _, pr := range pending {
			if ctx.Err() != nil {
				return
			}
			if !a.evaluatePendingAlertRound(ctx, rt, pr) {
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
func (a *App) evaluatePendingAlertRound(ctx context.Context, rt *config.Runtime, pr storage.PendingAlertRound) bool {
	meta, err := a.store.LookupSeries(ctx, pr.Round.SeriesKey)
	if err != nil {
		if errors.Is(err, storage.ErrSeriesNotFound) {
			outcome, derr := a.store.CompleteAlertRoundOutcome(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation)
			if derr != nil {
				a.logger.Error("drop alert evaluation for removed series", "series", pr.Round.SeriesKey, "err", derr)
				return false
			}
			a.logAlertRoundCompletion(pr, outcome)
			return true
		}
		a.logger.Error("lookup pending alert series", "series", pr.Round.SeriesKey, "err", err)
		return false
	}
	if !meta.RetiredAt.IsZero() {
		// Late results for a removed series remain queryable history but must
		// not recreate alert state after retirement.
		outcome, derr := a.store.CompleteAlertRoundOutcome(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation)
		if derr != nil {
			a.logger.Error("complete retired-series alert round", "series", pr.Round.SeriesKey, "err", derr)
			return false
		}
		a.logAlertRoundCompletion(pr, outcome)
		return true
	}
	if err := a.alerts.Evaluate(alert.WithQueuedEvaluation(ctx), rt, meta, pr.Round); err != nil {
		if ctx.Err() != nil {
			// Shutdown or timeout; the pending row stays durable for retry.
			return false
		}
		return a.deferPendingAlertRound(ctx, pr, err)
	}
	outcome, err := a.store.CompleteAlertRoundOutcome(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation)
	if err != nil {
		// Evaluation may have committed state; the retry will advance the
		// watermark/state idempotently and complete the queue row.
		a.logger.Error("complete alert evaluation", "series", pr.Round.SeriesKey, "err", err)
		return false
	}
	// A non-completed outcome does not fail the pass: a superseded row stays
	// queued for its newer generation, and a removed row was already handled
	// by maintenance or cleanup.
	a.logAlertRoundCompletion(pr, outcome)
	return true
}

// logAlertRoundCompletion records why CompleteAlertRoundOutcome did not
// delete a queue row, distinguishing a row already removed from one reset by
// a newer duplicate enqueue.
func (a *App) logAlertRoundCompletion(pr storage.PendingAlertRound, outcome storage.AlertRoundOutcome) {
	switch outcome {
	case storage.AlertRoundMissing:
		a.logger.Info("alert evaluation completion skipped: pending row removed",
			"series", pr.Round.SeriesKey, "scheduled_at", pr.Round.ScheduledAt,
			"generation", pr.Generation, "outcome", outcome.String())
	case storage.AlertRoundSuperseded:
		a.logger.Info("alert evaluation completion superseded by newer enqueue",
			"series", pr.Round.SeriesKey, "scheduled_at", pr.Round.ScheduledAt,
			"generation", pr.Generation, "outcome", outcome.String())
	}
}

func (a *App) deferPendingAlertRound(ctx context.Context, pr storage.PendingAlertRound, evalErr error) bool {
	attempts := pr.Attempts + 1
	next := a.clock().Add(alertRetryDelay(attempts))
	applied, err := a.store.DeferAlertRound(ctx, pr.Round.SeriesKey, pr.Round.ScheduledAt, pr.Generation, attempts, next, evalErr.Error())
	if err != nil {
		a.logger.Error("defer failed alert evaluation", "series", pr.Round.SeriesKey,
			"err", err, "eval_err", evalErr)
		return false
	}
	if !applied {
		a.logger.Info("alert evaluation retry skipped: pending row removed or superseded by newer enqueue",
			"series", pr.Round.SeriesKey, "scheduled_at", pr.Round.ScheduledAt,
			"attempts", pr.Attempts, "err", evalErr)
		return true
	}
	a.logger.Error("evaluate alerts failed; will retry", "series", pr.Round.SeriesKey,
		"scheduled_at", pr.Round.ScheduledAt, "attempts", attempts,
		"next_attempt_at", next, "err", evalErr)
	return true
}

func (a *App) updateSchedule(ctx context.Context, assignments []model.Assignment) error {
	if a.scheduleUpdateFn != nil {
		return a.scheduleUpdateFn(ctx, assignments)
	}
	return a.scheduler.Update(ctx, assignments)
}

func (a *App) registerSeries(ctx context.Context, assignments []model.Assignment) error {
	if a.registerSeriesFn != nil {
		return a.registerSeriesFn(ctx, assignments)
	}
	return a.store.RegisterAssignments(ctx, assignments)
}

func (a *App) pruneAlertStates(ctx context.Context, keepRules, keepSeries map[string]bool) (int64, error) {
	if a.pruneAlertStatesFn != nil {
		return a.pruneAlertStatesFn(ctx, keepRules, keepSeries)
	}
	return a.store.PruneAlertStates(ctx, keepRules, keepSeries)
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
	// The agent response waits for the durable round commit but not for the
	// alert pass; the persisted pending queue wakes the alert worker.
	res, err := a.ingestRounds(ctx, valid, false)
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

// retryAlertPrune repeats a prune that failed after an otherwise successful
// reload. The prune is idempotent, so retrying with the current runtime is safe.
func (a *App) retryAlertPrune(ctx context.Context) {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()
	if !a.pruneRetry.Load() {
		return
	}
	if ctx.Err() != nil {
		return
	}
	n, err := a.pruneAlertStateCurrent(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.logger.Error("retry prune obsolete alert state", "err", err)
		}
		return
	}
	a.pruneRetry.Store(false)
	if n > 0 {
		a.logger.Info("pruned obsolete alert state", "removed", n)
	}
}

// pruneAlertStateCurrent prunes obsolete alert state against the currently
// active runtime while the caller holds reloadMu, so a concurrent reload
// cannot change the keep set or pruneRetry flag underneath it.
func (a *App) pruneAlertStateCurrent(ctx context.Context) (int64, error) {
	keepRules, keepSeries := alertKeepSets(a.currentRuntime())
	a.ingestMu.Lock()
	a.evalMu.Lock()
	n, err := a.pruneAlertStates(ctx, keepRules, keepSeries)
	a.evalMu.Unlock()
	a.ingestMu.Unlock()
	return n, err
}

// Reload parses a new configuration atomically. Listener, data directory,
// worker count, TLS, and retention changes are rejected because they require
// a process restart.
func (a *App) Reload(ctx context.Context) error {
	a.reloadMu.Lock()
	defer a.reloadMu.Unlock()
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
	if err := a.registerSeries(ctx, rt.Assignments); err != nil {
		return fmt.Errorf("register reloaded series: %w", err)
	}
	if err := a.updateSchedule(ctx, rt.ActiveAssignments("")); err != nil {
		// Restore database registration that reflects the still-active
		// runtime. The failed update did not change the scheduler set.
		restoreCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		restoreErr := a.registerSeries(restoreCtx, old.Assignments)
		cancel()
		if restoreErr != nil {
			a.logger.Error("reload rollback failed; series registration is inconsistent",
				"scheduler_err", err, "restore_err", restoreErr)
			return errors.Join(
				fmt.Errorf("apply reloaded schedule: %w", err),
				fmt.Errorf("restore series registration after failed reload: %w", restoreErr),
			)
		}
		return fmt.Errorf("apply reloaded schedule: %w", err)
	}
	a.rt.Store(rt)
	n, pruneErr := a.pruneAlertStateCurrent(ctx)
	if pruneErr != nil {
		a.pruneRetry.Store(true)
		a.logger.Error("prune obsolete alert state after reload", "err", pruneErr)
		return &ReloadPruneError{Err: pruneErr}
	}
	a.pruneRetry.Store(false)
	if n > 0 {
		a.logger.Info("pruned obsolete alert state", "removed", n)
	}
	a.logger.Info("configuration reloaded", "config_version", rt.Version,
		"targets", len(rt.Targets), "series", len(rt.Assignments), "alerts", len(rt.Alerts))
	return nil
}
