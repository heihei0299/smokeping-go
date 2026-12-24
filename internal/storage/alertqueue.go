package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// PendingAlertRound is one persisted round that has not yet been evaluated
// against the alert rules.
type PendingAlertRound struct {
	Round      model.Round
	Attempts   int
	Generation int64
}

// GetAlertWatermark returns the newest scheduled_at (unix seconds) already
// evaluated for a rule/series pair. It returns 0 when no round was evaluated.
func (s *Store) GetAlertWatermark(ctx context.Context, rule, seriesKey string) (int64, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT last_scheduled_at FROM alert_watermark
		WHERE rule_name=? AND series_key=?`, rule, seriesKey)
	var at int64
	err := row.Scan(&at)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("storage: get alert watermark: %w", err)
	}
	return at, nil
}

// SaveAlertEvaluation atomically persists an optional state transition and its
// outbox messages together with the rule/series watermark for the evaluated
// round. The watermark is read and updated inside one immediate (write-locked)
// transaction: a round whose scheduledAt is not newer than the persisted
// watermark is skipped without touching state, outbox, or watermark, and the
// returned bool reports whether the evaluation was applied.
func (s *Store) SaveAlertEvaluation(ctx context.Context, rule, seriesKey string, scheduledAt int64, st *AlertState, msgs []OutboxMessage) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("storage: begin alert evaluation: %w", err)
	}
	defer tx.Rollback()
	var watermark int64
	err = tx.QueryRowContext(ctx, `
		SELECT last_scheduled_at FROM alert_watermark
		WHERE rule_name=? AND series_key=?`, rule, seriesKey).Scan(&watermark)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("storage: read alert watermark: %w", err)
	}
	if scheduledAt <= watermark {
		return false, nil
	}
	if st != nil {
		if err := saveAlertStateTx(ctx, tx, *st); err != nil {
			return false, err
		}
	}
	if err := saveOutboxTx(ctx, tx, msgs); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO alert_watermark(rule_name,series_key,last_scheduled_at)
		VALUES(?,?,?)
		ON CONFLICT(rule_name,series_key) DO UPDATE SET
			last_scheduled_at=excluded.last_scheduled_at`,
		rule, seriesKey, scheduledAt); err != nil {
		return false, fmt.Errorf("storage: save alert watermark: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("storage: commit alert evaluation: %w", err)
	}
	return true, nil
}

