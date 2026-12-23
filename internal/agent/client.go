// Package agent implements the outbound-only remote probe worker. It polls
// the server for assignments, executes due rounds on the local scheduler,
// spools results durably, and uploads them idempotently.
package agent

import (
	"bytes"
	"context"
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

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/probe"
	"github.com/heihei0299/smokeping-go/internal/resolve"
	"github.com/heihei0299/smokeping-go/internal/scheduler"
)

const (
	syncRequestTimeout = 25 * time.Second
	maxResponseBytes   = 16 << 20
	maxSyncBatches     = 20
)

// Client is one remote agent process.
type Client struct {
	cfg     config.AgentClientConfig
	version string
	logger  *slog.Logger
	spool   *spool
	http    *http.Client
	sched   *scheduler.Scheduler

	offsetNS atomic.Int64

	assigned       []model.Assignment
	lastSuccess    time.Time
	offlineStopped bool
}

// New opens the durable spool and prepares the local scheduler. Run starts
// probing and network synchronization.
func New(rt *config.Runtime, version string, logger *slog.Logger) (*Client, error) {
	if rt == nil || rt.AgentClient == nil {
		return nil, errors.New("agent: missing agent client configuration")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if version == "" {
		version = "dev"
	}
	cfg := *rt.AgentClient
	sp, err := openSpool(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: cfg.AllowInsecure}, //nolint:gosec // explicitly configured per agent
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
	workers := 16
	if rt.Server.Workers > 0 && rt.Server.Workers < workers {
		workers = rt.Server.Workers
	}
	c.sched = scheduler.New(workers, cfg.ID, resolve.New(60*time.Second), c, logger)
	c.sched.SetClock(func() time.Time {
		return time.Now().Add(time.Duration(c.offsetNS.Load())).UTC()
	})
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
				_ = c.sched.Update(uctx, nil)
				ucancel()
				c.assigned = nil
				c.offlineStopped = true
			}
		}
		timer.Reset(c.cfg.PollInterval)
	}
}

func (c *Client) syncOnce(ctx context.Context) error {
	lastAssignments := []model.Assignment(nil)
	gotResponse := false
	for batch := 0; batch < maxSyncBatches; batch++ {
		items, err := c.spool.pending(ctx, agentproto.MaxRoundsPerSync)
		if err != nil {
			return err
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
		if len(items) == 0 && gotResponse {
			break
		}
		req := agentproto.SyncRequest{
			Protocol: agentproto.ProtocolVersion,
			AgentID:  c.cfg.ID,
			Version:  c.version,
			Results:  results,
		}
		started := time.Now()
		resp, err := c.postSync(ctx, req)
		finished := time.Now()
		if err != nil {
			return err
		}
		gotResponse = true
		if !resp.ServerTime.IsZero() {
			mid := started.Add(finished.Sub(started) / 2)
			off := resp.ServerTime.Sub(mid)
			old := time.Duration(c.offsetNS.Swap(int64(off)))
			if absDuration(off-old) > 250*time.Millisecond {
				c.logger.Info("agent clock offset updated", "agent", c.cfg.ID,
					"offset_ms", float64(off)/float64(time.Millisecond))
			}
		}
		// Delete rows only after the server returned a valid protocol
		// response. Rejected records are permanently accounted for by the
		// server and must not be retried forever.
		if err := c.spool.remove(ctx, ids); err != nil {
			return err
		}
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
	return c.applyAssignments(ctx, lastAssignments)
}

func (c *Client) postSync(ctx context.Context, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
	var resp agentproto.SyncResponse
	body, err := json.Marshal(req)
	if err != nil {
		return resp, fmt.Errorf("agent: encode sync: %w", err)
	}
	url := strings.TrimRight(c.cfg.ServerURL, "/") + "/api/v1/agent/sync"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return resp, fmt.Errorf("agent: build sync request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+c.cfg.Token)
	httpReq.Header.Set("User-Agent", "smokeping-go-agent/"+c.version)
	ctx, cancel := context.WithTimeout(ctx, syncRequestTimeout)
	defer cancel()
	httpReq = httpReq.WithContext(ctx)
	res, err := c.http.Do(httpReq)
	if err != nil {
		return resp, fmt.Errorf("agent: sync request: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return resp, fmt.Errorf("agent: sync returned HTTP %d: %s", res.StatusCode, strings.TrimSpace(string(msg)))
	}
	limited := io.LimitReader(res.Body, maxResponseBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return resp, fmt.Errorf("agent: read sync response: %w", err)
	}
	if len(raw) > maxResponseBytes {
		return resp, errors.New("agent: sync response is too large")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&resp); err != nil {
		return resp, fmt.Errorf("agent: decode sync response: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return resp, errors.New("agent: sync response contains extra JSON documents")
	}
	if resp.Protocol != agentproto.ProtocolVersion {
		return resp, fmt.Errorf("agent: unsupported server protocol %d", resp.Protocol)
	}
	return resp, nil
}

func (c *Client) applyAssignments(ctx context.Context, incoming []model.Assignment) error {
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
	// Re-arm scheduled entries when the server clock offset changed enough
	// to move the next aligned tick.
	c.assigned = clean
	return c.sched.Update(ctx, clean)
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
