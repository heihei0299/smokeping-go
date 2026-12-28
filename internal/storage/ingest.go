package storage

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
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
	// SkipAlertQueue omits alert queue admission entirely. Callers use it
	// when no alert rules are configured, so no evaluation can result from
	// the queue row and no retry state needs to be persisted.
	SkipAlertQueue bool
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
	result.Inserted = make([]model.Round, 0, len(rounds))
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

	stmts := prepareIngestStatements(ctx, tx, &s.writes)
	defer stmts.close()

	dirty5, dirty1, addrEvents, err := applyIngestCandidates(ctx, tx, &stmts, rounds, candidates, win, opts, &result)
	if err != nil {
		return result, err
	}
	addrUpdates, err := recordAddressChanges(ctx, tx, addrEvents, s.addrLatest)
	if err != nil {
		return result, err
	}
	if err := recomputeRollups(ctx, tx, dirty5, dirty1, &s.writes); err != nil {
		return result, err
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("storage: commit ingest: %w", err)
	}
	if len(addrUpdates) > 0 {
		if s.addrLatest == nil {
			s.addrLatest = make(map[int64]addressChange, len(addrUpdates))
		}
		for _, u := range addrUpdates {
			s.addrLatest[u.seriesID] = u.latest
		}
	}
	if len(result.Inserted) > 0 {
		s.recordInsertedLatest(refs, result.Inserted)
		s.bumpReadRevision()
	}
	return result, nil
}

// recordInsertedLatest advances the latest-observation cache for the rounds
// this transaction inserted. Status readers copy the cached Round under the
// read lock and never retain the cache pointer, so an entry that already has a
// raw round is updated in place under the write lock; steady-state ingestion
// therefore does not allocate a Round copy per accepted round. The newest raw
// round wins even when the previous entry was a rollup aggregate, matching the
// source query.
func (s *Store) recordInsertedLatest(refs map[string]seriesRef, inserted []model.Round) {
	s.latestMu.Lock()
	defer s.latestMu.Unlock()
	for i := range inserted {
		r := inserted[i]
		ref, ok := refs[r.SeriesKey]
		if !ok {
			continue
		}
		entry, ok := s.latest[ref.id]
		if ok && entry.round != nil && !entry.aggregate {
			if r.ScheduledAt.After(entry.round.ScheduledAt) {
				*entry.round = r
			}
			continue
		}
		round := r
		s.latest[ref.id] = seriesLatest{round: &round}
	}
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
	// index points at the caller's round instead of copying the full
	// measurement payload into the candidate slice. The apply pass
	// re-normalizes the referenced round with the same window it validated.
	index int
	ref   seriesRef
}

// collectIngestCandidates validates rounds against the ingest window and
// records rejections into result.
func collectIngestCandidates(rounds []model.Round, refs map[string]seriesRef, win ingestWindow, result *IngestResult) []ingestCandidate {
	candidates := make([]ingestCandidate, 0, len(rounds))
	for i, raw := range rounds {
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
		candidates = append(candidates, ingestCandidate{index: i, ref: ref})
	}
	return candidates
}

type ingestStatements struct {
	insert         *sql.Stmt
	pending        *sql.Stmt
	pendingBatch   *sql.Stmt
	refreshPending *sql.Stmt
	storedRound    *sql.Stmt
}

func (st *ingestStatements) close() {
	st.storedRound.Close()
	st.refreshPending.Close()
	st.pendingBatch.Close()
	st.pending.Close()
	st.insert.Close()
}

const ingestRoundInsertSQL = `
		INSERT INTO rounds(series_id,scheduled_at,received_at,sent,recv,
			rtt_min_us,rtt_median_us,rtt_avg_us,rtt_max_us,rtt_stddev_us,
			error,duration_ms,resolved,pings_us)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(series_id,scheduled_at) DO NOTHING`

const ingestPendingInsertSQL = `
		INSERT INTO alert_pending(series_id,scheduled_at,attempts,next_attempt_at,last_error,generation)
		VALUES(?,?,0,0,'',0)
		ON CONFLICT(series_id,scheduled_at) DO UPDATE SET
			attempts=0,
			next_attempt_at=0,
			last_error='',
			generation=alert_pending.generation+1`

