// Package graph holds the pure calculations behind the graph APIs: step and
// range selection, window statistics and loss percentages. It depends only on
// configuration and model types, never on HTTP, storage or the web server.
package graph

import (
	"errors"
	"math"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

// Ranges maps the UI range names to durations for the multi-series graph API.
var Ranges = map[string]time.Duration{
	"1h":  time.Hour,
	"3h":  3 * time.Hour,
	"6h":  6 * time.Hour,
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"1w":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
	"1y":  365 * 24 * time.Hour,
}

// Stats mirrors the legends printed by the original SmokePing graphs:
// av md (average median RTT), av ls (average loss), av sd (average stddev)
// and am/as (average median divided by average stddev).
type Stats struct {
	AvMdMS  *float64 `json:"av_md_ms"`
	AvLsPct *float64 `json:"av_ls_pct"`
	AvSdMS  *float64 `json:"av_sd_ms"`
	// TotalSent/TotalReceived are summed over the same window as the points.
	// TotalLossPct is the sent-weighted loss of that whole window rather than
	// the average of the per-point percentages in AvLsPct.
	TotalSent     int64    `json:"total_sent"`
	TotalReceived int64    `json:"total_received"`
	TotalLossPct  *float64 `json:"total_loss_pct"`
	// MedianSdMS is the population standard deviation of the median series,
	// which is what the original graph legend prints as "sd".
	MedianSdMS *float64 `json:"median_sd_ms"`
	AmAs       *float64 `json:"am_as"`
	Samples    int      `json:"samples"`
}

// AutoStep picks a graph step from the storage configuration alone.
func AutoStep(storageCfg settings.StorageConfig, from, to, now time.Time) time.Duration {
	return AutoStepWithCadence(storageCfg, from, to, now, 0)
}

// ProbeCadence returns the least common multiple of the probe intervals of the
// requested series. Auto-step buckets are aligned to this cadence so a bucket
// always holds the same integer number of probe rounds even when the range
// would otherwise pick a step smaller than (or not divisible by) the probe
// interval.
func ProbeCadence(assignments []model.Assignment, keys []string) time.Duration {
	if len(keys) == 0 {
		return 0
	}
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[key] = struct{}{}
	}
	seen := make(map[int64]struct{})
	var cadence int64
	for i := range assignments {
		a := &assignments[i]
		if _, ok := wanted[a.SeriesKey]; !ok {
			continue
		}
		interval := a.Probe.Interval
		if interval < time.Second || interval%time.Second != 0 {
			continue
		}
		sec := int64(interval / time.Second)
		if _, ok := seen[sec]; ok {
			continue
		}
		seen[sec] = struct{}{}
		if cadence == 0 {
			cadence = sec
			continue
		}
		g := gcdInt64(cadence, sec)
		if cadence/g > math.MaxInt64/sec {
			return 0
		}
		cadence = (cadence / g) * sec
		if cadence > int64(math.MaxInt64/time.Second) {
			return 0
		}
	}
	return time.Duration(cadence) * time.Second
}

