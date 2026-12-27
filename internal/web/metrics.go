package web

import (
	"fmt"
	"net/http"

	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

// Metric names emitted by handleMetrics, without the smokeping_ prefix.
const (
	metricRoundsInsertedTotal             = "rounds_inserted_total"
	metricRoundsDuplicateTotal            = "rounds_duplicate_total"
	metricRoundsRejectedTotal             = "rounds_rejected_total"
	metricProbeInfrastructureFailures     = "probe_infrastructure_failures_total"
	metricAgentSyncRequestsTotal          = "agent_sync_requests_total"
	metricAgentResultsRejectedTotal       = "agent_results_rejected_total"
	metricAgentAuthSuccessTotal           = "agent_auth_success_total"
	metricAgentAuthFailuresTotal          = "agent_auth_failures_total"
	metricAgentEnrollmentsTotal           = "agent_enrollments_total"
	metricAgentRenewalsTotal              = "agent_renewals_total"
	metricNotificationsDeliveredTotal     = "notifications_delivered_total"
	metricNotificationsFailedTotal        = "notifications_failed_total"
	metricAlertRoundsSkippedOutOfOrder    = "alert_rounds_skipped_out_of_order_total"
	metricSchedulerDispatched             = "scheduler_dispatched"
	metricSchedulerCompleted              = "scheduler_completed"
	metricSchedulerInfrastructureFailures = "scheduler_infrastructure_failures"
	metricSchedulerSkippedOverlap         = "scheduler_skipped_overlap"
	metricSchedulerHandlerErrors          = "scheduler_handler_errors"
	metricStartedAtSeconds                = "started_at_seconds"
)

// metricNames lists every metric handleMetrics can emit, in output order.
// TestMetricsNamesContract pins this list and the /metrics text against it;
// started_at_seconds is emitted only when the process start time is known.
var metricNames = []string{
	metricRoundsInsertedTotal,
	metricRoundsDuplicateTotal,
	metricRoundsRejectedTotal,
	metricProbeInfrastructureFailures,
	metricAgentSyncRequestsTotal,
	metricAgentResultsRejectedTotal,
	metricAgentAuthSuccessTotal,
	metricAgentAuthFailuresTotal,
	metricAgentEnrollmentsTotal,
	metricAgentRenewalsTotal,
	metricNotificationsDeliveredTotal,
	metricNotificationsFailedTotal,
	metricAlertRoundsSkippedOutOfOrder,
	metricSchedulerDispatched,
	metricSchedulerCompleted,
	metricSchedulerInfrastructureFailures,
	metricSchedulerSkippedOverlap,
	metricSchedulerHandlerErrors,
	metricStartedAtSeconds,
}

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
	writeCounter(metricRoundsInsertedTotal, "Measurement rounds persisted.", st.RoundsInserted)
	writeCounter(metricRoundsDuplicateTotal, "Duplicate round submissions ignored.", st.RoundsDuplicate)
	writeCounter(metricRoundsRejectedTotal, "Round submissions rejected during validation.", st.RoundsRejected)
	writeCounter(metricProbeInfrastructureFailures, "Agent-local probe failures not counted as packet loss.", st.ProbeInfrastructure)
	writeCounter(metricAgentSyncRequestsTotal, "Authorized agent sync requests.", st.AgentSyncRequests)
	writeCounter(metricAgentResultsRejectedTotal, "Agent results rejected or unauthorized.", st.AgentResultsRejected)
	writeCounter(metricAgentAuthSuccessTotal, "Successful agent authentication decisions.", st.AgentAuthSuccess)
	writeCounter(metricAgentAuthFailuresTotal, "Rejected agent authentication decisions.", st.AgentAuthFailures)
	writeCounter(metricAgentEnrollmentsTotal, "Agents enrolled through one-time join tokens.", st.AgentEnrollments)
	writeCounter(metricAgentRenewalsTotal, "Agent session credentials renewed.", st.AgentRenewals)
	writeCounter(metricNotificationsDeliveredTotal, "Notifications delivered successfully.", st.NotificationsDelivered)
	writeCounter(metricNotificationsFailedTotal, "Notifications permanently failed.", st.NotificationsFailed)
	writeCounter(metricAlertRoundsSkippedOutOfOrder, "Alert evaluations skipped because the round was at or before the watermark.", st.AlertOutOfOrderSkipped)
	writeGauge(metricSchedulerDispatched, "Measurement rounds dispatched by the scheduler.", st.SchedulerDispatched)
	writeGauge(metricSchedulerCompleted, "Measurement rounds completed.", st.SchedulerCompleted)
	writeGauge(metricSchedulerInfrastructureFailures, "Probe rounds that failed at the agent.", st.SchedulerInfrastructure)
	writeGauge(metricSchedulerSkippedOverlap, "Ticks skipped because the prior round was still running.", st.SchedulerSkippedOverlap)
	writeGauge(metricSchedulerHandlerErrors, "Result handler panics or errors.", st.SchedulerHandlerErrors)
	if !st.StartedAt.IsZero() {
		writeGauge(metricStartedAtSeconds, "Unix time at which this process started.", st.StartedAt.Unix())
	}
}