const ingestPendingBatchSQL = `
		INSERT INTO alert_pending(series_id,scheduled_at,attempts,next_attempt_at,last_error,generation)
		SELECT json_extract(value,'$[0]'),json_extract(value,'$[1]'),0,0,'',0
		FROM json_each(?) WHERE true
		ON CONFLICT(series_id,scheduled_at) DO UPDATE SET
			attempts=0,
			next_attempt_at=0,
			last_error='',
			generation=alert_pending.generation+1`

const ingestPendingRefreshSQL = `
		UPDATE alert_pending SET
			attempts=0,
			next_attempt_at=0,
			last_error='',
			generation=generation+1
		WHERE series_id=? AND scheduled_at=?`

const ingestStoredRoundSQL = `
		SELECT sent, recv, rtt_min_us, rtt_median_us, rtt_avg_us, rtt_max_us,
			rtt_stddev_us, error, duration_ms, resolved, pings_us
		FROM rounds
		WHERE series_id=? AND scheduled_at=?`

func rollupScalarSQL(table string) string {
	return `
			INSERT INTO ` + table + `(series_id,bucket,sent_sum,recv_sum,min_us,max_us,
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
				valid_rounds=valid_rounds+excluded.valid_rounds`
}

func rollupRankSQL(table string) string {
	return `
					INSERT INTO ` + table + `(series_id,bucket,sent_sum,recv_sum,min_us,max_us,
						weighted_avg_sum_us,median_sum_us,stddev_sum_us,stddev_known,valid_rounds,
						rank_sum_us,rank_n,rank_known)
					VALUES(?,?,?,?,?,?,?,?,?,1,?,?,?,1)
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
						valid_rounds=valid_rounds+excluded.valid_rounds,
						rank_sum_us=excluded.rank_sum_us,
						rank_n=excluded.rank_n,
						rank_known=excluded.rank_known`
}

// ingestWriteStatements caches the statements every ingest transaction uses.
// Preparing them once on the pool lets Tx.StmtContext reuse the prepared
// statement on a connection instead of parsing the SQL again for every batch.
type ingestWriteStatements struct {
	roundInsert    *sql.Stmt
	pendingInsert  *sql.Stmt
	pendingBatch   *sql.Stmt
	pendingRefresh *sql.Stmt
	storedRound    *sql.Stmt
	rollup5mScalar *sql.Stmt
	rollup1hScalar *sql.Stmt
	rollup5mRank   *sql.Stmt
	rollup1hRank   *sql.Stmt
}

func (w *ingestWriteStatements) scalar(table string) *sql.Stmt {
	if table == "rollup_1h" {
		return w.rollup1hScalar
	}
	return w.rollup5mScalar
}

func (w *ingestWriteStatements) rank(table string) *sql.Stmt {
	if table == "rollup_1h" {
		return w.rollup1hRank
	}
	return w.rollup5mRank
}

func (w *ingestWriteStatements) close() {
	for _, stmt := range []*sql.Stmt{
		w.roundInsert, w.pendingInsert, w.pendingRefresh, w.storedRound,
		w.rollup5mScalar, w.rollup1hScalar, w.rollup5mRank, w.rollup1hRank,
		w.pendingBatch,
	} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
}

func prepareIngestWriteStatements(ctx context.Context, db *sql.DB) (ingestWriteStatements, error) {
	var w ingestWriteStatements
	statements := []struct {
		dst  **sql.Stmt
		sql  string
		name string
	}{
		{&w.roundInsert, ingestRoundInsertSQL, "round insert"},
		{&w.pendingInsert, ingestPendingInsertSQL, "alert queue insert"},
		{&w.pendingBatch, ingestPendingBatchSQL, "alert queue batch insert"},
		{&w.pendingRefresh, ingestPendingRefreshSQL, "alert queue refresh"},
		{&w.storedRound, ingestStoredRoundSQL, "conflicting round read"},
		{&w.rollup5mScalar, rollupScalarSQL("rollup_5m"), "5m rollup scalar merge"},
		{&w.rollup1hScalar, rollupScalarSQL("rollup_1h"), "1h rollup scalar merge"},
		{&w.rollup5mRank, rollupRankSQL("rollup_5m"), "5m rollup rank merge"},
		{&w.rollup1hRank, rollupRankSQL("rollup_1h"), "1h rollup rank merge"},
	}
	for _, st := range statements {
		stmt, err := db.PrepareContext(ctx, st.sql)
		if err != nil {
			w.close()
			return ingestWriteStatements{}, fmt.Errorf("storage: prepare %s: %w", st.name, err)
		}
		*st.dst = stmt
	}
	return w, nil
}