func gcdInt64(a, b int64) int64 {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

// AutoStepWithCadence picks a graph step that respects the storage source
// boundaries and, when cadence is non-zero, is a common multiple of it.
func AutoStepWithCadence(storageCfg settings.StorageConfig, from, to, now time.Time, cadence time.Duration) time.Duration {
	from = from.UTC()
	now = now.UTC()
	raw, r5 := storageCfg.Raw, storageCfg.Rollup5m
	// Match the storage source boundaries with the same safety margin the
	// resolver historically used, but evaluate the aligned bucket start
	// (floor(from, step)) because storage chooses its source from that.
	rawCut := now.Add(-raw).Add(5 * time.Minute).Unix()
	r5Cut := now.Add(-r5).Add(5 * time.Minute).Unix()
	rangeSec := int64(to.Sub(from) / time.Second)
	if rangeSec < 1 {
		rangeSec = 1
	}
	const targetPoints = int64(600)
	cadenceSec := int64(cadence / time.Second)
	if cadence < 0 || cadence%time.Second != 0 {
		cadenceSec = 0
	}
	stepSec := int64(1)
	minSec := int64(1)
	for i := 0; i < 5; i++ {
		aligned := floorUnixSec(from.Unix(), stepSec)
		want := int64(1)
		if aligned < r5Cut {
			want = int64(time.Hour / time.Second)
		} else if aligned < rawCut {
			want = int64(5 * time.Minute / time.Second)
		}
		base := (rangeSec + targetPoints - 1) / targetPoints
		if base < 1 {
			base = 1
		}
		gran := want
		if cadenceSec > 0 {
			g := gcdInt64(want, cadenceSec)
			if want/g <= math.MaxInt64/cadenceSec {
				if cand := (want / g) * cadenceSec; cand > 0 && cand <= int64(math.MaxInt64/time.Second) {
					gran = cand
				}
			}
		}
		next := base
		if rem := next % gran; rem != 0 {
			next += gran - rem
		}
		if next == stepSec && want == minSec {
			return time.Duration(next) * time.Second
		}
		stepSec, minSec = next, want
	}
	return time.Duration(stepSec) * time.Second
}

func floorUnixSec(v, width int64) int64 {
	if width <= 0 {
		width = 1
	}
	q := v / width
	if v < 0 && v%width != 0 {
		q--
	}
	return q * width
}

// ParseRange resolves the from/to or range query parameters of a graph
// request into a UTC window. Error messages are part of the API contract.
func ParseRange(fromRaw, toRaw, rangeName string, now time.Time) (time.Time, time.Time, error) {
	if fromRaw != "" || toRaw != "" {
		if fromRaw == "" || toRaw == "" {
			return time.Time{}, time.Time{}, errors.New("from and to are required together")
		}
		from, err := time.Parse(time.RFC3339, fromRaw)
		if err != nil {
			return time.Time{}, time.Time{}, errors.New("invalid from timestamp")
		}
		to, err := time.Parse(time.RFC3339, toRaw)
		if err != nil {
			return time.Time{}, time.Time{}, errors.New("invalid to timestamp")
		}
		from, to = from.UTC(), to.UTC()
		if to.After(now) {
			to = now
		}
		if !from.Before(to) {
			return time.Time{}, time.Time{}, errors.New("from must be before to")
		}
		return from, to, nil
	}
	name := rangeName
	if name == "" {
		name = "24h"
	}
	dur, ok := Ranges[name]
	if !ok {
		return time.Time{}, time.Time{}, errors.New("range must be one of 1h, 3h, 6h, 24h, 7d, 1w, 30d, 1y")
	}
	to := now.Truncate(time.Second)
	return to.Add(-dur), to, nil
}

// ComputeStats summarizes the points of one window. Points without data are
// ignored; a missing median, loss or stddev contributes to no average.
func ComputeStats(points []model.Point) Stats {
	var mdSum, lsSum, sdSum float64
	var mdN, lsN, sdN, samples int
	for _, p := range points {
		if !p.HasData {
			continue
		}
		samples++
		if p.RTTMedian != nil {
			mdSum += *p.RTTMedian
			mdN++
		}
		if p.LossPct != nil {
			lsSum += *p.LossPct
			lsN++
		}
		if p.RTTStddev != nil {
			sdSum += *p.RTTStddev
			sdN++
		}
	}
	var st Stats
	st.Samples = samples
	// The optional statistics all point into this one backing array so the
	// returned Stats needs a single allocation instead of one per value.
	var values [5]float64
	next := 0
	if mdN > 0 {
		v := mdSum / float64(mdN)
		values[next] = v
		st.AvMdMS = &values[next]
		next++
		// Re-walk the existing point slice for the second pass instead of
		// allocating a temporary []float64 of medians.
		var sq float64
		for i := range points {
			if points[i].HasData && points[i].RTTMedian != nil {
				d := *points[i].RTTMedian - v
				sq += d * d
			}
		}
		sd := math.Sqrt(sq / float64(mdN))
		values[next] = sd
		st.MedianSdMS = &values[next]
		next++
	}
	if lsN > 0 {
		v := lsSum / float64(lsN)
		values[next] = v
		st.AvLsPct = &values[next]
		next++
	}
	if sdN > 0 {
		v := sdSum / float64(sdN)
		values[next] = v
		st.AvSdMS = &values[next]
		next++
	}
	if st.AvMdMS != nil && st.AvSdMS != nil && *st.AvSdMS > 0 {
		v := *st.AvMdMS / *st.AvSdMS
		values[next] = v
		st.AmAs = &values[next]
	}
	return st
}

// WindowLossPct returns the loss percentage implied by all received/sent
// samples in the queried window. A window without sent samples has no loss
// value instead of reporting zero.
func WindowLossPct(sent, received int64) *float64 {
	if sent <= 0 {
		return nil
	}
	v := (1 - float64(received)/float64(sent)) * 100
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	return &v
}
