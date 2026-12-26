package graph

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func TestAutoStepAlignsWithStorageSourceAndStepRules(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	configs := []settings.StorageConfig{
		{Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour},
		{Raw: 7 * 24 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour},
		{Raw: 48 * time.Hour, Rollup5m: 72 * time.Hour, Rollup1h: 365 * 24 * time.Hour},
	}
	offsets := []time.Duration{
		-time.Hour, -10 * time.Minute, -5 * time.Minute, -time.Second,
		0, time.Second, 5 * time.Minute, 10 * time.Minute, time.Hour,
	}
	for _, st := range configs {
		for _, boundary := range []time.Time{now.Add(-st.Raw), now.Add(-st.Rollup5m)} {
			for _, off := range offsets {
				from := boundary.Add(off)
				if !from.Before(now) {
					continue
				}
				step := AutoStep(st, from, now, now)
				stepSec := int64(step / time.Second)
				if step < time.Second || stepSec*int64(time.Second) != int64(step) {
					t.Fatalf("invalid step %v for from=%v", step, from)
				}
				var minStep time.Duration
				switch {
				case !from.Before(now.Add(-st.Raw)):
					minStep = time.Second
				case !from.Before(now.Add(-st.Rollup5m)):
					minStep = 5 * time.Minute
				default:
					minStep = time.Hour
				}
				minSec := int64(minStep / time.Second)
				if stepSec < minSec || stepSec%minSec != 0 {
					t.Fatalf("step %v violates storage source min %v (raw=%v r5=%v from=%v)",
						step, minStep, st.Raw, st.Rollup5m, from)
				}
				outStart := floorUnixSec(from.Unix(), stepSec)
				toEnd := now.Unix()
				outEnd := ((toEnd + stepSec - 1) / stepSec) * stepSec
				n := (outEnd - outStart) / stepSec
				if n <= 0 || n > storage.MaxQueryPoints {
					t.Fatalf("point count %d out of bounds for step=%v from=%v", n, step, from)
				}
			}
		}
	}
}

func TestAutoStepAlignsToProbeCadence(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	st := settings.StorageConfig{
		Raw:      48 * time.Hour,
		Rollup5m: 30 * 24 * time.Hour,
		Rollup1h: 365 * 24 * time.Hour,
	}
	cases := []struct {
		from     time.Time
		cadence  time.Duration
		wantStep time.Duration
	}{
		{from: now.Add(-3 * time.Hour), cadence: 20 * time.Second, wantStep: 20 * time.Second},
		{from: now.Add(-6 * time.Hour), cadence: 20 * time.Second, wantStep: 40 * time.Second},
		{from: now.Add(-24 * time.Hour), cadence: 20 * time.Second, wantStep: 160 * time.Second},
		{from: now.Add(-30 * 24 * time.Hour), cadence: 20 * time.Second, wantStep: 2 * time.Hour},
		{from: now.Add(-365 * 24 * time.Hour), cadence: 20 * time.Second, wantStep: 54000 * time.Second},
		{from: now.Add(-3 * time.Hour), cadence: time.Minute, wantStep: time.Minute},
	}
	for _, tc := range cases {
		got := AutoStepWithCadence(st, tc.from, now, now, tc.cadence)
		if got != tc.wantStep {
			t.Fatalf("step for from=%v cadence=%v = %v, want %v", now.Sub(tc.from), tc.cadence, got, tc.wantStep)
		}
	}

	assignments := []model.Assignment{
		{SeriesKey: "a", Probe: model.ProbeSpec{Interval: 20 * time.Second}},
		{SeriesKey: "b", Probe: model.ProbeSpec{Interval: 60 * time.Second}},
		{SeriesKey: "c", Probe: model.ProbeSpec{Interval: 20 * time.Second}},
	}
	if got := ProbeCadence(assignments, []string{"a", "b", "c"}); got != time.Minute {
		t.Fatalf("mixed probe cadence = %v, want %v", got, time.Minute)
	}
	if got := ProbeCadence(assignments, []string{"a", "c"}); got != 20*time.Second {
		t.Fatalf("same probe cadence = %v, want 20s", got)
	}
	if got := ProbeCadence(assignments, []string{"missing"}); got != 0 {
		t.Fatalf("unknown series cadence = %v, want 0", got)
	}
}

