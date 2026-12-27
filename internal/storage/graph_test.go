package storage

import (
	"context"
	"math"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func roundWithPings(a model.Assignment, at time.Time, sent, recv int, pings []uint32) model.Round {
	r := roundAt(a, at, sent, recv, 0, 0, 0, 0, 0)
	r.PingsUS = pings
	return r
}

func smokeAt(t *testing.T, p model.Point, want ...float64) {
	t.Helper()
	if len(want) == 0 {
		if p.SmokeUS != nil {
			t.Fatalf("smoke = %v, want unknown", p.SmokeUS)
		}
		return
	}
	if len(p.SmokeUS) != len(want) {
		t.Fatalf("smoke = %v, want length %d", p.SmokeUS, len(want))
	}
	for i := range want {
		if p.SmokeUS[i] == nil || math.Abs(*p.SmokeUS[i]-want[i]) > 1e-9 {
			t.Fatalf("smoke[%d] = %v, want %v (all %v)", i, p.SmokeUS[i], want[i], p.SmokeUS)
		}
	}
}

func TestRawRoundsExposePerRankSmoke(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base, 3, 2, []uint32{1000, 3000}),
		roundWithPings(a, base.Add(time.Minute), 3, 3, []uint32{2000, 4000, 6000}),
		roundWithPings(a, base.Add(2*time.Minute), 3, 0, nil),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(3*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 3 {
		t.Fatalf("got %d points, want 3", len(res.Points))
	}
	// The unknown trailing rank (only two successful samples) stays null after
	// the web layer pads to samples, but storage itself keeps the shorter array.
	smokeAt(t, res.Points[0], 1000, 3000)
	smokeAt(t, res.Points[1], 2000, 4000, 6000)
	smokeAt(t, res.Points[2])
	var pingsNull int
	if err := s.db.QueryRowContext(ctx, `
		SELECT pings_us IS NULL FROM rounds
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
		a.SeriesKey, base.Add(2*time.Minute).Unix()).Scan(&pingsNull); err != nil {
		t.Fatal(err)
	}
	if pingsNull != 1 {
		t.Fatalf("round without per-sample data stored a non-NULL pings_us")
	}
}

func TestIngestValidatesPings(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		pings []uint32
		sent  int
		recv  int
	}{
		{"descending", []uint32{2000, 1000}, 2, 2},
		{"longer than sent", []uint32{1000, 2000, 3000}, 2, 2},
		{"longer than received", []uint32{1000, 2000, 3000}, 3, 2},
		{"shorter than received", []uint32{1000}, 2, 2},
		{"received zero", []uint32{1000}, 2, 0},
		{"above max", []uint32{model.MaxPingUS + 1}, 1, 1},
	}
	for i, tc := range cases {
		r := roundWithPings(a, base.Add(time.Duration(i)*time.Minute), tc.sent, tc.recv, tc.pings)
		res, err := s.IngestRounds(ctx, []model.Round{r})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(res.Rejected) != 1 || res.Rejected[0].Reason != RejectInvalid {
			t.Fatalf("%s: result %+v, want one invalid rejection", tc.name, res)
		}
	}
	// Equal neighbours are still ascending and a list shorter than sent is
	// allowed as long as it has one entry per received sample.
	res, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base.Add(4*time.Minute), 3, 2, []uint32{1000, 1000}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 1 || len(res.Rejected) != 0 {
		t.Fatalf("valid pings rejected: %+v", res)
	}
}

func TestRollupAndStepMergeRankMeans(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base, 2, 2, []uint32{1000, 2000}),
		roundWithPings(a, base.Add(time.Minute), 2, 1, []uint32{3000}),
		roundWithPings(a, base.Add(5*time.Minute), 2, 2, []uint32{5000, 7000}),
	}); err != nil {
		t.Fatal(err)
	}
	// Past the raw window, the 5 minute rollup carries the rank aggregates.
	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(10*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 2 {
		t.Fatalf("got %d rollup points, want 2", len(res.Points))
	}
	smokeAt(t, res.Points[0], 2000, 2000)
	smokeAt(t, res.Points[1], 5000, 7000)

	// A larger step combines the rank sums and counts over all covered 5
	// minute buckets: rank0 = (1000+3000+5000)/3, rank1 = (2000+7000)/2.
	merged, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(10*time.Minute), 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(merged.Points) != 1 {
		t.Fatalf("got %d merged points, want 1", len(merged.Points))
	}
	smokeAt(t, merged.Points[0], 3000, 4500)
}

func TestLateRoundIncrementallyMergesRankMeans(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base, 2, 2, []uint32{1000, 1000}),
		roundWithPings(a, base.Add(time.Minute), 2, 2, []uint32{2000, 2000}),
	}); err != nil {
		t.Fatal(err)
	}
	// The bucket start is older than the raw cutoff, so the late round takes
	// the incremental merge path rather than rebuilding from raw.
	s.SetClock(func() time.Time { return base.Add(time.Hour + 2*time.Minute) })
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base.Add(3*time.Minute), 2, 2, []uint32{3000, 3000}),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData {
		t.Fatalf("rollup missing after late merge: %+v", res.Points)
	}
	smokeAt(t, res.Points[0], 2000, 2000)
}

func TestLegacyUnknownRankStaysUnknownUntilFullRebuild(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base, 2, 2, []uint32{1000, 2000}),
	}); err != nil {
		t.Fatal(err)
	}
	// Mark both rollup rows as written by an older schema: the buckets keep
	// their other aggregates but have no rank data.
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		if _, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET rank_sum_us=NULL, rank_n=NULL, rank_known=0`); err != nil {
			t.Fatal(err)
		}
	}
	// Within the raw window a new round triggers a full rebuild from raw, so
	// the legacy flag is replaced by known rank data.
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base.Add(time.Minute), 2, 2, []uint32{3000, 4000}),
	}); err != nil {
		t.Fatal(err)
	}
	full, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	smokeAt(t, full.Points[0], 2000, 3000)

	// Force the rollup back to the legacy state and merge a late round after
	// the raw cutoff: the bucket must remain unknown rather than reporting a
	// mean of only the newly merged round.
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		if _, err := s.db.ExecContext(ctx, `UPDATE `+table+` SET rank_sum_us=NULL, rank_n=NULL, rank_known=0`); err != nil {
			t.Fatal(err)
		}
	}
	s.SetClock(func() time.Time { return base.Add(2*time.Hour + 2*time.Minute) })
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base.Add(2*time.Minute), 2, 2, []uint32{5000, 6000}),
	}); err != nil {
		t.Fatal(err)
	}
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	smokeAt(t, res.Points[0])
}

