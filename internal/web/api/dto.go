package api

// This file declares the JSON response contracts of the /api/v1 handlers in
// api.go. The handlers build their payloads as map literals; the structs below
// are the typed description of those payloads and exist for the contract
// tests:
//
//   - golden_test.go snapshots the real handler output for every endpoint and
//     graph shape;
//   - contract_test.go compares these Go field sets with the TypeScript
//     interfaces in web/src/api/types.ts and asserts that each response struct
//     lists exactly the keys present in the matching golden snapshot.
//
// A key added to a handler map therefore has to be reflected here, in
// types.ts, and in the golden snapshot.

import (
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/web/views"
)

// TargetsResponse is the body of /api/v1/targets.
type TargetsResponse struct {
	GeneratedAt      time.Time          `json:"generated_at"`
	FreshnessSeconds int64              `json:"freshness_seconds"`
	Targets          []views.TargetView `json:"targets"`
}

// TargetDetailResponse is the body of /api/v1/targets/{id}.
type TargetDetailResponse struct {
	GeneratedAt      time.Time               `json:"generated_at"`
	FreshnessSeconds int64                   `json:"freshness_seconds"`
	Target           views.TargetView        `json:"target"`
	Alerts           []views.AlertRecord     `json:"alerts"`
	DetailRanges     []views.DetailRangeView `json:"detail_ranges"`
}

// SeriesResponse is the body of /api/v1/series. TotalLossPct is null when the
// window contains no sent samples.
type SeriesResponse struct {
	Series          model.SeriesMeta `json:"series"`
	From            time.Time        `json:"from"`
	To              time.Time        `json:"to"`
	StepSeconds     int64            `json:"step_seconds"`
	IntervalSeconds int64            `json:"interval_seconds"`
	Samples         int              `json:"samples"`
	ProbeDesc       string           `json:"probe_desc"`
	Unit            string           `json:"unit"`
	TotalSent       int64            `json:"total_sent"`
	TotalReceived   int64            `json:"total_received"`
	TotalLossPct    *float64         `json:"total_loss_pct"`
	Points          []model.Point    `json:"points"`
}

// GraphResponse is the body of /api/v1/graph. Series uses graphSeries so the
// default, compact and overlay point shapes share one element contract.
type GraphResponse struct {
	From        time.Time     `json:"from"`
	To          time.Time     `json:"to"`
	StepSeconds int64         `json:"step_seconds"`
	Unit        string        `json:"unit"`
	Series      []graphSeries `json:"series"`
}

// AlertsResponse is the body of /api/v1/alerts.
type AlertsResponse struct {
	GeneratedAt time.Time           `json:"generated_at"`
	Alerts      []views.AlertRecord `json:"alerts"`
}

// NotificationsResponse is the body of /api/v1/notifications.
type NotificationsResponse struct {
	GeneratedAt   time.Time                  `json:"generated_at"`
	Notifications []views.NotificationRecord `json:"notifications"`
}

// StatusResponse is the body of /api/v1/status.
type StatusResponse struct {
	ServerTime       time.Time       `json:"server_time"`
	Version          string          `json:"version"`
	ConfigVersion    string          `json:"config_version"`
	StartedAt        time.Time       `json:"started_at"`
	Targets          int             `json:"targets"`
	SeriesActive     int             `json:"series_active"`
	AlertsFiring     int             `json:"alerts_firing"`
	FreshnessSeconds int64           `json:"freshness_seconds"`
	Scheduler        StatusScheduler `json:"scheduler"`
	Counters         StatusCounters  `json:"counters"`
}

// StatusScheduler is the scheduler block of /api/v1/status.
type StatusScheduler struct {
	Dispatched     int64 `json:"dispatched"`
	Completed      int64 `json:"completed"`
	Infrastructure int64 `json:"infrastructure"`
	Skipped        int64 `json:"skipped"`
	HandlerErrors  int64 `json:"handler_errors"`
}

// StatusCounters is the counters block of /api/v1/status. It exposes the
// process-lifetime counters that are safe to publish, not every field of
// contract.Counters.
type StatusCounters struct {
	RoundsInserted         uint64 `json:"rounds_inserted"`
	RoundsDuplicate        uint64 `json:"rounds_duplicate"`
	RoundsRejected         uint64 `json:"rounds_rejected"`
	ProbeInfrastructure    uint64 `json:"probe_infrastructure"`
	AgentSyncRequests      uint64 `json:"agent_sync_requests"`
	AgentResultsRejected   uint64 `json:"agent_results_rejected"`
	NotificationsDelivered uint64 `json:"notifications_delivered"`
	NotificationsFailed    uint64 `json:"notifications_failed"`
}