func TestProbeCadenceEdges(t *testing.T) {
	if got := ProbeCadence(nil, []string{"a"}); got != 0 {
		t.Fatalf("nil assignments cadence = %v, want 0", got)
	}
	if got := ProbeCadence([]model.Assignment{{SeriesKey: "a", Probe: model.ProbeSpec{Interval: 20 * time.Second}}}, nil); got != 0 {
		t.Fatalf("empty keys cadence = %v, want 0", got)
	}
	// Intervals below one second, sub-second, and unaligned to whole seconds
	// are ignored; duplicate second values only count once.
	assignments := []model.Assignment{
		{SeriesKey: "sub", Probe: model.ProbeSpec{Interval: 500 * time.Millisecond}},
		{SeriesKey: "half", Probe: model.ProbeSpec{Interval: 2500 * time.Millisecond}},
		{SeriesKey: "zero"},
		{SeriesKey: "a", Probe: model.ProbeSpec{Interval: 10 * time.Second}},
		{SeriesKey: "a2", Probe: model.ProbeSpec{Interval: 10 * time.Second}},
		{SeriesKey: "b", Probe: model.ProbeSpec{Interval: 15 * time.Second}},
	}
	if got := ProbeCadence(assignments, []string{"sub", "half", "zero", "a", "a2", "b"}); got != 30*time.Second {
		t.Fatalf("filtered cadence = %v, want 30s", got)
	}
	if got := ProbeCadence(assignments, []string{"sub", "half", "zero"}); got != 0 {
		t.Fatalf("all-invalid cadence = %v, want 0", got)
	}
	// Overflowing least common multiple falls back to "no cadence".
	overflow := []model.Assignment{
		{SeriesKey: "a", Probe: model.ProbeSpec{Interval: 3_000_000_000 * time.Second}},
		{SeriesKey: "b", Probe: model.ProbeSpec{Interval: 2_100_000_000 * time.Second}},
	}
	if got := ProbeCadence(overflow, []string{"a", "b"}); got != 0 {
		t.Fatalf("overflowing cadence = %v, want 0", got)
	}
	productOverflow := []model.Assignment{
		{SeriesKey: "a", Probe: model.ProbeSpec{Interval: 4_000_000_001 * time.Second}},
		{SeriesKey: "b", Probe: model.ProbeSpec{Interval: 4_000_000_003 * time.Second}},
	}
	if got := ProbeCadence(productOverflow, []string{"a", "b"}); got != 0 {
		t.Fatalf("product-overflow cadence = %v, want 0", got)
	}
}

