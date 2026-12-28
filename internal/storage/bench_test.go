package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func benchmarkStore(b *testing.B, series int) (*Store, []model.Assignment, time.Time) {
	b.Helper()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, err := Open(b.TempDir()+"/bench.db", Retention{
		Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	s.SetClock(func() time.Time { return base })
	assignments := make([]model.Assignment, 0, series)
	for i := 0; i < series; i++ {
		assignments = append(assignments, testAssignment(fmt.Sprintf("target-%05d", i), "https", "192.0.2.1"))
	}
	ctx := context.Background()
	if err := s.RegisterAssignments(ctx, assignments); err != nil {
		b.Fatal(err)
	}
	return s, assignments, base
}

// BenchmarkIngest1000Series measures one scheduler interval worth of rounds
// (1000 series x 1 round) through validation, insert, and rollup refresh.
func BenchmarkIngest1000Series(b *testing.B) {
	s, assignments, base := benchmarkStore(b, 1000)
	ctx := context.Background()
	rounds := make([]model.Round, len(assignments))
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		at := base.Add(time.Duration(n) * time.Minute)
		s.SetClock(func() time.Time { return at.Add(10 * time.Second) })
		for i, a := range assignments {
			rounds[i] = roundAt(a, at, 3, 3, 12000, 13000, 14000, 18000, 2000)
		}
		res, err := s.IngestRounds(ctx, rounds)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Inserted) != len(rounds) {
			b.Fatalf("inserted %d of %d", len(res.Inserted), len(rounds))
		}
	}
}

// BenchmarkIngest1000SeriesSmoke measures the same scheduler interval with
// per-sample ping data, so the rollup path also encodes and merges rank
// vectors instead of only scalar aggregates.
func BenchmarkIngest1000SeriesSmoke(b *testing.B) {
	s, assignments, base := benchmarkStore(b, 1000)
	ctx := context.Background()
	rounds := make([]model.Round, len(assignments))
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		at := base.Add(time.Duration(n) * time.Minute)
		s.SetClock(func() time.Time { return at.Add(10 * time.Second) })
		for i, a := range assignments {
			r := roundAt(a, at, 5, 5, 11000, 13000, 13500, 18000, 2000)
			r.PingsUS = []uint32{11000, 12000, 13000, 14000, 16000}
			rounds[i] = r
		}
		res, err := s.IngestRounds(ctx, rounds)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Inserted) != len(rounds) {
			b.Fatalf("inserted %d of %d", len(res.Inserted), len(rounds))
		}
	}
}

// BenchmarkQuery24Hours measures a 24h query at one-minute output resolution
// over raw rounds for one series.
func BenchmarkQuery24Hours(b *testing.B) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, err := Open(b.TempDir()+"/bench-query.db", Retention{
		Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	s.SetClock(func() time.Time { return base.Add(25 * time.Hour) })
	a := testAssignment("target", "https", "192.0.2.1")
	ctx := context.Background()
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		b.Fatal(err)
	}
	rounds := make([]model.Round, 1440)
	for i := range rounds {
		rounds[i] = roundAt(a, base.Add(time.Duration(i)*time.Minute), 3, 3, 12000, 13000, 14000, 18000, 2000)
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(24*time.Hour), time.Minute)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Points) != 1440 {
			b.Fatalf("points = %d", len(res.Points))
		}
	}
}

// BenchmarkQuery24HoursLean measures the same raw query with smoke ranks and
// uptime lookup omitted, as overview and compare charts request it.
func BenchmarkQuery24HoursLean(b *testing.B) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, err := Open(b.TempDir()+"/bench-query-lean.db", Retention{
		Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	s.SetClock(func() time.Time { return base.Add(25 * time.Hour) })
	a := testAssignment("target", "https", "192.0.2.1")
	ctx := context.Background()
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		b.Fatal(err)
	}
	rounds := make([]model.Round, 1440)
	for i := range rounds {
		rounds[i] = roundAt(a, base.Add(time.Duration(i)*time.Minute), 5, 5, 12000, 13000, 14000, 18000, 2000)
		rounds[i].PingsUS = []uint32{11000, 12000, 13000, 14000, 16000}
		rounds[i].Resolved = "192.0.2.1"
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		b.Fatal(err)
	}
	meta, err := s.LookupSeries(ctx, a.SeriesKey)
	if err != nil {
		b.Fatal(err)
	}
	opts := PointQueryOptions{OmitSmoke: true, OmitUptime: true}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		res, err := s.QueryPointsForSeries(ctx, meta, base, base.Add(24*time.Hour), time.Minute, opts)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Points) != 1440 {
			b.Fatalf("points = %d", len(res.Points))
		}
	}
}

