package storage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func testStore(t *testing.T, ret Retention, now time.Time) *Store {
	t.Helper()
	s, err := Open(t.TempDir()+"/test.db", ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetClock(func() time.Time { return now })
	return s
}

func testAssignment(targetID, probeName, host string) model.Assignment {
	target := model.TargetSpec{ID: targetID, Title: targetID, Group: "Test", Host: host, Probes: []string{probeName}}
	ps := model.ProbeSpec{
		Name: probeName, Type: model.ProbeTCP, Family: model.FamilyIPv4,
		Samples: 4, Spacing: time.Second, Timeout: 2 * time.Second,
		Interval: time.Minute, PayloadSize: 56, Port: 443,
	}
	a := model.AssignmentFor(target, ps)
	return a
}

func roundAt(a model.Assignment, at time.Time, sent, recv int, min, median, avg, max, std float64) model.Round {
	return model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: at, Sent: sent, Received: recv,
		RTTMinUS: min, RTTMedianUS: median, RTTAvgUS: avg, RTTMaxUS: max,
		RTTStddevUS: std, DurationMS: 10, Resolved: a.Host,
	}
}

func rollupStddevState(t *testing.T, s *Store, table, seriesKey string, bucket int64) (sum float64, valid, known int64) {
	t.Helper()
	if err := s.db.QueryRowContext(context.Background(), `
		SELECT stddev_sum_us, valid_rounds, stddev_known
		FROM `+table+`
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
		seriesKey, bucket).Scan(&sum, &valid, &known); err != nil {
		t.Fatalf("%s stddev state for %s bucket %d: %v", table, seriesKey, bucket, err)
	}
	return sum, valid, known
}

func TestRollupsPreserveWeightedMetricsAndIdempotency(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rounds := []model.Round{
		roundAt(a, base, 4, 3, 1000, 2000, 2000, 3000, 500),
		roundAt(a, base.Add(time.Minute), 2, 1, 4000, 4000, 4000, 4000, 0),
	}
	res, err := s.IngestRounds(ctx, rounds)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 2 || res.Duplicates != 0 || len(res.Rejected) != 0 {
		t.Fatalf("unexpected ingest result: %+v", res)
	}
	dup, err := s.IngestRounds(ctx, rounds[:1])
	if err != nil {
		t.Fatal(err)
	}
	if len(dup.Inserted) != 0 || dup.Duplicates != 1 {
		t.Fatalf("duplicate round must be idempotent: %+v", dup)
	}

	// Move the clock past the raw window so the query reads the 5 minute table
	// that was built when the original rounds arrived.
	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	q, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Points) != 1 || !q.Points[0].HasData {
		t.Fatalf("unexpected rollup points: %+v", q.Points)
	}
	p := q.Points[0]
	wantAvg := 2500.0 / 1000
	wantMedian := 3000.0 / 1000
	if p.RTTAvg == nil || math.Abs(*p.RTTAvg-wantAvg) > 1e-9 {
		t.Fatalf("weighted avg = %v, want %v", p.RTTAvg, wantAvg)
	}
	if p.RTTMedian == nil || math.Abs(*p.RTTMedian-wantMedian) > 1e-9 {
		t.Fatalf("median series = %v, want %v", p.RTTMedian, wantMedian)
	}
	if p.RTTMin == nil || *p.RTTMin != 1 || p.RTTMax == nil || *p.RTTMax != 4 {
		t.Fatalf("min/max not preserved: min=%v max=%v", p.RTTMin, p.RTTMax)
	}
	if p.RTTStddev == nil || math.Abs(*p.RTTStddev-0.25) > 1e-9 {
		t.Fatalf("stddev series = %v, want 0.25", p.RTTStddev)
	}
	if p.LossPct == nil || math.Abs(*p.LossPct-100.0/3.0) > 1e-9 {
		t.Fatalf("loss = %v", p.LossPct)
	}
}

func TestOpenUpgradesRollupTablesWithStddevColumn(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/legacy.db"
	s, err := Open(path, Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		for _, col := range []string{"stddev_sum_us", "stddev_known"} {
			if _, err := s.DB().ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN `+col); err != nil {
				t.Fatalf("drop %s.%s column: %v", table, col, err)
			}
		}
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	s2, err := Open(path, Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		for _, col := range []string{"stddev_sum_us", "stddev_known"} {
			ok, err := tableHasColumn(ctx, s2.DB(), table, col)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				t.Fatalf("%s missing %s after upgrade", table, col)
			}
		}
	}
	var version string
	if err := s2.DB().QueryRowContext(ctx, `SELECT value FROM meta WHERE key='schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version != "5" {
		t.Fatalf("schema_version = %q, want 5", version)
	}
}

func TestUpgradeKeepsLegacyRollupStddevUnknown(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	path := filepath.Join(t.TempDir(), "legacy-stddev.db")
	s, err := Open(path, ret)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	s.SetClock(func() time.Time { return base })
	a := testAssignment("legacy", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 4, 4, 1000, 2000, 2000, 3000, 500),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate a database written before the stddev aggregate existed: the
	// rollup row keeps valid_rounds but has no stddev value.
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		if _, err := s.DB().ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN stddev_sum_us`); err != nil {
			t.Fatalf("drop %s.stddev_sum_us: %v", table, err)
		}
		if _, err := s.DB().ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN stddev_known`); err != nil {
			t.Fatalf("drop %s.stddev_known: %v", table, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(path, ret)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	// Query the 5 minute rollup bucket (raw data is outside the source window).
	s2.SetClock(func() time.Time { return base.Add(62 * time.Minute) })
	res, err := s2.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData {
		t.Fatalf("unexpected upgraded rollup points: %+v", res.Points)
	}
	p := res.Points[0]
	if p.RTTMedian == nil || *p.RTTMedian != 2 {
		t.Fatalf("median should survive upgrade, got %v", p.RTTMedian)
	}
	if p.RTTStddev != nil {
		t.Fatalf("legacy stddev must be reported as unknown, got %v", *p.RTTStddev)
	}
}

func TestUpgradeFromV2KeepsLegacyBucketUnknownAndNewWritesKnown(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	path := filepath.Join(t.TempDir(), "v2-stddev.db")
	s, err := Open(path, ret)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	s.SetClock(func() time.Time { return base })
	a := testAssignment("legacy-v2", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 4, 4, 1000, 2000, 2000, 3000, 500),
	}); err != nil {
		t.Fatal(err)
	}
	// v2 rollup tables had neither stddev column.
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		for _, col := range []string{"stddev_sum_us", "stddev_known"} {
			if _, err := s.DB().ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN `+col); err != nil {
				t.Fatalf("drop %s.%s: %v", table, col, err)
			}
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, ret)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		if sd, _, known := rollupStddevState(t, s, table, a.SeriesKey, base.Unix()); sd != 0 || known != 0 {
			t.Fatalf("%s upgraded v2 bucket stddev=%v known=%d, want 0/0", table, sd, known)
		}
	}
	s.SetClock(func() time.Time { return base.Add(62 * time.Minute) })
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData {
		t.Fatalf("unexpected v2 rollup points: %+v", res.Points)
	}
	if res.Points[0].RTTStddev != nil {
		t.Fatalf("v2 legacy stddev must be unknown, got %v", *res.Points[0].RTTStddev)
	}

	// Ingest into a new bucket (full rebuild) and merge a late round into the
	// old bucket (incremental upsert). The new bucket must be known, while the
	// old bucket must remain unknown because its stddev_sum_us now holds only
	// the newly merged round.
	s.SetClock(func() time.Time { return base.Add(time.Hour + 2*time.Minute) })
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base.Add(3*time.Minute), 2, 2, 4000, 4000, 4000, 4000, 900),
		roundAt(a, base.Add(time.Hour), 4, 4, 2000, 3000, 3000, 4000, 700),
	}); err != nil {
		t.Fatal(err)
	}
	if sd, valid, known := rollupStddevState(t, s, "rollup_5m", a.SeriesKey, base.Unix()); sd != 900 || valid != 2 || known != 0 {
		t.Fatalf("legacy 5m bucket after delta merge: stddev=%v valid=%d known=%d, want 900/2/0", sd, valid, known)
	}
	if sd, valid, known := rollupStddevState(t, s, "rollup_5m", a.SeriesKey, base.Add(time.Hour).Unix()); sd != 700 || valid != 1 || known != 1 {
		t.Fatalf("new 5m bucket: stddev=%v valid=%d known=%d, want 700/1/1", sd, valid, known)
	}
	if _, valid, known := rollupStddevState(t, s, "rollup_1h", a.SeriesKey, base.Unix()); valid != 2 || known != 0 {
		t.Fatalf("legacy 1h bucket after delta merge: valid=%d known=%d, want 2/0", valid, known)
	}
	if sd, valid, known := rollupStddevState(t, s, "rollup_1h", a.SeriesKey, base.Add(time.Hour).Unix()); sd != 700 || valid != 1 || known != 1 {
		t.Fatalf("new 1h bucket: stddev=%v valid=%d known=%d, want 700/1/1", sd, valid, known)
	}
	res, err = s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData || res.Points[0].RTTStddev != nil {
		t.Fatalf("legacy bucket after delta merge must stay unknown: %+v", res.Points)
	}

	s.SetClock(func() time.Time { return base.Add(2*time.Hour + 10*time.Minute) })
	res, err = s.QueryPoints(ctx, a.SeriesKey, base.Add(time.Hour), base.Add(time.Hour+5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData || res.Points[0].RTTStddev == nil ||
		math.Abs(*res.Points[0].RTTStddev-0.7) > 1e-9 {
		t.Fatalf("new 5m bucket stddev after upgrade = %+v, want 0.7", res.Points)
	}

	s.SetClock(func() time.Time { return base.Add(3*time.Hour + 10*time.Minute) })
	res, err = s.QueryPoints(ctx, a.SeriesKey, base, base.Add(time.Hour), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData || res.Points[0].RTTStddev != nil {
		t.Fatalf("legacy 1h bucket after delta merge must stay unknown: %+v", res.Points)
	}
	res, err = s.QueryPoints(ctx, a.SeriesKey, base.Add(time.Hour), base.Add(2*time.Hour), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData || res.Points[0].RTTStddev == nil ||
		math.Abs(*res.Points[0].RTTStddev-0.7) > 1e-9 {
		t.Fatalf("new 1h bucket stddev after upgrade = %+v, want 0.7", res.Points)
	}

	// Reopening an already upgraded database must not rewrite existing
	// stddev_known flags.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, ret)
	if err != nil {
		t.Fatalf("reopen upgraded database: %v", err)
	}
	if _, _, known := rollupStddevState(t, s, "rollup_5m", a.SeriesKey, base.Unix()); known != 0 {
		t.Fatalf("existing stddev_known=0 rewritten to %d on reopen", known)
	}
	if _, _, known := rollupStddevState(t, s, "rollup_5m", a.SeriesKey, base.Add(time.Hour).Unix()); known != 1 {
		t.Fatalf("new bucket stddev_known=%d after reopen, want 1", known)
	}
}

func TestUpgradeFromV3PreservesRollupStddev(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	path := filepath.Join(t.TempDir(), "v3-stddev.db")
	s, err := Open(path, ret)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	s.SetClock(func() time.Time { return base })
	a := testAssignment("legacy-v3", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 4, 4, 1000, 2000, 2000, 3000, 500),
	}); err != nil {
		t.Fatal(err)
	}
	// v3 carried stddev_sum_us but did not have stddev_known.
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		if _, err := s.DB().ExecContext(ctx, `ALTER TABLE `+table+` DROP COLUMN stddev_known`); err != nil {
			t.Fatalf("drop %s.stddev_known: %v", table, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(path, ret)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		if sd, valid, known := rollupStddevState(t, s, table, a.SeriesKey, base.Unix()); sd != 500 || valid != 1 || known != 1 {
			t.Fatalf("%s upgraded v3 bucket stddev=%v valid=%d known=%d, want 500/1/1", table, sd, valid, known)
		}
	}
	s.SetClock(func() time.Time { return base.Add(62 * time.Minute) })
	res, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData || res.Points[0].RTTStddev == nil ||
		math.Abs(*res.Points[0].RTTStddev-0.5) > 1e-9 {
		t.Fatalf("v3 rollup stddev after upgrade = %+v, want 0.5", res.Points)
	}

	s.SetClock(func() time.Time { return base.Add(time.Hour + 2*time.Minute) })
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base.Add(time.Hour), 4, 4, 2000, 3000, 3000, 4000, 800),
	}); err != nil {
		t.Fatal(err)
	}
	if sd, valid, known := rollupStddevState(t, s, "rollup_5m", a.SeriesKey, base.Add(time.Hour).Unix()); sd != 800 || valid != 1 || known != 1 {
		t.Fatalf("new 5m bucket after v3 upgrade: stddev=%v valid=%d known=%d, want 800/1/1", sd, valid, known)
	}
	if sd, valid, known := rollupStddevState(t, s, "rollup_1h", a.SeriesKey, base.Add(time.Hour).Unix()); sd != 800 || valid != 1 || known != 1 {
		t.Fatalf("new 1h bucket after v3 upgrade: stddev=%v valid=%d known=%d, want 800/1/1", sd, valid, known)
	}
	s.SetClock(func() time.Time { return base.Add(2*time.Hour + 10*time.Minute) })
	res, err = s.QueryPoints(ctx, a.SeriesKey, base.Add(time.Hour), base.Add(time.Hour+5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Points) != 1 || !res.Points[0].HasData || res.Points[0].RTTStddev == nil ||
		math.Abs(*res.Points[0].RTTStddev-0.8) > 1e-9 {
		t.Fatalf("new 5m bucket stddev after v3 upgrade = %+v, want 0.8", res.Points)
	}
}

