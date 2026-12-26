package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

const MaxQueryPoints = 2000

var (
	ErrOutsideRetention = errors.New("range starts before available retention")
	ErrTooManyPoints    = errors.New("range produces too many points")
	ErrStepTooSmall     = errors.New("step is smaller than the available resolution")
	ErrStepUnaligned    = errors.New("step must align to the available resolution")
	ErrBadRange         = errors.New("from must be before to")
)

// PointResult carries all buckets in the requested window, including empty
// buckets where HasData is false.
type PointResult struct {
	SeriesKey     string
	From          time.Time
	To            time.Time
	Step          time.Duration
	Points        []model.Point
	TotalSent     int64
	TotalReceived int64
}

// PointQueryOptions lets callers omit data that their consumer never reads.
// The zero value preserves the full raw/rollup and uptime payload used by
// detail charts and the single-series API.
type PointQueryOptions struct {
	OmitSmoke  bool
	OmitUptime bool
}

type bucketAgg struct {
	sent        int64
	recv        int64
	minUS       *float64
	maxUS       *float64
	wAvgSumUS   float64
	medSumUS    float64
	stddevSumUS float64
	valid       int64
	// stddevUnknown is set when any contributing rollup row predates the
	// stddev aggregate; such buckets report no stddev at all.
	stddevUnknown bool
	// rankSum/rankN merge only rollup rows with rank_known=1. Legacy rows
	// without rank aggregates are ignored for smoke instead of invalidating
	// the whole output bucket; a bucket with no known rows has no smoke.
	rankSum []uint64
	rankN   []uint64
}

func (a *bucketAgg) mergeMin(v *float64) {
	if v == nil {
		return
	}
	if a.minUS == nil || *v < *a.minUS {
		x := *v
		a.minUS = &x
	}
}

func (a *bucketAgg) mergeMax(v *float64) {
	if v == nil {
		return
	}
	if a.maxUS == nil || *v > *a.maxUS {
		x := *v
		a.maxUS = &x
	}
}

// QueryPoints returns a bounded, uniformly stepped series. The source table is
// selected from the requested window start (not the aligned output start):
// raw rounds, 5 minute rollups, or 1 hour rollups.
//
// Output buckets span [floor(from, step), ceil(to, step)). A bucket aggregates
// only samples with scheduled_at inside [from, to): raw rounds are read with an
// exact half-open window, and rollup rows are read only for buckets fully
// contained in [from, to) because a rollup bucket cannot be partially
// reconstructed.
func (s *Store) QueryPoints(ctx context.Context, seriesKey string, from, to time.Time, step time.Duration) (PointResult, error) {
	return s.queryPoints(ctx, seriesKey, nil, from, to, step, PointQueryOptions{})
}

// QueryPointsForSeries is QueryPoints with metadata already loaded by the
// caller. Multi-series API handlers use it after one batched metadata lookup
// instead of issuing one series lookup per queried graph.
func (s *Store) QueryPointsForSeries(ctx context.Context, meta model.SeriesMeta, from, to time.Time, step time.Duration, opts PointQueryOptions) (PointResult, error) {
	if meta.ID == 0 || meta.Key == "" {
		return PointResult{}, ErrSeriesNotFound
	}
	return s.queryPoints(ctx, meta.Key, &meta, from, to, step, opts)
}

// pointSource names the table a point query reads from and the width of one
// of its rows in seconds.
type pointSource struct {
	table  string
	width  int64
	rollup bool
}

// pointPlan holds the validated window, selected source, and its bounds for
// one point query.
type pointPlan struct {
	stepSec   int64
	outStart  int64
	outEnd    int64
	n         int64
	fromBound int64
	toBound   int64
	toUnix    int64
	source    pointSource
}

// pointRow is one scanned query row before it is folded into a bucket.
type pointRow struct {
	at          int64
	sent        int64
	recv        int64
	minUS       sql.NullFloat64
	maxUS       sql.NullFloat64
	wAvg        float64
	med         float64
	stddev      float64
	valid       int64
	stddevKnown int64
	rankKnown   int64
	rankSumBuf  []byte
	rankNBuf    []byte
	pingsBuf    []byte
}