func TestAutoStepEdges(t *testing.T) {
	st := settings.StorageConfig{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	// A range shorter than one second is treated as one second.
	if got := AutoStepWithCadence(st, now, now, now, 0); got != time.Second {
		t.Fatalf("zero range step = %v, want 1s", got)
	}
	// Negative and sub-second cadences are ignored.
	from := now.Add(-3 * time.Hour)
	wantNoCadence := AutoStepWithCadence(st, from, now, now, 0)
	for _, cadence := range []time.Duration{-time.Minute, 1500 * time.Millisecond} {
		got := AutoStepWithCadence(st, from, now, now, cadence)
		if got != wantNoCadence {
			t.Fatalf("cadence %v step = %v, want %v", cadence, got, wantNoCadence)
		}
	}
	// A non-UTC from/now pair is normalized to UTC before choosing a step.
	loc := time.FixedZone("UTC+8", 8*3600)
	fromLocal := from.In(loc)
	nowLocal := now.In(loc)
	if a, b := AutoStep(st, fromLocal, nowLocal, nowLocal), AutoStep(st, from, now, now); a != b {
		t.Fatalf("local step = %v, want %v", a, b)
	}
}

func TestFloorUnixSecAndGCD(t *testing.T) {
	floors := []struct {
		v, width, want int64
	}{
		{0, 1, 0},
		{59, 60, 0},
		{60, 60, 60},
		{61, 60, 60},
		{-1, 60, -60},
		{-60, 60, -60},
		{-61, 60, -120},
		{5, 0, 5},
		{-5, -3, -5},
	}
	for _, tc := range floors {
		if got := floorUnixSec(tc.v, tc.width); got != tc.want {
			t.Fatalf("floorUnixSec(%d, %d) = %d, want %d", tc.v, tc.width, got, tc.want)
		}
	}
	gcds := []struct {
		a, b, want int64
	}{
		{12, 18, 6},
		{18, 12, 6},
		{7, 13, 1},
		{0, 5, 5},
		{5, 0, 5},
		{-12, 18, 6},
		{12, -18, 6},
		{0, 0, 0},
	}
	for _, tc := range gcds {
		if got := gcdInt64(tc.a, tc.b); got != tc.want {
			t.Fatalf("gcdInt64(%d, %d) = %d, want %d", tc.a, tc.b, got, tc.want)
		}
	}
}

func TestParseRange(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 500_000_000, time.UTC)
	truncNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	// Default and named ranges end at now truncated to seconds.
	for _, tc := range []struct {
		name string
		dur  time.Duration
	}{
		{"", 24 * time.Hour},
		{"1h", time.Hour},
		{"3h", 3 * time.Hour},
		{"6h", 6 * time.Hour},
		{"24h", 24 * time.Hour},
		{"7d", 7 * 24 * time.Hour},
		{"1w", 7 * 24 * time.Hour},
		{"30d", 30 * 24 * time.Hour},
		{"1y", 365 * 24 * time.Hour},
	} {
		from, to, err := ParseRange("", "", tc.name, now)
		if err != nil {
			t.Fatalf("range %q: %v", tc.name, err)
		}
		if !to.Equal(truncNow) || !from.Equal(truncNow.Add(-tc.dur)) {
			t.Fatalf("range %q = %v..%v, want %v..%v", tc.name, from, to, truncNow.Add(-tc.dur), truncNow)
		}
	}

	// Explicit from/to are converted to UTC and clamped to now.
	fromStr := "2026-06-01T10:00:00+08:00"
	toStr := "2026-06-01T23:00:00+08:00"
	from, to, err := ParseRange(fromStr, toStr, "1h", now)
	if err != nil {
		t.Fatal(err)
	}
	if !from.Equal(time.Date(2026, 6, 1, 2, 0, 0, 0, time.UTC)) {
		t.Fatalf("from = %v", from)
	}
	if !to.Equal(now) {
		t.Fatalf("to = %v, want clamped %v", to, now)
	}
	from, to, err = ParseRange("2026-06-01T10:00:00Z", "2026-06-01T11:00:00Z", "", now)
	if err != nil {
		t.Fatal(err)
	}
	if from.Location() != time.UTC || to.Location() != time.UTC {
		t.Fatalf("locations = %v, %v, want UTC", from.Location(), to.Location())
	}

	errCases := []struct {
		from, to, rangeName, wantErr string
	}{
		{"2026-06-01T10:00:00Z", "", "", "from and to are required together"},
		{"", "2026-06-01T10:00:00Z", "", "from and to are required together"},
		{"bad", "2026-06-01T10:00:00Z", "", "invalid from timestamp"},
		{"2026-06-01T10:00:00Z", "bad", "", "invalid to timestamp"},
		{"2026-06-01T11:00:00Z", "2026-06-01T10:00:00Z", "", "from must be before to"},
		{"2026-06-01T10:00:00Z", "2026-06-01T10:00:00Z", "", "from must be before to"},
		{"", "", "bogus", "range must be one of 1h, 3h, 6h, 24h, 7d, 1w, 30d, 1y"},
	}
	for _, tc := range errCases {
		_, _, err := ParseRange(tc.from, tc.to, tc.rangeName, now)
		if err == nil || err.Error() != tc.wantErr {
			t.Fatalf("ParseRange(%q, %q, %q) err = %v, want %q", tc.from, tc.to, tc.rangeName, err, tc.wantErr)
		}
	}
}

func f64(v float64) *float64 { return &v }

