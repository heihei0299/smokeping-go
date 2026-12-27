package storage

import (
	"context"
	"database/sql"
	"fmt"
)

const (
	alertRoundCompleteDeleteSQL = `DELETE FROM alert_pending
		WHERE series_id=? AND scheduled_at=? AND generation=?`
	alertRoundCompleteExistsSQL = `SELECT 1 FROM alert_pending
		WHERE series_id=? AND scheduled_at=?`
)

// alertStatements holds the static read/update queries on the alert worker and
// alert engine paths. Preparing them once per store avoids reparsing the same
// SQL for every evaluated round while preserving the existing transaction and
// locking behavior.
type alertStatements struct {
	pendingRounds  *sql.Stmt
	completeDelete *sql.Stmt
	completeExists *sql.Stmt
	deferRound     *sql.Stmt
	getWatermark   *sql.Stmt
	getState       *sql.Stmt
}

func prepareAlertStatements(ctx context.Context, db *sql.DB) (alertStatements, error) {
	var a alertStatements
	statements := []struct {
		dst  **sql.Stmt
		sql  string
		name string
	}{
		{
			&a.pendingRounds,
			`SELECT s.series_key, r.scheduled_at, r.received_at, r.sent, r.recv,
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
			LIMIT ?`,
			"pending alert rounds",
		},
		{
			&a.completeDelete,
			alertRoundCompleteDeleteSQL,
			"alert round completion delete",
		},
		{
			&a.completeExists,
			alertRoundCompleteExistsSQL,
			"alert round completion lookup",
		},
		{
			&a.deferRound,
			`UPDATE alert_pending SET attempts=?, next_attempt_at=?, last_error=?
			WHERE series_id=? AND scheduled_at=? AND generation=?`,
			"alert round defer",
		},
		{
			&a.getWatermark,
			`SELECT last_scheduled_at FROM alert_watermark
			WHERE rule_name=? AND series_key=?`,
			"alert watermark lookup",
		},
		{
			&a.getState,
			`SELECT rule_name, series_key, state, fail_count, ok_count, since,
				last_notified, updated_at, value_json
			FROM alert_state WHERE rule_name=? AND series_key=?`,
			"alert state lookup",
		},
	}
	for _, st := range statements {
		stmt, err := db.PrepareContext(ctx, st.sql)
		if err != nil {
			a.close()
			return alertStatements{}, fmt.Errorf("storage: prepare %s: %w", st.name, err)
		}
		*st.dst = stmt
	}
	return a, nil
}

func (a *alertStatements) close() {
	for _, stmt := range []*sql.Stmt{
		a.pendingRounds, a.completeDelete, a.completeExists,
		a.deferRound, a.getWatermark, a.getState,
	} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
}