// PendingAlertRounds returns queued evaluations in scheduled_at order so
// alert state advances chronologically even when uploads arrive out of order.
// Each series is a barrier: only its earliest pending round is eligible, and
// only while that round is due. A deferred earlier round therefore blocks all
// later rounds of the same series without blocking other series.
func (s *Store) PendingAlertRounds(ctx context.Context, now time.Time, limit int) ([]PendingAlertRound, error) {
	if limit < 1 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT s.series_key, r.scheduled_at, r.received_at, r.sent, r.recv,
			r.rtt_min_us, r.rtt_median_us, r.rtt_avg_us, r.rtt_max_us,
			r.rtt_stddev_us, r.error, r.duration_ms, r.resolved, p.attempts,
			p.generation
		FROM alert_pending p
		JOIN series s ON s.id=p.series_id
		JOIN rounds r ON r.series_id=p.series_id AND r.scheduled_at=p.scheduled_at
		WHERE p.next_attempt_at<=?
		  AND p.scheduled_at=(
			SELECT MIN(p2.scheduled_at) FROM alert_pending p2
			JOIN rounds r2 ON r2.series_id=p2.series_id AND r2.scheduled_at=p2.scheduled_at
			WHERE p2.series_id=p.series_id
		  )
		ORDER BY p.scheduled_at, p.series_id
		LIMIT ?`, now.UTC().Unix(), limit)
	if err != nil {
		return nil, fmt.Errorf("storage: query pending alert rounds: %w", err)
	}
	defer rows.Close()
	var out []PendingAlertRound
	for rows.Next() {
		var pr PendingAlertRound
		var scheduled, received int64
		if err := rows.Scan(&pr.Round.SeriesKey, &scheduled, &received,
			&pr.Round.Sent, &pr.Round.Received, &pr.Round.RTTMinUS,
			&pr.Round.RTTMedianUS, &pr.Round.RTTAvgUS, &pr.Round.RTTMaxUS,
			&pr.Round.RTTStddevUS, &pr.Round.Error, &pr.Round.DurationMS,
			&pr.Round.Resolved, &pr.Attempts, &pr.Generation); err != nil {
			return nil, fmt.Errorf("storage: scan pending alert round: %w", err)
		}
		pr.Round.ScheduledAt = time.Unix(scheduled, 0).UTC()
		pr.Round.ReceivedAt = time.Unix(received, 0).UTC()
		out = append(out, pr)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate pending alert rounds: %w", err)
	}
	return out, nil
}

// AlertRoundOutcome classifies the effect of CompleteAlertRoundOutcome on the
// durable alert evaluation queue.
type AlertRoundOutcome int

const (
	// AlertRoundMissing means no queue row exists for the round anymore; it
	// was removed by retention maintenance, series cleanup, or another
	// completion before this call.
	AlertRoundMissing AlertRoundOutcome = iota
	// AlertRoundCompleted means the matching queue row was deleted.
	AlertRoundCompleted
	// AlertRoundSuperseded means a queue row for the round still exists, but
	// with a newer generation because a duplicate ingest reset it.
	AlertRoundSuperseded
)

func (o AlertRoundOutcome) String() string {
	switch o {
	case AlertRoundMissing:
		return "missing"
	case AlertRoundCompleted:
		return "completed"
	case AlertRoundSuperseded:
		return "superseded"
	default:
		return "unknown"
	}
}

// CompleteAlertRound removes a round from the pending alert evaluation queue
// and reports whether the conditional delete was applied.
func (s *Store) CompleteAlertRound(ctx context.Context, seriesKey string, scheduledAt time.Time, generation int64) (bool, error) {
	outcome, err := s.CompleteAlertRoundOutcome(ctx, seriesKey, scheduledAt, generation)
	return outcome == AlertRoundCompleted, err
}

// CompleteAlertRoundOutcome removes a round from the pending alert evaluation
// queue and classifies a miss. The delete is conditional on the queue row
// generation observed by the caller, matching DeferAlertRound: a duplicate
// ingest that reset the row while evaluation was in flight increments its
// generation, so the stale completion leaves the reset row queued for
// re-evaluation. When the conditional delete affects no row, a follow-up
// lookup distinguishes a row superseded by a newer enqueue from one already
// removed by maintenance or cleanup.
func (s *Store) CompleteAlertRoundOutcome(ctx context.Context, seriesKey string, scheduledAt time.Time, generation int64) (AlertRoundOutcome, error) {
	at := scheduledAt.UTC().Unix()
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM alert_pending
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)
		  AND scheduled_at=? AND generation=?`, seriesKey, at, generation)
	if err != nil {
		return AlertRoundMissing, fmt.Errorf("storage: complete alert round: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return AlertRoundMissing, fmt.Errorf("storage: complete alert round result: %w", err)
	}
	if n > 0 {
		return AlertRoundCompleted, nil
	}
	var exists int
	err = s.db.QueryRowContext(ctx, `
		SELECT 1 FROM alert_pending p
		JOIN series s ON s.id=p.series_id
		WHERE s.series_key=? AND p.scheduled_at=?`, seriesKey, at).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return AlertRoundMissing, nil
	}
	if err != nil {
		return AlertRoundMissing, fmt.Errorf("storage: classify incomplete alert round: %w", err)
	}
	return AlertRoundSuperseded, nil
}

// DeferAlertRound reschedules a failed evaluation with retry metadata. The
// update is conditional on the queue row generation observed by the caller, so
// a duplicate ingest that reset the row while evaluation was in flight cannot
// be overwritten by the stale retry result. It reports whether the defer was
// applied.
func (s *Store) DeferAlertRound(ctx context.Context, seriesKey string, scheduledAt time.Time, generation int64, attempts int, next time.Time, errMsg string) (bool, error) {
	if len(errMsg) > 1000 {
		errMsg = errMsg[:1000]
	}
	if attempts < 1 {
		attempts = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE alert_pending SET attempts=?, next_attempt_at=?, last_error=?
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)
		  AND scheduled_at=? AND generation=?`,
		attempts, next.UTC().Unix(), errMsg, seriesKey, scheduledAt.UTC().Unix(), generation)
	if err != nil {
		return false, fmt.Errorf("storage: defer alert round: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: defer alert round result: %w", err)
	}
	return n > 0, nil
}
