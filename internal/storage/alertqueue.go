package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// PendingAlertRound is one persisted round that has not yet been evaluated
// against the alert rules.
type PendingAlertRound = model.PendingAlertRound

// GetAlertWatermark returns the newest scheduled_at (unix seconds) already
// evaluated for a rule/series pair. It returns 0 when no round was evaluated.
func (s *Store) GetAlertWatermark(ctx context.Context, rule, seriesKey string) (int64, error) {
	row := s.alerts.getWatermark.QueryRowContext(ctx, rule, seriesKey)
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
	if st != nil || len(msgs) > 0 {
		s.bumpReadRevision()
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
	rows, err := s.alerts.pendingRounds.QueryContext(ctx, now.UTC().Unix(), limit)
	if err != nil {
		return nil, fmt.Errorf("storage: query pending alert rounds: %w", err)
	}
	defer rows.Close()
	var out []PendingAlertRound
	for rows.Next() {
		// Append before scanning so the row fields point into the output
		// slice. Scanning into a loop-local PendingAlertRound forces that
		// large struct onto the heap on every row because rows.Scan takes
		// field addresses.
		out = append(out, PendingAlertRound{})
		pr := &out[len(out)-1]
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
	ref, ok := s.lookupSeriesRef(seriesKey)
	if !ok {
		return AlertRoundMissing, nil
	}
	at := scheduledAt.UTC().Unix()
	res, err := s.alerts.completeDelete.ExecContext(ctx, ref.id, at, generation)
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
	err = s.alerts.completeExists.QueryRowContext(ctx, ref.id, at).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return AlertRoundMissing, nil
	}
	if err != nil {
		return AlertRoundMissing, fmt.Errorf("storage: classify incomplete alert round: %w", err)
	}
	return AlertRoundSuperseded, nil
}

// CompleteAlertRoundsOutcome removes a batch of queued rounds in one
// transaction and classifies each miss exactly like
// CompleteAlertRoundOutcome. Drain batches can therefore pay one commit per
// pending batch instead of one autocommit delete per series, while any error
// rolls the whole batch back and leaves the queue for the next drain pass.
func (s *Store) CompleteAlertRoundsOutcome(ctx context.Context, rounds []model.PendingAlertRef) ([]AlertRoundOutcome, error) {
	if len(rounds) == 0 {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin alert round completions: %w", err)
	}
	defer tx.Rollback()
	outcomes := make([]AlertRoundOutcome, len(rounds))
	type completionTarget struct {
		index      int
		seriesID   int64
		at         int64
		generation int64
	}
	targets := make([]completionTarget, 0, len(rounds))
	for i, pr := range rounds {
		ref, ok := s.lookupSeriesRef(pr.SeriesKey)
		if !ok {
			outcomes[i] = AlertRoundMissing
			continue
		}
		targets = append(targets, completionTarget{
			index: i, seriesID: ref.id,
			at: pr.ScheduledAt.UTC().Unix(), generation: pr.Generation,
		})
	}
	var del, exists *sql.Stmt
	defer func() {
		if del != nil {
			del.Close()
		}
		if exists != nil {
			exists.Close()
		}
	}()
	classify := func(t completionTarget) (AlertRoundOutcome, error) {
		if exists == nil {
			var err error
			exists, err = tx.PrepareContext(ctx, alertRoundCompleteExistsSQL)
			if err != nil {
				return AlertRoundMissing, fmt.Errorf("storage: prepare alert round completion lookup: %w", err)
			}
		}
		var found int
		err := exists.QueryRowContext(ctx, t.seriesID, t.at).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return AlertRoundMissing, nil
		}
		if err != nil {
			return AlertRoundMissing, fmt.Errorf("storage: classify incomplete alert round: %w", err)
		}
		return AlertRoundSuperseded, nil
	}
	completeOne := func(t completionTarget) error {
		if del == nil {
			var err error
			del, err = tx.PrepareContext(ctx, alertRoundCompleteDeleteSQL)
			if err != nil {
				return fmt.Errorf("storage: prepare alert round completion delete: %w", err)
			}
		}
		res, err := del.ExecContext(ctx, t.seriesID, t.at, t.generation)
		if err != nil {
			return fmt.Errorf("storage: complete alert round: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("storage: complete alert round result: %w", err)
		}
		if n > 0 {
			outcomes[t.index] = AlertRoundCompleted
			return nil
		}
		outcome, err := classify(t)
		if err != nil {
			return err
		}
		outcomes[t.index] = outcome
		return nil
	}
	// Scheduler batches normally carry one timestamp and one generation for
	// many series. In that case a single DELETE ... RETURNING removes the
	// whole group and tells us exactly which queue rows matched; only misses
	// need the per-row missing/superseded classification.
	if len(targets) >= 2 {
		sameKey := true
		idToPos := make(map[int64]int, len(targets))
		for pos, t := range targets {
			if t.at != targets[0].at || t.generation != targets[0].generation {
				sameKey = false
				break
			}
			if _, dup := idToPos[t.seriesID]; dup {
				sameKey = false
				break
			}
			idToPos[t.seriesID] = pos
		}
		if sameKey {
			query := `DELETE FROM alert_pending WHERE series_id IN (` +
				strings.TrimSuffix(strings.Repeat("?,", len(targets)), ",") +
				`) AND scheduled_at=? AND generation=? RETURNING series_id`
			args := make([]any, 0, len(targets)+2)
			for _, t := range targets {
				args = append(args, t.seriesID)
			}
			args = append(args, targets[0].at, targets[0].generation)
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, fmt.Errorf("storage: complete alert round batch: %w", err)
			}
			deleted := make([]bool, len(targets))
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					rows.Close()
					return nil, fmt.Errorf("storage: scan completed alert round: %w", err)
				}
				if pos, ok := idToPos[id]; ok {
					deleted[pos] = true
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, fmt.Errorf("storage: iterate completed alert rounds: %w", err)
			}
			if err := rows.Close(); err != nil {
				return nil, fmt.Errorf("storage: close completed alert rounds: %w", err)
			}
			for pos, t := range targets {
				if deleted[pos] {
					outcomes[t.index] = AlertRoundCompleted
					continue
				}
				outcome, err := classify(t)
				if err != nil {
					return nil, err
				}
				outcomes[t.index] = outcome
			}
		} else {
			for _, t := range targets {
				if err := completeOne(t); err != nil {
					return nil, err
				}
			}
		}
	} else {
		for _, t := range targets {
			if err := completeOne(t); err != nil {
				return nil, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: commit alert round completions: %w", err)
	}
	return outcomes, nil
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
	ref, ok := s.lookupSeriesRef(seriesKey)
	if !ok {
		return false, nil
	}
	res, err := s.alerts.deferRound.ExecContext(ctx,
		attempts, next.UTC().Unix(), errMsg, ref.id, scheduledAt.UTC().Unix(), generation)
	if err != nil {
		return false, fmt.Errorf("storage: defer alert round: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("storage: defer alert round result: %w", err)
	}
	return n > 0, nil
}