// benchmarkRollupQuery builds the 30 day fixture shared by the hourly rollup
// query benchmarks.
func benchmarkRollupQuery(b *testing.B) (*Store, model.SeriesMeta, time.Time) {
	b.Helper()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s, err := Open(b.TempDir()+"/bench-query-30d.db", Retention{
		Raw: 31 * 24 * time.Hour, Rollup5m: 35 * 24 * time.Hour, Rollup1h: 400 * 24 * time.Hour,
	})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	now := base.Add(30*24*time.Hour + time.Hour)
	s.SetClock(func() time.Time { return now })
	a := testAssignment("target", "https", "192.0.2.1")
	ctx := context.Background()
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		b.Fatal(err)
	}
	const count = 30 * 24 * 12
	rounds := make([]model.Round, count)
	for i := range rounds {
		rounds[i] = roundAt(a, base.Add(time.Duration(i)*5*time.Minute), 3, 3, 12000, 13000, 14000, 18000, 2000)
		rounds[i].PingsUS = []uint32{12000, 13000, 14000}
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		b.Fatal(err)
	}
	// Keep ingestion validation permissive while building the fixture, then
	// use the normal 48 hour raw window so the 30 day query reads rollups.
	s.retention.Raw = 48 * time.Hour
	meta, err := s.LookupSeries(ctx, a.SeriesKey)
	if err != nil {
		b.Fatal(err)
	}
	return s, meta, base
}

// BenchmarkQuery30Days measures a 30 day full query at one hour resolution:
// scalar aggregates come from the hourly rollups and the fine rank rows come
// from the 5 minute rollups.
func BenchmarkQuery30Days(b *testing.B) {
	s, meta, base := benchmarkRollupQuery(b)
	ctx := context.Background()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		res, err := s.QueryPointsForSeries(ctx, meta, base, base.Add(30*24*time.Hour), time.Hour, PointQueryOptions{})
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Points) != 30*24 {
			b.Fatalf("points = %d", len(res.Points))
		}
	}
}

// BenchmarkQuery30DaysOverlay measures the long-range overview/compare shape:
// the same 30 day query with smoke and uptime omitted, which reads only the
// hourly rollups.
func BenchmarkQuery30DaysOverlay(b *testing.B) {
	s, meta, base := benchmarkRollupQuery(b)
	ctx := context.Background()
	opts := PointQueryOptions{OmitSmoke: true, OmitUptime: true, OverlayOnly: true}
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		res, err := s.QueryPointsForSeries(ctx, meta, base, base.Add(30*24*time.Hour), time.Hour, opts)
		if err != nil {
			b.Fatal(err)
		}
		if len(res.Points) != 30*24 {
			b.Fatalf("points = %d", len(res.Points))
		}
	}
}

// benchmarkStatusStore builds series with perSeries one-minute rounds each and
// the clock at the newest round, so status reads have to find the newest round
// of every series.
func benchmarkStatusStore(b *testing.B, series, perSeries int) (*Store, []model.Assignment) {
	b.Helper()
	s, assignments, base := benchmarkStore(b, series)
	ctx := context.Background()
	rounds := make([]model.Round, 0, len(assignments)*perSeries)
	for _, a := range assignments {
		for i := 0; i < perSeries; i++ {
			rounds = append(rounds, roundAt(a,
				base.Add(time.Duration(i-perSeries+1)*time.Minute),
				3, 3, 12000, 13000, 14000, 18000, 2000))
		}
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		b.Fatal(err)
	}
	return s, assignments
}

// BenchmarkListSeriesStatuses1000Series measures the overview/compare status
// read for 1000 series that each have twelve rounds of history.
func BenchmarkListSeriesStatuses1000Series(b *testing.B) {
	s, assignments := benchmarkStatusStore(b, 1000, 12)
	ctx := context.Background()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		statuses, err := s.ListSeriesStatuses(ctx, false)
		if err != nil {
			b.Fatal(err)
		}
		if len(statuses) != len(assignments) {
			b.Fatalf("statuses = %d", len(statuses))
		}
	}
}

// BenchmarkListAlertStatesForSeries1000Series measures the target detail alert
// read against 1000 series x 3 rules of persisted alert state.
func BenchmarkListAlertStatesForSeries1000Series(b *testing.B) {
	s, assignments := benchmarkStatusStore(b, 1000, 1)
	ctx := context.Background()
	insert := `INSERT INTO alert_state(rule_name,series_key,state,fail_count,ok_count,
		since,last_notified,updated_at,value_json) VALUES(?,?,'ok',0,0,1,0,1,'{}')`
	for _, a := range assignments {
		for rule := 0; rule < 3; rule++ {
			if _, err := s.db.ExecContext(ctx, insert, fmt.Sprintf("rule-%d", rule), a.SeriesKey); err != nil {
				b.Fatal(err)
			}
		}
	}
	keys := make([]string, 0, 4)
	for i := 0; i < 4; i++ {
		keys = append(keys, assignments[i].SeriesKey)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		states, err := s.ListAlertStatesForSeries(ctx, keys)
		if err != nil {
			b.Fatal(err)
		}
		if len(states) != 12 {
			b.Fatalf("alert states = %d", len(states))
		}
	}
}