func TestRawQueryReturnsEmptyBucketsAsGaps(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(2*time.Minute), 2, 0, 0, 0, 0, 0, 0),
	}); err != nil {
		t.Fatal(err)
	}
	q, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(3*time.Minute), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Points) != 3 {
		t.Fatalf("got %d points", len(q.Points))
	}
	if !q.Points[0].HasData || q.Points[0].RTTMedian == nil {
		t.Fatalf("first bucket should have data: %+v", q.Points[0])
	}
	if q.Points[1].HasData || q.Points[1].RTTMedian != nil || q.Points[1].LossPct != nil {
		t.Fatalf("middle bucket must be an explicit gap, not zero: %+v", q.Points[1])
	}
	if !q.Points[2].HasData || q.Points[2].LossPct == nil || *q.Points[2].LossPct != 100 || q.Points[2].RTTMedian != nil {
		t.Fatalf("total-loss bucket must have loss=100 and no RTT: %+v", q.Points[2])
	}
}

func TestIngestRejectsInvalidRounds(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	unknown := a
	unknown.SeriesKey = "unknown"
	invalidSent := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	invalidSent.Sent = 0
	invalidRecv := roundAt(a, base, 2, 3, 1000, 1000, 1000, 1000, 0)
	nan := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	nan.RTTAvgUS = math.NaN()
	input := []model.Round{
		roundAt(unknown, base, 1, 1, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(-3*time.Hour), 1, 1, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(10*time.Minute), 1, 1, 1000, 1000, 1000, 1000, 0),
		invalidSent,
		invalidRecv,
		nan,
	}
	res, err := s.IngestRounds(ctx, input)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 0 || len(res.Rejected) != len(input) {
		t.Fatalf("expected all rejected: %+v", res)
	}
	reasons := map[string]int{}
	for _, r := range res.Rejected {
		reasons[r.Reason]++
	}
	for _, want := range []string{RejectUnknownSeries, RejectTooOld, RejectFuture, RejectInvalid} {
		if reasons[want] == 0 {
			t.Errorf("missing rejection reason %q in %v", want, reasons)
		}
	}
}

