package storage

import (
	"context"
	"fmt"
	"time"
)

// MaintenanceStats summarizes one retention pass.
type MaintenanceStats struct {
	RawDeleted    int64
	Rollup5mDel   int64
	Rollup1hDel   int64
	SeriesDeleted int64
}

// Maintain deletes expired raw and rollup data in bounded batches. It never
// deletes a retired series while any of its rows remain.
func (s *Store) Maintain(ctx context.Context) (MaintenanceStats, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.maintain(ctx)
}

// maintain runs one retention pass while the caller holds writeMu.
func (s *Store) maintain(ctx context.Context) (MaintenanceStats, error) {
	var st MaintenanceStats
	now := s.now().UTC()
	rawCut := now.Add(-s.retention.Raw).Unix()
	r5Cut := bucketCut(now.Add(-s.retention.Rollup5m), 300)
	r1Cut := bucketCut(now.Add(-s.retention.Rollup1h), 3600)

	// Clear any orphan queue rows left by an interrupted earlier pass before
	// running retention work. Their rounds are gone, so they can never be
	// evaluated and must not linger in the queue.
	if err := s.cleanupOrphanAlertPending(ctx); err != nil {
		return st, err
	}

	var err error
	if st.RawDeleted, err = s.deleteExpiredRounds(ctx, rawCut); err != nil {
		return st, err
	}
	if st.Rollup5mDel, err = s.deleteBatched(ctx,
		`DELETE FROM rollup_5m WHERE rowid IN (SELECT rowid FROM rollup_5m WHERE bucket < ? LIMIT 10000)`,
		r5Cut,
	); err != nil {
		return st, err
	}
	if st.Rollup1hDel, err = s.deleteBatched(ctx,
		`DELETE FROM rollup_1h WHERE rowid IN (SELECT rowid FROM rollup_1h WHERE bucket < ? LIMIT 10000)`,
		r1Cut,
	); err != nil {
		return st, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return st, fmt.Errorf("storage: begin series cleanup: %w", err)
	}
	defer tx.Rollback()
	// Drop queued evaluations whose raw round has expired; they can no longer
	// be evaluated and would otherwise stay in the queue forever.
	if _, err := tx.ExecContext(ctx, deleteOrphanAlertPendingSQL); err != nil {
		return st, fmt.Errorf("storage: cleanup alert pending: %w", err)
	}
	cut := now.Add(-time.Hour).Unix()
	res, err := tx.ExecContext(ctx, `
		DELETE FROM series
		WHERE retired_at > 0 AND retired_at < ?
		  AND NOT EXISTS (SELECT 1 FROM rounds r WHERE r.series_id=series.id)
		  AND NOT EXISTS (SELECT 1 FROM rollup_5m r WHERE r.series_id=series.id)
		  AND NOT EXISTS (SELECT 1 FROM rollup_1h r WHERE r.series_id=series.id)`, cut)
	if err != nil {
		return st, fmt.Errorf("storage: cleanup series: %w", err)
	}
	if st.SeriesDeleted, err = res.RowsAffected(); err != nil {
		return st, fmt.Errorf("storage: cleanup series result: %w", err)
	}
	if st.SeriesDeleted > 0 {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM alert_state WHERE series_key NOT IN (SELECT series_key FROM series)`); err != nil {
			return st, fmt.Errorf("storage: cleanup alert state: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM alert_watermark WHERE series_key NOT IN (SELECT series_key FROM series)`); err != nil {
			return st, fmt.Errorf("storage: cleanup alert watermark: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return st, fmt.Errorf("storage: commit series cleanup: %w", err)
	}
	if st.SeriesDeleted > 0 {
		if err := s.reloadCache(ctx); err != nil {
			return st, err
		}
	}
	// Passive checkpoint keeps the WAL bounded without blocking readers.
	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`)
	return st, nil
}

func (s *Store) deleteBatched(ctx context.Context, query string, cutoff int64) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx, query, cutoff)
		if err != nil {
			return total, fmt.Errorf("storage: retention delete: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("storage: retention delete result: %w", err)
		}
		total += n
		if n < 10000 {
			return total, nil
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
}

const deleteOrphanAlertPendingSQL = `
	DELETE FROM alert_pending
	WHERE NOT EXISTS (
		SELECT 1 FROM rounds r
		WHERE r.series_id=alert_pending.series_id
		  AND r.scheduled_at=alert_pending.scheduled_at
	)`

// cleanupOrphanAlertPending removes queue rows whose rounds no longer exist.
func (s *Store) cleanupOrphanAlertPending(ctx context.Context) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin alert pending cleanup: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, deleteOrphanAlertPendingSQL); err != nil {
		return fmt.Errorf("storage: cleanup alert pending: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit alert pending cleanup: %w", err)
	}
	return nil
}

// deleteExpiredRounds deletes expired raw rounds in bounded batches. Each
// batch also removes alert_pending rows whose round was just deleted, in the
// same transaction, so an interrupted maintenance pass cannot leave orphan
// queue rows behind.
func (s *Store) deleteExpiredRounds(ctx context.Context, cutoff int64) (int64, error) {
	var total int64
	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return total, fmt.Errorf("storage: begin retention delete: %w", err)
		}
		res, err := tx.ExecContext(ctx,
			`DELETE FROM rounds WHERE rowid IN (SELECT rowid FROM rounds WHERE scheduled_at < ? LIMIT 10000)`,
			cutoff)
		if err != nil {
			tx.Rollback()
			return total, fmt.Errorf("storage: retention delete: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			tx.Rollback()
			return total, fmt.Errorf("storage: retention delete result: %w", err)
		}
		if _, err := tx.ExecContext(ctx, deleteOrphanAlertPendingSQL); err != nil {
			tx.Rollback()
			return total, fmt.Errorf("storage: cleanup alert pending: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return total, fmt.Errorf("storage: commit retention delete: %w", err)
		}
		total += n
		if n < 10000 {
			return total, nil
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
}

func bucketCut(t time.Time, width int64) int64 {
	return floorDiv(t.Unix(), width) * width
}

func (s *Store) reloadCache(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `SELECT id, series_key, agent_id FROM series`)
	if err != nil {
		return fmt.Errorf("storage: reload series cache: %w", err)
	}
	defer rows.Close()
	cache := make(map[string]seriesRef)
	for rows.Next() {
		var id int64
		var key, agent string
		if err := rows.Scan(&id, &key, &agent); err != nil {
			return fmt.Errorf("storage: reload series cache: %w", err)
		}
		cache[key] = seriesRef{id: id, agentID: agent}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("storage: reload series cache: %w", err)
	}
	s.cache = cache
	return nil
}
