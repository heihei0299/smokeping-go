package server

import (
	"errors"
	"fmt"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/probe"
)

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