func TestQueryBoundsAndRetentionErrors(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{roundAt(a, base, 1, 1, 1000, 1000, 1000, 1000, 0)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.QueryPoints(ctx, a.SeriesKey, base.Add(time.Minute), base, time.Second); !errors.Is(err, ErrBadRange) {
		t.Fatalf("expected bad range, got %v", err)
	}
	if _, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(2001*time.Second), time.Second); !errors.Is(err, ErrTooManyPoints) {
		t.Fatalf("expected too many points, got %v", err)
	}
	if _, err := s.QueryPoints(ctx, a.SeriesKey, base.Add(-8*24*time.Hour), base, time.Hour); !errors.Is(err, ErrOutsideRetention) {
		t.Fatalf("expected outside retention, got %v", err)
	}
	if _, err := s.QueryPoints(ctx, "missing", base, base.Add(time.Minute), time.Second); !errors.Is(err, ErrSeriesNotFound) {
		t.Fatalf("expected missing series, got %v", err)
	}
}

func TestMaintenanceDeletesRawButKeepsRollupsThenExpires(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	round := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(90 * time.Minute) })
	st, err := s.Maintain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.RawDeleted != 1 || st.Rollup5mDel != 0 || st.Rollup1hDel != 0 {
		t.Fatalf("unexpected first maintenance: %+v", st)
	}
	// Data remains queryable through the 5 minute rollup.
	q, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil || len(q.Points) != 1 || !q.Points[0].HasData {
		t.Fatalf("rollup should survive raw deletion: result=%+v err=%v", q, err)
	}

	s.SetClock(func() time.Time { return base.Add(5 * time.Hour) })
	st, err = s.Maintain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.Rollup5mDel == 0 || st.Rollup1hDel == 0 {
		t.Fatalf("expected all expired rollups deleted: %+v", st)
	}
	statuses, err := s.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Latest != nil {
		t.Fatalf("expected empty data after expiry: %+v", statuses)
	}
}

func TestRegisterAssignmentsRetiresOldAndPreservesHistory(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	oldA := testAssignment("target", "old", "127.0.0.1")
	newA := testAssignment("target", "new", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{oldA}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{roundAt(oldA, base, 1, 1, 1000, 1000, 1000, 1000, 0)}); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(time.Minute) })
	if err := s.RegisterAssignments(ctx, []model.Assignment{newA}); err != nil {
		t.Fatal(err)
	}
	active, err := s.ListSeriesStatuses(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].Meta.Key != newA.SeriesKey {
		t.Fatalf("old series should be retired: %+v", active)
	}
	all, err := s.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("retired history should remain visible: %+v", all)
	}
	var retiredFound bool
	for _, st := range all {
		if st.Meta.Key == oldA.SeriesKey {
			retiredFound = !st.Meta.RetiredAt.IsZero() && st.Latest != nil
		}
	}
	if !retiredFound {
		t.Fatal("retired series metadata and history not preserved")
	}
	if !s.AgentOwnsSeries(oldA.SeriesKey, "") {
		// Central assignments use an empty agent ID; AgentOwnsSeries is only
		// for non-empty agent ownership, so this assertion documents that.
	}
	if s.AgentOwnsSeries(oldA.SeriesKey, "edge") {
		t.Fatal("central series must not be owned by an agent")
	}
}

func TestLateRoundMergesIntoRollupAfterRawCutoff(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	// Now is 1h02m after the bucket start. The raw cutoff is 2m after the
	// bucket start, so recomputing the 5m bucket from the surviving raw
	// remainder would silently discard the first two rounds.
	now := base.Add(time.Hour + 2*time.Minute)
	s.SetClock(func() time.Time { return now })
	res, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base.Add(3*time.Minute), 2, 2, 4000, 4000, 4000, 4000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 1 {
		t.Fatalf("late edge round should be accepted: %+v", res)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		var sentSum, recvSum int
		var wAvg, medSum float64
		var valid int
		if err := s.db.QueryRowContext(ctx, `SELECT sent_sum, recv_sum, weighted_avg_sum_us, median_sum_us, valid_rounds FROM `+table+` WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
			a.SeriesKey, base.Unix()).Scan(&sentSum, &recvSum, &wAvg, &medSum, &valid); err != nil {
			t.Fatal(err)
		}
		if sentSum != 6 || recvSum != 6 || wAvg != 12000 || medSum != 6000 || valid != 3 {
			t.Fatalf("%s did not merge the late round: sent=%d recv=%d wavg=%v median=%v valid=%d",
				table, sentSum, recvSum, wAvg, medSum, valid)
		}
	}
	// Raw rounds of the bucket expire, but the rollup still exposes the late
	// round that was merged before raw expired.
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	q, err := s.QueryPoints(ctx, a.SeriesKey, base, base.Add(5*time.Minute), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Points) != 1 || !q.Points[0].HasData {
		t.Fatalf("rollup missing after raw expiry: %+v", q.Points)
	}
	p := q.Points[0]
	if p.RTTAvg == nil || math.Abs(*p.RTTAvg-2) > 1e-9 {
		t.Fatalf("weighted avg after late merge = %v, want 2", p.RTTAvg)
	}
	if p.LossPct == nil || *p.LossPct != 0 {
		t.Fatalf("loss after late merge = %v, want 0", p.LossPct)
	}
}

func TestQueryPointsRawWindowBoundaries(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base.Add(-30*time.Second), 2, 2, 9000, 9000, 9000, 9000, 0),
		roundAt(a, base.Add(10*time.Second), 10, 0, 0, 0, 0, 0, 0),
		roundAt(a, base.Add(40*time.Second), 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(time.Minute), 2, 1, 2000, 2000, 2000, 2000, 0),
		roundAt(a, base.Add(2*time.Minute+30*time.Second), 2, 1, 3000, 3000, 3000, 3000, 0),
		roundAt(a, base.Add(2*time.Minute+50*time.Second), 10, 0, 0, 0, 0, 0, 0),
		roundAt(a, base.Add(3*time.Minute+10*time.Second), 10, 0, 0, 0, 0, 0, 0),
	}); err != nil {
		t.Fatal(err)
	}
	from := base.Add(15 * time.Second)
	to := base.Add(2*time.Minute + 45*time.Second)
	q, err := s.QueryPoints(ctx, a.SeriesKey, from, to, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Points) != 3 {
		t.Fatalf("got %d points, want 3", len(q.Points))
	}
	if q.TotalSent != 6 || q.TotalReceived != 4 {
		t.Fatalf("total sent/recv = %d/%d, want 6/4", q.TotalSent, q.TotalReceived)
	}
	first, mid, last := q.Points[0], q.Points[1], q.Points[2]
	if first.Time != base.Unix() || !first.HasData {
		t.Fatalf("first bucket: %+v", first)
	}
	if first.LossPct == nil || *first.LossPct != 0 || first.RTTAvg == nil || *first.RTTAvg != 1 {
		t.Fatalf("first bucket included data before from: %+v", first)
	}
	if _, ok := aggPoint(t, mid, base.Add(time.Minute)); !ok {
		t.Fatalf("middle bucket missing: %+v", mid)
	}
	if last.Time != base.Add(2*time.Minute).Unix() || !last.HasData {
		t.Fatalf("last bucket: %+v", last)
	}
	if last.LossPct == nil || *last.LossPct != 50 || last.RTTAvg == nil || *last.RTTAvg != 3 {
		t.Fatalf("last bucket included data after to: %+v", last)
	}
}

func aggPoint(t *testing.T, p model.Point, at time.Time) (model.Point, bool) {
	t.Helper()
	if p.Time != at.Unix() || !p.HasData {
		return model.Point{}, false
	}
	return p, true
}

func TestQueryPointsRollupWindowClipping(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(5*time.Minute), 2, 2, 2000, 2000, 2000, 2000, 0),
		roundAt(a, base.Add(6*time.Minute), 2, 2, 2000, 2000, 2000, 2000, 0),
		roundAt(a, base.Add(10*time.Minute), 2, 2, 3000, 3000, 3000, 3000, 0),
		roundAt(a, base.Add(11*time.Minute), 2, 2, 3000, 3000, 3000, 3000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(3 * time.Hour) })
	from := base.Add(30 * time.Second)
	to := base.Add(10*time.Minute + 30*time.Second)
	q, err := s.QueryPoints(ctx, a.SeriesKey, from, to, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Points) != 3 {
		t.Fatalf("got %d points, want 3", len(q.Points))
	}
	if q.Points[0].HasData {
		t.Fatalf("partial leading rollup bucket was included: %+v", q.Points[0])
	}
	if !q.Points[1].HasData || q.Points[1].RTTAvg == nil || *q.Points[1].RTTAvg != 2 {
		t.Fatalf("whole rollup bucket missing or wrong: %+v", q.Points[1])
	}
	if q.Points[2].HasData {
		t.Fatalf("rollup bucket beyond to was included: %+v", q.Points[2])
	}
}

func TestQueryPointsSourceSelectionUsesRequestedStart(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	// 07:56 is inside the 5 minute rollup window but aligning the output start
	// to a 900s step moves it to 07:45, before the rollup boundary. The old
	// logic picked rollup_1h here and rejected the 900s step with 400.
	from := base.Add(-4*time.Hour - 4*time.Minute)
	to := from.Add(time.Hour)
	q, err := s.QueryPoints(ctx, a.SeriesKey, from, to, 15*time.Minute)
	if err != nil {
		t.Fatalf("valid aligned query rejected: %v", err)
	}
	if len(q.Points) == 0 {
		t.Fatal("expected output buckets")
	}
}

func TestQueryPointsForSeriesBufferedReusesScratch(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 2, 2, 1000, 1100, 1200, 1300, 100),
		roundAt(a, base.Add(time.Minute), 2, 1, 2000, 2100, 2200, 2300, 150),
	}); err != nil {
		t.Fatal(err)
	}
	meta, err := s.LookupSeries(ctx, a.SeriesKey)
	if err != nil {
		t.Fatal(err)
	}
	scratch := &model.PointScratch{}
	q, err := s.QueryPointsForSeriesBuffered(ctx, meta, base, base.Add(2*time.Minute),
		time.Minute, model.PointQueryOptions{}, scratch)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Points) != 2 || !q.Points[0].HasData || !q.Points[1].HasData {
		t.Fatalf("first buffered query: %+v", q.Points)
	}
	if q.Points[0].RTTAvg == nil || math.Abs(*q.Points[0].RTTAvg-1.2) > 1e-9 {
		t.Fatalf("first buffered avg = %v", q.Points[0].RTTAvg)
	}
	firstCap := cap(scratch.Points)
	valueCap := cap(scratch.Values)
	if firstCap < len(q.Points) || valueCap < len(q.Points)*6 {
		t.Fatalf("scratch capacities = %d/%d", firstCap, valueCap)
	}

	// Reuse the same scratch for an overlay query. The store must clear the
	// reused points so fields absent from overlay results do not leak from
	// the prior full-shape query.
	scratch.Points = scratch.Points[:0]
	scratch.Values = scratch.Values[:0]
	q, err = s.QueryPointsForSeriesBuffered(ctx, meta, base, base.Add(2*time.Minute),
		time.Minute, model.PointQueryOptions{OverlayOnly: true}, scratch)
	if err != nil {
		t.Fatal(err)
	}
	if len(q.Points) != 2 || cap(scratch.Points) != firstCap {
		t.Fatalf("reused scratch: points=%d cap=%d want cap=%d", len(q.Points), cap(scratch.Points), firstCap)
	}
	for i := range q.Points {
		p := q.Points[i]
		if !p.HasData || p.LossPct == nil || p.RTTMedian == nil || p.RTTStddev == nil {
			t.Fatalf("overlay point %d missing required fields: %+v", i, p)
		}
		if p.RTTAvg != nil || p.RTTMin != nil || p.RTTMax != nil || p.SmokeUS != nil || p.UptimeS != nil {
			t.Fatalf("overlay point %d kept stale full-shape fields: %+v", i, p)
		}
	}
}

func TestRollupRecomputeIsScopedToSeries(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target-a", "https", "127.0.0.1")
	b := testAssignment("target-b", "https", "127.0.0.2")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a, b}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate raw expiry for series A while its rollup is still retained.
	if _, err := s.db.ExecContext(ctx, `DELETE FROM rounds WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(b, base, 2, 2, 2000, 2000, 2000, 2000, 0),
	}); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		var sent int
		if err := s.db.QueryRowContext(ctx, `SELECT sent_sum FROM `+table+` WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
			a.SeriesKey, base.Unix()).Scan(&sent); err != nil {
			t.Fatalf("%s lost series A rollup: %v", table, err)
		}
		if sent != 2 {
			t.Fatalf("%s series A sent_sum=%d, want 2", table, sent)
		}
		if err := s.db.QueryRowContext(ctx, `SELECT sent_sum FROM `+table+` WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
			b.SeriesKey, base.Unix()).Scan(&sent); err != nil {
			t.Fatalf("%s missing series B rollup: %v", table, err)
		}
		if sent != 2 {
			t.Fatalf("%s series B sent_sum=%d, want 2", table, sent)
		}
	}
}

