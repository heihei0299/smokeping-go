package storage

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

const (
	RejectUnknownSeries = "unknown_series"
	RejectTooOld        = "too_old"
	RejectFuture        = "future_timestamp"
	RejectInvalid       = "invalid_round"
)

// Rejection describes one round excluded during validation.
type Rejection struct {
	SeriesKey   string    `json:"series_key"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Reason      string    `json:"reason"`
}

// IngestResult reports which rounds were newly persisted. Duplicates are
// successful retries and are not errors.
type IngestResult struct {
	Inserted   []model.Round
	Duplicates int
	Rejected   []Rejection
}

// IngestRounds validates and inserts rounds, then refreshes affected rollups
// in the same transaction. Rollups and alert dispatch are therefore never
// left observing a half-applied batch.
func (s *Store) IngestRounds(ctx context.Context, rounds []model.Round) (IngestResult, error) {
	var result IngestResult
	now := s.now().UTC().Truncate(time.Second)
	futureLimit := now.Add(5 * time.Minute)
	oldLimit := now.Add(-s.retention.Raw)

	keys := make([]string, 0, len(rounds))
	for _, r := range rounds {
		keys = append(keys, r.SeriesKey)
	}
	refs, _ := s.resolveSeries(keys)

	type candidate struct {
		round model.Round
		ref   seriesRef
	}
	candidates := make([]candidate, 0, len(rounds))
	for _, raw := range rounds {
		r := raw
		r.ScheduledAt = r.ScheduledAt.UTC().Truncate(time.Second)
		r.ReceivedAt = now
		if r.ReceivedAt.IsZero() {
			r.ReceivedAt = now
		}
		reason := ""
		if r.ScheduledAt.IsZero() {
			reason = RejectInvalid
		} else if r.ScheduledAt.After(futureLimit) {
			reason = RejectFuture
		} else if r.ScheduledAt.Before(oldLimit) {
			reason = RejectTooOld
		} else if r.Sent <= 0 || r.Received < 0 || r.Received > r.Sent || r.DurationMS < 0 {
			reason = RejectInvalid
		} else if !validRTTFields(r) {
			reason = RejectInvalid
		}
		ref, known := refs[r.SeriesKey]
		if reason == "" && !known {
			reason = RejectUnknownSeries
		}
		if reason != "" {
			result.Rejected = append(result.Rejected, Rejection{
				SeriesKey: r.SeriesKey, ScheduledAt: r.ScheduledAt, Reason: reason,
			})
			continue
		}
		r.Error = clip(r.Error, 64)
		r.Resolved = clip(r.Resolved, 128)
		candidates = append(candidates, candidate{round: r, ref: ref})
	}
	if len(candidates) == 0 {
		return result, nil
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("storage: begin ingest: %w", err)
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO rounds(series_id,scheduled_at,received_at,sent,recv,
			rtt_min_us,rtt_median_us,rtt_avg_us,rtt_max_us,rtt_stddev_us,
			error,duration_ms,resolved)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(series_id,scheduled_at) DO NOTHING`)
	if err != nil {
		return result, fmt.Errorf("storage: prepare round insert: %w", err)
	}
	defer stmt.Close()

	dirty5 := make(map[int64]struct{})
	dirty1 := make(map[int64]struct{})
	for _, c := range candidates {
		r := c.round
		res, err := stmt.ExecContext(ctx,
			c.ref.id, r.ScheduledAt.Unix(), r.ReceivedAt.Unix(),
			r.Sent, r.Received, r.RTTMinUS, r.RTTMedianUS, r.RTTAvgUS,
			r.RTTMaxUS, r.RTTStddevUS, r.Error, r.DurationMS, r.Resolved,
		)
		if err != nil {
			return result, fmt.Errorf("storage: insert round: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return result, fmt.Errorf("storage: round insert result: %w", err)
		}
		if n == 0 {
			result.Duplicates++
			continue
		}
		result.Inserted = append(result.Inserted, r)
		ts := r.ScheduledAt.Unix()
		b5 := floorDiv(ts, 300) * 300
		b1 := floorDiv(ts, 3600) * 3600
		// Never rebuild a bucket whose oldest raw seconds have already been
		// pruned. Rebuilding from the incomplete raw remainder would shrink
		// previously correct rollup history.
		if b5 >= oldLimit.Unix() {
			dirty5[b5] = struct{}{}
		}
		if b1 >= oldLimit.Unix() {
			dirty1[b1] = struct{}{}
		}
	}
	if err := recomputeRollups(ctx, tx, dirty5, dirty1); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("storage: commit ingest: %w", err)
	}
	return result, nil
}

func validRTTFields(r model.Round) bool {
	for _, v := range []float64{r.RTTMinUS, r.RTTMedianUS, r.RTTAvgUS, r.RTTMaxUS, r.RTTStddevUS} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	return true
}

func clip(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max]
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// flushRollup executes the delete/recompute/summary statements for each dirty
// bucket. It is shared by ingestion and maintenance.
func recomputeRollups(ctx context.Context, tx *sql.Tx, dirty5, dirty1 map[int64]struct{}) error {
	if err := recomputeBuckets(ctx, tx, "rollup_5m", 300, dirty5); err != nil {
		return err
	}
	return recomputeBuckets(ctx, tx, "rollup_1h", 3600, dirty1)
}

func recomputeBuckets(ctx context.Context, tx *sql.Tx, table string, width int64, dirty map[int64]struct{}) error {
	if len(dirty) == 0 {
		return nil
	}
	if table != "rollup_5m" && table != "rollup_1h" {
		return fmt.Errorf("storage: invalid rollup table %q", table)
	}
	del, err := tx.PrepareContext(ctx, `DELETE FROM `+table+` WHERE bucket=?`)
	if err != nil {
		return fmt.Errorf("storage: prepare rollup delete: %w", err)
	}
	defer del.Close()
	ins, err := tx.PrepareContext(ctx, `
		INSERT INTO `+table+`(series_id,bucket,sent_sum,recv_sum,min_us,max_us,
			weighted_avg_sum_us,median_sum_us,valid_rounds)
		SELECT series_id, ?, SUM(sent), SUM(recv),
			MIN(CASE WHEN recv>0 THEN rtt_min_us END),
			MAX(CASE WHEN recv>0 THEN rtt_max_us END),
			SUM(CASE WHEN recv>0 THEN rtt_avg_us*recv ELSE 0 END),
			SUM(CASE WHEN recv>0 THEN rtt_median_us ELSE 0 END),
			SUM(CASE WHEN recv>0 THEN 1 ELSE 0 END)
		FROM rounds WHERE scheduled_at>=? AND scheduled_at<?
		GROUP BY series_id`)
	if err != nil {
		return fmt.Errorf("storage: prepare rollup insert: %w", err)
	}
	defer ins.Close()
	for b := range dirty {
		if _, err := del.ExecContext(ctx, b); err != nil {
			return fmt.Errorf("storage: delete %s bucket %d: %w", table, b, err)
		}
		if _, err := ins.ExecContext(ctx, b, b, b+width); err != nil {
			return fmt.Errorf("storage: insert %s bucket %d: %w", table, b, err)
		}
	}
	return nil
}