func (s *Store) queryPoints(ctx context.Context, seriesKey string, loaded *model.SeriesMeta, from, to time.Time, step time.Duration, opts PointQueryOptions) (PointResult, error) {
	res, meta, plan, err := s.planPointQuery(ctx, seriesKey, loaded, from, to, step)
	if err != nil {
		return res, err
	}
	rows, err := s.queryPointRows(ctx, meta.ID, plan, opts)
	if err != nil {
		return res, fmt.Errorf("storage: query points: %w", err)
	}
	defer rows.Close()
	aggs, err := scanPointRows(rows, plan, opts)
	if err != nil {
		return res, err
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("storage: query points: %w", err)
	}

	points, totalSent, totalReceived := buildPointSeries(aggs, plan)
	res.Points = points
	res.TotalSent = totalSent
	res.TotalReceived = totalReceived
	if !opts.OmitUptime {
		if err := s.attachUptime(ctx, meta.ID, points); err != nil {
			return res, err
		}
	}
	return res, nil
}

// planPointQuery validates the requested range and step, checks retention, and
// selects the raw or rollup source. Errors return the partially built result
// exactly as the query entry points expect.
func (s *Store) planPointQuery(ctx context.Context, seriesKey string, loaded *model.SeriesMeta, from, to time.Time, step time.Duration) (res PointResult, meta model.SeriesMeta, plan pointPlan, err error) {
	res = PointResult{SeriesKey: seriesKey, From: from.UTC(), To: to.UTC(), Step: step}
	from = from.UTC()
	to = to.UTC()
	if !from.Before(to) {
		return res, meta, plan, ErrBadRange
	}
	if step < time.Second {
		return res, meta, plan, ErrStepTooSmall
	}
	stepSec := int64(step / time.Second)
	outStart := floorUnix(from.Unix(), stepSec)
	toEnd := to.Unix()
	if to.Nanosecond() != 0 {
		toEnd++
	}
	outEnd := ceilUnixStep(toEnd, stepSec)
	n := (outEnd - outStart) / stepSec
	if n <= 0 {
		return res, meta, plan, ErrBadRange
	}
	if n > MaxQueryPoints {
		return res, meta, plan, ErrTooManyPoints
	}

	now := s.now().UTC()
	cutRaw := now.Add(-s.retention.Raw)
	cut5 := now.Add(-s.retention.Rollup5m).Add(-5 * time.Minute)
	cut1 := now.Add(-s.retention.Rollup1h).Add(-time.Hour)
	if from.Before(cut1) {
		return res, meta, plan, ErrOutsideRetention
	}

	var src pointSource
	switch {
	case !from.Before(cutRaw):
		src = pointSource{table: "rounds", width: 1, rollup: false}
	case !from.Before(cut5):
		src = pointSource{table: "rollup_5m", width: 300, rollup: true}
	default:
		src = pointSource{table: "rollup_1h", width: 3600, rollup: true}
	}
	if src.rollup {
		if stepSec < src.width {
			return res, meta, plan, ErrStepTooSmall
		}
		if stepSec%src.width != 0 {
			return res, meta, plan, ErrStepUnaligned
		}
	}

	if loaded == nil {
		m, err := s.LookupSeries(ctx, seriesKey)
		if err != nil {
			return res, meta, plan, err
		}
		meta = m
	} else {
		meta = *loaded
	}
	fromBound := from.Unix()
	if from.Nanosecond() > 0 {
		fromBound++
	}
	toBound := to.Unix()
	if to.Nanosecond() != 0 {
		toBound++
	}
	plan = pointPlan{
		stepSec:   stepSec,
		outStart:  outStart,
		outEnd:    outEnd,
		n:         n,
		fromBound: fromBound,
		toBound:   toBound,
		toUnix:    to.Unix(),
		source:    src,
	}
	return res, meta, plan, nil
}

