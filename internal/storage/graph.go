package storage

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// maxSamplesPerRound mirrors the configuration limit on probe samples. It
// bounds the per-round payload accepted from agents.
const maxSamplesPerRound = 100

// validPings checks optional per-sample RTT data: ascending, bounded by the
// probe's sent count, the round's successful sample count and the global
// sample limit. Per-sample values are exactly one entry per successful
// sample, so non-empty data must have len(pings)==received; a round with no
// received samples cannot carry them. Empty means unknown.
func validPings(pings []uint32, sent, received int) bool {
	if len(pings) == 0 {
		return true
	}
	if received <= 0 || len(pings) > sent || len(pings) != received || len(pings) > maxSamplesPerRound {
		return false
	}
	for i, v := range pings {
		if v > model.MaxPingUS {
			return false
		}
		if i > 0 && v < pings[i-1] {
			return false
		}
	}
	return true
}

func encodePingsUS(pings []uint32) []byte {
	if len(pings) == 0 {
		return nil
	}
	buf := make([]byte, 4*len(pings))
	for i, v := range pings {
		binary.LittleEndian.PutUint32(buf[4*i:], v)
	}
	return buf
}

func decodePingsUS(buf []byte) ([]uint32, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	if len(buf)%4 != 0 {
		return nil, fmt.Errorf("pings_us length %d is not a multiple of 4", len(buf))
	}
	pings := make([]uint32, len(buf)/4)
	for i := range pings {
		pings[i] = binary.LittleEndian.Uint32(buf[4*i:])
	}
	return pings, nil
}

func encodeRankU64(vals []uint64) []byte {
	if len(vals) == 0 {
		return nil
	}
	buf := make([]byte, 8*len(vals))
	for i, v := range vals {
		binary.LittleEndian.PutUint64(buf[8*i:], v)
	}
	return buf
}

// encodeRankPair packs the sum and count vectors into one allocation while
// returning two slices, one for each SQLite blob parameter.
func encodeRankPair(sums, counts []uint64) ([]byte, []byte) {
	if len(sums) == 0 && len(counts) == 0 {
		return nil, nil
	}
	buf := make([]byte, 8*(len(sums)+len(counts)))
	sumBuf := buf[:8*len(sums)]
	countBuf := buf[8*len(sums):]
	for i, v := range sums {
		binary.LittleEndian.PutUint64(sumBuf[8*i:], v)
	}
	for i, v := range counts {
		binary.LittleEndian.PutUint64(countBuf[8*i:], v)
	}
	return sumBuf, countBuf
}

func decodeRankU64(buf []byte) ([]uint64, error) {
	if len(buf) == 0 {
		return nil, nil
	}
	if len(buf)%8 != 0 {
		return nil, fmt.Errorf("rank blob length %d is not a multiple of 8", len(buf))
	}
	vals := make([]uint64, len(buf)/8)
	for i := range vals {
		vals[i] = binary.LittleEndian.Uint64(buf[8*i:])
	}
	return vals, nil
}

// decodeRankPair decodes the sum and count vectors into one shared backing
// slice. Rollup rows normally carry both vectors together, so one allocation
// replaces two for every state read during ingestion and repair.
func decodeRankPair(sumBuf, countBuf []byte) ([]uint64, []uint64, error) {
	if len(sumBuf)%8 != 0 {
		return nil, nil, fmt.Errorf("rank_sum_us length %d is not a multiple of 8", len(sumBuf))
	}
	if len(countBuf)%8 != 0 {
		return nil, nil, fmt.Errorf("rank_n length %d is not a multiple of 8", len(countBuf))
	}
	if len(sumBuf) != len(countBuf) {
		return nil, nil, fmt.Errorf("rank blobs differ in length (%d/%d)",
			len(sumBuf)/8, len(countBuf)/8)
	}
	n := len(sumBuf) / 8
	if n == 0 {
		return nil, nil, nil
	}
	vals := make([]uint64, 2*n)
	sums, counts := vals[:n], vals[n:]
	for i := 0; i < n; i++ {
		sums[i] = binary.LittleEndian.Uint64(sumBuf[8*i:])
		counts[i] = binary.LittleEndian.Uint64(countBuf[8*i:])
	}
	return sums, counts, nil
}

// rankBlobLen validates one encoded rank vector and reports its element count.
func rankBlobLen(buf []byte) (int, error) {
	if len(buf)%8 != 0 {
		return 0, fmt.Errorf("rank blob length %d is not a multiple of 8", len(buf))
	}
	return len(buf) / 8, nil
}

