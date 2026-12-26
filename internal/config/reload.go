package config

import "github.com/heihei0299/smokeping-go/internal/model"

// ActiveAssignments returns the assignments executed by one agent. An empty
// agent ID selects central/local assignments.
func (r *Runtime) ActiveAssignments(agentID string) []model.Assignment {
	out := make([]model.Assignment, 0)
	for _, a := range r.Assignments {
		if a.AgentID == agentID {
			out = append(out, a)
		}
	}
	return out
}

// TargetByID looks up target metadata.
func (r *Runtime) TargetByID(id string) (model.TargetSpec, bool) {
	for _, t := range r.Targets {
		if t.ID == id {
			return t, true
		}
	}
	return model.TargetSpec{}, false
}

// ReloadSafe reports whether changing from old to new requires a restart.
func ReloadSafe(old, new *Runtime) bool {
	return old.Server.Listen == new.Server.Listen &&
		old.Server.DataDir == new.Server.DataDir &&
		old.Server.Workers == new.Server.Workers &&
		old.Server.TLSCert == new.Server.TLSCert &&
		old.Server.TLSKey == new.Server.TLSKey &&
		old.Server.TLSClientCA == new.Server.TLSClientCA &&
		old.AgentAuth.SigningKeyFile == new.AgentAuth.SigningKeyFile &&
		old.Storage == new.Storage
}