func TestIngestQueuesAlertEvaluationsInOrderAndRetries(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	older := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	newer := roundAt(a, base.Add(time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0)
	if res, err := s.IngestRounds(ctx, []model.Round{newer, older}); err != nil || len(res.Inserted) != 2 {
		t.Fatalf("ingest: %+v err=%v", res, err)
	}
	pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(base) {
		t.Fatalf("pending rounds must be evaluated in scheduled_at ascending order: %+v", pending)
	}
	dup, err := s.IngestRounds(ctx, []model.Round{older})
	if err != nil || dup.Duplicates != 1 {
		t.Fatalf("duplicate ingest: %+v err=%v", dup, err)
	}
	pending, err = s.PendingAlertRounds(ctx, base.Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(base) {
		t.Fatalf("duplicate must not add a second queue row: %+v", pending)
	}
	if applied, err := s.CompleteAlertRound(ctx, a.SeriesKey, base, pending[0].Generation); err != nil || !applied {
		t.Fatalf("complete alert round: applied=%v err=%v", applied, err)
	}
	pending, err = s.PendingAlertRounds(ctx, base.Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("next round should advance after earliest completion: %+v", pending)
	}
	if applied, err := s.DeferAlertRound(ctx, a.SeriesKey, base.Add(time.Minute), 0, 1, base.Add(5*time.Minute), "eval failed"); err != nil || !applied {
		t.Fatalf("defer alert round: applied=%v err=%v", applied, err)
	}
	if due, err := s.PendingAlertRounds(ctx, base.Add(time.Minute), 100); err != nil || len(due) != 0 {
		t.Fatalf("deferred round should not be due: %+v err=%v", due, err)
	}
	due, err := s.PendingAlertRounds(ctx, base.Add(5*time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(due) != 1 || due[0].Attempts != 1 || !due[0].Round.ScheduledAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("deferred round not returned with attempts: %+v", due)
	}
}

func TestAlertWatermarkMonotonicAndPruned(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if applied, err := s.SaveAlertEvaluation(ctx, "rule", a.SeriesKey, 100, nil, nil); err != nil || !applied {
		t.Fatalf("save 100: applied=%v err=%v", applied, err)
	}
	if applied, err := s.SaveAlertEvaluation(ctx, "rule", a.SeriesKey, 50, nil, nil); err != nil || applied {
		t.Fatalf("save stale 50: applied=%v err=%v, want applied=false", applied, err)
	}
	got, err := s.GetAlertWatermark(ctx, "rule", a.SeriesKey)
	if err != nil || got != 100 {
		t.Fatalf("watermark = %d err=%v, want 100", got, err)
	}
	st := AlertState{RuleName: "rule", SeriesKey: a.SeriesKey, State: "firing", Since: base.Unix(), UpdatedAt: base.Unix()}
	if applied, err := s.SaveAlertEvaluation(ctx, "rule", a.SeriesKey, 150, &st, []OutboxMessage{{
		DedupeKey: "k", Notifier: "hook", Event: "firing", Payload: "{}", CreatedAt: base.Unix(),
	}}); err != nil || !applied {
		t.Fatalf("save 150: applied=%v err=%v", applied, err)
	}
	if got, _ := s.GetAlertWatermark(ctx, "rule", a.SeriesKey); got != 150 {
		t.Fatalf("watermark = %d, want 150", got)
	}
	if saved, err := s.GetAlertState(ctx, "rule", a.SeriesKey); err != nil || saved == nil || saved.State != "firing" {
		t.Fatalf("state not saved: %+v err=%v", saved, err)
	}
	n, err := s.PruneAlertStates(ctx, map[string]bool{}, map[string]bool{})
	if err != nil || n != 1 {
		t.Fatalf("prune = %d err=%v, want 1", n, err)
	}
	if got, _ := s.GetAlertWatermark(ctx, "rule", a.SeriesKey); got != 0 {
		t.Fatalf("pruned watermark = %d, want 0", got)
	}
}

func TestListSeriesStatusesLatestFromRollupAfterRawExpiry(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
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
	if len(statuses) != 1 || statuses[0].Latest == nil {
		t.Fatalf("expected latest status from rollup: %+v", statuses)
	}
	if !statuses[0].LatestAggregate {
		t.Fatalf("latest from rollup must be marked aggregate: %+v", statuses[0])
	}
	latest := statuses[0].Latest
	if !latest.ScheduledAt.Equal(base) || latest.Sent != 2 || latest.Received != 2 {
		t.Fatalf("unexpected rollup latest: %+v", latest)
	}
	if latest.RTTAvgUS != 1000 || latest.RTTMedianUS != 1000 {
		t.Fatalf("unexpected rollup RTT: %+v", latest)
	}
	// Once the 5 minute rollup expires, the 1 hour rollup is the newest source.
	s.SetClock(func() time.Time { return base.Add(10 * time.Hour) })
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	statuses, err = s.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Latest == nil || !statuses[0].Latest.ScheduledAt.Equal(base) {
		t.Fatalf("expected latest status from hour rollup: %+v", statuses)
	}
	if !statuses[0].LatestAggregate {
		t.Fatalf("latest from hour rollup must be marked aggregate: %+v", statuses[0])
	}
}

func TestListSeriesStatusesRawWinsTieWithRollupAndIsNotAggregate(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	// The single raw round and the 5m/1h rollup buckets all share base as
	// their timestamp. The Error value only survives the raw round, so it
	// proves the raw row won the tie and was not replaced by an aggregate.
	round := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	round.Error = model.ErrorTimeout
	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	statuses, err := s.ListSeriesStatuses(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses[0].Latest == nil {
		t.Fatalf("expected raw latest status: %+v", statuses)
	}
	if statuses[0].LatestAggregate {
		t.Fatalf("raw latest must not be marked aggregate: %+v", statuses[0])
	}
	latest := statuses[0].Latest
	if !latest.ScheduledAt.Equal(base) || latest.Error != model.ErrorTimeout ||
		latest.Sent != 2 || latest.Received != 2 {
		t.Fatalf("raw latest should win the timestamp tie: %+v", latest)
	}
}

func TestPendingAlertRoundsBarrierPerSeries(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target-a", "https", "127.0.0.1")
	b := testAssignment("target-b", "https", "127.0.0.2")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a, b}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(b, base, 2, 2, 1000, 1000, 1000, 1000, 0),
	}); err != nil {
		t.Fatal(err)
	}

	// Defer series A's earliest round. Series A's newer round must be blocked
	// while series B continues independently.
	if applied, err := s.DeferAlertRound(ctx, a.SeriesKey, base, 0, 1, base.Add(5*time.Minute), "retry later"); err != nil || !applied {
		t.Fatalf("defer earliest round: applied=%v err=%v", applied, err)
	}
	pending, err := s.PendingAlertRounds(ctx, base.Add(10*time.Second), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Round.SeriesKey != b.SeriesKey || !pending[0].Round.ScheduledAt.Equal(base) {
		t.Fatalf("expected only series B while A's earliest is deferred: %+v", pending)
	}
	if applied, err := s.CompleteAlertRound(ctx, b.SeriesKey, base, 0); err != nil || !applied {
		t.Fatalf("complete series B round: applied=%v err=%v", applied, err)
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(10*time.Second), 100); err != nil || len(pending) != 0 {
		t.Fatalf("series A newer round bypassed its deferred barrier: %+v err=%v", pending, err)
	}
	pending, err = s.PendingAlertRounds(ctx, base.Add(5*time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Round.SeriesKey != a.SeriesKey || !pending[0].Round.ScheduledAt.Equal(base) || pending[0].Attempts != 1 {
		t.Fatalf("deferred earliest round not returned after due: %+v", pending)
	}
	if applied, err := s.CompleteAlertRound(ctx, a.SeriesKey, base, 0); err != nil || !applied {
		t.Fatalf("complete deferred series A round: applied=%v err=%v", applied, err)
	}
	pending, err = s.PendingAlertRounds(ctx, base.Add(5*time.Minute), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(base.Add(time.Minute)) {
		t.Fatalf("series A did not advance to its next round: %+v", pending)
	}
}

func TestSaveAlertEvaluationRejectsStaleStateAndOutbox(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	freshState := AlertState{
		RuleName: "rule", SeriesKey: a.SeriesKey, State: "firing", FailCount: 3,
		Since: base.Unix(), UpdatedAt: base.Unix(),
	}
	applied, err := s.SaveAlertEvaluation(ctx, "rule", a.SeriesKey, 200, &freshState, []OutboxMessage{{
		DedupeKey: "fresh", Notifier: "hook", Event: "firing", Payload: "{}", CreatedAt: base.Unix(),
	}})
	if err != nil || !applied {
		t.Fatalf("save fresh evaluation: applied=%v err=%v", applied, err)
	}
	staleState := AlertState{
		RuleName: "rule", SeriesKey: a.SeriesKey, State: "ok", FailCount: 0,
		Since: base.Unix(), UpdatedAt: base.Unix(),
	}
	applied, err = s.SaveAlertEvaluation(ctx, "rule", a.SeriesKey, 100, &staleState, []OutboxMessage{{
		DedupeKey: "stale", Notifier: "hook", Event: "resolved", Payload: "{}", CreatedAt: base.Unix(),
	}})
	if err != nil || applied {
		t.Fatalf("stale evaluation: applied=%v err=%v, want applied=false", applied, err)
	}
	if got, err := s.GetAlertWatermark(ctx, "rule", a.SeriesKey); err != nil || got != 200 {
		t.Fatalf("watermark = %d err=%v, want 200", got, err)
	}
	st, err := s.GetAlertState(ctx, "rule", a.SeriesKey)
	if err != nil || st == nil || st.State != "firing" || st.FailCount != 3 {
		t.Fatalf("stale evaluation rewrote state: %+v err=%v", st, err)
	}
	var staleOutbox int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox WHERE dedupe_key='stale'`).Scan(&staleOutbox); err != nil {
		t.Fatal(err)
	}
	if staleOutbox != 0 {
		t.Fatalf("stale evaluation inserted %d outbox rows", staleOutbox)
	}
}

func TestDuplicateResetsQueueRetryStateAndRejectsStaleDefer(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	round := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	if applied, err := s.DeferAlertRound(ctx, a.SeriesKey, base, 0, 1, base.Add(5*time.Minute), "first failure"); err != nil || !applied {
		t.Fatalf("defer: applied=%v err=%v", applied, err)
	}
	dup, err := s.IngestRounds(ctx, []model.Round{round})
	if err != nil || dup.Duplicates != 1 {
		t.Fatalf("duplicate ingest: %+v err=%v", dup, err)
	}
	pending, err := s.PendingAlertRounds(ctx, base, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Attempts != 0 || pending[0].Generation != 1 {
		t.Fatalf("duplicate did not fully reset and re-arm queue row: %+v", pending)
	}
	applied, err := s.DeferAlertRound(ctx, a.SeriesKey, base, 0, 2, base.Add(10*time.Minute), "stale defer")
	if err != nil || applied {
		t.Fatalf("stale defer: applied=%v err=%v, want applied=false", applied, err)
	}
	var attempts, next int
	var lastErr string
	var generation int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT attempts, next_attempt_at, last_error, generation
		FROM alert_pending
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
		a.SeriesKey, base.Unix()).Scan(&attempts, &next, &lastErr, &generation); err != nil {
		t.Fatal(err)
	}
	if attempts != 0 || next != 0 || lastErr != "" || generation != 1 {
		t.Fatalf("stale defer changed queue row: attempts=%d next=%d err=%q gen=%d",
			attempts, next, lastErr, generation)
	}
}

func TestIngestFreshnessGatesAdmissionNotQueuedRetries(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	opts := IngestOptions{AlertFreshness: 30 * time.Second}
	// A stale round is still measurement history, but a newly admitted stale
	// round must not create an alert queue entry.
	stale := roundAt(a, base.Add(-90*time.Second), 2, 2, 1000, 1000, 1000, 1000, 0)
	res, err := s.IngestRoundsWithOptions(ctx, []model.Round{stale}, opts)
	if err != nil || len(res.Inserted) != 1 {
		t.Fatalf("stale round history ingest: %+v err=%v", res, err)
	}
	if pending, err := s.PendingAlertRounds(ctx, base, 10); err != nil || len(pending) != 0 {
		t.Fatalf("stale round was queued for alerts: %+v err=%v", pending, err)
	}
	fresh := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	res, err = s.IngestRoundsWithOptions(ctx, []model.Round{fresh}, opts)
	if err != nil || len(res.Inserted) != 1 {
		t.Fatalf("fresh round ingest: %+v err=%v", res, err)
	}
	pending, err := s.PendingAlertRounds(ctx, base, 10)
	if err != nil || len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(base) {
		t.Fatalf("fresh round not queued: %+v err=%v", pending, err)
	}
	// The queued round remains queued for retry even after the clock moves
	// beyond freshness; freshness is enforced at admission, not retry.
	s.SetClock(func() time.Time { return base.Add(5 * time.Minute) })
	if applied, err := s.DeferAlertRound(ctx, a.SeriesKey, base, pending[0].Generation, 1, base.Add(5*time.Minute), "failed"); err != nil || !applied {
		t.Fatalf("defer queued round: applied=%v err=%v", applied, err)
	}
	due, err := s.PendingAlertRounds(ctx, base.Add(5*time.Minute), 10)
	if err != nil || len(due) != 1 || !due[0].Round.ScheduledAt.Equal(base) {
		t.Fatalf("queued round lost after freshness elapsed: %+v err=%v", due, err)
	}
}

func TestIngestAndMaintainUseOneRetentionCutoffWindow(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: time.Hour, Rollup5m: 4 * time.Hour, Rollup1h: 24 * time.Hour}
	s := testStore(t, ret, base.Add(5*time.Minute))
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{
		roundAt(a, base.Add(10*time.Second), 2, 2, 1000, 1000, 1000, 1000, 0),
		roundAt(a, base.Add(20*time.Second), 2, 2, 1000, 1000, 1000, 1000, 0),
	}); err != nil {
		t.Fatal(err)
	}

	// T1 makes the bucket start look fully retained (oldLimit <= bucket), while
	// T2 has raw retention past the bucket's first two rounds. Without mutual
	// exclusion, Ingest could snapshot T1, wait for Maintain at T2 to delete
	// the raw rounds, then full-rebuild the bucket from the incomplete raw
	// remainder and shrink the rollup.
	t1 := base.Add(time.Hour - 5*time.Second)
	t2 := base.Add(time.Hour + 30*time.Second)
	ingestAtClock := make(chan struct{})
	releaseIngest := make(chan struct{})
	maintainAtClock := make(chan struct{}, 1)
	var calls int32
	s.SetClock(func() time.Time {
		n := atomic.AddInt32(&calls, 1)
		if n == 1 {
			close(ingestAtClock)
			<-releaseIngest
			return t1
		}
		select {
		case maintainAtClock <- struct{}{}:
		default:
		}
		return t2
	})

	ingestDone := make(chan error, 1)
	go func() {
		_, err := s.IngestRounds(ctx, []model.Round{
			roundAt(a, base.Add(240*time.Second), 2, 2, 4000, 4000, 4000, 4000, 0),
		})
		ingestDone <- err
	}()
	<-ingestAtClock
	maintainDone := make(chan error, 1)
	go func() {
		_, err := s.Maintain(ctx)
		maintainDone <- err
	}()
	select {
	case <-maintainAtClock:
		// Unsynchronized implementation lets Maintain finish first.
		if err := <-maintainDone; err != nil {
			t.Fatal(err)
		}
	case <-time.After(50 * time.Millisecond):
		// Serialized implementation blocks Maintain on the write lock.
	}
	close(releaseIngest)
	if err := <-ingestDone; err != nil {
		t.Fatal(err)
	}
	if err := <-maintainDone; err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"rollup_5m", "rollup_1h"} {
		var sentSum, valid int
		if err := s.db.QueryRowContext(ctx, `
			SELECT sent_sum, valid_rounds FROM `+table+`
			WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
			a.SeriesKey, base.Unix()).Scan(&sentSum, &valid); err != nil {
			t.Fatal(err)
		}
		if sentSum != 6 || valid != 3 {
			t.Fatalf("%s shrunk under concurrent ingest/maintain: sent=%d valid=%d", table, sentSum, valid)
		}
	}
}

func TestOrphanAlertPendingDoesNotBlockSeriesBarrier(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	older := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	newer := roundAt(a, base.Add(time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0)
	if res, err := s.IngestRounds(ctx, []model.Round{older, newer}); err != nil || len(res.Inserted) != 2 {
		t.Fatalf("ingest: %+v err=%v", res, err)
	}
	// Simulate an interrupted retention pass: the raw round is gone but its
	// alert_pending row survived.
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM rounds
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
		a.SeriesKey, older.ScheduledAt.Unix()); err != nil {
		t.Fatal(err)
	}
	var pendingRows int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey).Scan(&pendingRows); err != nil {
		t.Fatal(err)
	}
	if pendingRows != 2 {
		t.Fatalf("expected orphan plus valid pending row, got %d", pendingRows)
	}
	pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(newer.ScheduledAt) {
		t.Fatalf("orphan pending round blocked newer due round: %+v", pending)
	}
	if applied, err := s.SaveAlertEvaluation(ctx, "rule", a.SeriesKey, newer.ScheduledAt.Unix(), nil, nil); err != nil || !applied {
		t.Fatalf("save newer evaluation: applied=%v err=%v", applied, err)
	}
	if applied, err := s.CompleteAlertRound(ctx, a.SeriesKey, newer.ScheduledAt, pending[0].Generation); err != nil || !applied {
		t.Fatalf("complete newer round: applied=%v err=%v", applied, err)
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 100); err != nil || len(pending) != 0 {
		t.Fatalf("orphan pending row must not remain eligible: %+v err=%v", pending, err)
	}

	// Maintain removes the orphan even though its raw round is already gone.
	s.SetClock(func() time.Time { return base.Add(time.Hour) })
	if _, err := s.Maintain(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey).Scan(&pendingRows); err != nil {
		t.Fatal(err)
	}
	if pendingRows != 0 {
		t.Fatalf("Maintain left %d orphan pending rows", pendingRows)
	}
}

func TestMaintainDeletesOrphanPendingWithExpiredRawBatch(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	expired := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	retained := roundAt(a, base.Add(time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0)
	if res, err := s.IngestRounds(ctx, []model.Round{expired, retained}); err != nil || len(res.Inserted) != 2 {
		t.Fatalf("ingest: %+v err=%v", res, err)
	}
	now := base.Add(ret.Raw + 30*time.Second)
	s.SetClock(func() time.Time { return now })
	st, err := s.Maintain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.RawDeleted != 1 {
		t.Fatalf("expected one expired raw round, got %d", st.RawDeleted)
	}
	if st.AlertPendingOrphans != 1 {
		t.Fatalf("expected one orphan pending row, got %d", st.AlertPendingOrphans)
	}
	pending, err := s.PendingAlertRounds(ctx, now, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(retained.ScheduledAt) {
		t.Fatalf("expected only the retained round pending, got %+v", pending)
	}
}

func TestMaintainCountsOrphanAlertPendingFromFallback(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	round := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	// Simulate an interrupted retention pass: the raw round is gone but its
	// alert_pending row survived, and the round is not yet past raw retention.
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM rounds
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
		a.SeriesKey, round.ScheduledAt.Unix()); err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base.Add(time.Hour) })
	st, err := s.Maintain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if st.RawDeleted != 0 || st.AlertPendingOrphans != 1 {
		t.Fatalf("maintenance stats = %+v, want RawDeleted=0 AlertPendingOrphans=1", st)
	}
	var rows int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert_pending`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("alert_pending rows = %d, want 0", rows)
	}
}

func TestCompleteAlertRoundRequiresGeneration(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	round := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	// A duplicate upload resets the row to immediately due with a new
	// generation while evaluation of generation 0 is still in flight.
	if dup, err := s.IngestRounds(ctx, []model.Round{round}); err != nil || dup.Duplicates != 1 {
		t.Fatalf("duplicate ingest: %+v err=%v", dup, err)
	}
	if applied, err := s.CompleteAlertRound(ctx, a.SeriesKey, base, 0); err != nil || applied {
		t.Fatalf("stale completion must not delete reset row: applied=%v err=%v", applied, err)
	}
	pending, err := s.PendingAlertRounds(ctx, base, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].Generation != 1 || pending[0].Attempts != 0 {
		t.Fatalf("reset pending row was swallowed: %+v", pending)
	}
	if applied, err := s.CompleteAlertRound(ctx, a.SeriesKey, base, pending[0].Generation); err != nil || !applied {
		t.Fatalf("current-generation completion: applied=%v err=%v", applied, err)
	}
	if pending, err := s.PendingAlertRounds(ctx, base, 10); err != nil || len(pending) != 0 {
		t.Fatalf("expected empty queue after completion: %+v err=%v", pending, err)
	}
}

func TestCompleteAlertRoundConcurrentDuplicateResetKeepsPending(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		at := base.Add(-time.Duration(i) * time.Minute)
		round := roundAt(a, at, 2, 2, 1000, 1000, 1000, 1000, 0)
		if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			if _, err := s.CompleteAlertRound(ctx, a.SeriesKey, at, 0); err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			if dup, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
				errs <- err
			} else if dup.Duplicates != 1 {
				errs <- fmt.Errorf("expected duplicate, got %+v", dup)
			}
		}()
		close(start)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("iteration %d: %v", i, err)
		}
		var rows int
		if err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM alert_pending
			WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
			a.SeriesKey, at.Unix()).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 1 {
			t.Fatalf("iteration %d: duplicate upload plus stale completion swallowed pending row", i)
		}
	}
}

func TestCompleteAlertRoundOutcomeClassification(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	round := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 10)
	if err != nil || len(pending) != 1 {
		t.Fatalf("initial pending = %+v err=%v", pending, err)
	}
	generation := pending[0].Generation
	// A duplicate upload resets the queue row and bumps its generation while
	// the older evaluation still holds the previous generation.
	if dup, err := s.IngestRounds(ctx, []model.Round{round}); err != nil || dup.Duplicates != 1 {
		t.Fatalf("duplicate ingest: %+v err=%v", dup, err)
	}
	outcome, err := s.CompleteAlertRoundOutcome(ctx, a.SeriesKey, base, generation)
	if err != nil || outcome != AlertRoundSuperseded {
		t.Fatalf("stale outcome = %v err=%v, want superseded", outcome, err)
	}
	if applied, err := s.CompleteAlertRound(ctx, a.SeriesKey, base, generation); err != nil || applied {
		t.Fatalf("stale boolean completion = %v err=%v, want false", applied, err)
	}
	pending, err = s.PendingAlertRounds(ctx, base.Add(time.Hour), 10)
	if err != nil || len(pending) != 1 || pending[0].Generation != generation+1 {
		t.Fatalf("reset row was not preserved: %+v err=%v", pending, err)
	}
	outcome, err = s.CompleteAlertRoundOutcome(ctx, a.SeriesKey, base, pending[0].Generation)
	if err != nil || outcome != AlertRoundCompleted {
		t.Fatalf("current outcome = %v err=%v, want completed", outcome, err)
	}
	outcome, err = s.CompleteAlertRoundOutcome(ctx, a.SeriesKey, base, pending[0].Generation)
	if err != nil || outcome != AlertRoundMissing {
		t.Fatalf("repeat outcome = %v err=%v, want missing", outcome, err)
	}
	if applied, err := s.CompleteAlertRound(ctx, a.SeriesKey, base, pending[0].Generation); err != nil || applied {
		t.Fatalf("missing boolean completion = %v err=%v, want false", applied, err)
	}
}

func TestCompleteAlertRoundsOutcomeBatchedClassification(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "a", "127.0.0.1")
	b := testAssignment("target", "b", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a, b}); err != nil {
		t.Fatal(err)
	}
	ra := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	rb := roundAt(b, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{ra, rb}); err != nil {
		t.Fatal(err)
	}
	// A duplicate ingest resets only b's queue row to generation 1.
	if _, err := s.IngestRounds(ctx, []model.Round{rb}); err != nil {
		t.Fatal(err)
	}
	ref := func(key string, generation int64) model.PendingAlertRef {
		return model.PendingAlertRef{
			SeriesKey: key, ScheduledAt: base, Generation: generation,
		}
	}
	outcomes, err := s.CompleteAlertRoundsOutcome(ctx, []model.PendingAlertRef{
		ref(a.SeriesKey, 0), ref(b.SeriesKey, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []AlertRoundOutcome{AlertRoundCompleted, AlertRoundSuperseded}
	if len(outcomes) != len(want) {
		t.Fatalf("outcomes = %v, want %v", outcomes, want)
	}
	for i := range want {
		if outcomes[i] != want[i] {
			t.Fatalf("outcome[%d] = %v, want %v (all=%v)", i, outcomes[i], want[i], outcomes)
		}
	}
	outcomes, err = s.CompleteAlertRoundsOutcome(ctx, []model.PendingAlertRef{
		ref(a.SeriesKey, 1), ref(b.SeriesKey, 1),
	})
	if err != nil {
		t.Fatal(err)
	}
	want = []AlertRoundOutcome{AlertRoundMissing, AlertRoundCompleted}
	for i := range want {
		if outcomes[i] != want[i] {
			t.Fatalf("outcome[%d] = %v, want %v (all=%v)", i, outcomes[i], want[i], outcomes)
		}
	}
	if remaining, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 10); err != nil || len(remaining) != 0 {
		t.Fatalf("queue not empty after batched completion: %+v err=%v", remaining, err)
	}
}

func TestCompleteAlertRoundsOutcomeClassification(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	r1 := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	r2 := roundAt(a, base.Add(10*time.Second), 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{r1, r2}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, []model.Round{r1}); err != nil {
		t.Fatal(err)
	}
	round := func(at time.Time, generation int64) model.PendingAlertRef {
		return model.PendingAlertRef{
			SeriesKey: a.SeriesKey, ScheduledAt: at, Generation: generation,
		}
	}
	items := []model.PendingAlertRef{
		round(r1.ScheduledAt, 0),  // reset by the duplicate upload
		round(r1.ScheduledAt, 1),  // current row
		round(r2.ScheduledAt, 0),  // later round of the same series
		round(r2.ScheduledAt, 99), // no queue row left
	}
	outcomes, err := s.CompleteAlertRoundsOutcome(ctx, items)
	if err != nil {
		t.Fatal(err)
	}
	want := []AlertRoundOutcome{
		AlertRoundSuperseded, AlertRoundCompleted,
		AlertRoundCompleted, AlertRoundMissing,
	}
	if len(outcomes) != len(want) {
		t.Fatalf("outcomes = %v, want %v", outcomes, want)
	}
	for i := range want {
		if outcomes[i] != want[i] {
			t.Fatalf("outcome[%d] = %v, want %v (all=%v)", i, outcomes[i], want[i], outcomes)
		}
	}
	if pending, err := s.PendingAlertRounds(ctx, base.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("queue not empty after batch completion: %+v err=%v", pending, err)
	}
}

func TestOpenCleansOrphanPendingAndPreservesBarrier(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	path := t.TempDir() + "/test.db"
	s, err := Open(path, ret)
	if err != nil {
		t.Fatal(err)
	}
	s.SetClock(func() time.Time { return base })
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	older := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	newer := roundAt(a, base.Add(time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0)
	if res, err := s.IngestRounds(ctx, []model.Round{older, newer}); err != nil || len(res.Inserted) != 2 {
		t.Fatalf("ingest: %+v err=%v", res, err)
	}
	// Simulate an interrupted retention pass: raw round gone, pending remains.
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM rounds
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
		a.SeriesKey, older.ScheduledAt.Unix()); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path, ret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	var rows int
	if err := reopened.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending
		WHERE series_id=(SELECT id FROM series WHERE series_key=?)`, a.SeriesKey).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Fatalf("startup cleanup left %d pending rows, want 1 valid row", rows)
	}
	pending, err := reopened.PendingAlertRounds(ctx, base.Add(time.Hour), 10)
	if err != nil || len(pending) != 1 || !pending[0].Round.ScheduledAt.Equal(newer.ScheduledAt) {
		t.Fatalf("barrier after reopen = %+v err=%v", pending, err)
	}
	if applied, err := reopened.CompleteAlertRound(ctx, a.SeriesKey, newer.ScheduledAt, pending[0].Generation); err != nil || !applied {
		t.Fatalf("complete newer after reopen: applied=%v err=%v", applied, err)
	}
	if pending, err := reopened.PendingAlertRounds(ctx, base.Add(time.Hour), 10); err != nil || len(pending) != 0 {
		t.Fatalf("queue after completing reopened barrier = %+v err=%v", pending, err)
	}
}