// addRankBlobs adds one encoded rank vector pair into the destination vectors
// without materializing temporary uint64 slices for every rollup row.
func addRankBlobs(sums, counts []uint64, sumBuf, countBuf []byte, n int) ([]uint64, []uint64) {
	if n == 0 {
		return sums, counts
	}
	if len(sums) < n {
		grow := n - len(sums)
		sums = append(sums, make([]uint64, grow)...)
		counts = append(counts, make([]uint64, grow)...)
	}
	for i := 0; i < n; i++ {
		sums[i] += binary.LittleEndian.Uint64(sumBuf[8*i:])
		counts[i] += binary.LittleEndian.Uint64(countBuf[8*i:])
	}
	return sums, counts
}

// accumulatePingsBlob folds an encoded per-sample latency array into the rank
// sums and counts without allocating an intermediate []uint32.
func accumulatePingsBlob(sums, counts []uint64, buf []byte, offset int) ([]uint64, []uint64, error) {
	if len(buf)%4 != 0 {
		return sums, counts, fmt.Errorf("pings_us length %d is not a multiple of 4", len(buf))
	}
	n := len(buf) / 4
	if n == 0 {
		return sums, counts, nil
	}
	if offset < 0 {
		offset = 0
	}
	need := offset + n
	sums, counts = growRankVectors(sums, counts, need)
	for i := 0; i < n; i++ {
		sums[offset+i] += uint64(binary.LittleEndian.Uint32(buf[4*i:]))
		counts[offset+i]++
	}
	return sums, counts, nil
}

// rankOffset mirrors upstream probes/base.pm rrdupdate_string: lost samples
// (sent minus successful replies) are split across the low and high ends of
// the ping rank array, so the first known rank is 1-indexed 1+loss/2. Sent is
// the probe sample count for current rounds; Round carries no separate sample
// field, so Sent is the available approximation for older rows.
func rankOffset(sent, recv int) int {
	loss := sent - recv
	if loss < 0 {
		loss = 0
	}
	return loss / 2
}

// accumulatePings folds one round's sorted samples into the per-rank sums and
// counts of a bucket. Rank i therefore averages the i-th sorted sample over
// the rounds that carry per-sample data; ranks between offset and
// offset+len(pings)-1 are the known positions for this round, and any other
// rank keeps its count untouched so it stays unknown (null).
func accumulatePings(sums, counts []uint64, pings []uint32, offset int) ([]uint64, []uint64) {
	if len(pings) == 0 {
		return sums, counts
	}
	if offset < 0 {
		offset = 0
	}
	need := offset + len(pings)
	sums, counts = growRankVectors(sums, counts, need)
	for j, v := range pings {
		i := offset + j
		sums[i] += uint64(v)
		counts[i]++
	}
	return sums, counts
}

func addRankVectors(a, b []uint64) []uint64 {
	if len(a) < len(b) {
		old := len(a)
		a = slices.Grow(a, len(b)-old)
		a = a[:len(b)]
		clear(a[old:])
	}
	for i, v := range b {
		a[i] += v
	}
	return a
}

func growRankVectors(sums, counts []uint64, need int) ([]uint64, []uint64) {
	if len(sums) < need {
		old := len(sums)
		sums = slices.Grow(sums, need-old)
		sums = sums[:need]
		clear(sums[old:])
	}
	if len(counts) < need {
		old := len(counts)
		counts = slices.Grow(counts, need-old)
		counts = counts[:need]
		clear(counts[old:])
	}
	return sums, counts
}

type rankState struct {
	sums    []uint64
	counts  []uint64
	known   bool
	existed bool
}

func readRankState(ctx context.Context, tx *sql.Tx, table string, k rollupKey) (rankState, error) {
	return scanRankState(table, tx.QueryRowContext(ctx, `
		SELECT rank_sum_us, rank_n, rank_known FROM `+table+`
		WHERE series_id=? AND bucket=?`, k.seriesID, k.bucket))
}

func readRankStatePrepared(ctx context.Context, stmt *sql.Stmt, table string, k rollupKey) (rankState, error) {
	return scanRankState(table, stmt.QueryRowContext(ctx, k.seriesID, k.bucket))
}

