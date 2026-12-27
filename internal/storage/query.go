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
type PointResult = model.PointResult

// PointQueryOptions lets callers omit data that their consumer never reads.
// The zero value preserves the full raw/rollup and uptime payload used by
// detail charts and the single-series API.
type PointQueryOptions = model.PointQueryOptions

type bucketAgg struct {
	sent        int64
	recv        int64
	minUS       float64
	maxUS       float64
	hasMin      bool
	hasMax      bool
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

func (a *bucketAgg) mergeMin(v float64) {
	if !a.hasMin || v < a.minUS {
		a.minUS = v
		a.hasMin = true
	}
}

func (a *bucketAgg) mergeMax(v float64) {
	if !a.hasMax || v > a.maxUS {
		a.maxUS = v
		a.hasMax = true
	}
}

// QueryPoints returns a bounded, uniformly stepped series. The source table is
// selected from the requested window start (not the aligned output start):
// raw rounds, 5 minute rollups, or 1 hour rollups. Windows whose output step
// is a whole number of hours can serve fully contained hour buckets (and
// scalar-only consumers) from the 1 hour rollups, while smoke ranks and
// partial edge buckets still come from the finer source.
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

// QueryPointsForSeriesBuffered is QueryPointsForSeries with caller-owned
// reusable slices. The returned points alias scratch.Points and their numeric
// fields point into scratch.Values, so the caller must not reuse the scratch
// until it is done with the result. The store resets point fields before
// scanning; values are overwritten as they are appended.
func (s *Store) QueryPointsForSeriesBuffered(ctx context.Context, meta model.SeriesMeta, from, to time.Time, step time.Duration, opts PointQueryOptions, scratch *model.PointScratch) (PointResult, error) {
	if meta.ID == 0 || meta.Key == "" {
		return PointResult{}, ErrSeriesNotFound
	}
	if scratch == nil {
		return s.queryPoints(ctx, meta.Key, &meta, from, to, step, opts)
	}
	return s.queryPointsWithScratch(ctx, meta.Key, &meta, from, to, step, opts, scratch)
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

// pointSegment is a sub-range of an output window served by one plan. The
// offset is the index of the segment's first output bucket in the full point
// slice.
type pointSegment struct {
	plan   pointPlan
	offset int64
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
	rankSumBuf  sql.RawBytes
	rankNBuf    sql.RawBytes
	pingsBuf    sql.RawBytes
}

func (s *Store) queryPoints(ctx context.Context, seriesKey string, loaded *model.SeriesMeta, from, to time.Time, step time.Duration, opts PointQueryOptions) (PointResult, error) {
	return s.queryPointsWithScratch(ctx, seriesKey, loaded, from, to, step, opts, nil)
}

func (s *Store) queryPointsWithScratch(ctx context.Context, seriesKey string, loaded *model.SeriesMeta, from, to time.Time, step time.Duration, opts PointQueryOptions, scratch *model.PointScratch) (PointResult, error) {
	if opts.OverlayOnly {
		opts.OmitSmoke = true
		opts.OmitUptime = true
	}
	res, meta, plan, err := s.planPointQuery(ctx, seriesKey, loaded, from, to, step, opts)
	if err != nil {
		return res, err
	}
	if segments, ok := hourlyRollupSegments(plan, from, to); ok {
		scanOpts := opts
		scanOpts.OmitSmoke = true
		points, totalSent, totalReceived, err := s.scanPointSegments(ctx, meta.ID, plan, segments, scanOpts, scratch)
		if err != nil {
			return res, err
		}
		if !opts.OmitSmoke {
			if err := s.attachRankSmoke(ctx, meta.ID, plan, points); err != nil {
				return res, err
			}
		}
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
	rows, err := s.queryPointRows(ctx, meta.ID, plan, opts)
	if err != nil {
		return res, fmt.Errorf("storage: query points: %w", err)
	}
	defer rows.Close()
	points, totalSent, totalReceived, err := scanPointSeries(rows, plan, opts, scratch)
	if err != nil {
		return res, err
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("storage: query points: %w", err)
	}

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
func (s *Store) planPointQuery(ctx context.Context, seriesKey string, loaded *model.SeriesMeta, from, to time.Time, step time.Duration, opts PointQueryOptions) (res PointResult, meta model.SeriesMeta, plan pointPlan, err error) {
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
	// Smoke-less consumers never read rank rows, and their hour step makes a
	// whole-hour window exactly representable by the 1 hour rollups. Use those
	// pre-aggregated rows even while the 5 minute rollups are still retained
	// so a 30 day chart reads 720 rows instead of 8640. Smoke-bearing queries
	// keep the finer source here because rank aggregation is defined at that
	// granularity; hourlyRollupSegments still serves their scalar fields from
	// the hourly rollups while the rank pass uses this source.
	smokelessHourly := opts.OmitSmoke && stepSec%3600 == 0 &&
		from.Nanosecond() == 0 && to.Nanosecond() == 0 &&
		from.Unix()%3600 == 0 && to.Unix()%3600 == 0
	switch {
	case smokelessHourly:
		src = pointSource{table: "rollup_1h", width: 3600, rollup: true}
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
	return s.queryPointRowsKind(ctx, seriesID, plan, pointQueryKindFor(opts))
}

func (s *Store) queryPointRowsKind(ctx context.Context, seriesID int64, plan pointPlan, kind pointQueryKind) (*sql.Rows, error) {
	if plan.source.rollup {
		// Only whole rollup buckets inside [from, to) can be used without
		// including samples before from or after to.
		lower := ceilUnixStep(plan.fromBound, plan.source.width)
		lastBucket := floorDiv(plan.toUnix-plan.source.width, plan.source.width) * plan.source.width
		return s.queries.rollup(plan.source.table, kind).QueryContext(ctx, seriesID, lower, lastBucket)
	}
	return s.queries.raw(kind).QueryContext(ctx, seriesID, plan.fromBound, plan.toBound)
}

type pointQueryKind uint8

const (
	pointQueryFull pointQueryKind = iota
	pointQueryLean
	pointQueryOverlay
	pointQueryRank
)

func pointQueryKindFor(opts PointQueryOptions) pointQueryKind {
	if !opts.OmitSmoke {
		return pointQueryFull
	}
	if opts.OverlayOnly {
		return pointQueryOverlay
	}
	return pointQueryLean
}

// queryStatements holds the read queries issued for every point series. They
// are prepared once per store instead of reparsed for each of the up to 48
// queries in a graph batch.
type queryStatements struct {
	rawFull         *sql.Stmt
	rawLean         *sql.Stmt
	rawOverlay      *sql.Stmt
	rawRank         *sql.Stmt
	rollup5mFull    *sql.Stmt
	rollup5mLean    *sql.Stmt
	rollup5mOverlay *sql.Stmt
	rollup5mRank    *sql.Stmt
	rollup1hFull    *sql.Stmt
	rollup1hLean    *sql.Stmt
	rollup1hOverlay *sql.Stmt
	rollup1hRank    *sql.Stmt
	addressChanges  *sql.Stmt
}

func prepareQueryStatements(ctx context.Context, db *sql.DB) (queryStatements, error) {
	var q queryStatements
	statements := []struct {
		dst  **sql.Stmt
		sql  string
		name string
	}{
		{&q.rawFull, rawPointQuery(pointQueryFull), "raw point query"},
		{&q.rawLean, rawPointQuery(pointQueryLean), "lean raw point query"},
		{&q.rawOverlay, rawPointQuery(pointQueryOverlay), "overlay raw point query"},
		{&q.rawRank, rawPointQuery(pointQueryRank), "raw rank query"},
		{&q.rollup5mFull, rollupPointQuery("rollup_5m", pointQueryFull), "5m rollup point query"},
		{&q.rollup5mLean, rollupPointQuery("rollup_5m", pointQueryLean), "lean 5m rollup point query"},
		{&q.rollup5mOverlay, rollupPointQuery("rollup_5m", pointQueryOverlay), "overlay 5m rollup point query"},
		{&q.rollup5mRank, rollupPointQuery("rollup_5m", pointQueryRank), "5m rollup rank query"},
		{&q.rollup1hFull, rollupPointQuery("rollup_1h", pointQueryFull), "1h rollup point query"},
		{&q.rollup1hLean, rollupPointQuery("rollup_1h", pointQueryLean), "lean 1h rollup point query"},
		{&q.rollup1hOverlay, rollupPointQuery("rollup_1h", pointQueryOverlay), "overlay 1h rollup point query"},
		{&q.rollup1hRank, rollupPointQuery("rollup_1h", pointQueryRank), "1h rollup rank query"},
		{&q.addressChanges, `SELECT changed_at FROM address_changes
			WHERE series_id=? AND changed_at<=? ORDER BY changed_at`, "address changes query"},
	}
	for _, st := range statements {
		stmt, err := db.PrepareContext(ctx, st.sql)
		if err != nil {
			q.close()
			return queryStatements{}, fmt.Errorf("storage: prepare %s: %w", st.name, err)
		}
		*st.dst = stmt
	}
	return q, nil
}

func (q *queryStatements) close() {
	for _, stmt := range []*sql.Stmt{
		q.rawFull, q.rawLean, q.rawOverlay,
		q.rawRank,
		q.rollup5mFull, q.rollup5mLean, q.rollup5mOverlay, q.rollup5mRank,
		q.rollup1hFull, q.rollup1hLean, q.rollup1hOverlay, q.rollup1hRank,
		q.addressChanges,
	} {
		if stmt != nil {
			_ = stmt.Close()
		}
	}
}

func (q *queryStatements) raw(kind pointQueryKind) *sql.Stmt {
	switch kind {
	case pointQueryOverlay:
		return q.rawOverlay
	case pointQueryLean:
		return q.rawLean
	case pointQueryRank:
		return q.rawRank
	default:
		return q.rawFull
	}
}

func (q *queryStatements) rollup(table string, kind pointQueryKind) *sql.Stmt {
	switch table {
	case "rollup_5m":
		switch kind {
		case pointQueryOverlay:
			return q.rollup5mOverlay
		case pointQueryLean:
			return q.rollup5mLean
		case pointQueryRank:
			return q.rollup5mRank
		default:
			return q.rollup5mFull
		}
	default:
		switch kind {
		case pointQueryOverlay:
			return q.rollup1hOverlay
		case pointQueryLean:
			return q.rollup1hLean
		case pointQueryRank:
			return q.rollup1hRank
		default:
			return q.rollup1hFull
		}
	}
}

func rawPointQuery(kind pointQueryKind) string {
	switch kind {
	case pointQueryOverlay:
		// Overlay consumers only draw the median and standard-deviation
		// band. The raw columns are NOT NULL; the scan normalizes values
		// for rounds without replies without paying for SQL CASE
		// expressions per stored row.
		return `
			SELECT scheduled_at, sent, recv, rtt_median_us, rtt_stddev_us
			FROM rounds
			WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
			ORDER BY scheduled_at`
	case pointQueryRank:
		return `
			SELECT scheduled_at, sent, recv, pings_us
			FROM rounds
			WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
			ORDER BY scheduled_at`
	case pointQueryLean:
		// Lean queries never decode rank or per-sample blobs; selecting only
		// the scalar aggregate columns avoids five dead columns per row.
		return `
			SELECT scheduled_at, sent, recv, rtt_min_us, rtt_max_us,
				rtt_avg_us, rtt_median_us, rtt_stddev_us
			FROM rounds
			WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
			ORDER BY scheduled_at`
	}
	return `
		SELECT scheduled_at, sent, recv, rtt_min_us, rtt_max_us,
			rtt_avg_us, rtt_median_us, rtt_stddev_us, pings_us
		FROM rounds
		WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
		ORDER BY scheduled_at`
}

func rollupPointQuery(table string, kind pointQueryKind) string {
	var columns string
	switch kind {
	case pointQueryOverlay:
		columns = `bucket, sent_sum, recv_sum, median_sum_us, stddev_sum_us,
			valid_rounds, stddev_known`
	case pointQueryRank:
		columns = `bucket, rank_sum_us, rank_n, rank_known`
	case pointQueryLean:
		columns = `bucket, sent_sum, recv_sum, min_us, max_us,
			weighted_avg_sum_us, median_sum_us, stddev_sum_us, valid_rounds, stddev_known`
	default:
		columns = `bucket, sent_sum, recv_sum, min_us, max_us,
			weighted_avg_sum_us, median_sum_us, stddev_sum_us, valid_rounds, stddev_known,
			rank_sum_us, rank_n, rank_known`
	}
	return `
		SELECT ` + columns + `
		FROM ` + table + `
		WHERE series_id=? AND bucket>=? AND bucket<=?
		ORDER BY bucket`
}

func scanPointRow(rows *sql.Rows, row *pointRow, rollup bool, kind pointQueryKind) error {
	switch kind {
	case pointQueryOverlay:
		row.minUS.Valid = false
		row.maxUS.Valid = false
		row.wAvg = 0
		row.stddevKnown = 1
		if rollup {
			return rows.Scan(&row.at, &row.sent, &row.recv, &row.med, &row.stddev,
				&row.valid, &row.stddevKnown)
		}
		if err := rows.Scan(&row.at, &row.sent, &row.recv, &row.med, &row.stddev); err != nil {
			return err
		}
		normalizeRawPointRow(row)
		return nil
	case pointQueryLean:
		if rollup {
			return rows.Scan(&row.at, &row.sent, &row.recv, &row.minUS, &row.maxUS,
				&row.wAvg, &row.med, &row.stddev, &row.valid, &row.stddevKnown)
		}
		row.stddevKnown = 1
		if err := rows.Scan(&row.at, &row.sent, &row.recv, &row.minUS.Float64, &row.maxUS.Float64,
			&row.wAvg, &row.med, &row.stddev); err != nil {
			return err
		}
		normalizeRawPointRow(row)
		return nil
	}
	if rollup {
		row.pingsBuf = nil
		return rows.Scan(&row.at, &row.sent, &row.recv, &row.minUS, &row.maxUS, &row.wAvg, &row.med, &row.stddev,
			&row.valid, &row.stddevKnown, &row.rankSumBuf, &row.rankNBuf, &row.rankKnown)
	}
	row.rankKnown = 0
	row.rankSumBuf = nil
	row.rankNBuf = nil
	row.stddevKnown = 1
	if err := rows.Scan(&row.at, &row.sent, &row.recv, &row.minUS.Float64, &row.maxUS.Float64,
		&row.wAvg, &row.med, &row.stddev, &row.pingsBuf); err != nil {
		return err
	}
	normalizeRawPointRow(row)
	return nil
}

// normalizeRawPointRow applies the same semantics as the former SQL CASE
// expressions on raw rounds: a round without replies contributes no RTT range
// and counts as invalid, and its weighted average is pre-multiplied by recv so
// the bucket aggregator can divide by the combined received count.
func normalizeRawPointRow(row *pointRow) {
	if row.recv > 0 {
		row.minUS.Valid = true
		row.maxUS.Valid = true
		row.wAvg *= float64(row.recv)
		row.valid = 1
		return
	}
	row.minUS.Valid = false
	row.maxUS.Valid = false
	row.wAvg = 0
	row.med = 0
	row.stddev = 0
	row.valid = 0
}

// hourlyRollupSegments splits a window whose output step is a whole number of
// hours into the fully contained hour buckets and the partial output buckets
// at either edge. The interior can be served from pre-aggregated 1 hour
// rollups, while the edges stay on the source selected by the window start so
// their partial content remains exact.
func hourlyRollupSegments(base pointPlan, from, to time.Time) ([]pointSegment, bool) {
	if base.stepSec%3600 != 0 || base.source.width >= 3600 {
		return nil, false
	}
	outStart := base.outStart
	firstIdx := int64(0)
	if from.Nanosecond() != 0 || from.Unix() > outStart {
		firstIdx = 1
	}
	endIdx := int64(0)
	if to.Unix() > outStart {
		endIdx = (to.Unix() - outStart) / base.stepSec
	}
	if endIdx > base.n {
		endIdx = base.n
	}
	if firstIdx >= endIdx {
		return nil, false
	}
	interiorStart := outStart + firstIdx*base.stepSec
	interiorEnd := outStart + endIdx*base.stepSec
	segments := make([]pointSegment, 0, 3)
	if firstIdx > 0 {
		segments = append(segments, pointSegment{
			plan:   makeSegmentPlan(from, time.Unix(interiorStart, 0), base.stepSec, base.source),
			offset: 0,
		})
	}
	segments = append(segments, pointSegment{
		plan: makeSegmentPlan(
			time.Unix(interiorStart, 0),
			time.Unix(interiorEnd, 0),
			base.stepSec,
			pointSource{table: "rollup_1h", width: 3600, rollup: true},
		),
		offset: firstIdx,
	})
	if interiorEnd < base.outEnd {
		segments = append(segments, pointSegment{
			plan:   makeSegmentPlan(time.Unix(interiorEnd, 0), to, base.stepSec, base.source),
			offset: endIdx,
		})
	}
	return segments, true
}

// makeSegmentPlan builds the plan fields for a validated sub-range. The
// segment boundaries are output-step aligned, so the count is exact.
func makeSegmentPlan(from, to time.Time, stepSec int64, source pointSource) pointPlan {
	outStart := floorUnix(from.Unix(), stepSec)
	toEnd := to.Unix()
	if to.Nanosecond() != 0 {
		toEnd++
	}
	outEnd := ceilUnixStep(toEnd, stepSec)
	fromBound := from.Unix()
	if from.Nanosecond() > 0 {
		fromBound++
	}
	toBound := to.Unix()
	if to.Nanosecond() != 0 {
		toBound++
	}
	return pointPlan{
		stepSec:   stepSec,
		outStart:  outStart,
		outEnd:    outEnd,
		n:         (outEnd - outStart) / stepSec,
		fromBound: fromBound,
		toBound:   toBound,
		toUnix:    to.Unix(),
		source:    source,
	}
}

// scanPointSeries folds the ordered result rows into output points. Rows are
// ordered by their bucket timestamp, so only the bucket currently being
// accumulated needs an aggregator: when the bucket index advances the
// previous point is rendered and the next bucket starts from zero. This avoids
// allocating one aggregator per bucket and a second pass over the window.
func scanPointSeries(rows *sql.Rows, plan pointPlan, opts PointQueryOptions, scratch *model.PointScratch) ([]model.Point, int64, int64, error) {
	// All numeric point fields share one backing slice. At most six values
	// are appended per point, so the capacity stays fixed and the pointers
	// handed out by pointFromAgg remain valid for the whole series.
	valueSlots := 6
	if opts.OverlayOnly {
		valueSlots = 3
	}
	valueCap := int(plan.n) * valueSlots
	var points []model.Point
	var values []float64
	if scratch != nil {
		n := int(plan.n)
		if cap(scratch.Points) >= n {
			points = scratch.Points[:n]
			clear(points)
		} else {
			points = make([]model.Point, n)
		}
		if cap(scratch.Values) >= valueCap {
			values = scratch.Values[:0]
		} else {
			values = make([]float64, 0, valueCap)
		}
		scratch.Points = points
		scratch.Values = values
	} else {
		points = make([]model.Point, plan.n)
		values = make([]float64, 0, valueCap)
	}
	totalSent, totalReceived, err := scanPointRows(rows, plan, opts, points, &values, 0)
	if err != nil {
		return nil, 0, 0, err
	}
	// Populated buckets already carry their timestamp from pointFromAgg.
	// Empty buckets still have the zero value from make, so stamp only
	// those instead of writing every point twice.
	for i := range points {
		if points[i].Time == 0 {
			points[i].Time = plan.outStart + int64(i)*plan.stepSec
		}
	}
	if scratch != nil {
		scratch.Points = points
		scratch.Values = values
	}
	return points, totalSent, totalReceived, nil
}

// scanPointRows folds one query cursor into the output slice starting at
// offset. The caller owns points and the value backing slice; it must reserve
// enough value capacity for every segment before scanning.
func scanPointRows(rows *sql.Rows, plan pointPlan, opts PointQueryOptions, points []model.Point, values *[]float64, offset int64) (int64, int64, error) {
	var totalSent, totalReceived int64
	var agg bucketAgg
	curIdx := int64(-1)
	var row pointRow
	kind := pointQueryKindFor(opts)
	for rows.Next() {
		if err := scanPointRow(rows, &row, plan.source.rollup, kind); err != nil {
			return 0, 0, fmt.Errorf("storage: scan point: %w", err)
		}
		// outStart is aligned to stepSec, and query bounds keep row.at at
		// or after outStart, so one non-negative division yields the same
		// bucket index as flooring the row timestamp first.
		idx := (row.at - plan.outStart) / plan.stepSec
		if idx < 0 || idx >= plan.n {
			// The query bounds above always keep rows inside the planned
			// window; guard the index so a malformed row cannot panic.
			continue
		}
		if idx != curIdx {
			if curIdx >= 0 {
				p, sent, received := pointFromAgg(plan.outStart+curIdx*plan.stepSec, &agg, values, opts.OverlayOnly)
				points[offset+curIdx] = p
				totalSent += sent
				totalReceived += received
			}
			agg = bucketAgg{}
			curIdx = idx
		}
		if err := agg.mergePointRow(&row, plan.source.rollup, opts); err != nil {
			return 0, 0, err
		}
	}
	if curIdx >= 0 {
		p, sent, received := pointFromAgg(plan.outStart+curIdx*plan.stepSec, &agg, values, opts.OverlayOnly)
		points[offset+curIdx] = p
		totalSent += sent
		totalReceived += received
	}
	return totalSent, totalReceived, nil
}

// scanPointSegments scans the hourly interior from the 1 hour rollups and the
// partial leading/trailing buckets from the finer source, sharing one point
// slice and one numeric value backing array across all segments.
func (s *Store) scanPointSegments(ctx context.Context, seriesID int64, base pointPlan, segments []pointSegment, opts PointQueryOptions, scratch *model.PointScratch) ([]model.Point, int64, int64, error) {
	valueSlots := 6
	if opts.OverlayOnly {
		valueSlots = 3
	}
	valueCap := int(base.n) * valueSlots
	var points []model.Point
	var values []float64
	if scratch != nil {
		n := int(base.n)
		if cap(scratch.Points) >= n {
			points = scratch.Points[:n]
			clear(points)
		} else {
			points = make([]model.Point, n)
		}
		if cap(scratch.Values) >= valueCap {
			values = scratch.Values[:0]
		} else {
			values = make([]float64, 0, valueCap)
		}
	} else {
		points = make([]model.Point, base.n)
		values = make([]float64, 0, valueCap)
	}
	var totalSent, totalReceived int64
	for _, segment := range segments {
		rows, err := s.queryPointRows(ctx, seriesID, segment.plan, opts)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("storage: query points: %w", err)
		}
		sent, received, scanErr := scanPointRows(rows, segment.plan, opts, points, &values, segment.offset)
		rowsErr := rows.Err()
		_ = rows.Close()
		if scanErr != nil {
			return nil, 0, 0, scanErr
		}
		if rowsErr != nil {
			return nil, 0, 0, fmt.Errorf("storage: query points: %w", rowsErr)
		}
		totalSent += sent
		totalReceived += received
	}
	for i := range points {
		if points[i].Time == 0 {
			points[i].Time = base.outStart + int64(i)*base.stepSec
		}
	}
	if scratch != nil {
		scratch.Points = points
		scratch.Values = values
	}
	return points, totalSent, totalReceived, nil
}

// attachRankSmoke runs the fine source's rank-only query and sets the smoke
// vector on the already-built scalar points. Scalar aggregates can come from
// the coarser hourly rollups, while rank rows keep the exact merge semantics
// of the source selected by the window start, including legacy rank state.
func (s *Store) attachRankSmoke(ctx context.Context, seriesID int64, plan pointPlan, points []model.Point) error {
	rows, err := s.queryPointRowsKind(ctx, seriesID, plan, pointQueryRank)
	if err != nil {
		return fmt.Errorf("storage: query points: %w", err)
	}
	scanErr := scanRankRows(rows, plan, points)
	rowsErr := rows.Err()
	_ = rows.Close()
	if scanErr != nil {
		return scanErr
	}
	if rowsErr != nil {
		return fmt.Errorf("storage: query points: %w", rowsErr)
	}
	return nil
}

// scanRankRows folds per-rank sums and counts into output points without
// touching any scalar field.
func scanRankRows(rows *sql.Rows, plan pointPlan, points []model.Point) error {
	var agg bucketAgg
	var row pointRow
	curIdx := int64(-1)
	finish := func() {
		if curIdx < 0 {
			return
		}
		if int(curIdx) < len(points) && points[curIdx].HasData {
			if smoke := smokeAverages(&agg); smoke != nil {
				points[curIdx].SmokeUS = smoke
			}
		}
	}
	for rows.Next() {
		if plan.source.rollup {
			if err := rows.Scan(&row.at, &row.rankSumBuf, &row.rankNBuf, &row.rankKnown); err != nil {
				return fmt.Errorf("storage: scan rank point: %w", err)
			}
		} else {
			if err := rows.Scan(&row.at, &row.sent, &row.recv, &row.pingsBuf); err != nil {
				return fmt.Errorf("storage: scan rank point: %w", err)
			}
		}
		idx := (row.at - plan.outStart) / plan.stepSec
		if idx < 0 || idx >= plan.n {
			continue
		}
		if idx != curIdx {
			finish()
			agg = bucketAgg{}
			curIdx = idx
		}
		if plan.source.rollup {
			if row.rankKnown == 0 {
				continue
			}
			sumN, err := rankBlobLen(row.rankSumBuf)
			if err != nil {
				return fmt.Errorf("storage: decode rank_sum_us: %w", err)
			}
			countN, err := rankBlobLen(row.rankNBuf)
			if err != nil {
				return fmt.Errorf("storage: decode rank_n: %w", err)
			}
			if sumN != countN {
				return fmt.Errorf("storage: rank blobs differ in length (%d/%d)", sumN, countN)
			}
			agg.rankSum, agg.rankN = addRankBlobs(agg.rankSum, agg.rankN, row.rankSumBuf, row.rankNBuf, sumN)
			continue
		}
		if len(row.pingsBuf) > 0 {
			var err error
			agg.rankSum, agg.rankN, err = accumulatePingsBlob(
				agg.rankSum, agg.rankN, row.pingsBuf, rankOffset(int(row.sent), int(row.recv)))
			if err != nil {
				return fmt.Errorf("storage: decode pings_us: %w", err)
			}
		}
	}
	finish()
	return nil
}

// mergePointRow folds one scanned row into this bucket's aggregates.
func (a *bucketAgg) mergePointRow(row *pointRow, rollup bool, opts PointQueryOptions) error {
	a.sent += row.sent
	a.recv += row.recv
	if row.minUS.Valid {
		a.mergeMin(row.minUS.Float64)
	}
	if row.maxUS.Valid {
		a.mergeMax(row.maxUS.Float64)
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
		sumN, err := rankBlobLen(row.rankSumBuf)
		if err != nil {
			return fmt.Errorf("storage: decode rank_sum_us: %w", err)
		}
		countN, err := rankBlobLen(row.rankNBuf)
		if err != nil {
			return fmt.Errorf("storage: decode rank_n: %w", err)
		}
		if sumN != countN {
			return fmt.Errorf("storage: rank blobs differ in length (%d/%d)", sumN, countN)
		}
		a.rankSum, a.rankN = addRankBlobs(a.rankSum, a.rankN, row.rankSumBuf, row.rankNBuf, sumN)
		return nil
	}
	if len(row.pingsBuf) > 0 {
		var err error
		a.rankSum, a.rankN, err = accumulatePingsBlob(
			a.rankSum, a.rankN, row.pingsBuf, rankOffset(int(row.sent), int(row.recv)))
		if err != nil {
			return fmt.Errorf("storage: decode pings_us: %w", err)
		}
	}
	return nil
}

// pointFromAgg renders one bucket. It reports zero sent/received when the
// bucket has no data so the caller's totals only count data buckets.
func pointFromAgg(b int64, a *bucketAgg, values *[]float64, overlayOnly bool) (model.Point, int64, int64) {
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
	lossIdx := len(*values)
	*values = append(*values, loss)
	p.LossPct = &(*values)[lossIdx]
	if a.recv > 0 && a.valid > 0 {
		med := a.medSumUS / float64(a.valid) / 1000
		medIdx := len(*values)
		*values = append(*values, med)
		p.RTTMedian = &(*values)[medIdx]
		if !a.stddevUnknown {
			sd := a.stddevSumUS / float64(a.valid) / 1000
			sdIdx := len(*values)
			*values = append(*values, sd)
			p.RTTStddev = &(*values)[sdIdx]
		}
		if overlayOnly {
			return p, a.sent, a.recv
		}
		avg := a.wAvgSumUS / float64(a.recv) / 1000
		avgIdx := len(*values)
		*values = append(*values, avg)
		p.RTTAvg = &(*values)[avgIdx]
		if a.hasMin {
			minMs := a.minUS / 1000
			minIdx := len(*values)
			*values = append(*values, minMs)
			p.RTTMin = &(*values)[minIdx]
		}
		if a.hasMax {
			maxMs := a.maxUS / 1000
			maxIdx := len(*values)
			*values = append(*values, maxMs)
			p.RTTMax = &(*values)[maxIdx]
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
	rows, err := s.queries.addressChanges.QueryContext(ctx, seriesID, last)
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
