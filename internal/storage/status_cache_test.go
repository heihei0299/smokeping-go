package storage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// The latest-observation cache must match the database query: ingest advances
// it immediately, older rounds do not move it back, a reopened store restores
// the persisted newest round, and callers cannot mutate cached state.
func TestSeriesStatusCacheFollowsIngestAndReopen(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	path := t.TempDir() + "/status-cache.db"
	s, err := Open(path, testRetention())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s.SetClock(func() time.Time { return base })
	a := testAssignment("target", "https", "192.0.2.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	r1 := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	r2 := roundAt(a, base.Add(time.Minute), 2, 2, 2000, 2000, 2000, 2000, 0)
	r0 := roundAt(a, base.Add(-30*time.Second), 2, 2, 500, 500, 500, 500, 0)
	for _, step := range []struct {
		round model.Round
		want  time.Time
	}{
		{r1, base},
		{r2, base.Add(time.Minute)},
		{r0, base.Add(time.Minute)},
	} {
		if _, err := s.IngestRounds(ctx, []model.Round{step.round}); err != nil {
			t.Fatalf("ingest %v: %v", step.round.ScheduledAt, err)
		}
		statuses, err := s.ListSeriesStatuses(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(statuses) != 1 || statuses[0].Latest == nil || statuses[0].LatestAggregate {
			t.Fatalf("statuses after ingest %v: %+v", step.round.ScheduledAt, statuses)
		}
		if got := statuses[0].Latest.ScheduledAt; !got.Equal(step.want) {
			t.Fatalf("latest after ingest %v = %v, want %v", step.round.ScheduledAt, got, step.want)
		}
	}
	// Mutating a returned round must not affect later reads.
	statuses, err := s.ListSeriesStatuses(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	statuses[0].Latest.Sent = 999
	again, err := s.ListSeriesStatuses(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if again[0].Latest.Sent != 2 {
		t.Fatalf("cached latest was mutated through a returned pointer: %+v", again[0].Latest)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, testRetention())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	reopened.SetClock(func() time.Time { return base.Add(time.Minute) })
	got, err := reopened.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Latest == nil || got[0].LatestAggregate {
		t.Fatalf("reopened statuses: %+v", got)
	}
	if !got[0].Latest.ScheduledAt.Equal(base.Add(time.Minute)) || got[0].Latest.Sent != 2 {
		t.Fatalf("reopened latest = %+v", got[0].Latest)
	}
}

// When retention removes raw rounds the cached latest falls back to the newest
// rollup bucket, then to nothing once the rollups expire, and a new raw round
// replaces a cached aggregate again.
func TestSeriesStatusCacheRetentionFallbackAndRecovery(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "192.0.2.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(2 * time.Hour) })
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	statuses, err := s.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Latest == nil || !statuses[0].LatestAggregate {
		t.Fatalf("expected rollup aggregate after raw expiry: %+v", statuses)
	}
	if !statuses[0].Latest.ScheduledAt.Equal(base) {
		t.Fatalf("aggregate latest = %v, want %v", statuses[0].Latest.ScheduledAt, base)
	}

	// New raw data supersedes the cached aggregate. The ingest window allows
	// rounds up to five minutes after the clock, which is already at base+2h.
	later := base.Add(2 * time.Hour)
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, later, 3, 3, 1500, 1500, 1500, 1500, 0),
	}); err != nil {
		t.Fatal(err)
	}
	statuses, err = s.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if statuses[0].Latest == nil || statuses[0].LatestAggregate ||
		!statuses[0].Latest.ScheduledAt.Equal(later) {
		t.Fatalf("new raw round did not replace aggregate: %+v", statuses[0].Latest)
	}

	// Once every raw round and rollup bucket has expired there is no latest.
	s.SetClock(func() time.Time { return base.Add(48 * time.Hour) })
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	statuses, err = s.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Latest != nil {
		t.Fatalf("expected empty data after expiry: %+v", statuses)
	}
}

// Status reads run concurrently with ingestion and maintenance.
func TestSeriesStatusCacheConcurrentReads(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := testStore(t, testRetention(), base)
	assignments := make([]model.Assignment, 8)
	for i := range assignments {
		assignments[i] = testAssignment(fmt.Sprintf("target-%02d", i), "https", "192.0.2.1")
	}
	if err := s.RegisterAssignments(ctx, assignments); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(assignments[0], base, 2, 2, 1000, 1000, 1000, 1000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, err := s.ListSeriesStatuses(ctx, false); err != nil {
					errs <- err
					return
				}
				if _, err := s.ListSeriesStatusesForTarget(ctx, assignments[0].TargetID, false); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			at := base.Add(time.Duration(i+1) * time.Second)
			rounds := make([]model.Round, 0, len(assignments))
			for _, a := range assignments {
				rounds = append(rounds, roundAt(a, at, 2, 2, 1000, 1000, 1000, 1000, 0))
			}
			if _, err := s.IngestRounds(ctx, rounds); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			if _, err := s.Maintain(ctx); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	statuses, err := s.ListSeriesStatuses(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != len(assignments) {
		t.Fatalf("statuses = %d, want %d", len(statuses), len(assignments))
	}
	wantLatest := base.Add(20 * time.Second)
	for _, st := range statuses {
		if st.Latest == nil || !st.Latest.ScheduledAt.Equal(wantLatest) {
			t.Fatalf("latest = %+v, want %v", st.Latest, wantLatest)
		}
	}
}
