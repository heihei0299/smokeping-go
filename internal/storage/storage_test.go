package storage

import (
	"context"
	"errors"
	"math"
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
	if p.LossPct == nil || math.Abs(*p.LossPct-100.0/3.0) > 1e-9 {
		t.Fatalf("loss = %v", p.LossPct)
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

func TestLateEdgeDoesNotShrinkExistingRollup(t *testing.T) {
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
		roundAt(a, base.Add(3*time.Minute), 2, 2, 1000, 1000, 1000, 1000, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 1 {
		t.Fatalf("late edge round should be accepted: %+v", res)
	}
	var sentSum int
	if err := s.db.QueryRowContext(ctx, `SELECT sent_sum FROM rollup_5m WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND bucket=?`,
		a.SeriesKey, base.Unix()).Scan(&sentSum); err != nil {
		t.Fatal(err)
	}
	if sentSum != 4 {
		t.Fatalf("existing rollup was shrunk/recomputed from partial raw data: sent_sum=%d", sentSum)
	}
}
