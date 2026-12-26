package server

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/heihei0299/smokeping-go/internal/agentapi"
	"github.com/heihei0299/smokeping-go/internal/alert"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

// runtimeState groups the configuration aggregate with the narrowed read-only
// views derived from it. The whole state is swapped as one pointer, so a
// reload can never expose a runtime alongside views built from a different
// one, and each runtime keeps a stable Snapshot pointer for web caches.
type runtimeState struct {
	rt       *config.Runtime
	snapshot *contract.Snapshot
	agentAPI *agentapi.Config
	alerts   alert.Config
}

func newRuntimeState(rt *config.Runtime) *runtimeState {
	return &runtimeState{
		rt: rt,
		snapshot: &contract.Snapshot{
			Server:       rt.Server,
			Storage:      rt.Storage,
			Presentation: rt.Presentation,
			Probes:       rt.Probes,
			Targets:      rt.Targets,
			Assignments:  rt.Assignments,
			Version:      rt.Version,
		},
		agentAPI: &agentapi.Config{
			Server:    rt.Server,
			Agents:    rt.Agents,
			AgentAuth: rt.AgentAuth,
			Version:   rt.Version,
		},
		alerts: alert.Config{Alerts: rt.Alerts, Server: rt.Server},
	}
}

// runtimeManager owns the active runtime state plus every mutation path that
// swaps it or prunes state derived from it: reload serialization, the
// prune-retry flag, and the ingest/eval locks the prune must hold. App keeps
// component assembly and lifecycle and delegates the views and reload to it.
type runtimeManager struct {
	cfgPath string
	logger  *slog.Logger

	state      atomic.Pointer[runtimeState]
	reloadMu   sync.Mutex
	pruneRetry atomic.Bool
	ingestMu   sync.Mutex
	evalMu     sync.Mutex

	registerSeries   func(context.Context, []model.Assignment) error
	updateSchedule   func(context.Context, []model.Assignment) error
	pruneAlertStates func(context.Context, map[string]bool, map[string]bool) (int64, error)
}

func newRuntimeManager(cfgPath string, logger *slog.Logger, rt *config.Runtime,
	registerSeries func(context.Context, []model.Assignment) error,
	updateSchedule func(context.Context, []model.Assignment) error,
	pruneAlertStates func(context.Context, map[string]bool, map[string]bool) (int64, error),
) *runtimeManager {
	m := &runtimeManager{
		cfgPath:          cfgPath,
		logger:           logger,
		registerSeries:   registerSeries,
		updateSchedule:   updateSchedule,
		pruneAlertStates: pruneAlertStates,
	}
	m.state.Store(newRuntimeState(rt))
	return m
}

func (m *runtimeManager) currentRuntime() *config.Runtime {
	if st := m.state.Load(); st != nil {
		return st.rt
	}
	return nil
}

func (m *runtimeManager) currentSnapshot() *contract.Snapshot {
	if st := m.state.Load(); st != nil {
		return st.snapshot
	}
	return nil
}

func (m *runtimeManager) currentAgentConfig() *agentapi.Config {
	if st := m.state.Load(); st != nil {
		return st.agentAPI
	}
	return nil
}

func (m *runtimeManager) currentAlertConfig() alert.Config {
	if st := m.state.Load(); st != nil {
		return st.alerts
	}
	return alert.Config{}
}
