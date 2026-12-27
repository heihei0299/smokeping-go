package storage

import (
	"bytes"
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
	RejectConflict      = "conflict"
)

// Rejection describes one round excluded during validation.
type Rejection struct {
	SeriesKey   string    `json:"series_key"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Reason      string    `json:"reason"`
}

// IngestResult reports which rounds were newly persisted. Duplicates counts
// retries whose payload matches the persisted round; a same-key upload with
// different content is rejected with RejectConflict instead.
type IngestResult struct {
	Inserted   []model.Round
	Duplicates int
	Rejected   []Rejection
}

// IngestOptions controls optional ingestion policies.
type IngestOptions struct {
	// AlertFreshness limits alert queue admission to rounds scheduled within
	// this window of the ingest transaction time. Zero admits every accepted
	// round. Stale rounds are still stored as measurement history, but a newly
	// stale round is not added to the durable alert queue. Once a round is in
	// the queue, retries and startup compensation ignore freshness.
	AlertFreshness time.Duration
}

// IngestRounds validates and inserts rounds, then refreshes affected rollups
// in the same transaction. Rollups and alert dispatch are therefore never
// left observing a half-applied batch.
func (s *Store) IngestRounds(ctx context.Context, rounds []model.Round) (IngestResult, error) {
	return s.IngestRoundsWithOptions(ctx, rounds, IngestOptions{})
}

// IngestRoundsWithOptions is IngestRounds with explicit admission policies.
func (s *Store) IngestRoundsWithOptions(ctx context.Context, rounds []model.Round, opts IngestOptions) (IngestResult, error) {
	var result IngestResult
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	keys := make([]string, 0, len(rounds))
	for _, r := range rounds {
		keys = append(keys, r.SeriesKey)
	}
	refs, _ := s.resolveSeries(keys)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("storage: begin ingest: %w", err)
	}
	defer tx.Rollback()

	// Retention cutoffs are computed inside the write transaction, after any
	// concurrent maintenance pass has finished. This keeps validation and the
	// full-rebuild versus rollup-merge decision on one consistent raw window.
	now := s.now().UTC().Truncate(time.Second)
	win := ingestWindow{
		now:         now,
		futureLimit: now.Add(5 * time.Minute),
		oldLimit:    now.Add(-s.retention.Raw),
	}
	if opts.AlertFreshness > 0 {
		win.freshSince = now.Add(-opts.AlertFreshness)
	}

	candidates := collectIngestCandidates(rounds, refs, win, &result)
	if len(candidates) == 0 {
		return result, nil
	}

	stmts, err := prepareIngestStatements(ctx, tx)
	if err != nil {
		return result, err
	}
	defer stmts.close()

	dirty5, dirty1, addrEvents, err := applyIngestCandidates(ctx, &stmts, candidates, win, opts, &result)
	if err != nil {
		return result, err
	}
	if err := recordAddressChanges(ctx, tx, addrEvents); err != nil {
		return result, err
	}
	if err := recomputeRollups(ctx, tx, dirty5, dirty1); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("storage: commit ingest: %w", err)
	}
	return result, nil
}

// ingestWindow is the retention and freshness window evaluated for one ingest
// transaction.
type ingestWindow struct {
	now         time.Time
	futureLimit time.Time
	oldLimit    time.Time
	freshSince  time.Time
}

type ingestCandidate struct {
	round model.Round
	ref   seriesRef
}

// collectIngestCandidates validates rounds against the ingest window and
// records rejections into result.
func collectIngestCandidates(rounds []model.Round, refs map[string]seriesRef, win ingestWindow, result *IngestResult) []ingestCandidate {
	candidates := make([]ingestCandidate, 0, len(rounds))
	for _, raw := range rounds {
		r := raw
		r.ScheduledAt = r.ScheduledAt.UTC().Truncate(time.Second)
		r.ReceivedAt = win.now
		if r.ReceivedAt.IsZero() {
			r.ReceivedAt = win.now
		}
		reason := ""
		if r.ScheduledAt.IsZero() {
			reason = RejectInvalid
		} else if r.ScheduledAt.After(win.futureLimit) {
			reason = RejectFuture
		} else if r.ScheduledAt.Before(win.oldLimit) {
			reason = RejectTooOld
		} else if r.Sent <= 0 || r.Received < 0 || r.Received > r.Sent || r.DurationMS < 0 {
			reason = RejectInvalid
		} else if !validRTTFields(r) {
			reason = RejectInvalid
		} else if !validPings(r.PingsUS, r.Sent, r.Received) {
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
		candidates = append(candidates, ingestCandidate{round: r, ref: ref})
	}
	return candidates
}

type ingestStatements struct {
	insert         *sql.Stmt
	pending        *sql.Stmt
	refreshPending *sql.Stmt
	storedRound    *sql.Stmt
}

func (st *ingestStatements) close() {
	st.storedRound.Close()
	st.refreshPending.Close()
	st.pending.Close()
	st.insert.Close()
}

// prepareIngestStatements prepares the round insert and alert queue statements
// on the ingest transaction.
func prepareIngestStatements(ctx context.Context, tx *sql.Tx) (ingestStatements, error) {
	var st ingestStatements
	var err error
	st.insert, err = tx.PrepareContext(ctx, `
		INSERT INTO rounds(series_id,scheduled_at,received_at,sent,recv,
			rtt_min_us,rtt_median_us,rtt_avg_us,rtt_max_us,rtt_stddev_us,
			error,duration_ms,resolved,pings_us)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(series_id,scheduled_at) DO NOTHING`)
	if err != nil {
		return ingestStatements{}, fmt.Errorf("storage: prepare round insert: %w", err)
	}

	st.pending, err = tx.PrepareContext(ctx, `
		INSERT INTO alert_pending(series_id,scheduled_at,attempts,next_attempt_at,last_error,generation)
		VALUES(?,?,0,0,'',0)
		ON CONFLICT(series_id,scheduled_at) DO UPDATE SET
			attempts=0,
			next_attempt_at=0,
			last_error='',
			generation=alert_pending.generation+1`)
	if err != nil {
		st.insert.Close()
		return ingestStatements{}, fmt.Errorf("storage: prepare alert queue insert: %w", err)
	}

	st.refreshPending, err = tx.PrepareContext(ctx, `
		UPDATE alert_pending SET
			attempts=0,
			next_attempt_at=0,
			last_error='',
			generation=generation+1
		WHERE series_id=? AND scheduled_at=?`)
	if err != nil {
		st.insert.Close()
		st.pending.Close()
		return ingestStatements{}, fmt.Errorf("storage: prepare alert queue refresh: %w", err)
	}

	st.storedRound, err = tx.PrepareContext(ctx, `
		SELECT sent, recv, rtt_min_us, rtt_median_us, rtt_avg_us, rtt_max_us,
			rtt_stddev_us, error, duration_ms, resolved, pings_us
		FROM rounds
		WHERE series_id=? AND scheduled_at=?`)
	if err != nil {
		st.insert.Close()
		st.pending.Close()
		st.refreshPending.Close()
		return ingestStatements{}, fmt.Errorf("storage: prepare conflicting round read: %w", err)
	}
	return st, nil
}

// applyIngestCandidates inserts each candidate round, queues alert evaluation,
// and records the rollup buckets and address changes it touched. Result fields
// are updated as the loop progresses so a later error keeps partial accounting.
func applyIngestCandidates(ctx context.Context, st *ingestStatements, candidates []ingestCandidate, win ingestWindow, opts IngestOptions, result *IngestResult) (rollupDirty, rollupDirty, []addressEvent, error) {
	dirty5 := newRollupDirty()
	dirty1 := newRollupDirty()
	var addrEvents []addressEvent
	for _, c := range candidates {
		r := c.round
		res, err := st.insert.ExecContext(ctx,
			c.ref.id, r.ScheduledAt.Unix(), r.ReceivedAt.Unix(),
			r.Sent, r.Received, r.RTTMinUS, r.RTTMedianUS, r.RTTAvgUS,
			r.RTTMaxUS, r.RTTStddevUS, r.Error, r.DurationMS, r.Resolved,
			encodePingsUS(r.PingsUS),
		)
		if err != nil {
			return dirty5, dirty1, addrEvents, fmt.Errorf("storage: insert round: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return dirty5, dirty1, addrEvents, fmt.Errorf("storage: round insert result: %w", err)
		}
		if n == 0 {
			// The primary key already exists. Only identical content counts as a
			// successful duplicate retry; different content is rejected so the
			// stored value is not overwritten or reported as accepted.
			same, err := storedRoundMatches(ctx, st.storedRound, c.ref.id, r.ScheduledAt.Unix(), r)
			if err != nil {
				return dirty5, dirty1, addrEvents, err
			}
			if !same {
				result.Rejected = append(result.Rejected, Rejection{
					SeriesKey: r.SeriesKey, ScheduledAt: r.ScheduledAt, Reason: RejectConflict,
				})
				continue
			}
		}
		// Queue the round for alert evaluation in the same transaction as the
		// round itself, including matching duplicates: a retry after a failed
		// or cancelled evaluation must still be able to complete the
		// evaluation. Freshness only gates admission of a new queue entry. An
		// already queued round is reset to immediately due on a duplicate
		// upload, and stale rounds that were never queued are left out of the
		// queue. Conflicting uploads above are rejected before touching it.
		fresh := opts.AlertFreshness <= 0 || !r.ScheduledAt.Before(win.freshSince)
		if fresh {
			if _, err := st.pending.ExecContext(ctx, c.ref.id, r.ScheduledAt.Unix()); err != nil {
				return dirty5, dirty1, addrEvents, fmt.Errorf("storage: enqueue alert evaluation: %w", err)
			}
		} else {
			if _, err := st.refreshPending.ExecContext(ctx, c.ref.id, r.ScheduledAt.Unix()); err != nil {
				return dirty5, dirty1, addrEvents, fmt.Errorf("storage: refresh queued alert evaluation: %w", err)
			}
		}
		if n == 0 {
			result.Duplicates++
			continue
		}
		result.Inserted = append(result.Inserted, r)
		if addr := canonicalResolvedAddr(r); addr != "" {
			addrEvents = append(addrEvents, addressEvent{
				seriesID: c.ref.id, at: r.ScheduledAt.Unix(), addr: addr,
			})
		}
		ts := r.ScheduledAt.Unix()
		b5 := floorDiv(ts, 300) * 300
		b1 := floorDiv(ts, 3600) * 3600
		dirty5.addSeriesBucket(c.ref.id, b5, r)
		dirty1.addSeriesBucket(c.ref.id, b1, r)
	}
	return dirty5, dirty1, addrEvents, nil
}

// storedRoundMatches compares the persisted round with the candidate's
// normalized payload fields. received_at is assigned by the server and
// resolved_set is not persisted, so neither is compared. Error and Resolved
// have already been clipped by collectIngestCandidates.
func storedRoundMatches(ctx context.Context, stmt *sql.Stmt, seriesID, scheduledAt int64, r model.Round) (bool, error) {
	var sent, recv, durationMS int64
	var minUS, medianUS, avgUS, maxUS, stddevUS float64
	var errText, resolved string
	var pingsUS []byte
	if err := stmt.QueryRowContext(ctx, seriesID, scheduledAt).Scan(
		&sent, &recv, &minUS, &medianUS, &avgUS, &maxUS, &stddevUS,
		&errText, &durationMS, &resolved, &pingsUS,
	); err != nil {
		return false, fmt.Errorf("storage: read conflicting round: %w", err)
	}
	return sent == int64(r.Sent) &&
		recv == int64(r.Received) &&
		minUS == r.RTTMinUS &&
		medianUS == r.RTTMedianUS &&
		avgUS == r.RTTAvgUS &&
		maxUS == r.RTTMaxUS &&
		stddevUS == r.RTTStddevUS &&
		errText == r.Error &&
		durationMS == r.DurationMS &&
		resolved == r.Resolved &&
		bytes.Equal(pingsUS, encodePingsUS(r.PingsUS)), nil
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

type rollupKey struct {
	seriesID int64
	bucket   int64
}

type rollupDelta struct {
	sentSum   int64
	recvSum   int64
	minUS     *float64
	maxUS     *float64
	wAvgSum   float64
	medSum    float64
	stddevSum float64
	valid     int64
	rankSum   []uint64
	rankN     []uint64
}

func (d *rollupDelta) add(r model.Round) {
	d.sentSum += int64(r.Sent)
	d.recvSum += int64(r.Received)
	if r.Received > 0 {
		if d.minUS == nil || r.RTTMinUS < *d.minUS {
			v := r.RTTMinUS
			d.minUS = &v
		}
		if d.maxUS == nil || r.RTTMaxUS > *d.maxUS {
			v := r.RTTMaxUS
			d.maxUS = &v
		}
		d.wAvgSum += r.RTTAvgUS * float64(r.Received)
		d.medSum += r.RTTMedianUS
		d.stddevSum += r.RTTStddevUS
		d.valid++
	}
	d.rankSum, d.rankN = accumulatePings(d.rankSum, d.rankN, r.PingsUS, rankOffset(r.Sent, r.Received))
}

type rollupDirty struct {
	delta map[rollupKey]*rollupDelta
}

func newRollupDirty() rollupDirty {
	return rollupDirty{
		delta: make(map[rollupKey]*rollupDelta),
	}
}

// addSeriesBucket records one newly inserted raw round. The rollup is updated
// incrementally for both wholly retained and partially pruned buckets: a full
// rebuild on every round of a live bucket repeatedly scans and re-aggregates
// the entire bucket, which makes ingestion quadratic in rounds per bucket.
// Missing rollup rows are still repaired during recompute.
func (d *rollupDirty) addSeriesBucket(seriesID, bucket int64, r model.Round) {
	key := rollupKey{seriesID: seriesID, bucket: bucket}
	delta := d.delta[key]
	if delta == nil {
		delta = &rollupDelta{}
		d.delta[key] = delta
	}
	delta.add(r)
}

// recomputeRollups refreshes only the affected (series, bucket) rows. It is
// shared by ingestion and maintenance.
func recomputeRollups(ctx context.Context, tx *sql.Tx, dirty5, dirty1 rollupDirty) error {
	if err := recomputeBuckets(ctx, tx, "rollup_5m", 300, dirty5); err != nil {
		return err
	}
	return recomputeBuckets(ctx, tx, "rollup_1h", 3600, dirty1)
}

func recomputeBuckets(ctx context.Context, tx *sql.Tx, table string, width int64, dirty rollupDirty) error {
	if len(dirty.delta) == 0 {
		return nil
	}
	if table != "rollup_5m" && table != "rollup_1h" {
		return fmt.Errorf("storage: invalid rollup table %q", table)
	}
	del, err := tx.PrepareContext(ctx, `DELETE FROM `+table+` WHERE series_id=? AND bucket=?`)
	if err != nil {
		return fmt.Errorf("storage: prepare rollup delete: %w", err)
	}
	defer del.Close()
	ins, err := tx.PrepareContext(ctx, `
		INSERT INTO `+table+`(series_id,bucket,sent_sum,recv_sum,min_us,max_us,
			weighted_avg_sum_us,median_sum_us,stddev_sum_us,stddev_known,valid_rounds)
		SELECT series_id, ?, SUM(sent), SUM(recv),
			MIN(CASE WHEN recv>0 THEN rtt_min_us END),
			MAX(CASE WHEN recv>0 THEN rtt_max_us END),
			SUM(CASE WHEN recv>0 THEN rtt_avg_us*recv ELSE 0 END),
			SUM(CASE WHEN recv>0 THEN rtt_median_us ELSE 0 END),
			SUM(CASE WHEN recv>0 THEN rtt_stddev_us ELSE 0 END),
			1,
			SUM(CASE WHEN recv>0 THEN 1 ELSE 0 END)
		FROM rounds WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
		GROUP BY series_id`)
	if err != nil {
		return fmt.Errorf("storage: prepare rollup rebuild insert: %w", err)
	}
	defer ins.Close()
	readRank, err := tx.PrepareContext(ctx, `
		SELECT rank_sum_us, rank_n, rank_known FROM `+table+`
		WHERE series_id=? AND bucket=?`)
	if err != nil {
		return fmt.Errorf("storage: prepare rollup rank read: %w", err)
	}
	defer readRank.Close()
	writeRank, err := tx.PrepareContext(ctx, `
		UPDATE `+table+` SET rank_sum_us=?, rank_n=?, rank_known=?
		WHERE series_id=? AND bucket=?`)
	if err != nil {
		return fmt.Errorf("storage: prepare rollup rank write: %w", err)
	}
	defer writeRank.Close()
	up, err := tx.PrepareContext(ctx, `
			INSERT INTO `+table+`(series_id,bucket,sent_sum,recv_sum,min_us,max_us,
				weighted_avg_sum_us,median_sum_us,stddev_sum_us,stddev_known,valid_rounds)
			VALUES(?,?,?,?,?,?,?,?,?,1,?)
			ON CONFLICT(series_id,bucket) DO UPDATE SET
				sent_sum=sent_sum+excluded.sent_sum,
				recv_sum=recv_sum+excluded.recv_sum,
				min_us=CASE
					WHEN min_us IS NULL THEN excluded.min_us
					WHEN excluded.min_us IS NULL THEN min_us
					WHEN excluded.min_us<min_us THEN excluded.min_us
					ELSE min_us END,
				max_us=CASE
					WHEN max_us IS NULL THEN excluded.max_us
					WHEN excluded.max_us IS NULL THEN max_us
					WHEN excluded.max_us>max_us THEN excluded.max_us
					ELSE max_us END,
				weighted_avg_sum_us=weighted_avg_sum_us+excluded.weighted_avg_sum_us,
				median_sum_us=median_sum_us+excluded.median_sum_us,
				stddev_sum_us=stddev_sum_us+excluded.stddev_sum_us,
				valid_rounds=valid_rounds+excluded.valid_rounds`)
	if err != nil {
		return fmt.Errorf("storage: prepare rollup merge: %w", err)
	}
	defer up.Close()
	for k, d := range dirty.delta {
		old, err := readRankStatePrepared(ctx, readRank, table, k)
		if err != nil {
			return err
		}
		if !old.existed {
			// Repair a missing rollup row from every retained raw round in
			// the bucket before the next incremental merge. This is the
			// migration/repair fallback, not the normal per-round path.
			if _, err := del.ExecContext(ctx, k.seriesID, k.bucket); err != nil {
				return fmt.Errorf("storage: delete %s series %d bucket %d: %w", table, k.seriesID, k.bucket, err)
			}
			if _, err := ins.ExecContext(ctx, k.bucket, k.seriesID, k.bucket, k.bucket+width); err != nil {
				return fmt.Errorf("storage: insert %s series %d bucket %d: %w", table, k.seriesID, k.bucket, err)
			}
			if err := refreshFullRankPrepared(ctx, tx, writeRank, table, k, width); err != nil {
				return err
			}
			continue
		}
		var minUS, maxUS any
		if d.minUS != nil {
			minUS = *d.minUS
		}
		if d.maxUS != nil {
			maxUS = *d.maxUS
		}
		if _, err := up.ExecContext(ctx, k.seriesID, k.bucket, d.sentSum,
			d.recvSum, minUS, maxUS, d.wAvgSum, d.medSum, d.stddevSum, d.valid); err != nil {
			return fmt.Errorf("storage: merge %s series %d bucket %d: %w", table, k.seriesID, k.bucket, err)
		}
		switch {
		case !old.known:
			// A legacy bucket whose rank aggregate is unknown stays unknown:
			// the rounds that were merged before are lost.
		case len(d.rankN) > 0:
			sums := addRankVectors(old.sums, d.rankSum)
			counts := append([]uint64(nil), old.counts...)
			counts = addRankVectors(counts, d.rankN)
			if err := writeRankStatePrepared(ctx, writeRank, table, k, sums, counts, true); err != nil {
				return err
			}
		}
	}
	return nil
}
