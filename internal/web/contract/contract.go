// Package contract holds the read-only types shared by the web HTTP layer and
// its assets, views and API subpackages. It is a leaf package: it imports only
// model, settings and storage, so every web subpackage can depend on it
// without creating an import cycle.
package contract

import (
	"context"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// Counters are process-lifetime totals exposed through status and metrics.
type Counters struct {
	RoundsInserted         uint64
	RoundsDuplicate        uint64
	RoundsRejected         uint64
	ProbeInfrastructure    uint64
	AgentSyncRequests      uint64
	AgentResultsRejected   uint64
	AgentAuthSuccess       uint64
	AgentAuthFailures      uint64
	AgentEnrollments       uint64
	AgentRenewals          uint64
	NotificationsDelivered uint64
	NotificationsFailed    uint64
}

// Stats is the point-in-time operational snapshot provided by the app.
type Stats struct {
	SchedulerDispatched     int64
	SchedulerCompleted      int64
	SchedulerInfrastructure int64
	SchedulerSkippedOverlap int64
	SchedulerHandlerErrors  int64
	StartedAt               time.Time
	Counters
}

// Snapshot is the read-only configuration view consumed by the HTTP layer.
// The assembly root builds one Snapshot per config.Runtime and publishes it
// atomically, so a handler that holds a Snapshot pointer sees immutable data
// and reloads invalidate caches keyed by that pointer.
type Snapshot struct {
	Server       settings.ServerConfig
	Storage      settings.StorageConfig
	Presentation settings.PresentationConfig
	Probes       map[string]model.ProbeSpec
	Targets      []model.TargetSpec
	Assignments  []model.Assignment
	Version      string
}

// QueryStore is the read-only storage port declared by the web package. It
// lists only the methods the pages and JSON API call; *storage.Store
// implements it.
type QueryStore interface {
	ListAlertStates(ctx context.Context) ([]storage.AlertState, error)
	ListAlertStatesForSeries(ctx context.Context, keys []string) ([]storage.AlertState, error)
	ListSeriesStatuses(ctx context.Context, includeRetired bool) ([]storage.SeriesStatus, error)
	ListSeriesStatusesForTarget(ctx context.Context, targetID string, includeRetired bool) ([]storage.SeriesStatus, error)
	QueryPointsForSeries(ctx context.Context, meta model.SeriesMeta, from, to time.Time, step time.Duration, opts storage.PointQueryOptions) (storage.PointResult, error)
	LookupSeries(ctx context.Context, key string) (model.SeriesMeta, error)
	LookupSeriesMany(ctx context.Context, keys []string) (map[string]model.SeriesMeta, error)
	ListOutbox(ctx context.Context, limit int) ([]storage.OutboxRecord, error)
	PingContext(ctx context.Context) error
}

// PageData is the minimal view model rendered into the HTML page shells.
// Page content is rendered client-side by the Vite/Preact bundles; the shell
// only carries navigation, presentation configuration and startup parameters.
type PageData struct {
	Title            string
	Version          string
	Page             string
	TargetID         string
	ProbeName        string
	SeriesKey        string
	PresentationJSON string
}