func TestComputeStats(t *testing.T) {
	// Empty and dataless windows produce no averages.
	for name, points := range map[string][]model.Point{
		"nil":   nil,
		"empty": {},
		"no-data": {
			{HasData: false, RTTMedian: f64(5), LossPct: f64(50), RTTStddev: f64(2)},
		},
	} {
		st := ComputeStats(points)
		if st.Samples != 0 || st.AvMdMS != nil || st.AvLsPct != nil || st.AvSdMS != nil ||
			st.MedianSdMS != nil || st.AmAs != nil {
			t.Fatalf("%s stats = %+v, want all empty", name, st)
		}
	}

	// A single point has zero stddev, so am/as is undefined.
	st := ComputeStats([]model.Point{{HasData: true, RTTMedian: f64(10), LossPct: f64(0), RTTStddev: f64(0)}})
	if st.Samples != 1 || st.AvMdMS == nil || *st.AvMdMS != 10 ||
		st.MedianSdMS == nil || *st.MedianSdMS != 0 ||
		st.AvLsPct == nil || *st.AvLsPct != 0 ||
		st.AvSdMS == nil || *st.AvSdMS != 0 || st.AmAs != nil {
		t.Fatalf("single point stats = %+v", st)
	}

	// Missing fields only drop out of their own average.
	st = ComputeStats([]model.Point{
		{HasData: true, RTTMedian: f64(10), LossPct: f64(0), RTTStddev: f64(2)},
		{HasData: true, RTTMedian: f64(20), LossPct: f64(100)},
		{HasData: false, RTTMedian: f64(99), LossPct: f64(99), RTTStddev: f64(99)},
		{HasData: true},
	})
	if st.Samples != 3 ||
		st.AvMdMS == nil || *st.AvMdMS != 15 ||
		st.MedianSdMS == nil || *st.MedianSdMS != 5 ||
		st.AvLsPct == nil || *st.AvLsPct != 50 ||
		st.AvSdMS == nil || *st.AvSdMS != 2 ||
		st.AmAs == nil || *st.AmAs != 7.5 {
		t.Fatalf("mixed stats = %+v", st)
	}

	// All points lost: loss is 100 and no RTT-derived value exists.
	st = ComputeStats([]model.Point{
		{HasData: true, LossPct: f64(100)},
		{HasData: true, LossPct: f64(100)},
	})
	if st.Samples != 2 || st.AvMdMS != nil || st.MedianSdMS != nil || st.AvSdMS != nil ||
		st.AmAs != nil || st.AvLsPct == nil || *st.AvLsPct != 100 {
		t.Fatalf("all-lost stats = %+v", st)
	}

	// RTT present but every stddev zero keeps am/as undefined.
	st = ComputeStats([]model.Point{
		{HasData: true, RTTMedian: f64(10), RTTStddev: f64(0)},
		{HasData: true, RTTMedian: f64(20), RTTStddev: f64(0)},
	})
	if st.AvMdMS == nil || *st.AvMdMS != 15 || st.MedianSdMS == nil || *st.MedianSdMS != 5 ||
		st.AvSdMS == nil || *st.AvSdMS != 0 || st.AmAs != nil {
		t.Fatalf("zero-sd stats = %+v", st)
	}
}

func TestWindowLossPct(t *testing.T) {
	if got := WindowLossPct(0, 0); got != nil {
		t.Fatalf("zero sent = %v, want nil", *got)
	}
	if got := WindowLossPct(-5, 3); got != nil {
		t.Fatalf("negative sent = %v, want nil", *got)
	}
	cases := []struct {
		sent, received int64
		want           float64
	}{
		{100, 100, 0},
		{100, 50, 50},
		{100, 0, 100},
		{100, 150, 0},
		{1, 0, 100},
		{3, 1, 200.0 / 3.0},
	}
	for _, tc := range cases {
		got := WindowLossPct(tc.sent, tc.received)
		if got == nil || math.Abs(*got-tc.want) > 1e-12 {
			t.Fatalf("WindowLossPct(%d, %d) = %v, want %v", tc.sent, tc.received, got, tc.want)
		}
	}
}

func TestStatsJSONFieldNames(t *testing.T) {
	data, err := json.Marshal(Stats{
		AvMdMS:        f64(1),
		AvLsPct:       f64(2),
		AvSdMS:        f64(3),
		TotalSent:     4,
		TotalReceived: 5,
		TotalLossPct:  f64(6),
		MedianSdMS:    f64(7),
		AmAs:          f64(8),
		Samples:       9,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"av_md_ms":1,"av_ls_pct":2,"av_sd_ms":3,"total_sent":4,"total_received":5,` +
		`"total_loss_pct":6,"median_sd_ms":7,"am_as":8,"samples":9}`
	if string(data) != want {
		t.Fatalf("stats JSON = %s, want %s", data, want)
	}
}
