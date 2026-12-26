package web

import (
	"fmt"
	"net/http"

	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

func (s *Server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	st := contract.Stats{}
	if s.deps.Stats != nil {
		st = s.deps.Stats()
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	writeCounter := func(name, help string, value uint64) {
		fmt.Fprintf(w, "# HELP smokeping_%s %s\n# TYPE smokeping_%s counter\nsmokeping_%s %d\n", name, help, name, name, value)
	}
	writeGauge := func(name, help string, value int64) {
		fmt.Fprintf(w, "# HELP smokeping_%s %s\n# TYPE smokeping_%s gauge\nsmokeping_%s %d\n", name, help, name, name, value)
	}
	writeCounter("rounds_inserted_total", "Measurement rounds persisted.", st.RoundsInserted)
	writeCounter("rounds_duplicate_total", "Duplicate round submissions ignored.", st.RoundsDuplicate)
	writeCounter("rounds_rejected_total", "Round submissions rejected during validation.", st.RoundsRejected)
	writeCounter("probe_infrastructure_failures_total", "Collector-local probe failures not counted as packet loss.", st.ProbeInfrastructure)
	writeCounter("agent_sync_requests_total", "Authorized agent sync requests.", st.AgentSyncRequests)
	writeCounter("agent_results_rejected_total", "Agent results rejected or unauthorized.", st.AgentResultsRejected)
	writeCounter("agent_auth_success_total", "Successful agent authentication decisions.", st.AgentAuthSuccess)
	writeCounter("agent_auth_failures_total", "Rejected agent authentication decisions.", st.AgentAuthFailures)
	writeCounter("agent_enrollments_total", "Agents enrolled through one-time join tokens.", st.AgentEnrollments)
	writeCounter("agent_renewals_total", "Agent session credentials renewed.", st.AgentRenewals)
	writeCounter("notifications_delivered_total", "Notifications delivered successfully.", st.NotificationsDelivered)
	writeCounter("notifications_failed_total", "Notifications permanently failed.", st.NotificationsFailed)
	writeGauge("scheduler_dispatched", "Measurement rounds dispatched by the scheduler.", st.SchedulerDispatched)
	writeGauge("scheduler_completed", "Measurement rounds completed.", st.SchedulerCompleted)
	writeGauge("scheduler_infrastructure_failures", "Probe rounds that failed at the collector.", st.SchedulerInfrastructure)
	writeGauge("scheduler_skipped_overlap", "Ticks skipped because the prior round was still running.", st.SchedulerSkippedOverlap)
	writeGauge("scheduler_handler_errors", "Result handler panics or errors.", st.SchedulerHandlerErrors)
	if !st.StartedAt.IsZero() {
		writeGauge("started_at_seconds", "Unix time at which this process started.", st.StartedAt.Unix())
	}
}
