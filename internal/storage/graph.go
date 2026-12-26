package storage

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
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
	if len(sums) < need {
		grow := need - len(sums)
		sums = append(sums, make([]uint64, grow)...)
		counts = append(counts, make([]uint64, grow)...)
	}
	for j, v := range pings {
		i := offset + j
		sums[i] += uint64(v)
		counts[i]++
	}
	return sums, counts
}

func addRankVectors(a, b []uint64) []uint64 {
	if len(a) < len(b) {
		a = append(a, make([]uint64, len(b)-len(a))...)
	}
	for i, v := range b {
		a[i] += v
	}
	return a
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
	st := rankState{known: known != 0, existed: true}
	if !st.known {
		return st, nil
	}
	sums, err := decodeRankU64(sumBuf)
	if err != nil {
		return rankState{}, fmt.Errorf("storage: decode %s rank_sum_us: %w", table, err)
	}
	counts, err := decodeRankU64(countBuf)
	if err != nil {
		return rankState{}, fmt.Errorf("storage: decode %s rank_n: %w", table, err)
	}
	if len(sums) != len(counts) {
		return rankState{}, fmt.Errorf("storage: %s rank blobs differ in length (%d/%d)", table, len(sums), len(counts))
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
		sumBuf = encodeRankU64(sums)
		countBuf = encodeRankU64(counts)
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

func refreshFullRankPrepared(ctx context.Context, tx *sql.Tx, stmt *sql.Stmt, table string, k rollupKey, width int64) error {
	sums, counts, err := fullRankVectors(ctx, tx, table, k, width)
	if err != nil {
		return err
	}
	return writeRankStatePrepared(ctx, stmt, table, k, sums, counts, len(counts) > 0)
}

func fullRankVectors(ctx context.Context, tx *sql.Tx, table string, k rollupKey, width int64) ([]uint64, []uint64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT pings_us, sent, recv FROM rounds
		WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
		ORDER BY scheduled_at`, k.seriesID, k.bucket, k.bucket+width)
	if err != nil {
		return nil, nil, fmt.Errorf("storage: read %s bucket pings: %w", table, err)
	}
	var sums, counts []uint64
	for rows.Next() {
		var buf []byte
		var sent, recv int64
		if err := rows.Scan(&buf, &sent, &recv); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("storage: scan %s bucket pings: %w", table, err)
		}
		pings, err := decodePingsUS(buf)
		if err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("storage: decode rounds.pings_us: %w", err)
		}
		if len(pings) > 0 && !validStoredPings(pings) {
			rows.Close()
			return nil, nil, fmt.Errorf("storage: invalid stored pings_us in series %d bucket %d", k.seriesID, k.bucket)
		}
		sums, counts = accumulatePings(sums, counts, pings, rankOffset(int(sent), int(recv)))
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("storage: iterate %s bucket pings: %w", table, err)
	}
	rows.Close()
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

// recordAddressChanges appends a row to address_changes whenever the
// canonical resolved address set observed for a series differs from the
// latest recorded one. The first observation for a series is recorded as its
// baseline. Events are ordered by scheduled time so late rounds that predate
// the latest record do not fabricate a transition, and repeats are
// idempotent.
//
// Unlike upstream SmokePing, which removes the .adr file after a fully lost
// round and therefore records a fresh change on the next reply, this
// implementation only records changes of the resolved address set.
func recordAddressChanges(ctx context.Context, tx *sql.Tx, events []addressEvent) error {
	if len(events) == 0 {
		return nil
	}
	bySeries := make(map[int64][]addressEvent)
	for _, ev := range events {
		if ev.addr == "" {
			continue
		}
		bySeries[ev.seriesID] = append(bySeries[ev.seriesID], ev)
	}
	for seriesID, list := range bySeries {
		sort.SliceStable(list, func(i, j int) bool {
			if list[i].at != list[j].at {
				return list[i].at < list[j].at
			}
			return list[i].addr < list[j].addr
		})
		var lastAt int64 = math.MinInt64
		var lastAddr string
		err := tx.QueryRowContext(ctx, `
			SELECT changed_at, addr FROM address_changes
			WHERE series_id=? ORDER BY changed_at DESC LIMIT 1`, seriesID).Scan(&lastAt, &lastAddr)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("storage: read last address change: %w", err)
		}
		for _, ev := range list {
			if ev.at <= lastAt || ev.addr == lastAddr {
				continue
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO address_changes(series_id, changed_at, addr)
				VALUES(?,?,?) ON CONFLICT(series_id, changed_at) DO NOTHING`,
				seriesID, ev.at, ev.addr); err != nil {
				return fmt.Errorf("storage: insert address change: %w", err)
			}
			lastAt, lastAddr = ev.at, ev.addr
		}
	}
	return nil
}
