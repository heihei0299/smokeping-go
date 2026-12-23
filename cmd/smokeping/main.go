// Command smokeping is a Go rewrite of SmokePing with native ICMP ping,
// TCP connect timing, and UDP echo/closed-port probes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agent"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/probe"
	"github.com/heihei0299/smokeping-go/internal/resolve"
	"github.com/heihei0299/smokeping-go/internal/scheduler"
	"github.com/heihei0299/smokeping-go/internal/server"
)

var version = "dev"

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printUsage()
		return 2
	}
	switch args[0] {
	case "serve":
		return runServe(args[1:])
	case "agent":
		return runAgent(args[1:])
	case "check":
		return runCheck(args[1:])
	case "once":
		return runOnce(args[1:])
	case "version", "--version", "-version":
		fmt.Println(resolveVersion())
		return 0
	case "help", "--help", "-h":
		printUsage()
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", args[0])
		printUsage()
		return 2
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `SmokePing Go — native network latency and loss monitoring

Usage:
  smokeping serve  --config PATH [--log-level LEVEL]
  smokeping agent  --config PATH [--log-level LEVEL]
  smokeping check  --config PATH [--agent]
  smokeping once   --config PATH --target ID --probe NAME [--json]
  smokeping version

Commands:
  serve     run scheduler, storage, alerts, notifications, web UI and agent API
  agent     run an outbound remote probe worker
  check     strictly validate configuration and platform probe requirements
  once      execute one measurement round and print it without storing data
  version   print build version

Signals (serve):
  SIGHUP    atomically reload probes, targets, alerts, notifiers and agent tokens
  INT/TERM  graceful shutdown`)
}

func resolveVersion() string {
	if version != "" && version != "dev" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}
	return "dev"
}

func newLogger(level string) (*slog.Logger, error) {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "", "info":
		lvl = slog.LevelInfo
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		return nil, fmt.Errorf("log-level must be debug, info, warn, or error")
	}
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})), nil
}

func runServe(args []string) int {
	fs := flag.NewFlagSet("smokeping serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "configuration file")
	logLevel := fs.String("log-level", "info", "log level: debug, info, warn, error")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "serve requires --config PATH and no positional arguments")
		return 2
	}
	logger, err := newLogger(*logLevel)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	rt, err := config.LoadFile(*cfgPath, config.ModeServer)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := server.ValidateRuntime(rt, true); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	app, err := server.New(*cfgPath, rt, resolveVersion(), logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	baseCtx, stopSignals := setupSignals()
	defer stopSignals()
	reloads, stopReload := setupReloadSignal()
	defer stopReload()

	// app.Run owns final teardown. Keep shutdown gating so an in-flight
	// SIGHUP reload is canceled and finished before app.Run is allowed to
	// close storage, and derive reload contexts from the serve context.
	serveCtx, serveCancel := context.WithCancel(context.Background())
	defer serveCancel()
	reloadCtx, reloadCancel := context.WithCancel(serveCtx)
	defer reloadCancel()

	var reloadWG sync.WaitGroup
	reloadWG.Add(1)
	go func() {
		defer reloadWG.Done()
		runReloadLoop(reloadCtx, reloads, logger, app.Reload)
	}()

	// App.Run closes storage on every return path, including an early listener
	// or TLS failure. Install the shutdown hook so an in-flight SIGHUP reload
	// is always canceled and finished before the store can be closed.
	app.SetBeforeClose(func() {
		reloadCancel()
		reloadWG.Wait()
	})

	appDone := make(chan error, 1)
	go func() { appDone <- app.Run(serveCtx) }()

	var runErr error
	select {
	case <-baseCtx.Done():
		reloadCancel()
		reloadWG.Wait()
		serveCancel()
		runErr = <-appDone
	case runErr = <-appDone:
		reloadCancel()
		reloadWG.Wait()
		serveCancel()
	}
	if runErr != nil {
		fmt.Fprintln(os.Stderr, runErr)
		return 1
	}
	return 0
}

func runReloadLoop(ctx context.Context, reloads <-chan os.Signal, logger *slog.Logger, reload func(context.Context) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-reloads:
			if !ok {
				return
			}
			rctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			err := reload(rctx)
			cancel()
			if err != nil && ctx.Err() == nil {
				var pruneErr *server.ReloadPruneError
				if errors.Is(err, server.ErrReloadPrunePending) || errors.As(err, &pruneErr) {
					logger.Error("configuration reload applied; alert state prune pending retry", "err", err)
				} else {
					logger.Error("configuration reload failed; keeping previous configuration", "err", err)
				}
			}
		}
	}
}