// queryPointRows issues the source-specific point query for the planned
// window. The caller owns the returned rows cursor.
func (s *Store) queryPointRows(ctx context.Context, seriesID int64, plan pointPlan, opts PointQueryOptions) (*sql.Rows, error) {
	if plan.source.rollup {
		// Only whole rollup buckets inside [from, to) can be used without
		// including samples before from or after to.
		lower := ceilUnixStep(plan.fromBound, plan.source.width)
		lastBucket := floorDiv(plan.toUnix-plan.source.width, plan.source.width) * plan.source.width
		rankColumns := `rank_sum_us, rank_n, rank_known, NULL`
		if opts.OmitSmoke {
			rankColumns = `NULL, NULL, 0, NULL`
		}
		return s.db.QueryContext(ctx, `
			SELECT bucket, sent_sum, recv_sum, min_us, max_us,
				weighted_avg_sum_us, median_sum_us, stddev_sum_us, valid_rounds, stddev_known,
				`+rankColumns+`
			FROM `+plan.source.table+`
			WHERE series_id=? AND bucket>=? AND bucket<=?
			ORDER BY bucket`, seriesID, lower, lastBucket)
	}
	pingColumn := `pings_us`
	if opts.OmitSmoke {
		pingColumn = `NULL`
	}
	return s.db.QueryContext(ctx, `
		SELECT scheduled_at, sent, recv,
			CASE WHEN recv>0 THEN rtt_min_us END,
			CASE WHEN recv>0 THEN rtt_max_us END,
			CASE WHEN recv>0 THEN rtt_avg_us*recv ELSE 0 END,
			CASE WHEN recv>0 THEN rtt_median_us ELSE 0 END,
			CASE WHEN recv>0 THEN rtt_stddev_us ELSE 0 END,
			CASE WHEN recv>0 THEN 1 ELSE 0 END,
			1, NULL, NULL, 0, `+pingColumn+`
		FROM rounds
		WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
		ORDER BY scheduled_at`, seriesID, plan.fromBound, plan.toBound)
}

func scanPointRow(rows *sql.Rows) (pointRow, error) {
	var row pointRow
	err := rows.Scan(&row.at, &row.sent, &row.recv, &row.minUS, &row.maxUS, &row.wAvg, &row.med, &row.stddev,
		&row.valid, &row.stddevKnown, &row.rankSumBuf, &row.rankNBuf, &row.rankKnown, &row.pingsBuf)
	return row, err
}

// scanPointRows folds every result row into its output bucket.
func scanPointRows(rows *sql.Rows, plan pointPlan, opts PointQueryOptions) (map[int64]*bucketAgg, error) {
	aggs := make(map[int64]*bucketAgg)
	for rows.Next() {
		row, err := scanPointRow(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan point: %w", err)
		}
		bucket := floorDiv(row.at, plan.stepSec) * plan.stepSec
		a := aggs[bucket]
		if a == nil {
			a = &bucketAgg{}
			aggs[bucket] = a
		}
		if err := a.mergePointRow(row, plan.source.rollup, opts); err != nil {
			return nil, err
		}
	}
	return aggs, nil
}

// mergePointRow folds one scanned row into this bucket's aggregates.
func (a *bucketAgg) mergePointRow(row pointRow, rollup bool, opts PointQueryOptions) error {
	a.sent += row.sent
	a.recv += row.recv
	if row.minUS.Valid {
		v := row.minUS.Float64
		a.mergeMin(&v)
	}
	if row.maxUS.Valid {
		v := row.maxUS.Float64
		a.mergeMax(&v)
	}
	a.wAvgSumUS += row.wAvg
	a.medSumUS += row.med
	a.stddevSumUS += row.stddev
	a.valid += row.valid
	if row.stddevKnown == 0 {
		a.stddevUnknown = true
	}
	if opts.OmitSmoke {
		return nil
	}
	if rollup {
		if row.rankKnown == 0 {
			// Legacy rollup rows without rank aggregates are ignored
			// for smoke, matching the raw path's treatment of rounds
			// without per-sample data. Their other aggregates still
			// contribute to this bucket.
			return nil
		}
		sums, err := decodeRankU64(row.rankSumBuf)
		if err != nil {
			return fmt.Errorf("storage: decode rank_sum_us: %w", err)
		}
		counts, err := decodeRankU64(row.rankNBuf)
		if err != nil {
			return fmt.Errorf("storage: decode rank_n: %w", err)
		}
		if len(sums) != len(counts) {
			return fmt.Errorf("storage: rank blobs differ in length (%d/%d)", len(sums), len(counts))
		}
		a.rankSum = addRankVectors(a.rankSum, sums)
		a.rankN = addRankVectors(a.rankN, counts)
		return nil
	}
	if len(row.pingsBuf) > 0 {
		pings, err := decodePingsUS(row.pingsBuf)
		if err != nil {
			return fmt.Errorf("storage: decode pings_us: %w", err)
		}
		a.rankSum, a.rankN = accumulatePings(a.rankSum, a.rankN, pings, rankOffset(int(row.sent), int(row.recv)))
	}
	return nil
}