func scanRankState(table string, row *sql.Row) (rankState, error) {
	var sumBuf, countBuf []byte
	var known int64
	err := row.Scan(&sumBuf, &countBuf, &known)
	if errors.Is(err, sql.ErrNoRows) {
		return rankState{}, nil
	}
	if err != nil {
		return rankState{}, fmt.Errorf("storage: read %s rank state: %w", table, err)
	}
	return decodeRankState(table, sumBuf, countBuf, known != 0)
}

func decodeRankState(table string, sumBuf, countBuf []byte, known bool) (rankState, error) {
	st := rankState{known: known, existed: true}
	if !st.known {
		return st, nil
	}
	sums, counts, err := decodeRankPair(sumBuf, countBuf)
	if err != nil {
		return rankState{}, fmt.Errorf("storage: decode %s rank state: %w", table, err)
	}
	st.sums, st.counts = sums, counts
	return st, nil
}

func writeRankState(ctx context.Context, tx *sql.Tx, table string, k rollupKey, sums, counts []uint64, known bool) error {
	sumBuf, countBuf, flag := rankStateArgs(sums, counts, known)
	if _, err := tx.ExecContext(ctx, `
		UPDATE `+table+` SET rank_sum_us=?, rank_n=?, rank_known=?
		WHERE series_id=? AND bucket=?`, sumBuf, countBuf, flag, k.seriesID, k.bucket); err != nil {
		return fmt.Errorf("storage: write %s rank state: %w", table, err)
	}
	return nil
}

func writeRankStatePrepared(ctx context.Context, stmt *sql.Stmt, table string, k rollupKey, sums, counts []uint64, known bool) error {
	sumBuf, countBuf, flag := rankStateArgs(sums, counts, known)
	if _, err := stmt.ExecContext(ctx, sumBuf, countBuf, flag, k.seriesID, k.bucket); err != nil {
		return fmt.Errorf("storage: write %s rank state: %w", table, err)
	}
	return nil
}

func rankStateArgs(sums, counts []uint64, known bool) (sumBuf, countBuf any, flag int) {
	if known && len(counts) > 0 {
		sb, cb := encodeRankPair(sums, counts)
		sumBuf, countBuf = sb, cb
		flag = 1
	}
	return sumBuf, countBuf, flag
}

// refreshFullRank recomputes a full-rebuild bucket's rank aggregate from all
// raw rounds still present in it. Rounds without per-sample data are ignored
// (same rule as the raw query path); a bucket with none stays unknown.
func refreshFullRank(ctx context.Context, tx *sql.Tx, table string, k rollupKey, width int64) error {
	sums, counts, err := fullRankVectors(ctx, tx, table, k, width)
	if err != nil {
		return err
	}
	return writeRankState(ctx, tx, table, k, sums, counts, len(counts) > 0)
}

func refreshFullRankPrepared(ctx context.Context, readPings, writeRank *sql.Stmt, table string, k rollupKey, width int64) error {
	sums, counts, err := fullRankVectorsPrepared(ctx, readPings, table, k, width)
	if err != nil {
		return err
	}
	return writeRankStatePrepared(ctx, writeRank, table, k, sums, counts, len(counts) > 0)
}

