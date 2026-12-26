package admin

import (
	"errors"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/server"
)

// CheckResult is the validated configuration summary printed by the check
// command. AgentMode selects which subset of fields is populated.
type CheckResult struct {
	AgentMode bool
	Source    string
	Version   string

	AgentID      string
	ServerURL    string
	StateDir     string
	PollInterval time.Duration
	MaxOffline   time.Duration

	Listen           string
	DataDir          string
	Workers          int
	Targets          int
	Probes           int
	Series           int
	Alerts           int
	Notifiers        int
	RegisteredAgents int
}

// CheckConfig strictly validates a server or agent configuration and returns
// the values the CLI reports.
func CheckConfig(cfgPath string, agentMode bool) (CheckResult, error) {
	mode := config.ModeServer
	if agentMode {
		mode = config.ModeAgent
	}
	rt, err := config.LoadFile(cfgPath, mode)
	if err != nil {
		return CheckResult{}, err
	}
	if agentMode {
		if rt.AgentClient == nil {
			return CheckResult{}, errors.New("agent client configuration is missing")
		}
		return CheckResult{
			AgentMode:    true,
			Source:       rt.Source,
			Version:      rt.Version,
			AgentID:      rt.AgentClient.ID,
			ServerURL:    rt.AgentClient.ServerURL,
			StateDir:     rt.AgentClient.StateDir,
			PollInterval: rt.AgentClient.PollInterval,
			MaxOffline:   rt.AgentClient.MaxOffline,
		}, nil
	}
	if err := server.ValidateRuntime(rt, true); err != nil {
		return CheckResult{}, err
	}
	return CheckResult{
		Source:           rt.Source,
		Version:          rt.Version,
		Listen:           rt.Server.Listen,
		DataDir:          rt.Server.DataDir,
		Workers:          rt.Server.Workers,
		Targets:          len(rt.Targets),
		Probes:           len(rt.Probes),
		Series:           len(rt.Assignments),
		Alerts:           len(rt.Alerts),
		Notifiers:        len(rt.Notifiers),
		RegisteredAgents: len(rt.Agents),
	}, nil
}