// buildPointSeries emits one point per output bucket, aggregating totals over
// buckets that hold data.
func buildPointSeries(aggs map[int64]*bucketAgg, plan pointPlan) ([]model.Point, int64, int64) {
	points := make([]model.Point, 0, plan.n)
	var totalSent, totalReceived int64
	for b := plan.outStart; b < plan.outEnd; b += plan.stepSec {
		p, sent, received := pointFromAgg(b, aggs[b])
		totalSent += sent
		totalReceived += received
		points = append(points, p)
	}
	return points, totalSent, totalReceived
}

// pointFromAgg renders one bucket. It reports zero sent/received when the
// bucket has no data so the caller's totals only count data buckets.
func pointFromAgg(b int64, a *bucketAgg) (model.Point, int64, int64) {
	p := model.Point{Time: b}
	if a == nil || a.sent <= 0 {
		return p, 0, 0
	}
	p.HasData = true
	loss := (1 - float64(a.recv)/float64(a.sent)) * 100
	if loss < 0 {
		loss = 0
	}
	if loss > 100 {
		loss = 100
	}
	p.LossPct = &loss
	if a.recv > 0 && a.valid > 0 {
		avg := a.wAvgSumUS / float64(a.recv) / 1000
		med := a.medSumUS / float64(a.valid) / 1000
		p.RTTAvg = &avg
		p.RTTMedian = &med
		if !a.stddevUnknown {
			sd := a.stddevSumUS / float64(a.valid) / 1000
			p.RTTStddev = &sd
		}
		if a.minUS != nil {
			minMs := *a.minUS / 1000
			p.RTTMin = &minMs
		}
		if a.maxUS != nil {
			maxMs := *a.maxUS / 1000
			p.RTTMax = &maxMs
		}
	}
	if len(a.rankN) > 0 {
		if smoke := smokeAverages(a); smoke != nil {
			p.SmokeUS = smoke
		}
	}
	return p, a.sent, a.recv
}

// smokeAverages reports the per-rank mean smoke latency, or nil when no rank
// has a contributing sample.
func smokeAverages(a *bucketAgg) []*float64 {
	smoke := make([]*float64, len(a.rankN))
	hasSmoke := false
	for i, n := range a.rankN {
		if n == 0 {
			continue
		}
		v := float64(a.rankSum[i]) / float64(n)
		smoke[i] = &v
		hasSmoke = true
	}
	if !hasSmoke {
		return nil
	}
	return smoke
}

// attachUptime sets each point's uptime from the latest address change for
// the series at or before the point timestamp. Points before the first
// recorded change keep UptimeS=nil (unknown).
func (s *Store) attachUptime(ctx context.Context, seriesID int64, points []model.Point) error {
	if seriesID == 0 || len(points) == 0 {
		return nil
	}
	last := points[len(points)-1].Time
	for i := len(points) - 2; i >= 0; i-- {
		if points[i].Time > last {
			last = points[i].Time
		}
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT changed_at FROM address_changes
		WHERE series_id=? AND changed_at<=? ORDER BY changed_at`, seriesID, last)
	if err != nil {
		return fmt.Errorf("storage: query address changes: %w", err)
	}
	defer rows.Close()
	var changes []int64
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return fmt.Errorf("storage: scan address change: %w", err)
		}
		changes = append(changes, at)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("storage: iterate address changes: %w", err)
	}
	idx := 0
	var current int64 = -1
	for i := range points {
		for idx < len(changes) && changes[idx] <= points[i].Time {
			current = changes[idx]
			idx++
		}
		if current >= 0 {
			up := points[i].Time - current
			points[i].UptimeS = &up
		}
	}
	return nil
}

func floorUnix(v, width int64) int64 {
	return floorDiv(v, width) * width
}

func ceilUnixStep(v, width int64) int64 {
	floored := floorDiv(v, width) * width
	if floored < v {
		floored += width
	}
	return floored
}
