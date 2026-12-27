package model

import "time"

// Outbox delivery statuses reported by OutboxRecord.Status.
const (
	OutboxStatusPending   = "pending"
	OutboxStatusDelivered = "delivered"
	OutboxStatusFailed    = "failed"
)

// AlertState is the persisted hysteresis state of one alert rule for one
// measurement series.
type AlertState struct {
	RuleName     string
	SeriesKey    string
	State        string
	FailCount    int
	OKCount      int
	Since        int64
	LastNotified int64
	UpdatedAt    int64
	ValueJSON    string
}

// OutboxMessage is a notification created atomically with an alert transition.
type OutboxMessage struct {
	DedupeKey string
	Notifier  string
	Event     string
	Payload   string
	CreatedAt int64
}

// OutboxEntry is a pending notification read by the delivery worker.
type OutboxEntry struct {
	ID        int64
	DedupeKey string
	Notifier  string
	Event     string
	Payload   string
	CreatedAt int64
	Attempts  int
}

// OutboxRecord is a recent delivery record for status views. Payloads are
// omitted because they may contain target metadata and URLs.
type OutboxRecord struct {
	ID            int64
	Notifier      string
	Event         string
	CreatedAt     time.Time
	NextAttemptAt time.Time
	Attempts      int
	LastError     string
	DeliveredAt   time.Time
	Status        string
}

// PendingAlertRound is one persisted round that has not yet been evaluated
// against the alert rules.
type PendingAlertRound struct {
	Round      Round
	Attempts   int
	Generation int64
}

// PendingAlertRef identifies a queued alert round for batch completion. Batch
// completion only needs the series key, schedule time and generation; carrying
// this small reference instead of a whole PendingAlertRound avoids copying the
// full measurement payload for every evaluated round.
type PendingAlertRef struct {
	SeriesKey   string
	ScheduledAt time.Time
	Generation  int64
}

// Ref returns the completion reference for this queued round.
func (p PendingAlertRound) Ref() PendingAlertRef {
	return PendingAlertRef{
		SeriesKey:   p.Round.SeriesKey,
		ScheduledAt: p.Round.ScheduledAt,
		Generation:  p.Generation,
	}
}