// prepareIngestStatements binds the cached statements to the ingest
// transaction. Tx.StmtContext reuses a statement already prepared on the
// transaction's connection and only prepares it again on a fresh connection.
func prepareIngestStatements(ctx context.Context, tx *sql.Tx, writes *ingestWriteStatements) ingestStatements {
	return ingestStatements{
		insert:         tx.StmtContext(ctx, writes.roundInsert),
		pending:        tx.StmtContext(ctx, writes.pendingInsert),
		pendingBatch:   tx.StmtContext(ctx, writes.pendingBatch),
		refreshPending: tx.StmtContext(ctx, writes.pendingRefresh),
		storedRound:    tx.StmtContext(ctx, writes.storedRound),
	}
}

// pendingBatchRows bounds one multi-row alert queue upsert. SQLite's variable
// limit is far above two parameters per row, so a scheduler interval's queue
// entries fit in one statement.
const pendingBatchRows = 1000

type pendingKey struct {
	seriesID    int64
	scheduledAt int64
}

// applyIngestCandidates inserts each candidate round, queues alert evaluation,
// and records the rollup buckets and address changes it touched. Result fields
// are updated as the loop progresses so a later error keeps partial accounting.
func applyIngestCandidates(ctx context.Context, tx *sql.Tx, st *ingestStatements, rounds []model.Round, candidates []ingestCandidate, win ingestWindow, opts IngestOptions, result *IngestResult) (rollupDirty, rollupDirty, []addressEvent, error) {
	dirty5 := newRollupDirty(len(candidates))
	dirty1 := newRollupDirty(len(candidates))
	var addrEvents []addressEvent
	var freshPending []pendingKey
	if !opts.SkipAlertQueue {
		freshPending = make([]pendingKey, 0, min(len(candidates), pendingBatchRows))
	}
	for _, c := range candidates {
		r := rounds[c.index]
		r.ScheduledAt = r.ScheduledAt.UTC().Truncate(time.Second)
		r.ReceivedAt = win.now
		r.Error = clip(r.Error, 64)
		r.Resolved = clip(r.Resolved, 128)
		pings := encodePingsUS(r.PingsUS)
		res, err := st.insert.ExecContext(ctx,
			c.ref.id, r.ScheduledAt.Unix(), r.ReceivedAt.Unix(),
			int64(r.Sent), int64(r.Received), r.RTTMinUS, r.RTTMedianUS, r.RTTAvgUS,
			r.RTTMaxUS, r.RTTStddevUS, r.Error, r.DurationMS, r.Resolved,
			pings,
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
			same, err := storedRoundMatches(ctx, st.storedRound, c.ref.id, r.ScheduledAt.Unix(), r, pings)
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
		if !opts.SkipAlertQueue {
			fresh := opts.AlertFreshness <= 0 || !r.ScheduledAt.Before(win.freshSince)
			if fresh {
				freshPending = append(freshPending, pendingKey{seriesID: c.ref.id, scheduledAt: r.ScheduledAt.Unix()})
				if len(freshPending) == pendingBatchRows {
					if err := enqueueFreshPending(ctx, tx, st.pending, st.pendingBatch, freshPending); err != nil {
						return dirty5, dirty1, addrEvents, err
					}
					freshPending = freshPending[:0]
				}
			} else {
				if _, err := st.refreshPending.ExecContext(ctx, c.ref.id, r.ScheduledAt.Unix()); err != nil {
					return dirty5, dirty1, addrEvents, fmt.Errorf("storage: refresh queued alert evaluation: %w", err)
				}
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
	if !opts.SkipAlertQueue {
		if err := enqueueFreshPending(ctx, tx, st.pending, st.pendingBatch, freshPending); err != nil {
			return dirty5, dirty1, addrEvents, err
		}
	}
	return dirty5, dirty1, addrEvents, nil
}

// enqueueFreshPending upserts accepted fresh rounds into the alert queue. Small
// batches keep the prepared single-row statement; larger batches use one
// multi-row upsert, which still resets attempts and bumps the generation on
// conflict exactly like the single-row form.
func enqueueFreshPending(ctx context.Context, tx *sql.Tx, single, batch *sql.Stmt, keys []pendingKey) error {
	if len(keys) == 0 {
		return nil
	}
	if len(keys) <= 4 {
		for _, k := range keys {
			if _, err := single.ExecContext(ctx, k.seriesID, k.scheduledAt); err != nil {
				return fmt.Errorf("storage: enqueue alert evaluation: %w", err)
			}
		}
		return nil
	}
	buf := make([]byte, 0, len(keys)*14+2)
	buf = append(buf, '[')
	for i, k := range keys {
		if i > 0 {
			buf = append(buf, ',')
		}
		buf = append(buf, '[')
		buf = strconv.AppendInt(buf, k.seriesID, 10)
		buf = append(buf, ',')
		buf = strconv.AppendInt(buf, k.scheduledAt, 10)
		buf = append(buf, ']')
	}
	buf = append(buf, ']')
	if _, err := batch.ExecContext(ctx, buf); err != nil {
		return fmt.Errorf("storage: enqueue alert evaluation: %w", err)
	}
	return nil
}

// storedRoundMatches compares the persisted round with the candidate's
// normalized payload fields. received_at is assigned by the server and
// resolved_set is not persisted, so neither is compared. Error and Resolved
// have already been clipped by collectIngestCandidates.
func storedRoundMatches(ctx context.Context, stmt *sql.Stmt, seriesID, scheduledAt int64, r model.Round, pings []byte) (bool, error) {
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
		bytes.Equal(pingsUS, pings), nil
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

func compareRollupKeys(a, b rollupKey) int {
	if a.seriesID != b.seriesID {
		if a.seriesID < b.seriesID {
			return -1
		}
		return 1
	}
	if a.bucket < b.bucket {
		return -1
	}
	if a.bucket > b.bucket {
		return 1
	}
	return 0
}

type rollupDelta struct {
	sentSum   int64
	recvSum   int64
	minUS     float64
	maxUS     float64
	hasMin    bool
	hasMax    bool
	wAvgSum   float64
	medSum    float64
	stddevSum float64
	valid     int64
	rounds    int64
	rankSum   []uint64
	rankN     []uint64
}

func (d *rollupDelta) add(r model.Round) {
	d.rounds++
	d.sentSum += int64(r.Sent)
	d.recvSum += int64(r.Received)
	if r.Received > 0 {
		if !d.hasMin || r.RTTMinUS < d.minUS {
			d.minUS = r.RTTMinUS
			d.hasMin = true
		}
		if !d.hasMax || r.RTTMaxUS > d.maxUS {
			d.maxUS = r.RTTMaxUS
			d.hasMax = true
		}
		d.wAvgSum += r.RTTAvgUS * float64(r.Received)
		d.medSum += r.RTTMedianUS
		d.stddevSum += r.RTTStddevUS
		d.valid++
	}
	if len(r.PingsUS) > 0 {
		offset := rankOffset(r.Sent, r.Received)
		if d.rankSum == nil {
			// Sum and count vectors have the same length for every delta.
			// Allocate them from one backing array; the capacity split keeps
			// later append growth from overwriting the sibling vector.
			need := offset + len(r.PingsUS)
			backing := make([]uint64, 2*need)
			d.rankSum = backing[:0:need]
			d.rankN = backing[need : need : 2*need]
		}
		d.rankSum, d.rankN = accumulatePings(d.rankSum, d.rankN, r.PingsUS, offset)
	}
}

type rollupDirty struct {
	delta map[rollupKey]*rollupDelta
}

func newRollupDirty(capacity int) rollupDirty {
	return rollupDirty{
		delta: make(map[rollupKey]*rollupDelta, capacity),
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
func recomputeRollups(ctx context.Context, tx *sql.Tx, dirty5, dirty1 rollupDirty, writes *ingestWriteStatements) error {
	if err := recomputeBuckets(ctx, tx, "rollup_5m", 300, dirty5, writes); err != nil {
		return err
	}
	return recomputeBuckets(ctx, tx, "rollup_1h", 3600, dirty1, writes)
}

func recomputeBuckets(ctx context.Context, tx *sql.Tx, table string, width int64, dirty rollupDirty, writes *ingestWriteStatements) error {
	if len(dirty.delta) == 0 {
		return nil
	}
	if table != "rollup_5m" && table != "rollup_1h" {
		return fmt.Errorf("storage: invalid rollup table %q", table)
	}
	keys := make([]rollupKey, 0, len(dirty.delta))
	for k := range dirty.delta {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, compareRollupKeys)
	rankCount := 0
	for _, k := range keys {
		if len(dirty.delta[k].rankN) > 0 {
			rankCount++
		}
	}
	rankKeys := make([]rollupKey, 0, rankCount)
	plainKeys := make([]rollupKey, 0, len(keys)-rankCount)
	for _, k := range keys {
		if len(dirty.delta[k].rankN) > 0 {
			rankKeys = append(rankKeys, k)
		} else {
			plainKeys = append(plainKeys, k)
		}
	}
	states, err := readRollupRankStatesBatch(ctx, tx, table, rankKeys)
	if err != nil {
		return err
	}
	existing, err := readRollupExistenceBatch(ctx, tx, table, plainKeys)
	if err != nil {
		return err
	}
	var unrecorded []rollupKey
	plainPos := 0
	rankPos := 0
	for _, k := range keys {
		if len(dirty.delta[k].rankN) > 0 {
			st := states[rankPos]
			rankPos++
			if st.existed {
				continue
			}
			unrecorded = append(unrecorded, k)
			continue
		}
		if !existing[plainPos] {
			unrecorded = append(unrecorded, k)
		}
		plainPos++
	}
	rawCounts, err := countRawRoundsBatch(ctx, tx, unrecorded, width)
	if err != nil {
		return err
	}
	// One upsert merges a dirty bucket's scalar delta into its rollup row. A
	// second variant also replaces the merged rank vectors; it is only
	// prepared and used when this ingest actually added rank samples, so
	// scalar-only merges avoid binding rank blobs and evaluating rank cases.
	// The repair path statements are only needed when a rollup row is missing
	// raw rounds from older ingests, so they are prepared lazily.
	upScalar := tx.StmtContext(ctx, writes.scalar(table))
	defer upScalar.Close()
	var upRank *sql.Stmt
	var del, ins, readPings, writeRank *sql.Stmt
	defer func() {
		if upRank != nil {
			upRank.Close()
		}
		if del != nil {
			del.Close()
		}
		if ins != nil {
			ins.Close()
		}
		if readPings != nil {
			readPings.Close()
		}
		if writeRank != nil {
			writeRank.Close()
		}
	}()
	plainPos = 0
	rankPos = 0
	for _, k := range keys {
		d := dirty.delta[k]
		var old rankState
		var exists bool
		if len(d.rankN) > 0 {
			old = states[rankPos]
			rankPos++
			exists = old.existed
		} else {
			exists = existing[plainPos]
			plainPos++
		}
		if !exists {
			// A new bucket usually contains only the rounds inserted by this
			// batch. In that case the accumulated delta is the complete
			// rollup and falls through to the normal merged upsert. Only a
			// genuinely missing rollup row with older raw rounds needs the
			// repair scan below.
			if rawCounts[k] != d.rounds {
				// Repair a missing rollup row from every retained raw round
				// in the bucket before the next incremental merge. This is
				// the migration/repair fallback, not the normal per-round
				// path.
				if del == nil {
					del, err = tx.PrepareContext(ctx, `DELETE FROM `+table+` WHERE series_id=? AND bucket=?`)
					if err != nil {
						return fmt.Errorf("storage: prepare rollup delete: %w", err)
					}
				}
				if _, err := del.ExecContext(ctx, k.seriesID, k.bucket); err != nil {
					return fmt.Errorf("storage: delete %s series %d bucket %d: %w", table, k.seriesID, k.bucket, err)
				}
				if ins == nil {
					ins, err = tx.PrepareContext(ctx, `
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
				}
				if _, err := ins.ExecContext(ctx, k.bucket, k.seriesID, k.bucket, k.bucket+width); err != nil {
					return fmt.Errorf("storage: insert %s series %d bucket %d: %w", table, k.seriesID, k.bucket, err)
				}
				if readPings == nil {
					readPings, err = tx.PrepareContext(ctx, `
						SELECT pings_us, sent, recv FROM rounds
						WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
						ORDER BY scheduled_at`)
					if err != nil {
						return fmt.Errorf("storage: prepare rollup rebuild pings: %w", err)
					}
				}
				if writeRank == nil {
					writeRank, err = tx.PrepareContext(ctx, `
						UPDATE `+table+` SET rank_sum_us=?, rank_n=?, rank_known=?
						WHERE series_id=? AND bucket=?`)
					if err != nil {
						return fmt.Errorf("storage: prepare rollup rank write: %w", err)
					}
				}
				if err := refreshFullRankPrepared(ctx, readPings, writeRank, table, k, width); err != nil {
					return err
				}
				continue
			}
		}
		var minUS, maxUS any
		if d.hasMin {
			minUS = d.minUS
		}
		if d.hasMax {
			maxUS = d.maxUS
		}
		var rankSum, rankN any
		writeRanks := false
		if old.known && len(d.rankN) > 0 {
			sums := addRankVectors(old.sums, d.rankSum)
			counts := addRankVectors(append([]uint64(nil), old.counts...), d.rankN)
			rankSum, rankN, _ = rankStateArgs(sums, counts, true)
			writeRanks = true
		} else if !old.existed && len(d.rankN) > 0 {
			rankSum, rankN, _ = rankStateArgs(d.rankSum, d.rankN, true)
			writeRanks = true
		}
		if writeRanks {
			if upRank == nil {
				upRank = tx.StmtContext(ctx, writes.rank(table))
			}
			if _, err := upRank.ExecContext(ctx, k.seriesID, k.bucket, d.sentSum, d.recvSum,
				minUS, maxUS, d.wAvgSum, d.medSum, d.stddevSum, d.valid,
				rankSum, rankN); err != nil {
				return fmt.Errorf("storage: merge %s series %d bucket %d: %w", table, k.seriesID, k.bucket, err)
			}
		} else {
			if _, err := upScalar.ExecContext(ctx, k.seriesID, k.bucket, d.sentSum, d.recvSum,
				minUS, maxUS, d.wAvgSum, d.medSum, d.stddevSum, d.valid); err != nil {
				return fmt.Errorf("storage: merge %s series %d bucket %d: %w", table, k.seriesID, k.bucket, err)
			}
		}
	}
	return nil
}

// rollupCountBatchRows bounds one batch of raw-round counts for rollup keys
// that have no existing rollup row. A new 5 minute or hourly bucket for every
// series would otherwise issue one COUNT query per key; grouping the keys into
// one CTE values list keeps the same index lookups with a handful of
// statements.
const rollupCountBatchRows = 200

// rollupRangeMaxSpan bounds how sparse a same-bucket key chunk may be before it
// falls back to one bind pair per key. Scheduler batches normally touch
// consecutive series in the current bucket, where one range lookup avoids
// thousands of boxed arguments without scanning unbounded row ranges.
const rollupRangeMaxSpan = 4

// denseRollupRange reports whether one chunk can be read as a bounded range.
// Every key must share a bucket, and the covered series-id span may be at most
// rollupRangeMaxSpan times the key count.
func denseRollupRange(keys []rollupKey) (bucket, minSeriesID, maxSeriesID int64, ok bool) {
	if len(keys) < 16 {
		return 0, 0, 0, false
	}
	bucket = keys[0].bucket
	minSeriesID, maxSeriesID = keys[0].seriesID, keys[0].seriesID
	for _, k := range keys[1:] {
		if k.bucket != bucket || k.seriesID < 0 {
			return 0, 0, 0, false
		}
		if k.seriesID < minSeriesID {
			minSeriesID = k.seriesID
		}
		if k.seriesID > maxSeriesID {
			maxSeriesID = k.seriesID
		}
	}
	if maxSeriesID < minSeriesID {
		return 0, 0, 0, false
	}
	span := maxSeriesID - minSeriesID
	if span >= int64(len(keys))*rollupRangeMaxSpan {
		return 0, 0, 0, false
	}
	return bucket, minSeriesID, maxSeriesID, true
}

func countRawRoundsBatch(ctx context.Context, tx *sql.Tx, keys []rollupKey, width int64) (map[rollupKey]int64, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	counts := make(map[rollupKey]int64, len(keys))
	for _, k := range keys {
		counts[k] = 0
	}
	_, _, _, dense := denseRollupRange(keys)
	step := rollupCountBatchRows
	if dense {
		step = rollupStateBatchRows
	}
	for start := 0; start < len(keys); start += step {
		end := min(start+step, len(keys))
		chunk := keys[start:end]
		if bucket, minSeriesID, maxSeriesID, ok := denseRollupRange(chunk); ok {
			rows, err := tx.QueryContext(ctx, `
				SELECT series_id, COUNT(scheduled_at)
				FROM rounds
				WHERE scheduled_at>=? AND scheduled_at<? AND series_id>=? AND series_id<=?
				GROUP BY series_id`, bucket, bucket+width,
				minSeriesID, maxSeriesID)
			if err != nil {
				return nil, fmt.Errorf("storage: count raw rounds for rollups: %w", err)
			}
			for rows.Next() {
				var seriesID, count int64
				if err := rows.Scan(&seriesID, &count); err != nil {
					rows.Close()
					return nil, fmt.Errorf("storage: scan raw round count: %w", err)
				}
				k := rollupKey{seriesID: seriesID, bucket: bucket}
				if _, found := counts[k]; found {
					counts[k] = count
				}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, fmt.Errorf("storage: iterate raw round counts: %w", err)
			}
			if err := rows.Close(); err != nil {
				return nil, fmt.Errorf("storage: close raw round counts: %w", err)
			}
			continue
		}
		var b strings.Builder
		b.Grow(len(chunk)*8 + 220)
		b.WriteString(`WITH keys(series_id,bucket) AS (VALUES `)
		args := make([]any, 0, len(chunk)*2+1)
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`(?,?)`)
			args = append(args, k.seriesID, k.bucket)
		}
		b.WriteString(`) SELECT k.series_id, k.bucket, COUNT(r.scheduled_at)
			FROM keys k LEFT JOIN rounds r
				ON r.series_id=k.series_id
				AND r.scheduled_at>=k.bucket AND r.scheduled_at<k.bucket+?
			GROUP BY k.series_id, k.bucket`)
		args = append(args, width)
		rows, err := tx.QueryContext(ctx, b.String(), args...)
		if err != nil {
			return nil, fmt.Errorf("storage: count raw rounds for rollups: %w", err)
		}
		for rows.Next() {
			var k rollupKey
			var count int64
			if err := rows.Scan(&k.seriesID, &k.bucket, &count); err != nil {
				rows.Close()
				return nil, fmt.Errorf("storage: scan raw round count: %w", err)
			}
			counts[k] = count
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("storage: iterate raw round counts: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("storage: close raw round counts: %w", err)
		}
	}
	return counts, nil
}

// rollupStateBatchRows bounds one multi-key rollup rank lookup. Ingest batches
// commonly touch hundreds of series at once; reading their existing rows in
// chunks replaces one query per (series, bucket) with a handful of
// primary-key lookups while keeping each statement well below SQLite's
// variable limit.
const rollupStateBatchRows = 1000

func scanRollupRankStates(rows *sql.Rows, table string, keys []rollupKey, states []rankState) error {
	var seriesID, bucket, known int64
	// RawBytes lets decodeRankState consume the driver's blob buffer
	// immediately, avoiding the database/sql copy made for []byte.
	var sumBuf, countBuf sql.RawBytes
	for rows.Next() {
		if err := rows.Scan(&seriesID, &bucket, &sumBuf, &countBuf, &known); err != nil {
			rows.Close()
			return fmt.Errorf("storage: read %s rollup state: %w", table, err)
		}
		k := rollupKey{seriesID: seriesID, bucket: bucket}
		idx, ok := slices.BinarySearchFunc(keys, k, compareRollupKeys)
		if !ok {
			continue
		}
		st, err := decodeRankState(table, sumBuf, countBuf, known != 0)
		if err != nil {
			rows.Close()
			return err
		}
		states[idx] = st
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("storage: read %s rollup states: %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("storage: close %s rollup states: %w", table, err)
	}
	return nil
}

// readRollupRankStatesBatch decodes the rank state for each sorted key. The
// dense result mirrors the input order, avoiding a map keyed by the full
// (series_id,bucket) pair for every bucket touched by an ingest batch.
func readRollupRankStatesBatch(ctx context.Context, tx *sql.Tx, table string, keys []rollupKey) ([]rankState, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	states := make([]rankState, len(keys))
	for start := 0; start < len(keys); start += rollupStateBatchRows {
		end := min(start+rollupStateBatchRows, len(keys))
		chunk := keys[start:end]
		if bucket, minSeriesID, maxSeriesID, ok := denseRollupRange(chunk); ok {
			rows, err := tx.QueryContext(ctx, `
				SELECT series_id, bucket, rank_sum_us, rank_n, rank_known
				FROM `+table+` WHERE bucket=? AND series_id>=? AND series_id<=?`,
				bucket, minSeriesID, maxSeriesID)
			if err != nil {
				return nil, fmt.Errorf("storage: query %s rollup states: %w", table, err)
			}
			if err := scanRollupRankStates(rows, table, keys, states); err != nil {
				return nil, err
			}
			continue
		}
		var b strings.Builder
		b.Grow(len(chunk)*8 + 220)
		b.WriteString(`SELECT series_id, bucket, rank_sum_us, rank_n, rank_known
			FROM ` + table + ` WHERE (series_id, bucket) IN (VALUES `)
		args := make([]any, 0, len(chunk)*2)
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`(?,?)`)
			args = append(args, k.seriesID, k.bucket)
		}
		b.WriteByte(')')
		rows, err := tx.QueryContext(ctx, b.String(), args...)
		if err != nil {
			return nil, fmt.Errorf("storage: query %s rollup states: %w", table, err)
		}
		if err := scanRollupRankStates(rows, table, keys, states); err != nil {
			return nil, err
		}
	}
	return states, nil
}

func scanRollupExistence(rows *sql.Rows, table string, keys []rollupKey, existing []bool) error {
	var seriesID, bucket int64
	for rows.Next() {
		if err := rows.Scan(&seriesID, &bucket); err != nil {
			rows.Close()
			return fmt.Errorf("storage: read %s existing rollup row: %w", table, err)
		}
		k := rollupKey{seriesID: seriesID, bucket: bucket}
		if idx, ok := slices.BinarySearchFunc(keys, k, compareRollupKeys); ok {
			existing[idx] = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("storage: read %s existing rollup rows: %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("storage: close %s existing rollup rows: %w", table, err)
	}
	return nil
}

// readRollupExistenceBatch reports whether each sorted key already has a
// rollup row. Returning a bit per input key avoids building a map keyed by
// the full (series_id,bucket) pair for every ingest batch.
func readRollupExistenceBatch(ctx context.Context, tx *sql.Tx, table string, keys []rollupKey) ([]bool, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	existing := make([]bool, len(keys))
	for start := 0; start < len(keys); start += rollupStateBatchRows {
		end := min(start+rollupStateBatchRows, len(keys))
		chunk := keys[start:end]
		if bucket, minSeriesID, maxSeriesID, ok := denseRollupRange(chunk); ok {
			rows, err := tx.QueryContext(ctx, `
				SELECT series_id, bucket
				FROM `+table+` WHERE bucket=? AND series_id>=? AND series_id<=?`,
				bucket, minSeriesID, maxSeriesID)
			if err != nil {
				return nil, fmt.Errorf("storage: query %s existing rollup rows: %w", table, err)
			}
			if err := scanRollupExistence(rows, table, keys, existing); err != nil {
				return nil, err
			}
			continue
		}
		var b strings.Builder
		b.Grow(len(chunk)*8 + 180)
		b.WriteString(`SELECT series_id, bucket FROM ` + table + ` WHERE (series_id, bucket) IN (VALUES `)
		args := make([]any, 0, len(chunk)*2)
		for i, k := range chunk {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(`(?,?)`)
			args = append(args, k.seriesID, k.bucket)
		}
		b.WriteByte(')')
		rows, err := tx.QueryContext(ctx, b.String(), args...)
		if err != nil {
			return nil, fmt.Errorf("storage: query %s existing rollup rows: %w", table, err)
		}
		if err := scanRollupExistence(rows, table, keys, existing); err != nil {
			return nil, err
		}
	}
	return existing, nil
}