func TestAddressChangesDriveUptimeAndAreIdempotent(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rounds := []model.Round{
		roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(5*time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(10*time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0),
	}
	rounds[0].Resolved = "192.0.2.1"
	rounds[1].Resolved = "192.0.2.2"
	rounds[2].Resolved = "192.0.2.2"
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	// Re-ingesting the same rounds is idempotent and must not add transitions.
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM address_changes WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("address_changes rows = %d, want 2 (initial + one change)", rows)
	}

	res, err := s.QueryPoints(ctx, a.SeriesKey, base.Add(-10*time.Minute), base.Add(15*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 5 {
		t.Fatalf("got %d points, want 5", len(res.Points))
	}
	want := []*int64{nil, nil, ptrInt64(0), ptrInt64(0), ptrInt64(300)}
	for i := range want {
		p := res.Points[i]
		if want[i] == nil {
			if p.UptimeS != nil {
				t.Fatalf("point %d uptime = %d, want null", i, *p.UptimeS)
			}
			continue
		}
		if p.UptimeS == nil || *p.UptimeS != *want[i] {
			t.Fatalf("point %d uptime = %v, want %d", i, p.UptimeS, *want[i])
		}
	}
}

func TestConcurrentIngestWritesOneAddressTransition(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	const n = 8
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := roundAt(a, base.Add(time.Duration(i)*time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0)
			r.Resolved = "192.0.2.9"
			if _, err := s.IngestRounds(ctx, []model.Round{r}); err != nil {
				t.Errorf("concurrent ingest %d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()
	var rows int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM address_changes WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("concurrent address_changes rows = %d, want 1", rows)
	}
}

func TestAddressChangesCacheTracksCommittedTransitions(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	ingest := func(at time.Time, addr string) {
		t.Helper()
		r := roundAt(a, at, 2, 2, 1000, 1000, 1000, 1000, 0)
		r.Resolved = addr
		if _, err := s.IngestRounds(ctx, []model.Round{r}); err != nil {
			t.Fatalf("ingest %s at %s: %v", addr, at, err)
		}
	}
	// Each ingest is its own transaction so the in-memory latest-address
	// cache is exercised: repeated addresses must not add rows, and a changed
	// address must update the cache before the next comparison.
	ingest(base, "192.0.2.1")
	ingest(base.Add(time.Minute), "192.0.2.1")
	ingest(base.Add(2*time.Minute), "192.0.2.2")
	ingest(base.Add(3*time.Minute), "192.0.2.2")
	ingest(base.Add(4*time.Minute), "192.0.2.1")
	// A late round older than the latest change must not fabricate a
	// transition, even through the cache.
	ingest(base.Add(time.Minute+30*time.Second), "192.0.2.3")

	rows, err := s.db.QueryContext(ctx, `
		SELECT changed_at, addr FROM address_changes
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)
		ORDER BY changed_at`, a.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	wantAt := []int64{base.Unix(), base.Add(2 * time.Minute).Unix(), base.Add(4 * time.Minute).Unix()}
	wantAddr := []string{"192.0.2.1", "192.0.2.2", "192.0.2.1"}
	i := 0
	for rows.Next() {
		var at int64
		var addr string
		if err := rows.Scan(&at, &addr); err != nil {
			t.Fatal(err)
		}
		if i >= len(wantAt) || at != wantAt[i] || addr != wantAddr[i] {
			t.Fatalf("address_changes[%d] = (%d,%q), want (%d,%q)", i, at, addr, wantAt[min(i, len(wantAt)-1)], wantAddr[min(i, len(wantAddr)-1)])
		}
		i++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if i != len(wantAt) {
		t.Fatalf("address_changes rows = %d, want %d", i, len(wantAt))
	}
}

func TestOpenMigratesV4ToV5(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	path := filepath.Join(t.TempDir(), "v4.db")
	s, err := Open(path, ret)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s.SetClock(func() time.Time { return base })
	a := testAssignment("legacy-v4", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base, 2, 2, []uint32{1000, 2000}),
	}); err != nil {
		t.Fatal(err)
	}
	// Rebuild the on-disk shape of a v4 database: no per-sample data, no rank
	// aggregates, and no address change table.
	if _, err := s.DB().ExecContext(ctx, `ALTER TABLE rounds DROP COLUMN pings_us`); err != nil {
		t.Fatalf("drop rounds.pings_us: %v", err)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		for _, col := range []string{"rank_sum_us", "rank_n", "rank_known"} {
			if _, err := s.DB().ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN `+col); err != nil {
				t.Fatalf("drop %s.%s: %v", table, col, err)
			}
		}
	}
	if _, err := s.DB().ExecContext(ctx, `DROP TABLE address_changes`); err != nil {
		t.Fatalf("drop address_changes: %v", err)
	}
	if _, err := s.DB().ExecContext(ctx, `UPDATE meta SET value='4' WHERE key='schema_version'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(path, ret)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	var version string
	if err := s2.DB().QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != "5" {
		t.Fatalf("schema_version = %q, want 5", version)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		for _, col := range []string{"rank_sum_us", "rank_n", "rank_known"} {
			ok, err := tableHasColumn(ctx, s2.DB(), table, col)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				t.Fatalf("%s missing %s after upgrade", table, col)
			}
		}
		var known int
		if err := s2.db.QueryRowContext(ctx, `SELECT rank_known FROM `+table+` WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
			a.SeriesKey, base.Unix()).Scan(&known); err != nil {
			t.Fatal(err)
		}
		if known != 0 {
			t.Fatalf("%s legacy rank_known = %d, want 0", table, known)
		}
	}
	if ok, err := tableHasColumn(ctx, s2.DB(), "rounds", "pings_us"); err != nil || !ok {
		t.Fatalf("rounds.pings_us after upgrade: ok=%v err=%v", ok, err)
	}
	if _, err := s2.DB().ExecContext(ctx, `SELECT 1 FROM address_changes LIMIT 1`); err != nil {
		t.Fatalf("address_changes missing after upgrade: %v", err)
	}

	// Raw rounds survive with unknown smoke, and the rollup bucket does too.
	s2.SetClock(func() time.Time { return base.Add(10 * time.Minute) })
	raw, err := s2.QueryPoints(ctx, a.SeriesKey, base, base.Add(time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw.Points) != 1 || !raw.Points[0].HasData {
		t.Fatalf("legacy raw point lost: %+v", raw.Points)
	}
	smokeAt(t, raw.Points[0])
	s2.SetClock(func() time.Time { return base.Add(time.Hour + 10*time.Minute) })
	roll, err := s2.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(roll.Points) != 1 || !roll.Points[0].HasData {
		t.Fatalf("legacy rollup point lost: %+v", roll.Points)
	}
	smokeAt(t, roll.Points[0])
}

func ptrInt64(v int64) *int64 { return &v }

func TestRankOffsetPadsLostSamplesLikeUpstream(t *testing.T) {
	if got := rankOffset(5, 3); got != 1 {
		t.Fatalf("rankOffset(5,3) = %d, want 1", got)
	}
	if got := rankOffset(5, 2); got != 1 {
		t.Fatalf("rankOffset(5,2) = %d, want 1", got)
	}
	if got := rankOffset(5, 5); got != 0 {
		t.Fatalf("rankOffset(5,5) = %d, want 0 for loss=0", got)
	}
	if got := rankOffset(5, 4); got != 0 {
		t.Fatalf("rankOffset(5,4) = %d, want 0 for loss=1", got)
	}
	if got := rankOffset(3, 5); got != 0 {
		t.Fatalf("rankOffset(3,5) = %d, want 0 for negative loss", got)
	}

	// p=5, recv=3 (loss=2): ranks 2..4 (1-indexed) are known; rank 1 and 5
	// stay unknown, so the vector ends before rank 5 and rank 1 has count 0.
	sums, counts := accumulatePings(nil, nil, []uint32{100, 200, 300}, rankOffset(5, 3))
	if len(counts) != 4 || counts[0] != 0 || counts[1] != 1 || counts[2] != 1 || counts[3] != 1 {
		t.Fatalf("recv=3 counts = %v, want [0 1 1 1]", counts)
	}
	if sums[0] != 0 || sums[1] != 100 || sums[2] != 200 || sums[3] != 300 {
		t.Fatalf("recv=3 sums = %v, want [0 100 200 300]", sums)
	}

	// p=5, recv=2 (loss=3): ranks 2..3 (1-indexed) are known.
	sums, counts = accumulatePings(nil, nil, []uint32{400, 500}, rankOffset(5, 2))
	if len(counts) != 3 || counts[0] != 0 || counts[1] != 1 || counts[2] != 1 {
		t.Fatalf("recv=2 counts = %v, want [0 1 1]", counts)
	}
	if sums[0] != 0 || sums[1] != 400 || sums[2] != 500 {
		t.Fatalf("recv=2 sums = %v, want [0 400 500]", sums)
	}

	// Loss 0 and 1 keep the original alignment starting at rank 1.
	for _, recv := range []int{5, 4} {
		_, counts = accumulatePings(nil, nil, []uint32{1, 2, 3, 4}, rankOffset(5, recv))
		if rankOffset(5, recv) != 0 || counts[0] != 1 {
			t.Fatalf("loss=%d counts = %v, want rank 1 known", 5-recv, counts)
		}
	}
}

func TestRankPaddingMatchesRawRollupAndIncrementalPaths(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// Mixed rounds in one 5 minute bucket:
	// A loss=2 -> ranks 2..4 = 100,200,300
	// B loss=3 -> ranks 2..3 = 400,500
	// C loss=0 -> ranks 1..5 = 10,20,30,40,50
	// D loss=1 -> ranks 1..4 = 1000,2000,3000,4000
	rounds := func(a model.Assignment) []model.Round {
		return []model.Round{
			roundWithPings(a, base, 5, 3, []uint32{100, 200, 300}),
			roundWithPings(a, base.Add(time.Minute), 5, 2, []uint32{400, 500}),
			roundWithPings(a, base.Add(2*time.Minute), 5, 5, []uint32{10, 20, 30, 40, 50}),
			roundWithPings(a, base.Add(3*time.Minute), 5, 4, []uint32{1000, 2000, 3000, 4000}),
		}
	}
	// Rank means across the four rounds (0-indexed ranks 0..4):
	// 0: 10+1000 /2 = 505
	// 1: 100+400+20+2000 /4 = 630
	// 2: 200+500+30+3000 /4 = 932.5
	// 3: 300+40+4000 /3 = 4340/3
	// 4: 50 /1 = 50
	want := []float64{505, 630, 932.5, 4340.0 / 3.0, 50}

	// Raw query path, plus the full-rebuild rollup built when raw was complete.
	fullStore := testStore(t, Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := fullStore.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := fullStore.IngestRounds(ctx, rounds(a)); err != nil {
		t.Fatal(err)
	}
	rawRes, err := fullStore.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawRes.Points) != 1 {
		t.Fatalf("raw points = %d, want 1", len(rawRes.Points))
	}
	smokeAt(t, rawRes.Points[0], want...)

	fullStore.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	rollupRes, err := fullStore.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(rollupRes.Points) != 1 {
		t.Fatalf("full rebuild points = %d, want 1", len(rollupRes.Points))
	}
	smokeAt(t, rollupRes.Points[0], want...)

	// Incremental rollup path: A..C populate the bucket, then D arrives after
	// the raw cutoff and merges through rollupDelta.
	incStore := testStore(t, Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}, base)
	if err := incStore.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	all := rounds(a)
	if _, err := incStore.IngestRounds(ctx, all[:3]); err != nil {
		t.Fatal(err)
	}
	incStore.SetClock(func() time.Time { return base.Add(time.Hour + 2*time.Minute) })
	if _, err := incStore.IngestRounds(ctx, all[3:]); err != nil {
		t.Fatal(err)
	}
	incRes, err := incStore.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(incRes.Points) != 1 {
		t.Fatalf("incremental points = %d, want 1", len(incRes.Points))
	}
	smokeAt(t, incRes.Points[0], want...)
}

func TestAddressChangesAreScopedPerSeries(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a1 := testAssignment("target", "https", "127.0.0.1")
	a2 := testAssignment("target", "http", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a1, a2}); err != nil {
		t.Fatal(err)
	}
	r1 := roundAt(a1, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	r1.Resolved = "192.0.2.1"
	r2 := roundAt(a2, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	r2.Resolved = "192.0.2.2"
	if _, err := s.IngestRounds(ctx, []model.Round{r1, r2}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		asg  model.Assignment
		addr string
	}{
		{a1, "192.0.2.1"},
		{a2, "192.0.2.2"},
	} {
		var rows int
		if err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM address_changes
			WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, tc.asg.SeriesKey).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Fatalf("series %s address_changes rows = %d, want 1", tc.asg.SeriesKey, rows)
		}
		var addr string
		if err := s.db.QueryRowContext(ctx, `
			SELECT addr FROM address_changes
			WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, tc.asg.SeriesKey).Scan(&addr); err != nil {
			t.Fatal(err)
		}
		if addr != tc.addr {
			t.Fatalf("series %s address = %q, want %q", tc.asg.SeriesKey, addr, tc.addr)
		}
	}
}

func TestAddressSetRotationDoesNotCreateChange(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	newRound := func(at time.Time, resolved string, set []string) model.Round {
		r := roundAt(a, at, 2, 2, 1000, 1000, 1000, 1000, 0)
		r.Resolved = resolved
		r.ResolvedSet = set
		return r
	}
	rounds := []model.Round{
		// Unsorted duplicates in ResolvedSet canonicalize to the same set.
		newRound(base, "192.0.2.1", []string{"192.0.2.2", "192.0.2.1", "192.0.2.2"}),
		newRound(base.Add(time.Minute), "192.0.2.2", []string{"192.0.2.1", "192.0.2.2"}),
		newRound(base.Add(2*time.Minute), "192.0.2.1", []string{"192.0.2.2", "192.0.2.1"}),
		newRound(base.Add(3*time.Minute), "192.0.2.1", []string{"192.0.2.3", "192.0.2.1"}),
		newRound(base.Add(4*time.Minute), "192.0.2.3", []string{"192.0.2.1", "192.0.2.3"}),
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM address_changes
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("address_changes rows = %d, want 2 (baseline + real set change)", rows)
	}
	var first, last string
	if err := s.db.QueryRowContext(ctx, `
		SELECT addr FROM address_changes
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)
		ORDER BY changed_at LIMIT 1`, a.SeriesKey).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT addr FROM address_changes
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)
		ORDER BY changed_at DESC LIMIT 1`, a.SeriesKey).Scan(&last); err != nil {
		t.Fatal(err)
	}
	if first != "192.0.2.1,192.0.2.2" {
		t.Fatalf("baseline addr = %q, want canonical sorted set", first)
	}
	if last != "192.0.2.1,192.0.2.3" {
		t.Fatalf("changed addr = %q, want canonical sorted set", last)
	}

	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{0, 60, 120, 0, 60}
	if len(res.Points) != len(want) {
		t.Fatalf("points = %d, want %d", len(res.Points), len(want))
	}
	for i, w := range want {
		p := res.Points[i]
		if p.UptimeS == nil || *p.UptimeS != w {
			t.Fatalf("point %d uptime = %v, want %d", i, p.UptimeS, w)
		}
	}
}

func TestMaintainCleansOldAddressChangesKeepingLatest(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 6 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target-a", "https", "127.0.0.1")
	b := testAssignment("target-b", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a, b}); err != nil {
		t.Fatal(err)
	}
	round := func(asg model.Assignment, at time.Time, addr string) model.Round {
		r := roundAt(asg, at, 2, 2, 1000, 1000, 1000, 1000, 0)
		r.Resolved = addr
		return r
	}
	s.SetClock(func() time.Time { return base })
	if _, err := s.IngestRounds(ctx, []model.Round{
		round(a, base, "192.0.2.1"), round(b, base, "198.51.100.1"),
	}); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(time.Hour) })
	if _, err := s.IngestRounds(ctx, []model.Round{
		round(a, base.Add(time.Hour), "192.0.2.2"),
		round(b, base.Add(30*time.Minute), "198.51.100.2"),
	}); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	if _, err := s.IngestRounds(ctx, []model.Round{
		round(a, base.Add(3*time.Hour), "192.0.2.3"),
	}); err != nil {
		t.Fatal(err)
	}

	// Rollup1h retention cutoff is base+2h: older rows are removed except
	// each series' latest row at or before the cutoff.
	s.SetClock(func() time.Time { return base.Add(8 * time.Hour) })
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	checkTimes := func(asg model.Assignment, want ...int64) {
		t.Helper()
		rows, err := s.db.QueryContext(ctx, `
			SELECT changed_at FROM address_changes
			WHERE series_id=(SELECT id FROM series WHERE series_key=?)
			ORDER BY changed_at`, asg.SeriesKey)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []int64
		for rows.Next() {
			var at int64
			if err := rows.Scan(&at); err != nil {
				t.Fatal(err)
			}
			got = append(got, at)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(want) {
			t.Fatalf("series %s changes = %v, want %v", asg.SeriesKey, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("series %s changes = %v, want %v", asg.SeriesKey, got, want)
			}
		}
	}
	checkTimes(a, base.Add(time.Hour).Unix(), base.Add(3*time.Hour).Unix())
	checkTimes(b, base.Add(30*time.Minute).Unix())

	// The retained rows still anchor uptime for points after the cutoff.
	for _, tc := range []struct {
		asg  model.Assignment
		want int64
	}{
		{a, 3600},
		{b, 5400},
	} {
		meta, err := s.LookupSeries(ctx, tc.asg.SeriesKey)
		if err != nil {
			t.Fatal(err)
		}
		points := []model.Point{{Time: base.Add(2 * time.Hour).Unix()}}
		if err := s.attachUptime(ctx, meta.ID, points); err != nil {
			t.Fatal(err)
		}
		if points[0].UptimeS == nil || *points[0].UptimeS != tc.want {
			t.Fatalf("series %s uptime = %v, want %d", tc.asg.SeriesKey, points[0].UptimeS, tc.want)
		}
	}
}

func TestOpenMigratesLegacyAddressChangesToSeriesKey(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	path := filepath.Join(t.TempDir(), "legacy-address.db")
	s, err := Open(path, ret)
	if err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base })
	a1 := testAssignment("target", "https", "127.0.0.1")
	a2 := testAssignment("target", "http", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a1, a2}); err != nil {
		t.Fatal(err)
	}
	// Rebuild the legacy target-keyed table with existing history.
	for _, stmt := range []string{
		`DROP TABLE address_changes`,
		`CREATE TABLE address_changes (
			target_id TEXT NOT NULL,
			changed_at INTEGER NOT NULL,
			addr TEXT NOT NULL,
			PRIMARY KEY(target_id, changed_at)
		) STRICT`,
		`CREATE INDEX address_changes_target_idx ON address_changes(target_id, changed_at)`,
	} {
		if _, err := s.DB().ExecContext(ctx, stmt); err != nil {
			t.Fatalf("legacy setup %q: %v", stmt, err)
		}
	}
	if _, err := s.DB().ExecContext(ctx, `
		INSERT INTO address_changes(target_id, changed_at, addr) VALUES
			(?, ?, ?), (?, ?, ?)`,
		a1.TargetID, base.Unix(), "192.0.2.1",
		a1.TargetID, base.Add(time.Minute).Unix(), "192.0.2.2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s2, err := Open(path, ret)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	if ok, err := tableHasColumn(ctx, s2.DB(), "address_changes", "series_id"); err != nil || !ok {
		t.Fatalf("address_changes.series_id after upgrade: ok=%v err=%v", ok, err)
	}
	if ok, err := tableHasColumn(ctx, s2.DB(), "address_changes", "target_id"); err != nil || ok {
		t.Fatalf("address_changes.target_id after upgrade: ok=%v err=%v, want removed", ok, err)
	}
	var legacyIdx int
	if err := s2.DB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM sqlite_master
		WHERE type='index' AND name='address_changes_target_idx'`).Scan(&legacyIdx); err != nil {
		t.Fatal(err)
	}
	if legacyIdx != 0 {
		t.Fatalf("legacy address_changes_target_idx still exists")
	}
	for _, asg := range []model.Assignment{a1, a2} {
		var rows int
		if err := s2.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM address_changes
			WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, asg.SeriesKey).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 2 {
			t.Fatalf("series %s migrated rows = %d, want 2", asg.SeriesKey, rows)
		}
	}
}

func TestQueryMergesKnownRankRowsWhenSomeRollupRowsLegacy(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base, 2, 2, []uint32{1000, 2000}),
		roundWithPings(a, base.Add(5*time.Minute), 2, 2, []uint32{3000, 4000}),
	}); err != nil {
		t.Fatal(err)
	}
	// The first 5 minute row predates rank aggregates; the second carries
	// valid rank data. A 1 hour query merges both 5 minute rows.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE rollup_5m SET rank_sum_us=NULL, rank_n=NULL, rank_known=0
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
		a.SeriesKey, base.Unix()); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(time.Hour), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData {
		t.Fatalf("points = %+v, want one data point", res.Points)
	}
	smokeAt(t, res.Points[0], 3000, 4000)

	// With every contributing row unknown the bucket still has no smoke.
	if _, err := s.db.ExecContext(ctx, `
		UPDATE rollup_5m SET rank_sum_us=NULL, rank_n=NULL, rank_known=0
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey); err != nil {
		t.Fatal(err)
	}
	res, err = s.QueryPoints(ctx, a.SeriesKey, base, base.Add(time.Hour), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData {
		t.Fatalf("points = %+v, want one data point", res.Points)
	}
	smokeAt(t, res.Points[0])
}

func TestQueryOptionsOmitSmokeAndUptime(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	r := roundWithPings(a, base, 2, 2, []uint32{1000, 2000})
	r.Resolved = "192.0.2.1"
	if _, err := s.IngestRounds(ctx, []model.Round{r}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{roundWithPings(a, base.Add(5*time.Minute), 2, 2, []uint32{3000, 4000})}); err != nil {
		t.Fatal(err)
	}

	metas, err := s.LookupSeriesMany(ctx, []string{a.SeriesKey, "missing"})
	if err != nil {
		t.Fatal(err)
	}
	meta, ok := metas[a.SeriesKey]
	if !ok || len(metas) != 1 {
		t.Fatalf("batch lookup = %+v, want only %s", metas, a.SeriesKey)
	}
	if _, ok := metas["missing"]; ok {
		t.Fatal("missing key unexpectedly present")
	}

	check := func(label string, from, to time.Time, step time.Duration) {
		t.Helper()
		full, err := s.QueryPointsForSeries(ctx, meta, from, to, step, PointQueryOptions{})
		if err != nil {
			t.Fatalf("%s full: %v", label, err)
		}
		if len(full.Points) == 0 || full.Points[0].SmokeUS == nil || full.Points[0].UptimeS == nil {
			t.Fatalf("%s full point lost smoke/uptime: %+v", label, full.Points)
		}
		lean, err := s.QueryPointsForSeries(ctx, meta, from, to, step, PointQueryOptions{OmitSmoke: true, OmitUptime: true})
		if err != nil {
			t.Fatalf("%s lean: %v", label, err)
		}
		if len(lean.Points) != len(full.Points) {
			t.Fatalf("%s lean points = %d, want %d", label, len(lean.Points), len(full.Points))
		}
		for i := range lean.Points {
			if lean.Points[i].SmokeUS != nil || lean.Points[i].UptimeS != nil {
				t.Fatalf("%s lean point kept omitted fields: %+v", label, lean.Points[i])
			}
			if (lean.Points[i].RTTMedian == nil) != (full.Points[i].RTTMedian == nil) ||
				(lean.Points[i].RTTMedian != nil && *lean.Points[i].RTTMedian != *full.Points[i].RTTMedian) {
				t.Fatalf("%s lean median mismatch at %d: %+v vs %+v", label, i, lean.Points[i], full.Points[i])
			}
		}
	}
	check("raw", base, base.Add(5*time.Minute), time.Minute)

	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	check("rollup", base, base.Add(5*time.Minute), 5*time.Minute)
}

func TestOverlayOnlyQueryKeepsMedianStddevAndTotals(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	r1 := roundWithPings(a, base, 3, 2, []uint32{1000, 2000})
	r1.Resolved = "192.0.2.1"
	r2 := roundWithPings(a, base.Add(time.Minute), 3, 3, []uint32{2000, 3000, 4000})
	r2.Resolved = "192.0.2.1"
	r3 := roundWithPings(a, base.Add(5*time.Minute), 3, 1, []uint32{5000})
	r3.Resolved = "192.0.2.2"
	if _, err := s.IngestRounds(ctx, []model.Round{r1, r2, r3}); err != nil {
		t.Fatal(err)
	}
	meta, err := s.LookupSeries(ctx, a.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	check := func(label string, from, to time.Time, step time.Duration) {
		t.Helper()
		full, err := s.QueryPointsForSeries(ctx, meta, from, to, step, PointQueryOptions{})
		if err != nil {
			t.Fatalf("%s full: %v", label, err)
		}
		overlay, err := s.QueryPointsForSeries(ctx, meta, from, to, step, PointQueryOptions{OverlayOnly: true})
		if err != nil {
			t.Fatalf("%s overlay: %v", label, err)
		}
		if len(overlay.Points) != len(full.Points) {
			t.Fatalf("%s overlay points = %d, want %d", label, len(overlay.Points), len(full.Points))
		}
		if overlay.TotalSent != full.TotalSent || overlay.TotalReceived != full.TotalReceived {
			t.Fatalf("%s overlay totals = %d/%d, want %d/%d", label,
				overlay.TotalSent, overlay.TotalReceived, full.TotalSent, full.TotalReceived)
		}
		for i := range full.Points {
			fp, op := full.Points[i], overlay.Points[i]
			if op.Time != fp.Time || op.HasData != fp.HasData {
				t.Fatalf("%s point %d identity = %d/%v, want %d/%v", label, i,
					op.Time, op.HasData, fp.Time, fp.HasData)
			}
			if !sameFloatPtr(op.LossPct, fp.LossPct) ||
				!sameFloatPtr(op.RTTMedian, fp.RTTMedian) ||
				!sameFloatPtr(op.RTTStddev, fp.RTTStddev) {
				t.Fatalf("%s point %d trade-off metrics differ: overlay=%+v full=%+v", label, i, op, fp)
			}
			if op.RTTAvg != nil || op.RTTMin != nil || op.RTTMax != nil ||
				op.SmokeUS != nil || op.UptimeS != nil {
				t.Fatalf("%s point %d overlay kept detail fields: %+v", label, i, op)
			}
		}
	}
	check("raw", base, base.Add(5*time.Minute), time.Minute)

	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	check("rollup", base, base.Add(10*time.Minute), 5*time.Minute)
}

func sameFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func TestIngestRepairsMissingRollupRowFromAllRetainedRounds(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base, 2, 2, []uint32{1000, 2000}),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a damaged/missing rollup row while raw history is intact.
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM `+table+`
			WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundWithPings(a, base.Add(time.Minute), 2, 2, []uint32{3000, 4000}),
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		table string
		width int64
	}{
		{"rollup_5m", 300}, {"rollup_1h", 3600},
	} {
		var sent, valid int
		if err := s.db.QueryRowContext(ctx, `
			SELECT sent_sum, valid_rounds FROM `+tc.table+`
			WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
			a.SeriesKey, base.Unix()).Scan(&sent, &valid); err != nil {
			t.Fatalf("%s row: %v", tc.table, err)
		}
		if sent != 4 || valid != 2 {
			t.Fatalf("%s repaired sent=%d valid=%d, want 4/2", tc.table, sent, valid)
		}
	}
	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || res.Points[0].SmokeUS == nil {
		t.Fatalf("repaired rollup smoke missing: %+v", res.Points)
	}
}

