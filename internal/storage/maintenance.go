package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const (
	// Retention deletes run in bounded write transactions so a large table
	// cannot hold the SQLite writer longer than busy_timeout.
	retentionBatchSize = 10000
	// Orphan alert queue cleanup is deliberately small: each batch pays one
	// pending row scan and one rounds primary-key probe per candidate.
	orphanAlertPendingBatch = 1000
	// Startup orphan cleanup gets its own budget; the periodic Maintain
	// fallback finishes any remainder without delaying process start.
	startupAlertCleanupBudget = 2 * time.Second
)

// MaintenanceStats summarizes one retention pass.
type MaintenanceStats struct {
	RawDeleted    int64
	Rollup5mDel   int64
	Rollup1hDel   int64
	SeriesDeleted int64
	// AlertPendingOrphans counts alert_pending rows removed in this pass
	// because their raw round no longer exists. Those rounds can never be
	// evaluated, so no alert is emitted for them.
	AlertPendingOrphans int64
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
	// evaluated and must not linger in the queue. This fallback runs in
	// bounded transactions and is idempotent with the per-batch cleanup.
	orphans, err := s.cleanupOrphanAlertPendingBatches(ctx, orphanAlertPendingBatch)
	if err != nil {
		return st, err
	}
	st.AlertPendingOrphans += orphans

	if st.RawDeleted, orphans, err = s.deleteExpiredRounds(ctx, rawCut); err != nil {
		return st, err
	}
	st.AlertPendingOrphans += orphans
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
	if err := s.deleteExpiredAddressChanges(ctx, r1Cut); err != nil {
		return st, err
	}

	// Series deletion updates the in-memory cache under s.mu. Scope the lock
	// to this transaction and cache refresh so the later orphan fallback does
	// not hold the cache write lock across multiple database batches.
	if err := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("storage: begin series cleanup: %w", err)
		}
		defer tx.Rollback()
		cut := now.Add(-time.Hour).Unix()
		res, err := tx.ExecContext(ctx, `
			DELETE FROM series
			WHERE retired_at > 0 AND retired_at < ?
			  AND NOT EXISTS (SELECT 1 FROM rounds r WHERE r.series_id=series.id)
			  AND NOT EXISTS (SELECT 1 FROM rollup_5m r WHERE r.series_id=series.id)
			  AND NOT EXISTS (SELECT 1 FROM rollup_1h r WHERE r.series_id=series.id)`, cut)
		if err != nil {
			return fmt.Errorf("storage: cleanup series: %w", err)
		}
		if st.SeriesDeleted, err = res.RowsAffected(); err != nil {
			return fmt.Errorf("storage: cleanup series result: %w", err)
		}
		if st.SeriesDeleted > 0 {
			// Dropped series take their address changes with them. Clear the
			// cache so it cannot retain entries for deleted series IDs.
			s.addrLatest = nil
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM alert_state WHERE series_key NOT IN (SELECT series_key FROM series)`); err != nil {
				return fmt.Errorf("storage: cleanup alert state: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM alert_watermark WHERE series_key NOT IN (SELECT series_key FROM series)`); err != nil {
				return fmt.Errorf("storage: cleanup alert watermark: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("storage: commit series cleanup: %w", err)
		}
		if st.SeriesDeleted > 0 {
			if err := s.reloadCache(ctx); err != nil {
				return err
			}
		}
		return nil
	}(); err != nil {
		return st, err
	}
	// End-of-pass fallback for any orphan queue rows outside the raw batches
	// (for example rows left by an earlier crash or external deletion).
	if orphans, err = s.cleanupOrphanAlertPendingBatches(ctx, orphanAlertPendingBatch); err != nil {
		return st, err
	}
	st.AlertPendingOrphans += orphans
	if err := s.refreshLatestCache(ctx); err != nil {
		return st, err
	}
	if st.RawDeleted+st.Rollup5mDel+st.Rollup1hDel+st.SeriesDeleted+st.AlertPendingOrphans > 0 {
		s.bumpReadRevision()
	}
	s.checkpointWAL(ctx)
	optimizePlanner(ctx, s.db)
	return st, nil
}