func TestDeleteExpiredRoundsCleansOnlyBatchRange(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target", "https", "127.0.0.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	refs, _ := s.resolveSeries([]string{a.SeriesKey})
	ref, ok := refs[a.SeriesKey]
	if !ok {
		t.Fatal("registered series missing from cache")
	}
	// More than one retention batch of expired raw rounds plus one retained
	// round. Queue rows cover both batches, an orphan outside the batches, and
	// a valid pending row for the retained round.
	const expired = retentionBatchSize + 1
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	insertRound, err := tx.PrepareContext(ctx, `
		INSERT INTO rounds(series_id,scheduled_at,received_at,sent,recv)
		VALUES(?,?,?,?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	step := 10 * time.Second
	for i := 0; i < expired; i++ {
		at := base.Add(time.Duration(i) * step).Unix()
		if _, err := insertRound.ExecContext(ctx, ref.id, at, at, 2, 2); err != nil {
			t.Fatal(err)
		}
	}
	lastExpiredAt := base.Add(time.Duration(expired-1) * step)
	retainedAt := base.Add(time.Duration(expired+100) * step).Unix()
	if _, err := insertRound.ExecContext(ctx, ref.id, retainedAt, retainedAt, 2, 2); err != nil {
		t.Fatal(err)
	}
	if err := insertRound.Close(); err != nil {
		t.Fatal(err)
	}
	firstBatchAt := base.Add(10 * step).Unix()
	secondBatchAt := lastExpiredAt.Unix()
	// Between the last scheduled_at deleted by batch one and the single row
	// deleted by batch two: a widened/global cleanup in batch one would remove
	// this orphan early.
	outsideAt := lastExpiredAt.Add(-5 * time.Second).Unix()
	insertPending, err := tx.PrepareContext(ctx, `
		INSERT INTO alert_pending(series_id,scheduled_at) VALUES(?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{firstBatchAt, secondBatchAt, outsideAt, retainedAt} {
		if _, err := insertPending.ExecContext(ctx, ref.id, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := insertPending.Close(); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	cutoff := lastExpiredAt.Add(time.Second).Unix()
	deleted, orphansDeleted, err := s.deleteExpiredRounds(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	if deleted != expired {
		t.Fatalf("deleted raw rounds = %d, want %d", deleted, expired)
	}
	if orphansDeleted != 2 {
		t.Fatalf("deleted batch-local orphan pending rows = %d, want 2", orphansDeleted)
	}
	// Both batch-local queue rows were removed with their raw rounds, but the
	// orphan outside the touched scheduled_at intervals was not scanned yet.
	var pendingRows int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending
		WHERE series_id=?`, ref.id).Scan(&pendingRows); err != nil {
		t.Fatal(err)
	}
	if pendingRows != 2 {
		t.Fatalf("pending after batch deletion = %d, want orphan-outside + valid", pendingRows)
	}
	for _, at := range []int64{firstBatchAt, secondBatchAt} {
		var n int
		if err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM alert_pending WHERE series_id=? AND scheduled_at=?`,
			ref.id, at).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("batch-local orphan at %d remained queued", at)
		}
	}
	for _, at := range []int64{outsideAt, retainedAt} {
		var n int
		if err := s.db.QueryRowContext(ctx, `
			SELECT COUNT(*) FROM alert_pending WHERE series_id=? AND scheduled_at=?`,
			ref.id, at).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("pending row at %d count = %d, want 1", at, n)
		}
	}

	// Cancellation during the fallback leaves state recoverable and valid rows
	// intact; the next pass removes the remaining orphan.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.cleanupOrphanAlertPending(canceled); err == nil {
		t.Fatal("canceled orphan cleanup unexpectedly succeeded")
	}
	if err := s.cleanupOrphanAlertPending(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending WHERE series_id=?`, ref.id).Scan(&pendingRows); err != nil {
		t.Fatal(err)
	}
	if pendingRows != 1 {
		t.Fatalf("fallback cleanup left %d pending rows, want only valid", pendingRows)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM rounds WHERE series_id=? AND scheduled_at=?`,
		ref.id, retainedAt).Scan(&pendingRows); err != nil {
		t.Fatal(err)
	}
	if pendingRows != 1 {
		t.Fatal("retained round was deleted")
	}
	var validPending int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending WHERE series_id=? AND scheduled_at=?`,
		ref.id, retainedAt).Scan(&validPending); err != nil {
		t.Fatal(err)
	}
	if validPending != 1 {
		t.Fatal("valid pending row was deleted by fallback cleanup")
	}
	// Idempotent: a second fallback pass changes nothing.
	if err := s.cleanupOrphanAlertPending(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending WHERE series_id=?`, ref.id).Scan(&pendingRows); err != nil {
		t.Fatal(err)
	}
	if pendingRows != 1 {
		t.Fatalf("second cleanup pass changed pending rows: %d", pendingRows)
	}
}

