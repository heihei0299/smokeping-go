package server

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
)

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
	srv, err := newHTTPServer(a.Handler(), rt)
	if err != nil {
		ln.Close()
		a.Close()
		return err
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

// newHTTPServer builds the HTTP server and, when configured, its TLS settings.
// The caller owns the listener and closes it when an error is returned.
func newHTTPServer(handler http.Handler, rt *config.Runtime) (*http.Server, error) {
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	if rt.Server.TLSCert == "" {
		return srv, nil
	}
	cert, err := tls.LoadX509KeyPair(rt.Server.TLSCert, rt.Server.TLSKey)
	if err != nil {
		return nil, fmt.Errorf("server: load TLS certificate: %w", err)
	}
	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}
	if rt.Server.TLSClientCA != "" {
		pem, err := os.ReadFile(rt.Server.TLSClientCA)
		if err != nil {
			return nil, fmt.Errorf("server: read TLS client CA: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("server: TLS client CA file contains no certificates")
		}
		// Client certificates are optional at the TLS layer so the web UI
		// still works; the agent API requires a verified chain itself.
		tlsCfg.ClientCAs = pool
		tlsCfg.ClientAuth = tls.VerifyClientCertIfGiven
	}
	srv.TLSConfig = tlsCfg
	return srv, nil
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
		if st.RawDeleted+st.Rollup5mDel+st.Rollup1hDel+st.SeriesDeleted+st.AlertPendingOrphans > 0 {
			a.logger.Info("retention maintenance completed",
				"raw_deleted", st.RawDeleted, "rollup_5m_deleted", st.Rollup5mDel,
				"rollup_1h_deleted", st.Rollup1hDel, "series_deleted", st.SeriesDeleted,
				"alert_pending_orphans", st.AlertPendingOrphans)
		}
		if st.AlertPendingOrphans > 0 {
			a.logger.Warn("alert queue rows dropped by retention",
				"count", st.AlertPendingOrphans)
		}
	}
}