// walTruncateThresholdPages is the WAL size, in pages, above which maintenance
// truncates the WAL file after a passive checkpoint. It is a package-level
// setting so tests can exercise the threshold without writing thousands of
// pages.
var walTruncateThresholdPages = 4096

// checkpointWAL runs a passive checkpoint, which never blocks readers, and
// truncates the WAL file once its size exceeds walTruncateThresholdPages. A
// passive checkpoint copies frames into the database but leaves the WAL file
// at its high-water size; a long-running writer would otherwise keep that
// space forever. Truncation is skipped while another connection is busy so
// maintenance does not wait on readers.
func (s *Store) checkpointWAL(ctx context.Context) {
	var busy, logFrames, checkpointed int
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(PASSIVE)`).
		Scan(&busy, &logFrames, &checkpointed); err != nil {
		return
	}
	if busy != 0 || logFrames <= walTruncateThresholdPages {
		return
	}
	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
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
		if n < retentionBatchSize {
			return total, nil
		}
		if err := ctx.Err(); err != nil {
			return total, err
		}
	}
}

// cleanupOrphanAlertPending removes queue rows whose rounds no longer exist.
func (s *Store) cleanupOrphanAlertPending(ctx context.Context) error {
	_, err := s.cleanupOrphanAlertPendingBatches(ctx, orphanAlertPendingBatch)
	return err
}

const (
	selectAlertPendingPageFirstSQL = `
		SELECT scheduled_at, series_id
		FROM alert_pending
		ORDER BY scheduled_at, series_id
		LIMIT ?`
	selectAlertPendingPageAfterSQL = `
		SELECT scheduled_at, series_id
		FROM alert_pending
		WHERE (scheduled_at, series_id) > (?, ?)
		ORDER BY scheduled_at, series_id
		LIMIT ?`
	deleteOrphanAlertPendingUpToSQL = `
		DELETE FROM alert_pending
		WHERE (scheduled_at, series_id) <= (?, ?)
		  AND NOT EXISTS (
			SELECT 1 FROM rounds r
			WHERE r.series_id=alert_pending.series_id
			  AND r.scheduled_at=alert_pending.scheduled_at
		  )`
	deleteOrphanAlertPendingBetweenSQL = `
		DELETE FROM alert_pending
		WHERE (scheduled_at, series_id) > (?, ?)
		  AND (scheduled_at, series_id) <= (?, ?)
		  AND NOT EXISTS (
			SELECT 1 FROM rounds r
			WHERE r.series_id=alert_pending.series_id
			  AND r.scheduled_at=alert_pending.scheduled_at
		  )`
)

// cleanupOrphanAlertPendingBatches scans the queue in scheduled_at order using
// keyset pagination and deletes orphans in bounded write transactions. The
// (scheduled_at, series_id) index makes each page an index range scan, and
// each candidate probes the rounds primary key. Total work is O(P log R) for P
// queue rows and R raw rounds, but no transaction locks more than batch queue
// rows. Oldest entries are scanned first because orphaned rows are typically
// older than the raw retention cutoff, so progress is made even when a pass is
// canceled before the entire queue is scanned.
func (s *Store) cleanupOrphanAlertPendingBatches(ctx context.Context, batch int) (int64, error) {
	if batch < 1 {
		batch = orphanAlertPendingBatch
	}
	var (
		havePrev      bool
		prevScheduled int64
		prevSeries    int64
		total         int64
	)
	for {
		if err := ctx.Err(); err != nil {
			return total, fmt.Errorf("storage: cleanup alert pending: %w", err)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return total, fmt.Errorf("storage: begin alert pending cleanup: %w", err)
		}
		var rows *sql.Rows
		if havePrev {
			rows, err = tx.QueryContext(ctx, selectAlertPendingPageAfterSQL,
				prevScheduled, prevSeries, batch)
		} else {
			rows, err = tx.QueryContext(ctx, selectAlertPendingPageFirstSQL, batch)
		}
		if err != nil {
			tx.Rollback()
			return total, fmt.Errorf("storage: scan alert pending cleanup: %w", err)
		}
		var count int
		var lastScheduled, lastSeries int64
		for rows.Next() {
			if err := rows.Scan(&lastScheduled, &lastSeries); err != nil {
				rows.Close()
				tx.Rollback()
				return total, fmt.Errorf("storage: scan alert pending cleanup: %w", err)
			}
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			tx.Rollback()
			return total, fmt.Errorf("storage: scan alert pending cleanup: %w", err)
		}
		if err := rows.Close(); err != nil {
			tx.Rollback()
			return total, fmt.Errorf("storage: scan alert pending cleanup: %w", err)
		}
		if count == 0 {
			if err := tx.Commit(); err != nil {
				return total, fmt.Errorf("storage: commit alert pending cleanup: %w", err)
			}
			return total, nil
		}
		var res sql.Result
		if havePrev {
			res, err = tx.ExecContext(ctx, deleteOrphanAlertPendingBetweenSQL,
				prevScheduled, prevSeries, lastScheduled, lastSeries)
		} else {
			res, err = tx.ExecContext(ctx, deleteOrphanAlertPendingUpToSQL,
				lastScheduled, lastSeries)
		}
		if err != nil {
			tx.Rollback()
			return total, fmt.Errorf("storage: cleanup alert pending: %w", err)
		}
		deleted, err := res.RowsAffected()
		if err != nil {
			tx.Rollback()
			return total, fmt.Errorf("storage: cleanup alert pending result: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return total, fmt.Errorf("storage: commit alert pending cleanup: %w", err)
		}
		total += deleted
		prevScheduled, prevSeries, havePrev = lastScheduled, lastSeries, true
		if count < batch {
			// Every row after the previous cursor was inspected in this
			// transaction, so there is nothing left to scan.
			return total, nil
		}
	}
}

const (
	expiredRoundsBoundsSQL = `
		SELECT MIN(scheduled_at), MAX(scheduled_at) FROM (
			SELECT scheduled_at FROM rounds
			WHERE scheduled_at < ?
			ORDER BY scheduled_at
			LIMIT ?
		)`
	deleteExpiredRoundsBatchSQL = `
		DELETE FROM rounds WHERE rowid IN (
			SELECT rowid FROM rounds
			WHERE scheduled_at < ?
			ORDER BY scheduled_at
			LIMIT ?
		)`
	deleteOrphanAlertPendingRangeSQL = `
		DELETE FROM alert_pending
		WHERE scheduled_at BETWEEN ? AND ?
		  AND NOT EXISTS (
			SELECT 1 FROM rounds r
			WHERE r.series_id=alert_pending.series_id
			  AND r.scheduled_at=alert_pending.scheduled_at
		  )`
)

// deleteOrphanAlertPendingRange removes only orphan queue rows in the
// scheduled_at interval touched by a raw deletion batch. The interval is a
// contiguous index range, so the (scheduled_at, series_id) index bounds the
// scan while the NOT EXISTS probe keeps any still-valid queue row.
func deleteOrphanAlertPendingRange(ctx context.Context, tx *sql.Tx, lo, hi int64) (int64, error) {
	res, err := tx.ExecContext(ctx, deleteOrphanAlertPendingRangeSQL, lo, hi)
	if err != nil {
		return 0, fmt.Errorf("storage: cleanup alert pending: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("storage: cleanup alert pending result: %w", err)
	}
	return n, nil
}

// deleteExpiredRounds deletes expired raw rounds in bounded batches. Each
// batch computes the scheduled_at range it is about to delete and removes
// alert_pending rows only within that range in the same transaction. This
// keeps crash safety without a global queue scan per batch (which would scan
// a large pending backlog under the write lock).
func (s *Store) deleteExpiredRounds(ctx context.Context, cutoff int64) (int64, int64, error) {
	var total, orphans int64
	for {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return total, orphans, fmt.Errorf("storage: begin retention delete: %w", err)
		}
		var minAt, maxAt sql.NullInt64
		if err := tx.QueryRowContext(ctx, expiredRoundsBoundsSQL, cutoff, retentionBatchSize).
			Scan(&minAt, &maxAt); err != nil {
			tx.Rollback()
			return total, orphans, fmt.Errorf("storage: retention delete bounds: %w", err)
		}
		if !minAt.Valid || !maxAt.Valid {
			if err := tx.Commit(); err != nil {
				return total, orphans, fmt.Errorf("storage: commit retention delete: %w", err)
			}
			return total, orphans, nil
		}
		res, err := tx.ExecContext(ctx, deleteExpiredRoundsBatchSQL, cutoff, retentionBatchSize)
		if err != nil {
			tx.Rollback()
			return total, orphans, fmt.Errorf("storage: retention delete: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			tx.Rollback()
			return total, orphans, fmt.Errorf("storage: retention delete result: %w", err)
		}
		var deleted int64
		if n > 0 {
			deleted, err = deleteOrphanAlertPendingRange(ctx, tx, minAt.Int64, maxAt.Int64)
			if err != nil {
				tx.Rollback()
				return total, orphans, err
			}
		}
		if err := tx.Commit(); err != nil {
			return total, orphans, fmt.Errorf("storage: commit retention delete: %w", err)
		}
		total += n
		orphans += deleted
		if n < retentionBatchSize {
			return total, orphans, nil
		}
		if err := ctx.Err(); err != nil {
			return total, orphans, err
		}
	}
}

func bucketCut(t time.Time, width int64) int64 {
	return floorDiv(t.Unix(), width) * width
}

// deleteExpiredAddressChanges removes address_changes rows older than the
// rollup_1h retention cutoff, but keeps the latest row at or before that
// cutoff for every series so the uptime background for retained points can
// still be anchored to the last known address change.
func (s *Store) deleteExpiredAddressChanges(ctx context.Context, cutoff int64) error {
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("storage: cleanup address changes: %w", err)
		}
		res, err := s.db.ExecContext(ctx, `
			DELETE FROM address_changes WHERE rowid IN (
				SELECT old.rowid FROM address_changes AS old
				WHERE old.changed_at < ?
				  AND EXISTS (
					SELECT 1 FROM address_changes AS newer
					WHERE newer.series_id=old.series_id
					  AND newer.changed_at>old.changed_at
					  AND newer.changed_at<=?
				  )
				LIMIT ?
			)`, cutoff, cutoff, retentionBatchSize)
		if err != nil {
			return fmt.Errorf("storage: cleanup address changes: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("storage: cleanup address changes result: %w", err)
		}
		if n < retentionBatchSize {
			return nil
		}
	}
}

func (s *Store) reloadCache(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, series_key, target_id, probe_name, agent_id, host, probe_type,
			port, mode, family, target_title, group_name, created_at, retired_at
		FROM series`)
	if err != nil {
		return fmt.Errorf("storage: reload series cache: %w", err)
	}
	defer rows.Close()
	cache := make(map[string]seriesRef)
	for rows.Next() {
		meta, err := scanSeries(rows.Scan)
		if err != nil {
			return fmt.Errorf("storage: reload series cache: %w", err)
		}
		cache[meta.Key] = seriesRef{id: meta.ID, agentID: meta.AgentID, meta: &meta}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("storage: reload series cache: %w", err)
	}
	s.cache = cache
	return nil
}
