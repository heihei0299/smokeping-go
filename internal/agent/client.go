// Package agent implements the outbound-only remote probe worker. It polls
// the server for assignments, executes due rounds on the local scheduler,
// spools results durably, and uploads them idempotently.
package agent

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/probe"
	"github.com/heihei0299/smokeping-go/internal/resolve"
	"github.com/heihei0299/smokeping-go/internal/scheduler"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

const (
	syncRequestTimeout = 25 * time.Second
	maxResponseBytes   = 16 << 20
	maxSyncBatches     = 20

	// Small server-time differences are slewed to avoid schedule jitter. Only
	// a larger clock correction explicitly re-anchors the scheduler.
	serverTimeDeadband       = 20 * time.Millisecond
	serverTimeRealignLimit   = 250 * time.Millisecond
	serverTimeSmoothingDenom = 4
)

// Client is one remote agent process.
type Client struct {
	cfg     settings.AgentClientConfig
	version string
	logger  *slog.Logger
	spool   *spool
	key     *agentauth.Key
	http    *http.Client
	sched   scheduleRunner

	offsetNS          atomic.Int64
	offsetInitialized atomic.Bool
	legacyClockLogged atomic.Bool
	unsignedWarn      atomic.Bool

	session       string
	sessionExpiry time.Time
	sessionTTL    time.Duration
	serverPub     ed25519.PublicKey

	assigned       []model.Assignment
	realignPending bool
	lastSuccess    time.Time
	offlineStopped bool
}

type scheduleRunner interface {
	Run(ctx context.Context, initial []model.Assignment)
	Update(ctx context.Context, assignments []model.Assignment) error
	Realign(ctx context.Context, assignments []model.Assignment) error
}

// Config is the narrowed agent configuration input: the agent client block and
// the central server worker limit that bounds the local scheduler.
type Config struct {
	AgentClient *settings.AgentClientConfig
	Workers     int
}

// New opens the durable spool and prepares the local scheduler. Run starts
// probing and network synchronization.
func New(conf Config, version string, logger *slog.Logger) (*Client, error) {
	if conf.AgentClient == nil {
		return nil, errors.New("agent: missing agent client configuration")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if version == "" {
		version = "dev"
	}
	cfg := *conf.AgentClient
	sp, err := openSpool(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.AllowInsecure} //nolint:gosec // explicitly configured per agent
	if cfg.ClientCert != "" {
		cert, err := tls.LoadX509KeyPair(cfg.ClientCert, cfg.ClientKey)
		if err != nil {
			sp.Close()
			return nil, fmt.Errorf("agent: load client certificate: %w", err)
		}
		tlsCfg.Certificates = []tls.Certificate{cert}
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       tlsCfg,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          2,
		MaxIdleConnsPerHost:   1,
	}
	c := &Client{
		cfg:     cfg,
		version: version,
		logger:  logger,
		spool:   sp,
		http:    &http.Client{Transport: tr},
	}
	if cfg.KeyFile != "" {
		key, created, err := agentauth.LoadOrCreateKey(cfg.KeyFile)
		if err != nil {
			sp.Close()
			return nil, err
		}
		c.key = key
		if created {
			logger.Info("agent: generated new signing key; register its public key on the server",
				"agent", cfg.ID, "key_file", cfg.KeyFile,
				"public_key", agentauth.EncodePublicKey(key.Public()))
		}
		c.loadAuthState()
	}
	workers := 16
	if conf.Workers > 0 && conf.Workers < workers {
		workers = conf.Workers
	}
	sched := scheduler.New(workers, cfg.ID, resolve.New(60*time.Second), c, logger)
	sched.SetClock(func() time.Time {
		return time.Now().Add(time.Duration(c.offsetNS.Load())).UTC()
	})
	c.sched = sched
	return c, nil
}

// Run blocks until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	defer c.spool.Close()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.sched.Run(runCtx, nil)
	}()

	started := time.Now()
	c.lastSuccess = started
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			cancel()
			<-done
			return nil
		case <-timer.C:
		}
		sctx, scancel := context.WithTimeout(ctx, syncRequestTimeout+5*time.Second)
		err := c.syncOnce(sctx)
		scancel()
		if ctx.Err() != nil {
			cancel()
			<-done
			return nil
		}
		if err == nil {
			c.lastSuccess = time.Now()
			c.offlineStopped = false
		} else {
			c.logger.Warn("agent sync failed", "agent", c.cfg.ID, "err", err)
			if !c.offlineStopped && time.Since(c.lastSuccess) >= c.cfg.MaxOffline {
				c.logger.Error("agent offline limit exceeded; stopping probes until server returns",
					"agent", c.cfg.ID, "max_offline", c.cfg.MaxOffline)
				uctx, ucancel := context.WithTimeout(ctx, 10*time.Second)
				uerr := c.sched.Update(uctx, nil)
				ucancel()
				if uerr != nil {
					// Keep retrying the stop on later failed polls instead of
					// pretending the scheduler accepted an empty assignment.
					c.logger.Warn("failed to stop probes after offline limit; will retry",
						"agent", c.cfg.ID, "err", uerr)
				} else {
					c.assigned = nil
					c.offlineStopped = true
				}
			}
		}
		timer.Reset(c.cfg.PollInterval)
	}
}

