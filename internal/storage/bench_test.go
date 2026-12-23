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
