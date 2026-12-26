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
	SeriesKey string
	From      time.Time
	To        time.Time
	Step      time.Duration
	Points    []model.Point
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
	res := PointResult{SeriesKey: seriesKey, From: from.UTC(), To: to.UTC(), Step: step}
	from = from.UTC()
	to = to.UTC()
	if !from.Before(to) {
		return res, ErrBadRange
	}
	if step < time.Second {
		return res, ErrStepTooSmall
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
		return res, ErrBadRange
	}
	if n > MaxQueryPoints {
		return res, ErrTooManyPoints
	}

	now := s.now().UTC()
	cutRaw := now.Add(-s.retention.Raw)
	cut5 := now.Add(-s.retention.Rollup5m).Add(-5 * time.Minute)
	cut1 := now.Add(-s.retention.Rollup1h).Add(-time.Hour)
	if from.Before(cut1) {
		return res, ErrOutsideRetention
	}

	type source struct {
		table  string
		width  int64
		rollup bool
	}
	var src source
	switch {
	case !from.Before(cutRaw):
		src = source{table: "rounds", width: 1, rollup: false}
	case !from.Before(cut5):
		src = source{table: "rollup_5m", width: 300, rollup: true}
	default:
		src = source{table: "rollup_1h", width: 3600, rollup: true}
	}
	if src.rollup {
		if stepSec < src.width {
			return res, ErrStepTooSmall
		}
		if stepSec%src.width != 0 {
			return res, ErrStepUnaligned
		}
	}

	meta, err := s.LookupSeries(ctx, seriesKey)
	if err != nil {
		return res, err
	}
	fromBound := from.Unix()
	if from.Nanosecond() > 0 {
		fromBound++
	}
	var rows *sql.Rows
	if src.rollup {
		// Only whole rollup buckets inside [from, to) can be used without
		// including samples before from or after to.
		lower := ceilUnixStep(fromBound, src.width)
		lastBucket := floorDiv(to.Unix()-src.width, src.width) * src.width
		rows, err = s.db.QueryContext(ctx, `
			SELECT bucket, sent_sum, recv_sum, min_us, max_us,
				weighted_avg_sum_us, median_sum_us, stddev_sum_us, valid_rounds, stddev_known
			FROM `+src.table+`
			WHERE series_id=? AND bucket>=? AND bucket<=?
			ORDER BY bucket`, meta.ID, lower, lastBucket)
	} else {
		toBound := to.Unix()
		if to.Nanosecond() != 0 {
			toBound++
		}
		rows, err = s.db.QueryContext(ctx, `
			SELECT scheduled_at, sent, recv,
				CASE WHEN recv>0 THEN rtt_min_us END,
				CASE WHEN recv>0 THEN rtt_max_us END,
				CASE WHEN recv>0 THEN rtt_avg_us*recv ELSE 0 END,
				CASE WHEN recv>0 THEN rtt_median_us ELSE 0 END,
				CASE WHEN recv>0 THEN rtt_stddev_us ELSE 0 END,
				CASE WHEN recv>0 THEN 1 ELSE 0 END,
				1
			FROM rounds
			WHERE series_id=? AND scheduled_at>=? AND scheduled_at<?
			ORDER BY scheduled_at`, meta.ID, fromBound, toBound)
	}
	if err != nil {
		return res, fmt.Errorf("storage: query points: %w", err)
	}
	defer rows.Close()
	aggs := make(map[int64]*bucketAgg)
	for rows.Next() {
		var t, sent, recv, valid, stddevKnown int64
		var minUS, maxUS sql.NullFloat64
		var wAvg, med, stddev float64
		if err := rows.Scan(&t, &sent, &recv, &minUS, &maxUS, &wAvg, &med, &stddev, &valid, &stddevKnown); err != nil {
			return res, fmt.Errorf("storage: scan point: %w", err)
		}
		bucket := floorDiv(t, stepSec) * stepSec
		a := aggs[bucket]
		if a == nil {
			a = &bucketAgg{}
			aggs[bucket] = a
		}
		a.sent += sent
		a.recv += recv
		if minUS.Valid {
			v := minUS.Float64
			a.mergeMin(&v)
		}
		if maxUS.Valid {
			v := maxUS.Float64
			a.mergeMax(&v)
		}
		a.wAvgSumUS += wAvg
		a.medSumUS += med
		a.stddevSumUS += stddev
		a.valid += valid
		if stddevKnown == 0 {
			a.stddevUnknown = true
		}
	}
	if err := rows.Err(); err != nil {
		return res, fmt.Errorf("storage: query points: %w", err)
	}

	points := make([]model.Point, 0, n)
	for b := outStart; b < outEnd; b += stepSec {
		p := model.Point{Time: b}
		if a := aggs[b]; a != nil && a.sent > 0 {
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
		}
		points = append(points, p)
	}
	res.Points = points
	return res, nil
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