func TestOverlayQueryHourlySegmentsMatchFullAggregation(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "192.0.2.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rounds := make([]model.Round, 0, 48)
	for i := 0; i < 48; i++ {
		at := base.Add(time.Duration(i) * 5 * time.Minute)
		sent, recv := 3, 3
		if i%5 == 0 {
			recv = 2
		}
		if i%11 == 0 {
			recv = 0
		}
		rounds = append(rounds, roundAt(a, at, sent, recv,
			float64(1000+i*10), float64(1300+i*10), float64(1400+i*10),
			float64(1800+i*10), float64(100+i*3)))
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	meta, err := s.LookupSeries(ctx, a.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(4 * time.Hour) })

	check := func(label string, from, to time.Time, step time.Duration) {
		t.Helper()
		full, err := s.QueryPointsForSeries(ctx, meta, from, to, step, PointQueryOptions{})
		if err != nil {
			t.Fatalf("%s full: %v", label, err)
		}
		overlay, err := s.QueryPointsForSeries(ctx, meta, from, to, step, PointQueryOptions{OverlayOnly: true})
		if err != nil {
			t.Fatalf("%s overlay: %v", label, err)
		}
		lean, err := s.QueryPointsForSeries(ctx, meta, from, to, step, PointQueryOptions{OmitSmoke: true, OmitUptime: true})
		if err != nil {
			t.Fatalf("%s lean: %v", label, err)
		}
		if len(overlay.Points) != len(full.Points) || len(lean.Points) != len(full.Points) {
			t.Fatalf("%s points overlay=%d lean=%d full=%d", label, len(overlay.Points), len(lean.Points), len(full.Points))
		}
		if overlay.TotalSent != full.TotalSent || overlay.TotalReceived != full.TotalReceived ||
			lean.TotalSent != full.TotalSent || lean.TotalReceived != full.TotalReceived {
			t.Fatalf("%s totals mismatch: full=%d/%d overlay=%d/%d lean=%d/%d", label,
				full.TotalSent, full.TotalReceived, overlay.TotalSent, overlay.TotalReceived,
				lean.TotalSent, lean.TotalReceived)
		}
		for i := range full.Points {
			fp, op, lp := full.Points[i], overlay.Points[i], lean.Points[i]
			if op.Time != fp.Time || op.HasData != fp.HasData || lp.Time != fp.Time || lp.HasData != fp.HasData {
				t.Fatalf("%s point %d identity: full=%+v overlay=%+v lean=%+v", label, i, fp, op, lp)
			}
			if !sameFloatPtr(op.LossPct, fp.LossPct) || !sameFloatPtr(op.RTTMedian, fp.RTTMedian) ||
				!sameFloatPtr(op.RTTStddev, fp.RTTStddev) {
				t.Fatalf("%s point %d overlay metrics differ: overlay=%+v full=%+v", label, i, op, fp)
			}
			if !sameFloatPtr(lp.LossPct, fp.LossPct) || !sameFloatPtr(lp.RTTMedian, fp.RTTMedian) ||
				!sameFloatPtr(lp.RTTStddev, fp.RTTStddev) || !sameFloatPtr(lp.RTTAvg, fp.RTTAvg) ||
				!sameFloatPtr(lp.RTTMin, fp.RTTMin) || !sameFloatPtr(lp.RTTMax, fp.RTTMax) {
				t.Fatalf("%s point %d lean metrics differ: lean=%+v full=%+v", label, i, lp, fp)
			}
			if op.RTTAvg != nil || op.RTTMin != nil || op.RTTMax != nil || op.SmokeUS != nil || op.UptimeS != nil {
				t.Fatalf("%s point %d overlay kept detail fields: %+v", label, i, op)
			}
			if lp.SmokeUS != nil || lp.UptimeS != nil {
				t.Fatalf("%s point %d lean kept omitted fields: %+v", label, i, lp)
			}
		}
	}
	// Interior hours come from the 1 hour rollup while the leading and
	// trailing partial hours stay on the 5 minute source.
	check("5m edges", base.Add(7*time.Minute+13*time.Second), base.Add(2*time.Hour+13*time.Minute), time.Hour)
	// The same split when the partial leading hour comes from raw rounds.
	check("raw leading", base.Add(2*time.Hour+7*time.Minute), base.Add(4*time.Hour), time.Hour)
	// Fully aligned windows use only the hourly rollups.
	check("aligned", base.Add(time.Hour), base.Add(3*time.Hour), time.Hour)
}