func runAgent(args []string) int {
	fs := flag.NewFlagSet("smokeping agent", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "agent configuration file")
	logLevel := fs.String("log-level", "info", "log level: debug, info, warn, error")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "agent requires --config PATH and no positional arguments")
		return 2
	}
	logger, err := newLogger(*logLevel)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	rt, err := config.LoadFile(*cfgPath, config.ModeAgent)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	client, err := agent.New(rt, resolveVersion(), logger)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	ctx, stop := setupSignals()
	defer stop()
	if err := client.Run(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func runCheck(args []string) int {
	fs := flag.NewFlagSet("smokeping check", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "configuration file")
	agentMode := fs.Bool("agent", false, "validate as an agent client configuration")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "check requires --config PATH and no positional arguments")
		return 2
	}
	mode := config.ModeServer
	if *agentMode {
		mode = config.ModeAgent
	}
	rt, err := config.LoadFile(*cfgPath, mode)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *agentMode {
		if rt.AgentClient == nil {
			fmt.Fprintln(os.Stderr, "agent client configuration is missing")
			return 1
		}
		fmt.Printf("configuration OK (agent)\nsource: %s\nversion: %s\nagent_id: %s\nserver_url: %s\nstate_dir: %s\npoll_interval: %s\nmax_offline: %s\n",
			rt.Source, rt.Version, rt.AgentClient.ID, rt.AgentClient.ServerURL,
			rt.AgentClient.StateDir, rt.AgentClient.PollInterval, rt.AgentClient.MaxOffline)
		return 0
	}
	if err := server.ValidateRuntime(rt, true); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	activeAlerts := len(rt.Alerts)
	fmt.Printf("configuration OK (server)\nsource: %s\nversion: %s\nlisten: %s\ndata_dir: %s\nworkers: %d\ntargets: %d\nprobes: %d\nseries: %d\nalerts: %d\nnotifiers: %d\nregistered_agents: %d\n",
		rt.Source, rt.Version, rt.Server.Listen, rt.Server.DataDir, rt.Server.Workers,
		len(rt.Targets), len(rt.Probes), len(rt.Assignments), activeAlerts,
		len(rt.Notifiers), len(rt.Agents))
	return 0
}

type onceResult struct {
	SeriesKey   string    `json:"series_key"`
	TargetID    string    `json:"target_id"`
	ProbeName   string    `json:"probe_name"`
	ProbeType   string    `json:"probe_type"`
	Host        string    `json:"host"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Sent        int       `json:"sent"`
	Received    int       `json:"received"`
	LossPct     float64   `json:"loss_pct"`
	RTTMinMS    float64   `json:"rtt_min_ms,omitempty"`
	RTTMedianMS float64   `json:"rtt_median_ms,omitempty"`
	RTTAvgMS    float64   `json:"rtt_avg_ms,omitempty"`
	RTTMaxMS    float64   `json:"rtt_max_ms,omitempty"`
	StddevMS    float64   `json:"rtt_stddev_ms,omitempty"`
	Error       string    `json:"error,omitempty"`
	Resolved    string    `json:"resolved_addr,omitempty"`
	DurationMS  int64     `json:"duration_ms"`
	Infra       bool      `json:"infrastructure_failure,omitempty"`
	Detail      string    `json:"detail,omitempty"`
}

func runOnce(args []string) int {
	fs := flag.NewFlagSet("smokeping once", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "configuration file")
	targetID := fs.String("target", "", "target id")
	probeName := fs.String("probe", "", "probe name from the target's probe list")
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *cfgPath == "" || *targetID == "" || *probeName == "" || fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "once requires --config PATH --target ID --probe NAME")
		return 2
	}
	pname := *probeName
	rt, err := config.LoadFile(*cfgPath, config.ModeServer)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	target, ok := rt.TargetByID(*targetID)
	if !ok {
		fmt.Fprintf(os.Stderr, "target %q not found\n", *targetID)
		return 1
	}
	found := false
	for _, name := range target.Probes {
		if name == pname {
			found = true
			break
		}
	}
	if !found {
		fmt.Fprintf(os.Stderr, "probe %q is not configured on target %q\n", pname, *targetID)
		return 1
	}
	ps, ok := rt.Probes[pname]
	if !ok {
		fmt.Fprintf(os.Stderr, "probe %q not found\n", pname)
		return 1
	}
	if err := probe.ValidateSpec(ps); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	asg := model.AssignmentFor(target, ps)
	timeout := ps.Interval + time.Duration(ps.Samples)*ps.Spacing + 5*time.Second
	if timeout < 15*time.Second {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ex := scheduler.ExecuteRound(ctx, resolve.New(60*time.Second), asg, time.Now().UTC())
	r := ex.Round
	out := onceResult{
		SeriesKey: asg.SeriesKey, TargetID: target.ID, ProbeName: pname,
		ProbeType: ps.Type, Host: target.Host, ScheduledAt: r.ScheduledAt,
		Sent: r.Sent, Received: r.Received, LossPct: r.LossPct(),
		Error: r.Error, Resolved: r.Resolved, DurationMS: r.DurationMS,
		Infra: ex.Infra, Detail: ex.Detail,
	}
	if r.Received > 0 {
		out.RTTMinMS = r.RTTMinUS / 1000
		out.RTTMedianMS = r.RTTMedianUS / 1000
		out.RTTAvgMS = r.RTTAvgUS / 1000
		out.RTTMaxMS = r.RTTMaxUS / 1000
		out.StddevMS = r.RTTStddevUS / 1000
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(out)
	} else {
		if ex.Infra {
			fmt.Printf("target=%s probe=%s host=%s infrastructure_failure=true detail=%q\n", target.ID, pname, target.Host, ex.Detail)
		} else {
			fmt.Printf("target=%s probe=%s host=%s resolved=%s sent=%d received=%d loss=%.1f%% error=%q\n",
				target.ID, pname, target.Host, r.Resolved, r.Sent, r.Received, out.LossPct, r.Error)
			if r.Received > 0 {
				fmt.Printf("rtt_ms min=%.3f median=%.3f avg=%.3f max=%.3f stddev=%.3f\n",
					out.RTTMinMS, out.RTTMedianMS, out.RTTAvgMS, out.RTTMaxMS, out.StddevMS)
			}
		}
	}
	if ex.Infra {
		if ex.Detail != "" && !*asJSON {
			fmt.Fprintln(os.Stderr, ex.Detail)
		}
		return 1
	}
	return 0
}
