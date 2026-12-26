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

	"github.com/heihei0299/smokeping-go/internal/admin"
	"github.com/heihei0299/smokeping-go/internal/agent"
	"github.com/heihei0299/smokeping-go/internal/config"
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
		if len(args) > 1 {
			switch args[1] {
			case "keygen":
				return runAgentKeygen(args[2:])
			case "join-token":
				return runAgentJoinToken(args[2:])
			case "revoke":
				return runAgentRevoke(args[2:])
			case "tpm-challenge":
				return runAgentTPMChallenge(args[2:])
			case "tpm-attestation":
				return runAgentTPMAttestation(args[2:])
			}
		}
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
  smokeping agent keygen --key-file PATH | --config PATH
  smokeping agent join-token --config SERVER_CONFIG --agent ID [--ttl 10m]
  smokeping agent revoke --config SERVER_CONFIG --agent ID | --host HOST
  smokeping agent tpm-challenge --config AGENT_CONFIG
  smokeping agent tpm-attestation --config AGENT_CONFIG --quote FILE --signature FILE [--out FILE]
  smokeping check  --config PATH [--agent]
  smokeping once   --config PATH --target ID --probe NAME [--json]
  smokeping version

Commands:
  serve     run scheduler, storage, alerts, notifications, web UI and agent API
  agent     run an outbound remote probe worker
  join-token mint a one-time enrollment token for an agent
  revoke    revoke an enrolled agent or every agent on a host
  tpm-challenge  print the TPM qualifying data hex for this agent key
  tpm-attestation  wrap tpm2_quote output as agent.attestation_file JSON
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
	client, err := agent.New(agent.Config{AgentClient: rt.AgentClient, Workers: rt.Server.Workers}, resolveVersion(), logger)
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

// exitCode maps admin errors to CLI exit statuses: invocation errors return 2
// and every other failure returns 1.
func exitCode(err error) int {
	if admin.IsUsage(err) {
		return 2
	}
	return 1
}

// fail prints an error returned by internal/admin and selects its exit status.
func fail(err error) int {
	fmt.Fprintln(os.Stderr, err)
	return exitCode(err)
}

// runAgentKeygen creates or reads an agent signing key and prints the public
// key to register on the central server.
func runAgentKeygen(args []string) int {
	fs := flag.NewFlagSet("smokeping agent keygen", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	keyFile := fs.String("key-file", "", "path of the Ed25519 private key file")
	cfgPath := fs.String("config", "", "agent configuration file used to locate key_file")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "agent keygen takes no positional arguments")
		return 2
	}
	res, err := admin.Keygen(admin.KeygenOptions{ConfigPath: *cfgPath, KeyFile: *keyFile})
	if err != nil {
		return fail(err)
	}
	fmt.Printf("key_file: %s\n", res.KeyFile)
	fmt.Printf("created: %t\n", res.Created)
	fmt.Printf("public_key: %s\n", res.PublicKey)
	fmt.Printf("fingerprint: %s\n", res.Fingerprint)
	return 0
}

// runAgentTPMChallenge prints the qualifying data hex that must be passed to
// `tpm2_quote --qual-data` so the quote is bound to this agent and key.
func runAgentTPMChallenge(args []string) int {
	fs := flag.NewFlagSet("smokeping agent tpm-challenge", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "agent configuration file")
	agentID := fs.String("agent-id", "", "agent id (overrides configuration)")
	keyFile := fs.String("key-file", "", "Ed25519 private key file (overrides configuration)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "agent tpm-challenge takes no positional arguments")
		return 2
	}
	res, err := admin.TPMChallenge(admin.TPMChallengeOptions{
		ConfigPath: *cfgPath,
		AgentID:    *agentID,
		KeyFile:    *keyFile,
	})
	if err != nil {
		return fail(err)
	}
	fmt.Printf("agent_id: %s\nqualifying_data_hex: %s\n", res.AgentID, res.QualifyingDataHex)
	return 0
}