func (c *Client) syncOnce(ctx context.Context) error {
	var lastAssignments []model.Assignment
	gotResponse := false
	for batch := 0; batch < maxSyncBatches; batch++ {
		items, err := c.spool.pendingProtected(ctx, agentproto.MaxRoundsPerSync)
		if err != nil {
			return err
		}
		if len(items) == 0 && gotResponse {
			break
		}
		results := make([]agentproto.Round, 0, len(items))
		ids := make([]int64, 0, len(items))
		for _, item := range items {
			var r agentproto.Round
			if err := json.Unmarshal([]byte(item.Payload), &r); err != nil {
				// A corrupt spool row can never become valid by retrying.
				c.logger.Error("discarding corrupt spool entry", "id", item.ID, "err", err)
				ids = append(ids, item.ID)
				continue
			}
			results = append(results, r)
			ids = append(ids, item.ID)
		}
		req := agentproto.SyncRequest{
			Protocol: agentproto.WireProtocolVersion,
			AgentID:  c.cfg.ID,
			Version:  c.version,
			Results:  results,
		}
		resp, started, finished, err := c.postSyncTimed(ctx, req)
		if err != nil {
			c.spool.release(ids)
			return err
		}
		gotResponse = true
		if c.observeServerTime(resp, started, finished) {
			// A clock correction must survive later batch/cleanup failures, so
			// keep the realignment request on the client until it is applied.
			c.realignPending = true
		}
		// Delete rows only after the server returned a valid protocol
		// response. Rejected records are permanently accounted for by the
		// server and must not be retried forever.
		if err := c.spool.remove(ctx, ids); err != nil {
			c.spool.release(ids)
			return err
		}
		c.spool.release(ids)
		if len(resp.Rejected) > 0 {
			c.logger.Warn("agent results rejected by server", "agent", c.cfg.ID, "rejected", len(resp.Rejected))
		}
		lastAssignments = resp.Config
		if len(items) < agentproto.MaxRoundsPerSync {
			break
		}
	}
	if !gotResponse {
		return nil
	}
	if err := c.applyAssignmentsMode(ctx, lastAssignments, c.realignPending); err != nil {
		return err
	}
	c.realignPending = false
	return nil
}

func (c *Client) postSync(ctx context.Context, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
	resp, _, _, err := c.postSyncTimed(ctx, req)
	return resp, err
}

func (c *Client) postSyncTimed(ctx context.Context, req agentproto.SyncRequest) (agentproto.SyncResponse, time.Time, time.Time, error) {
	var resp agentproto.SyncResponse
	started, finished := time.Time{}, time.Time{}
	body, err := json.Marshal(req)
	if err != nil {
		return resp, started, finished, fmt.Errorf("agent: encode sync: %w", err)
	}
	c.ensureSession(ctx)
	for attempt := 0; attempt < 2; attempt++ {
		var status int
		resp, started, finished, status, err = c.doSyncOnce(ctx, body)
		if status == http.StatusUnauthorized && attempt == 0 && c.key != nil && c.recoverSession(ctx) {
			continue
		}
		if err != nil {
			return resp, started, finished, err
		}
		return resp, started, finished, nil
	}
	return resp, started, finished, errors.New("agent: sync unauthorized")
}