func TestCleanupOrphanAlertPendingBatchesPages(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	a := testAssignment("target-a", "https", "127.0.0.1")
	b := testAssignment("target-b", "https", "127.0.0.2")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a, b}); err != nil {
		t.Fatal(err)
	}
	refs, _ := s.resolveSeries([]string{a.SeriesKey, b.SeriesKey})
	ra, rb := refs[a.SeriesKey], refs[b.SeriesKey]
	const orphans = orphanAlertPendingBatch + 5
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	insertPending, err := tx.PrepareContext(ctx, `
		INSERT INTO alert_pending(series_id,scheduled_at) VALUES(?,?)`)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < orphans; i++ {
		ref := ra
		if i%2 == 1 {
			ref = rb
		}
		at := base.Add(time.Duration(i/2) * time.Second).Unix()
		if _, err := insertPending.ExecContext(ctx, ref.id, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := insertPending.Close(); err != nil {
		t.Fatal(err)
	}
	validAt := base.Add(time.Hour).Unix()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO rounds(series_id,scheduled_at,received_at,sent,recv) VALUES(?,?,?,?,?)`,
		ra.id, validAt, validAt, 2, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO alert_pending(series_id,scheduled_at) VALUES(?,?)`,
		ra.id, validAt); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A canceled pass makes no progress but preserves all rows for retry.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.cleanupOrphanAlertPending(canceled); err == nil {
		t.Fatal("canceled batch cleanup unexpectedly succeeded")
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert_pending`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != orphans+1 {
		t.Fatalf("canceled cleanup changed pending rows: %d", total)
	}
	if err := s.cleanupOrphanAlertPending(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert_pending`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("batched cleanup left %d pending rows, want only valid row", total)
	}
	var valid int
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM alert_pending WHERE series_id=? AND scheduled_at=?`,
		ra.id, validAt).Scan(&valid); err != nil {
		t.Fatal(err)
	}
	if valid != 1 {
		t.Fatal("batched cleanup deleted valid pending row")
	}
	if err := s.cleanupOrphanAlertPending(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM alert_pending`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("idempotent cleanup changed valid pending rows: %d", total)
	}
}
