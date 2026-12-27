package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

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

// GetAlertState returns nil, nil when no state has been recorded yet.
func (s *Store) GetAlertState(ctx context.Context, rule, key string) (*AlertState, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT rule_name, series_key, state, fail_count, ok_count, since,
			last_notified, updated_at, value_json
		FROM alert_state WHERE rule_name=? AND series_key=?`, rule, key)
	var st AlertState
	err := row.Scan(&st.RuleName, &st.SeriesKey, &st.State, &st.FailCount,
		&st.OKCount, &st.Since, &st.LastNotified, &st.UpdatedAt, &st.ValueJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get alert state: %w", err)
	}
	return &st, nil
}

// SaveAlertStateAndOutbox commits the state transition and every notification
// it creates in one transaction. Duplicate outbox dedupe keys are ignored, so
// replaying a transition after a crash cannot duplicate delivery.
func (s *Store) SaveAlertStateAndOutbox(ctx context.Context, st AlertState, msgs []OutboxMessage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin alert transition: %w", err)
	}
	defer tx.Rollback()
	if err := saveAlertStateTx(ctx, tx, st); err != nil {
		return err
	}
	if err := saveOutboxTx(ctx, tx, msgs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit alert transition: %w", err)
	}
	return nil
}

func saveAlertStateTx(ctx context.Context, tx *sql.Tx, st AlertState) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO alert_state(rule_name,series_key,state,fail_count,ok_count,
			since,last_notified,updated_at,value_json)
		VALUES(?,?,?,?,?,?,?,?,?)
		ON CONFLICT(rule_name,series_key) DO UPDATE SET
			state=excluded.state, fail_count=excluded.fail_count,
			ok_count=excluded.ok_count, since=excluded.since,
			last_notified=excluded.last_notified, updated_at=excluded.updated_at,
			value_json=excluded.value_json`,
		st.RuleName, st.SeriesKey, st.State, st.FailCount, st.OKCount,
		st.Since, st.LastNotified, st.UpdatedAt, st.ValueJSON,
	); err != nil {
		return fmt.Errorf("storage: save alert state: %w", err)
	}
	return nil
}

func saveOutboxTx(ctx context.Context, tx *sql.Tx, msgs []OutboxMessage) error {
	if len(msgs) == 0 {
		return nil
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO outbox(dedupe_key,notifier,event,payload,created_at,
			next_attempt_at,attempts,last_error,delivered_at)
		VALUES(?,?,?,?,?,?,0,'',0)
		ON CONFLICT(dedupe_key) DO NOTHING`)
	if err != nil {
		return fmt.Errorf("storage: prepare outbox insert: %w", err)
	}
	defer stmt.Close()
	for _, m := range msgs {
		if _, err := stmt.ExecContext(ctx, m.DedupeKey, m.Notifier, m.Event,
			m.Payload, m.CreatedAt, m.CreatedAt); err != nil {
			return fmt.Errorf("storage: insert outbox: %w", err)
		}
	}
	return nil
}

// PendingOutbox returns messages whose delivery should be attempted.
func (s *Store) PendingOutbox(ctx context.Context, now time.Time, limit int) ([]OutboxEntry, error) {
	if limit < 1 || limit > 1000 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, dedupe_key, notifier, event, payload, created_at, attempts
		FROM outbox
		WHERE delivered_at=0 AND next_attempt_at<=?
		ORDER BY next_attempt_at, id LIMIT ?`, now.Unix(), limit)
	if err != nil {
		return nil, fmt.Errorf("storage: query outbox: %w", err)
	}
	defer rows.Close()
	var out []OutboxEntry
	for rows.Next() {
		var e OutboxEntry
		if err := rows.Scan(&e.ID, &e.DedupeKey, &e.Notifier, &e.Event,
			&e.Payload, &e.CreatedAt, &e.Attempts); err != nil {
			return nil, fmt.Errorf("storage: scan outbox: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate outbox: %w", err)
	}
	return out, nil
}

// ListOutbox returns the newest delivery records first. Status is pending,
// delivered, or failed (delivered_at=-1 marks permanent failure).
func (s *Store) ListOutbox(ctx context.Context, limit int) ([]OutboxRecord, error) {
	if limit < 1 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, notifier, event, created_at, next_attempt_at, attempts,
			last_error, delivered_at
		FROM outbox ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: list outbox: %w", err)
	}
	defer rows.Close()
	out := make([]OutboxRecord, 0, limit)
	for rows.Next() {
		var rec OutboxRecord
		var created, next, delivered int64
		if err := rows.Scan(&rec.ID, &rec.Notifier, &rec.Event, &created,
			&next, &rec.Attempts, &rec.LastError, &delivered); err != nil {
			return nil, fmt.Errorf("storage: scan outbox record: %w", err)
		}
		rec.CreatedAt = time.Unix(created, 0).UTC()
		rec.NextAttemptAt = time.Unix(next, 0).UTC()
		switch {
		case delivered > 0:
			rec.Status = OutboxStatusDelivered
			rec.DeliveredAt = time.Unix(delivered, 0).UTC()
		case delivered < 0:
			rec.Status = OutboxStatusFailed
		default:
			rec.Status = OutboxStatusPending
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate outbox: %w", err)
	}
	return out, nil
}

// MarkOutboxDelivered records successful delivery.
func (s *Store) MarkOutboxDelivered(ctx context.Context, id int64, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE outbox SET delivered_at=?, attempts=attempts+1, last_error='' WHERE id=?`, at.Unix(), id)
	if err != nil {
		return fmt.Errorf("storage: mark outbox delivered: %w", err)
	}
	return nil
}

// RetryOutbox schedules another attempt after a transient failure.
func (s *Store) RetryOutbox(ctx context.Context, id int64, attempts int, next time.Time, errMsg string) error {
	if len(errMsg) > 1000 {
		errMsg = errMsg[:1000]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE outbox SET attempts=?, next_attempt_at=?, last_error=? WHERE id=?`,
		attempts, next.Unix(), errMsg, id)
	if err != nil {
		return fmt.Errorf("storage: retry outbox: %w", err)
	}
	return nil
}