func (c *Client) doSyncOnce(ctx context.Context, body []byte) (agentproto.SyncResponse, time.Time, time.Time, int, error) {
	var resp agentproto.SyncResponse
	started, finished := time.Time{}, time.Time{}
	url := strings.TrimRight(c.cfg.ServerURL, "/") + agentroutes.SyncPath
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return resp, started, finished, 0, fmt.Errorf("agent: build sync request: %w", err)
	}
	if err := c.setRequestHeaders(httpReq, agentroutes.SyncPath, body); err != nil {
		return resp, started, finished, 0, err
	}
	rctx, cancel := context.WithTimeout(ctx, syncRequestTimeout)
	defer cancel()
	httpReq = httpReq.WithContext(rctx)
	// Time only the network round trip; body encoding/decoding must not bias
	// the clock offset estimate.
	started = time.Now()
	res, err := c.http.Do(httpReq)
	finished = time.Now()
	if err != nil {
		return resp, started, finished, 0, fmt.Errorf("agent: sync request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return resp, started, finished, res.StatusCode, fmt.Errorf("agent: sync returned HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	limited := io.LimitReader(res.Body, maxResponseBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return resp, started, finished, res.StatusCode, fmt.Errorf("agent: read sync response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return resp, started, finished, res.StatusCode, errors.New("agent: sync response is too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&resp); err != nil {
		return resp, started, finished, res.StatusCode, fmt.Errorf("agent: decode sync response: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return resp, started, finished, res.StatusCode, errors.New("agent: sync response contains extra JSON documents")
	}
	if resp.Protocol != agentproto.WireProtocolVersion {
		return resp, started, finished, res.StatusCode, fmt.Errorf("agent: unsupported server protocol %d", resp.Protocol)
	}
	if len(c.serverPub) == ed25519.PublicKeySize {
		if !agentauth.VerifyAssignments(c.serverPub, c.cfg.ID, resp.ConfigVersion, resp.Config, resp.AssignmentsSignature) {
			return resp, started, finished, res.StatusCode, errors.New("agent: assignment signature verification failed")
		}
	} else if c.unsignedWarn.CompareAndSwap(false, true) {
		c.logger.Warn("agent: server public key is not configured; assignment responses are not verified", "agent", c.cfg.ID)
	}
	return resp, started, finished, res.StatusCode, nil
}

func (c *Client) applyAssignments(ctx context.Context, incoming []model.Assignment) error {
	return c.applyAssignmentsMode(ctx, incoming, false)
}

func (c *Client) applyAssignmentsMode(ctx context.Context, incoming []model.Assignment, realign bool) error {
	clean := make([]model.Assignment, 0, len(incoming))
	seen := make(map[string]bool, len(incoming))
	for _, a := range incoming {
		if a.AgentID != c.cfg.ID {
			c.logger.Warn("ignoring assignment for another agent", "series", a.SeriesKey, "agent", a.AgentID)
			continue
		}
		if a.SeriesKey == "" || model.MeasurementKey(a.TargetID, a.ProbeName, a.AgentID, a.Host, a.Probe) != a.SeriesKey {
			c.logger.Warn("ignoring assignment with mismatched identity", "series", a.SeriesKey)
			continue
		}
		if seen[a.SeriesKey] {
			continue
		}
		if err := probe.ValidateSpec(a.Probe); err != nil {
			c.logger.Warn("ignoring unsupported probe on this platform", "series", a.SeriesKey, "err", err)
			continue
		}
		seen[a.SeriesKey] = true
		clean = append(clean, a)
	}
	// Ordinary syncs must not reset already-pending tick/jitter state. Only a
	// changed set is pushed to the scheduler, and only an explicit clock
	// calibration requests a full realignment.
	if assignmentsEqual(c.assigned, clean) && !realign {
		return nil
	}
	var err error
	if realign {
		err = c.sched.Realign(ctx, clean)
	} else {
		err = c.sched.Update(ctx, clean)
	}
	if err != nil {
		return err
	}
	c.assigned = clean
	return nil
}

func (c *Client) observeServerTime(resp agentproto.SyncResponse, started, finished time.Time) bool {
	measured, legacy, ok := measureServerOffset(resp, started, finished)
	if !ok {
		return false
	}
	if legacy && c.legacyClockLogged.CompareAndSwap(false, true) {
		c.logger.Warn("server does not provide full clock timestamps; using legacy server_time estimate",
			"agent", c.cfg.ID)
	}
	return c.applyClockOffset(measured)
}

// measureServerOffset implements the NTP four-timestamp offset formula
// ((t2-t1)+(t3-t4))/2. Server processing time cancels out when the response
// carries both arrival (t2) and pre-response (t3) timestamps. Older servers
// only expose server_time, which is treated as t2 and combined with the client
// round-trip midpoint as a compatibility fallback.
func measureServerOffset(resp agentproto.SyncResponse, started, finished time.Time) (time.Duration, bool, bool) {
	if started.IsZero() || finished.Before(started) {
		return 0, false, false
	}
	if !resp.ServerReceivedAt.IsZero() && !resp.ServerSentAt.IsZero() {
		if resp.ServerSentAt.Before(resp.ServerReceivedAt) {
			return 0, false, false
		}
		measured := (resp.ServerReceivedAt.Sub(started) + resp.ServerSentAt.Sub(finished)) / 2
		return measured, false, true
	}
	if resp.ServerTime.IsZero() {
		return 0, false, false
	}
	mid := started.Add(finished.Sub(started) / 2)
	return resp.ServerTime.Sub(mid), true, true
}

func (c *Client) applyClockOffset(measured time.Duration) bool {
	old := time.Duration(c.offsetNS.Load())
	if !c.offsetInitialized.Load() {
		c.offsetNS.Store(int64(measured))
		c.offsetInitialized.Store(true)
		if absDuration(measured) > serverTimeRealignLimit {
			c.logger.Info("agent clock offset updated", "agent", c.cfg.ID,
				"offset_ms", float64(measured)/float64(time.Millisecond))
			return true
		}
		return false
	}
	if absDuration(measured-old) > serverTimeRealignLimit {
		c.offsetNS.Store(int64(measured))
		c.logger.Info("agent clock offset updated", "agent", c.cfg.ID,
			"offset_ms", float64(measured)/float64(time.Millisecond))
		return true
	}
	if absDuration(measured-old) >= serverTimeDeadband {
		next := old + (measured-old)/serverTimeSmoothingDenom
		c.offsetNS.Store(int64(next))
	}
	return false
}

func assignmentsEqual(a, b []model.Assignment) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	byKey := make(map[string]model.Assignment, len(a))
	for _, asg := range a {
		if _, dup := byKey[asg.SeriesKey]; dup {
			return false
		}
		byKey[asg.SeriesKey] = asg
	}
	for _, asg := range b {
		old, ok := byKey[asg.SeriesKey]
		if !ok || old != asg {
			return false
		}
		delete(byKey, asg.SeriesKey)
	}
	return len(byKey) == 0
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// Round implements scheduler.Handler by durably appending to the local spool.
func (c *Client) Round(ctx context.Context, asg model.Assignment, round model.Round) {
	if round.SeriesKey == "" {
		round.SeriesKey = asg.SeriesKey
	}
	wire := agentproto.FromModel(round)
	payload, err := json.Marshal(wire)
	if err != nil {
		c.logger.Error("agent: encode round", "series", asg.SeriesKey, "err", err)
		return
	}
	if err := c.spool.add(ctx, string(payload), time.Now()); err != nil && ctx.Err() == nil {
		c.logger.Error("agent: spool round", "series", asg.SeriesKey, "err", err)
	}
}

// Infra implements scheduler.Handler. Collector failures are never spooled as
// target loss; they are logged for the operator.
func (c *Client) Infra(ctx context.Context, asg model.Assignment, at time.Time, detail string) {
	if ctx.Err() != nil {
		return
	}
	c.logger.Warn("agent probe infrastructure failure", "agent", c.cfg.ID,
		"series", asg.SeriesKey, "at", at.UTC(), "detail", detail)
}