func fullRankVectors(ctx context.Context, tx *sql.Tx, table string, k rollupKey, width int64) ([]uint64, []uint64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT pings_us, sent, recv FROM rounds
		WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
		ORDER BY scheduled_at`, k.seriesID, k.bucket, k.bucket+width)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: read %s bucket pings: %w", table, err)
	}
	return scanFullRankVectors(rows, table, k)
}

func fullRankVectorsPrepared(ctx context.Context, stmt *sql.Stmt, table string, k rollupKey, width int64) ([]uint64, []uint64, error) {
	rows, err := stmt.QueryContext(ctx, k.seriesID, k.bucket, k.bucket+width)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: read %s bucket pings: %w", table, err)
	}
	return scanFullRankVectors(rows, table, k)
}

func scanFullRankVectors(rows *sql.Rows, table string, k rollupKey) ([]uint64, []uint64, error) {
	defer rows.Close()
	var sums, counts []uint64
	for rows.Next() {
		var buf []byte
		var sent, recv int64
		if err := rows.Scan(&buf, &sent, &recv); err != nil {
			return nil, nil, fmt.Errorf("storage: scan %s bucket pings: %w", table, err)
		}
		pings, err := decodePingsUS(buf)
		if err != nil {
			return nil, nil, fmt.Errorf("storage: decode rounds.pings_us: %w", err)
		}
		if len(pings) > 0 && !validStoredPings(pings) {
			return nil, nil, fmt.Errorf("storage: invalid stored pings_us in series %d bucket %d", k.seriesID, k.bucket)
		}
		sums, counts = accumulatePings(sums, counts, pings, rankOffset(int(sent), int(recv)))
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("storage: iterate %s bucket pings: %w", table, err)
	}
	return sums, counts, nil
}

func validStoredPings(pings []uint32) bool {
	if len(pings) == 0 || len(pings) > maxSamplesPerRound {
		return false
	}
	for i, v := range pings {
		if v > model.MaxPingUS {
			return false
		}
		if i > 0 && v < pings[i-1] {
			return false
		}
	}
	return true
}

type addressEvent struct {
	seriesID int64
	at       int64
	addr     string
}

type addressChange struct {
	at   int64
	addr string
}

// canonicalResolvedAddr returns the address-set key recorded for address
// changes. Non-empty ResolvedSet values are sorted, deduplicated and joined
// with commas; otherwise the legacy single Resolved address is used.
func canonicalResolvedAddr(r model.Round) string {
	if len(r.ResolvedSet) > 0 {
		seen := make(map[string]struct{}, len(r.ResolvedSet))
		set := make([]string, 0, len(r.ResolvedSet))
		for _, addr := range r.ResolvedSet {
			if addr == "" {
				continue
			}
			if _, ok := seen[addr]; ok {
				continue
			}
			seen[addr] = struct{}{}
			set = append(set, addr)
		}
		if len(set) > 0 {
			sort.Strings(set)
			return strings.Join(set, ",")
		}
	}
	return r.Resolved
}

// addressCacheUpdate carries the newest address state for one series from a
// successfully committed ingest into the store's in-memory cache.
type addressCacheUpdate struct {
	seriesID int64
	latest   addressChange
}

// recordAddressChanges appends a row to address_changes whenever the
// canonical resolved address set observed for a series differs from the
// latest recorded one. The first observation for a series is recorded as its
// baseline. Events are ordered by scheduled time so late rounds that predate
// the latest record do not fabricate a transition, and repeats are
// idempotent.
//
// known is the store's cache of the newest row for each series, guarded by
// the caller's write lock. Only series missing from the cache are read from
// the database. The returned updates must be applied only after the ingest
// transaction commits, so a failed or rolled-back transaction leaves the
// cache untouched.
//
// Unlike upstream SmokePing, which removes the .adr file after a fully lost
// round and therefore records a fresh change on the next reply, this
// implementation only records changes of the resolved address set.
func recordAddressChanges(ctx context.Context, tx *sql.Tx, events []addressEvent,
	known map[int64]addressChange) ([]addressCacheUpdate, error) {
	if len(events) == 0 {
		return nil, nil
	}
	// Drop empty addresses in place, then order by series so each series'
	// events form one contiguous, time-ordered run. This avoids a map of
	// per-series slices and a sort for every series.
	filtered := events[:0]
	for _, ev := range events {
		if ev.addr != "" {
			filtered = append(filtered, ev)
		}
	}
	events = filtered
	if len(events) == 0 {
		return nil, nil
	}
	sort.Slice(events, func(i, j int) bool {
		if events[i].seriesID != events[j].seriesID {
			return events[i].seriesID < events[j].seriesID
		}
		if events[i].at != events[j].at {
			return events[i].at < events[j].at
		}
		return events[i].addr < events[j].addr
	})
	missing := make([]int64, 0, len(events))
	for _, ev := range events {
		if _, ok := known[ev.seriesID]; ok {
			continue
		}
		if len(missing) == 0 || missing[len(missing)-1] != ev.seriesID {
			missing = append(missing, ev.seriesID)
		}
	}
	var fetched map[int64]addressChange
	if len(missing) > 0 {
		var err error
		fetched, err = latestAddressChanges(ctx, tx, missing)
		if err != nil {
			return nil, err
		}
	}
	var updates []addressCacheUpdate
	var insertStmt *sql.Stmt
	defer func() {
		if insertStmt != nil {
			insertStmt.Close()
		}
	}()
	for lo := 0; lo < len(events); {
		seriesID := events[lo].seriesID
		hi := lo + 1
		for hi < len(events) && events[hi].seriesID == seriesID {
			hi++
		}
		list := events[lo:hi]
		last, cached := known[seriesID]
		if !cached {
			last, cached = fetched[seriesID]
		}
		var lastAt int64 = math.MinInt64
		var lastAddr string
		if cached {
			lastAt, lastAddr = last.at, last.addr
		}
		inserted := false
		for _, ev := range list {
			if ev.at <= lastAt || ev.addr == lastAddr {
				continue
			}
			if insertStmt == nil {
				stmt, err := tx.PrepareContext(ctx, `
					INSERT INTO address_changes(series_id, changed_at, addr)
					VALUES(?,?,?) ON CONFLICT(series_id, changed_at) DO NOTHING`)
				if err != nil {
					return nil, fmt.Errorf("storage: prepare address change insert: %w", err)
				}
				insertStmt = stmt
			}
			if _, err := insertStmt.ExecContext(ctx, seriesID, ev.at, ev.addr); err != nil {
				return nil, fmt.Errorf("storage: insert address change: %w", err)
			}
			inserted = true
			lastAt, lastAddr = ev.at, ev.addr
		}
		if inserted || !cached {
			updates = append(updates, addressCacheUpdate{
				seriesID: seriesID,
				latest:   addressChange{at: lastAt, addr: lastAddr},
			})
		}
		lo = hi
	}
	return updates, nil
}

// latestAddressChanges loads the newest address-change row for each series
// with one query per bounded chunk. Ingest batches commonly touch hundreds of
// resolved series, so a per-series lookup would add one SQL round trip for
// every series in the batch.
func latestAddressChanges(ctx context.Context, tx *sql.Tx, seriesIDs []int64) (map[int64]addressChange, error) {
	out := make(map[int64]addressChange, len(seriesIDs))
	const chunk = 500
	for start := 0; start < len(seriesIDs); start += chunk {
		end := start + chunk
		if end > len(seriesIDs) {
			end = len(seriesIDs)
		}
		ids := seriesIDs[start:end]
		var rows *sql.Rows
		var err error
		dense := false
		if minID, maxID, ok := denseSeriesIDs(ids); ok {
			dense = true
			rows, err = tx.QueryContext(ctx, `
				SELECT ac.series_id, ac.changed_at, ac.addr
				FROM address_changes ac
				JOIN (
					SELECT series_id, MAX(changed_at) AS changed_at
					FROM address_changes
					WHERE series_id>=? AND series_id<=?
					GROUP BY series_id
				) latest ON latest.series_id=ac.series_id AND latest.changed_at=ac.changed_at`,
				minID, maxID)
		} else {
			placeholders := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
			args := make([]any, len(ids))
			for i, id := range ids {
				args[i] = id
			}
			rows, err = tx.QueryContext(ctx, `
				SELECT ac.series_id, ac.changed_at, ac.addr
				FROM address_changes ac
				JOIN (
					SELECT series_id, MAX(changed_at) AS changed_at
					FROM address_changes
					WHERE series_id IN (`+placeholders+`)
					GROUP BY series_id
				) latest ON latest.series_id=ac.series_id AND latest.changed_at=ac.changed_at`, args...)
		}
		if err != nil {
			return nil, fmt.Errorf("storage: read latest address changes: %w", err)
		}
		var seriesID, changedAt int64
		var addr string
		for rows.Next() {
			if err := rows.Scan(&seriesID, &changedAt, &addr); err != nil {
				rows.Close()
				return nil, fmt.Errorf("storage: scan latest address change: %w", err)
			}
			if dense {
				if _, ok := slices.BinarySearch(ids, seriesID); !ok {
					continue
				}
			}
			out[seriesID] = addressChange{at: changedAt, addr: addr}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("storage: iterate latest address changes: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("storage: close latest address changes: %w", err)
		}
	}
	return out, nil
}

// denseSeriesIDs reports whether a sorted, unique id slice is compact enough
// for a bounded range query. Range lookups avoid one bound argument per id
// when an ingest batch touches consecutive series.
func denseSeriesIDs(ids []int64) (minID, maxID int64, ok bool) {
	if len(ids) < 16 {
		return 0, 0, false
	}
	for i := 1; i < len(ids); i++ {
		if ids[i] <= ids[i-1] {
			return 0, 0, false
		}
	}
	minID = ids[0]
	maxID = ids[len(ids)-1]
	if ids[0] < 0 || maxID < minID || maxID-minID >= int64(len(ids))*rollupRangeMaxSpan {
		return 0, 0, false
	}
	return minID, maxID, true
}
