package server

import (
	"context"

	"github.com/heihei0299/smokeping-go/internal/agentapi"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// RecordAgentAuth logs one agent authentication decision with identity,
// key fingerprint, host, and request id, and updates its metric.
func (a *App) RecordAgentAuth(ev agentapi.AgentAuditEvent) {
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
				SeriesKey: r.SeriesKey, ScheduledAt: r.ScheduledAt, Reason: storage.RejectUnknownSeries,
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
	// Assignments and their config version come from one runtime snapshot so
	// a reload during the sync cannot pair new assignments with an old version.
	rt := a.currentRuntime()
	resp.Config = rt.ActiveAssignments(agentID)
	resp.ConfigVersion = rt.Version
	return resp, nil
}