// FailOutbox permanently stops retries while retaining the entry and its error.
func (s *Store) FailOutbox(ctx context.Context, id int64, attempts int, errMsg string) error {
	if len(errMsg) > 1000 {
		errMsg = errMsg[:1000]
	}
	_, err := s.db.ExecContext(ctx, `UPDATE outbox SET attempts=?, last_error=?, delivered_at=-1 WHERE id=?`,
		attempts, errMsg, id)
	if err != nil {
		return fmt.Errorf("storage: fail outbox: %w", err)
	}
	return nil
}

// ListAlertStates returns the current persisted state of every rule/series.
func (s *Store) ListAlertStates(ctx context.Context) ([]AlertState, error) {
	return s.listAlertStates(ctx, `
		SELECT rule_name, series_key, state, fail_count, ok_count, since,
			last_notified, updated_at, value_json
		FROM alert_state ORDER BY rule_name, series_key`)
}

// ListAlertStatesForSeries returns alert state for only the given series.
// Target pages use it so one target does not read every rule/series pair in
// the deployment.
func (s *Store) ListAlertStatesForSeries(ctx context.Context, keys []string) ([]AlertState, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(keys))
	args := make([]any, 0, len(keys))
	for _, key := range keys {
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		args = append(args, key)
	}
	if len(args) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
	return s.listAlertStates(ctx, `
		SELECT rule_name, series_key, state, fail_count, ok_count, since,
			last_notified, updated_at, value_json
		FROM alert_state WHERE series_key IN (`+placeholders+`)
		ORDER BY rule_name, series_key`, args...)
}

func (s *Store) listAlertStates(ctx context.Context, query string, args ...any) ([]AlertState, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list alert states: %w", err)
	}
	defer rows.Close()
	var out []AlertState
	for rows.Next() {
		var st AlertState
		if err := rows.Scan(&st.RuleName, &st.SeriesKey, &st.State, &st.FailCount,
			&st.OKCount, &st.Since, &st.LastNotified, &st.UpdatedAt, &st.ValueJSON); err != nil {
			return nil, fmt.Errorf("storage: scan alert state: %w", err)
		}
		out = append(out, st)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: iterate alert states: %w", err)
	}
	return out, nil
}

// PruneAlertStates removes hysteresis state for rules or series that are no
// longer active. Removed rules/series must not keep the UI in a firing state
// forever after a reload.
func (s *Store) PruneAlertStates(ctx context.Context, keepRules, keepSeries map[string]bool) (int64, error) {
	// Read outside the write transaction. A deferred SQLite transaction that
	// reads first and then tries to write can fail with SQLITE_BUSY_SNAPSHOT
	// when a concurrent outbox update commits in WAL mode.
	rows, err := s.db.QueryContext(ctx, `
		SELECT rule_name, series_key FROM alert_state
		UNION
		SELECT rule_name, series_key FROM alert_watermark`)
	if err != nil {
		return 0, fmt.Errorf("storage: list alert keys: %w", err)
	}
	type key struct{ rule, series string }
	var obsolete []key
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.rule, &k.series); err != nil {
			rows.Close()
			return 0, fmt.Errorf("storage: scan alert key: %w", err)
		}
		if !keepRules[k.rule] || !keepSeries[k.series] {
			obsolete = append(obsolete, k)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("storage: close alert keys: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("storage: iterate alert keys: %w", err)
	}
	if len(obsolete) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("storage: begin alert prune: %w", err)
	}
	defer tx.Rollback()
	del, err := tx.PrepareContext(ctx, `DELETE FROM alert_state WHERE rule_name=? AND series_key=?`)
	if err != nil {
		return 0, fmt.Errorf("storage: prepare alert prune: %w", err)
	}
	defer del.Close()
	delWatermark, err := tx.PrepareContext(ctx, `DELETE FROM alert_watermark WHERE rule_name=? AND series_key=?`)
	if err != nil {
		return 0, fmt.Errorf("storage: prepare alert watermark prune: %w", err)
	}
	defer delWatermark.Close()
	var n int64
	for _, k := range obsolete {
		res, err := del.ExecContext(ctx, k.rule, k.series)
		if err != nil {
			return 0, fmt.Errorf("storage: delete obsolete alert state: %w", err)
		}
		affected, _ := res.RowsAffected()
		n += affected
		if _, err := delWatermark.ExecContext(ctx, k.rule, k.series); err != nil {
			return 0, fmt.Errorf("storage: delete obsolete alert watermark: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("storage: commit alert prune: %w", err)
	}
	return n, nil
}

// PingContext checks database availability for readiness probes.
func (s *Store) PingContext(ctx context.Context) error {
	return s.db.PingContext(ctx)
}