// runAgentTPMAttestation wraps tpm2_quote output into the JSON envelope that
// agent.attestation_file expects, after checking the quote is bound to this
// agent identity and signing key.
func runAgentTPMAttestation(args []string) int {
	fs := flag.NewFlagSet("smokeping agent tpm-attestation", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "agent configuration file")
	agentID := fs.String("agent-id", "", "agent id (overrides configuration)")
	keyFile := fs.String("key-file", "", "Ed25519 private key file (overrides configuration)")
	quotePath := fs.String("quote", "", "TPM2B_ATTEST file written by tpm2_quote -m")
	sigPath := fs.String("signature", "", "TPMT_SIGNATURE file written by tpm2_quote -s")
	outPath := fs.String("out", "", "output path; defaults to stdout")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *quotePath == "" || *sigPath == "" {
		fmt.Fprintln(os.Stderr, "agent tpm-attestation requires --quote FILE --signature FILE")
		return 2
	}
	res, err := admin.TPMAttestation(admin.TPMAttestationOptions{
		ConfigPath:    *cfgPath,
		AgentID:       *agentID,
		KeyFile:       *keyFile,
		QuotePath:     *quotePath,
		SignaturePath: *sigPath,
	})
	if err != nil {
		return fail(err)
	}
	if *outPath == "" {
		if _, err := os.Stdout.Write(res.Payload); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if err := os.WriteFile(*outPath, res.Payload, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Printf("attestation_file: %s\n", *outPath)
	return 0
}

// runAgentJoinToken mints a one-time enrollment token for an agent whose
// server registration has enrollment enabled.
func runAgentJoinToken(args []string) int {
	fs := flag.NewFlagSet("smokeping agent join-token", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "server configuration file")
	agentID := fs.String("agent", "", "agent id allowed to enroll")
	ttl := fs.Duration("ttl", 0, "join token lifetime (default agent_auth.enrollment_ttl)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *cfgPath == "" || *agentID == "" {
		fmt.Fprintln(os.Stderr, "agent join-token requires --config PATH --agent ID")
		return 2
	}
	res, err := admin.MintJoinToken(admin.JoinTokenOptions{
		ConfigPath: *cfgPath,
		AgentID:    *agentID,
		TTL:        *ttl,
	})
	if err != nil {
		return fail(err)
	}
	fmt.Printf("agent_id: %s\ntoken: %s\nexpires_at: %s\n", res.AgentID, res.Token, res.ExpiresAt.Format(time.RFC3339))
	return 0
}

// runAgentRevoke revokes one enrolled agent or every enrolled agent on a host.
func runAgentRevoke(args []string) int {
	fs := flag.NewFlagSet("smokeping agent revoke", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	cfgPath := fs.String("config", "", "server configuration file")
	agentID := fs.String("agent", "", "agent id to revoke")
	host := fs.String("host", "", "host whose enrolled agents are revoked")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *cfgPath == "" || (*agentID == "") == (*host == "") {
		fmt.Fprintln(os.Stderr, "agent revoke requires --config PATH and exactly one of --agent ID or --host HOST")
		return 2
	}
	if *agentID != "" {
		res, err := admin.RevokeAgent(*cfgPath, *agentID)
		if err != nil {
			return fail(err)
		}
		if res.Revoked {
			fmt.Printf("revoked agent: %s\n", res.AgentID)
		} else {
			fmt.Printf("no active credential for agent: %s\n", res.AgentID)
		}
		return 0
	}
	res, err := admin.RevokeHost(*cfgPath, *host)
	if err != nil {
		return fail(err)
	}
	fmt.Printf("revoked %d credential(s) on host: %s\n", res.Count, res.Host)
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
	res, err := admin.CheckConfig(*cfgPath, *agentMode)
	if err != nil {
		return fail(err)
	}
	if res.AgentMode {
		fmt.Printf("configuration OK (agent)\nsource: %s\nversion: %s\nagent_id: %s\nserver_url: %s\nstate_dir: %s\npoll_interval: %s\nmax_offline: %s\n",
			res.Source, res.Version, res.AgentID, res.ServerURL, res.StateDir, res.PollInterval, res.MaxOffline)
		return 0
	}
	fmt.Printf("configuration OK (server)\nsource: %s\nversion: %s\nlisten: %s\ndata_dir: %s\nworkers: %d\ntargets: %d\nprobes: %d\nseries: %d\nalerts: %d\nnotifiers: %d\nregistered_agents: %d\n",
		res.Source, res.Version, res.Listen, res.DataDir, res.Workers, res.Targets, res.Probes, res.Series, res.Alerts, res.Notifiers, res.RegisteredAgents)
	return 0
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
	res, err := admin.Once(admin.OnceOptions{
		ConfigPath: *cfgPath,
		TargetID:   *targetID,
		ProbeName:  *probeName,
	})
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
	} else {
		if res.Infra {
			fmt.Printf("target=%s probe=%s host=%s infrastructure_failure=true detail=%q\n", res.TargetID, res.ProbeName, res.Host, res.Detail)
		} else {
			fmt.Printf("target=%s probe=%s host=%s resolved=%s sent=%d received=%d loss=%.1f%% error=%q\n",
				res.TargetID, res.ProbeName, res.Host, res.Resolved, res.Sent, res.Received, res.LossPct, res.Error)
			if res.Received > 0 {
				fmt.Printf("rtt_ms min=%.3f median=%.3f avg=%.3f max=%.3f stddev=%.3f\n",
					res.RTTMinMS, res.RTTMedianMS, res.RTTAvgMS, res.RTTMaxMS, res.StddevMS)
			}
		}
	}
	if res.Infra {
		if res.Detail != "" && !*asJSON {
			fmt.Fprintln(os.Stderr, res.Detail)
		}
		return 1
	}
	return 0
}
