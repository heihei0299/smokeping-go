package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

type storedRoundRow struct {
	ScheduledAt int64
	ReceivedAt  int64
	Sent        int
	Recv        int
	RTTMinUS    float64
	RTTMedianUS float64
	RTTAvgUS    float64
	RTTMaxUS    float64
	RTTStddevUS float64
	Error       string
	DurationMS  int64
	Resolved    string
	PingsUS     []uint32
}

func readStoredRound(t *testing.T, s *Store, seriesKey string, scheduledAt int64) storedRoundRow {
	t.Helper()
	var row storedRoundRow
	var pings []byte
	err := s.db.QueryRowContext(context.Background(), `
		SELECT scheduled_at, received_at, sent, recv,
			rtt_min_us, rtt_median_us, rtt_avg_us, rtt_max_us, rtt_stddev_us,
			error, duration_ms, resolved, pings_us
		FROM rounds
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
		seriesKey, scheduledAt).Scan(
		&row.ScheduledAt, &row.ReceivedAt, &row.Sent, &row.Recv,
		&row.RTTMinUS, &row.RTTMedianUS, &row.RTTAvgUS, &row.RTTMaxUS, &row.RTTStddevUS,
		&row.Error, &row.DurationMS, &row.Resolved, &pings,
	)
	if err != nil {
		t.Fatalf("read stored round: %v", err)
	}
	row.PingsUS, err = decodePingsUS(pings)
	if err != nil {
		t.Fatalf("decode stored pings: %v", err)
	}
	return row
}

type pendingRowState struct {
	Attempts int64
	Next     int64
	LastErr  string
	Gen      int64
}

func readPendingRowState(t *testing.T, s *Store, seriesKey string, scheduledAt int64) (pendingRowState, bool) {
	t.Helper()
	var st pendingRowState
	err := s.db.QueryRowContext(context.Background(), `
		SELECT attempts, next_attempt_at, last_error, generation
		FROM alert_pending
		WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
		seriesKey, scheduledAt).Scan(&st.Attempts, &st.Next, &st.LastErr, &st.Gen)
	if errors.Is(err, sql.ErrNoRows) {
		return pendingRowState{}, false
	}
	if err != nil {
		t.Fatalf("read alert_pending: %v", err)
	}
	return st, true
}

func TestIngestDuplicatePayloadConflict(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	a := testAssignment("target", "https", "127.0.0.1")
	original := model.Round{
		SeriesKey: a.SeriesKey, ScheduledAt: base,
		Sent: 4, Received: 2,
		RTTMinUS: 1000, RTTMedianUS: 2000, RTTAvgUS: 2400, RTTMaxUS: 3100, RTTStddevUS: 450,
		Error: strings.Repeat("e", 64), DurationMS: 25, Resolved: strings.Repeat("r", 128),
		ResolvedSet: []string{"192.0.2.1"},
		PingsUS:     []uint32{1000, 3100},
	}

	cases := []struct {
		name           string
		mutate         func(*model.Round)
		clockAdvance   time.Duration
		wantDuplicates int
		wantConflict   bool
	}{
		{
			name:           "identical payload",
			mutate:         func(*model.Round) {},
			wantDuplicates: 1,
		},
		{
			name:           "received_at is server assigned",
			mutate:         func(*model.Round) {},
			clockAdvance:   time.Second,
			wantDuplicates: 1,
		},
		{
			name: "resolved_set is not persisted",
			mutate: func(r *model.Round) {
				r.ResolvedSet = []string{"192.0.2.2"}
			},
			wantDuplicates: 1,
		},
		{
			name: "clipped error and resolved match",
			mutate: func(r *model.Round) {
				r.Error += "tail"
				r.Resolved += "tail"
			},
			wantDuplicates: 1,
		},
		{
			name:         "sent differs",
			mutate:       func(r *model.Round) { r.Sent = 5 },
			wantConflict: true,
		},
		{
			name: "received differs",
			mutate: func(r *model.Round) {
				r.Received = 1
				r.PingsUS = []uint32{1000}
			},
			wantConflict: true,
		},
		{
			name:         "rtt_min differs",
			mutate:       func(r *model.Round) { r.RTTMinUS = 1001 },
			wantConflict: true,
		},
		{
			name:         "rtt_median differs",
			mutate:       func(r *model.Round) { r.RTTMedianUS = 2001 },
			wantConflict: true,
		},
		{
			name:         "rtt_avg differs",
			mutate:       func(r *model.Round) { r.RTTAvgUS = 2401 },
			wantConflict: true,
		},
		{
			name:         "rtt_max differs",
			mutate:       func(r *model.Round) { r.RTTMaxUS = 3101 },
			wantConflict: true,
		},
		{
			name:         "rtt_stddev differs",
			mutate:       func(r *model.Round) { r.RTTStddevUS = 451 },
			wantConflict: true,
		},
		{
			name:         "error differs",
			mutate:       func(r *model.Round) { r.Error = "different" },
			wantConflict: true,
		},
		{
			name:         "duration_ms differs",
			mutate:       func(r *model.Round) { r.DurationMS = 26 },
			wantConflict: true,
		},
		{
			name:         "resolved differs",
			mutate:       func(r *model.Round) { r.Resolved = "192.0.2.9" },
			wantConflict: true,
		},
		{
			name:         "pings_us differs",
			mutate:       func(r *model.Round) { r.PingsUS = []uint32{1000, 3000} },
			wantConflict: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := testStore(t, ret, base)
			if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
				t.Fatal(err)
			}
			res, err := s.IngestRounds(ctx, []model.Round{original})
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Inserted) != 1 || res.Duplicates != 0 || len(res.Rejected) != 0 {
				t.Fatalf("initial ingest: %+v", res)
			}
			before := readStoredRound(t, s, a.SeriesKey, base.Unix())
			if _, err := s.db.ExecContext(ctx, `
				UPDATE alert_pending SET attempts=2, next_attempt_at=12345,
					last_error='keep', generation=7
				WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
				a.SeriesKey, base.Unix()); err != nil {
				t.Fatal(err)
			}
			pendingBefore, ok := readPendingRowState(t, s, a.SeriesKey, base.Unix())
			if !ok || pendingBefore.Gen != 7 {
				t.Fatalf("pending setup = %+v ok=%v", pendingBefore, ok)
			}
			if tc.clockAdvance > 0 {
				s.SetClock(func() time.Time { return base.Add(tc.clockAdvance) })
			}

			upload := original
			tc.mutate(&upload)
			res, err = s.IngestRounds(ctx, []model.Round{upload})
			if err != nil {
				t.Fatal(err)
			}

			after := readStoredRound(t, s, a.SeriesKey, base.Unix())
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("stored round changed:\nbefore=%+v\nafter=%+v", before, after)
			}
			pendingAfter, ok := readPendingRowState(t, s, a.SeriesKey, base.Unix())
			if tc.wantConflict {
				if len(res.Inserted) != 0 || res.Duplicates != 0 || len(res.Rejected) != 1 {
					t.Fatalf("conflict ingest: %+v", res)
				}
				rej := res.Rejected[0]
				if rej.Reason != RejectConflict || rej.SeriesKey != a.SeriesKey || rej.ScheduledAt.Unix() != base.Unix() {
					t.Fatalf("conflict rejection = %+v", rej)
				}
				if !ok || pendingAfter != pendingBefore {
					t.Fatalf("conflict touched alert_pending: before=%+v after=%+v ok=%v",
						pendingBefore, pendingAfter, ok)
				}
				// A conflict must not create a queue row when none exists.
				if _, err := s.db.ExecContext(ctx, `
					DELETE FROM alert_pending
					WHERE series_id=(SELECT id FROM series WHERE series_key=?) AND scheduled_at=?`,
					a.SeriesKey, base.Unix()); err != nil {
					t.Fatal(err)
				}
				res, err = s.IngestRounds(ctx, []model.Round{upload})
				if err != nil {
					t.Fatal(err)
				}
				if res.Duplicates != 0 || len(res.Rejected) != 1 || res.Rejected[0].Reason != RejectConflict {
					t.Fatalf("second conflict ingest: %+v", res)
				}
				if _, ok := readPendingRowState(t, s, a.SeriesKey, base.Unix()); ok {
					t.Fatal("conflict created an alert_pending row")
				}
				return
			}
			if len(res.Inserted) != 0 || res.Duplicates != tc.wantDuplicates || len(res.Rejected) != 0 {
				t.Fatalf("duplicate ingest: %+v", res)
			}
			wantPending := pendingRowState{Attempts: 0, Next: 0, LastErr: "", Gen: 8}
			if !ok || pendingAfter != wantPending {
				t.Fatalf("duplicate did not refresh alert_pending: got=%+v ok=%v want=%+v",
					pendingAfter, ok, wantPending)
			}
		})
	}
}

func TestIngestBatchesAlertPendingUpserts(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base)
	const count = 205
	assignments := make([]model.Assignment, count)
	rounds := make([]model.Round, count)
	for i := range count {
		a := testAssignment(fmt.Sprintf("target-%03d", i), "https", "192.0.2.1")
		assignments[i] = a
		rounds[i] = roundAt(a, base, 3, 3, 1000, 2000, 2100, 3000, 500)
	}
	if err := s.RegisterAssignments(ctx, assignments); err != nil {
		t.Fatal(err)
	}
	res, err := s.IngestRounds(ctx, rounds)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != count || res.Duplicates != 0 || len(res.Rejected) != 0 {
		t.Fatalf("initial batch ingest: %+v", res)
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE alert_pending SET attempts=2, next_attempt_at=12345,
			last_error='keep', generation=7`); err != nil {
		t.Fatal(err)
	}
	res, err = s.IngestRounds(ctx, rounds)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 0 || res.Duplicates != count || len(res.Rejected) != 0 {
		t.Fatalf("duplicate batch ingest: %+v", res)
	}
	var rows, badReset, maxGeneration int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*),
			COALESCE(SUM(CASE WHEN attempts!=0 OR next_attempt_at!=0 OR last_error!='' THEN 1 ELSE 0 END), 0),
			COALESCE(MAX(generation), 0)
		FROM alert_pending`).Scan(&rows, &badReset, &maxGeneration); err != nil {
		t.Fatal(err)
	}
	if rows != count || badReset != 0 || maxGeneration != 8 {
		t.Fatalf("pending rows=%d badReset=%d maxGeneration=%d", rows, badReset, maxGeneration)
	}
}

func TestIngestBatchClassifiesDuplicateAndConflict(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := testStore(t, Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}, base)
	assignments := make([]model.Assignment, 5)
	for i := range assignments {
		assignments[i] = testAssignment(fmt.Sprintf("target-%02d", i), "https", "192.0.2.1")
	}
	if err := s.RegisterAssignments(ctx, assignments); err != nil {
		t.Fatal(err)
	}
	a := assignments[0]
	rounds := []model.Round{
		roundAt(a, base, 3, 3, 11000, 13000, 14000, 18000, 2000),
		roundAt(assignments[1], base, 3, 3, 11000, 13000, 14000, 18000, 2000),
		roundAt(assignments[2], base, 3, 3, 11000, 13000, 14000, 18000, 2000),
		roundAt(a, base, 3, 3, 11000, 13000, 14000, 18000, 2000),
		roundAt(assignments[3], base, 3, 3, 11000, 13000, 14000, 18000, 2000),
		roundAt(a, base, 3, 3, 11000, 13000, 15000, 18000, 2000),
		roundAt(assignments[4], base, 3, 3, 11000, 13000, 14000, 18000, 2000),
	}
	res, err := s.IngestRounds(ctx, rounds)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Inserted) != 5 || res.Duplicates != 1 || len(res.Rejected) != 1 {
		t.Fatalf("mixed batch ingest: %+v", res)
	}
	if rej := res.Rejected[0]; rej.Reason != RejectConflict || rej.SeriesKey != a.SeriesKey {
		t.Fatalf("mixed batch rejection = %+v", rej)
	}
	var storedAvg float64
	if err := s.db.QueryRowContext(ctx, `
		SELECT r.rtt_avg_us FROM rounds r JOIN series s ON s.id=r.series_id
		WHERE s.series_key=? AND r.scheduled_at=?`, a.SeriesKey, base.Unix()).Scan(&storedAvg); err != nil {
		t.Fatal(err)
	}
	if storedAvg != 14000 {
		t.Fatalf("conflicting payload overwrote stored avg: %v", storedAvg)
	}
	var pendingRows, maxGeneration int64
	if err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(MAX(generation), 0) FROM alert_pending`).Scan(&pendingRows, &maxGeneration); err != nil {
		t.Fatal(err)
	}
	if pendingRows != 5 || maxGeneration != 1 {
		t.Fatalf("pending rows=%d maxGeneration=%d, want 5/1", pendingRows, maxGeneration)
	}
}

func TestCountRawRoundsBatchAcrossChunks(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := testStore(t, Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}, base)
	const count = 205
	assignments := make([]model.Assignment, count)
	rounds := make([]model.Round, 0, count*2)
	for i := range assignments {
		assignments[i] = testAssignment(fmt.Sprintf("target-%03d", i), "https", "192.0.2.1")
		rounds = append(rounds,
			roundAt(assignments[i], base, 2, 2, 1000, 1000, 1000, 1000, 0),
			roundAt(assignments[i], base.Add(5*time.Minute), 2, 2, 2000, 2000, 2000, 2000, 0),
		)
	}
	if err := s.RegisterAssignments(ctx, assignments); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, count)
	for _, a := range assignments {
		keys = append(keys, a.SeriesKey)
	}
	refs, _ := s.resolveSeries(keys)
	rollupKeys := make([]rollupKey, 0, count)
	for _, a := range assignments {
		rollupKeys = append(rollupKeys, rollupKey{seriesID: refs[a.SeriesKey].id, bucket: base.Unix()})
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	counts, err := countRawRoundsBatch(ctx, tx, rollupKeys, 300)
	if err != nil {
		t.Fatal(err)
	}
	if len(counts) != count {
		t.Fatalf("counted %d keys, want %d", len(counts), count)
	}
	for _, k := range rollupKeys {
		if counts[k] != 1 {
			t.Fatalf("raw count for series %d bucket %d = %d, want 1", k.seriesID, k.bucket, counts[k])
		}
	}
}

func TestRollupBatchRangeLookups(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := testStore(t, Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}, base)
	const total = 200
	assignments := make([]model.Assignment, total)
	rounds := make([]model.Round, total)
	keysBySeries := make([]string, total)
	for i := range assignments {
		assignments[i] = testAssignment(fmt.Sprintf("target-%03d", i), "https", "192.0.2.1")
		keysBySeries[i] = assignments[i].SeriesKey
		r := roundAt(assignments[i], base, 3, 3, 1000, 2000, 2000, 3000, 500)
		r.PingsUS = []uint32{1000, 2000, 3000}
		rounds[i] = r
	}
	if err := s.RegisterAssignments(ctx, assignments); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	refs, _ := s.resolveSeries(keysBySeries)
	all := make([]rollupKey, 0, total)
	for _, a := range assignments {
		all = append(all, rollupKey{seriesID: refs[a.SeriesKey].id, bucket: base.Unix()})
	}
	slices.SortFunc(all, compareRollupKeys)
	dense := append([]rollupKey(nil), all[:40]...)
	sparse := make([]rollupKey, 0, 40)
	for i := 0; i < total; i += 5 {
		sparse = append(sparse, all[i])
	}
	if _, _, _, ok := denseRollupRange(dense); !ok {
		t.Fatal("test setup: dense key set was not dense")
	}
	if _, _, _, ok := denseRollupRange(sparse); ok {
		t.Fatal("test setup: sparse key set was not sparse")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for name, keys := range map[string][]rollupKey{"dense": dense, "sparse": sparse} {
		existing, err := readRollupExistenceBatch(ctx, tx, "rollup_5m", keys)
		if err != nil {
			t.Fatalf("%s existence: %v", name, err)
		}
		if len(existing) != len(keys) {
			t.Fatalf("%s existence length = %d, want %d", name, len(existing), len(keys))
		}
		for i, ok := range existing {
			if !ok {
				t.Fatalf("%s existence[%d] = false, want true", name, i)
			}
		}
		states, err := readRollupRankStatesBatch(ctx, tx, "rollup_5m", keys)
		if err != nil {
			t.Fatalf("%s rank states: %v", name, err)
		}
		if len(states) != len(keys) {
			t.Fatalf("%s rank state length = %d, want %d", name, len(states), len(keys))
		}
		for i, st := range states {
			if !st.existed || !st.known || len(st.sums) != 3 || len(st.counts) != 3 {
				t.Fatalf("%s rank state[%d] = %+v, want three known rank vectors", name, i, st)
			}
			if st.sums[0] != 1000 || st.sums[2] != 3000 || st.counts[0] != 1 {
				t.Fatalf("%s rank state[%d] = %+v, want summed samples", name, i, st)
			}
		}
		counts, err := countRawRoundsBatch(ctx, tx, keys, 300)
		if err != nil {
			t.Fatalf("%s raw counts: %v", name, err)
		}
		if len(counts) != len(keys) {
			t.Fatalf("%s raw count map length = %d, want %d", name, len(counts), len(keys))
		}
		for _, k := range keys {
			if counts[k] != 1 {
				t.Fatalf("%s raw count for %+v = %d, want 1", name, k, counts[k])
			}
		}
	}
}

func TestIngestSkipAlertQueue(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := testStore(t, ret, base.Add(time.Hour))
	a := testAssignment("target-skip-alert-queue", "https", "192.0.2.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		return n
	}
	first := roundAt(a, base, 3, 3, 1000, 2000, 2000, 3000, 500)
	if res, err := s.IngestRoundsWithOptions(ctx, []model.Round{first},
		IngestOptions{SkipAlertQueue: true}); err != nil || len(res.Inserted) != 1 {
		t.Fatalf("skip-queue ingest: %+v err=%v", res, err)
	}
	if got := count("rounds"); got != 1 {
		t.Fatalf("rounds = %d, want 1", got)
	}
	if got := count("rollup_5m"); got != 1 {
		t.Fatalf("rollup_5m = %d, want 1", got)
	}
	if got := count("rollup_1h"); got != 1 {
		t.Fatalf("rollup_1h = %d, want 1", got)
	}
	if got := count("alert_pending"); got != 0 {
		t.Fatalf("alert_pending after skip-queue ingest = %d, want 0", got)
	}
	second := roundAt(a, base.Add(time.Minute), 3, 3, 1000, 2000, 2000, 3000, 500)
	if res, err := s.IngestRounds(ctx, []model.Round{second}); err != nil || len(res.Inserted) != 1 {
		t.Fatalf("queueing ingest: %+v err=%v", res, err)
	}
	if got := count("alert_pending"); got != 1 {
		t.Fatalf("alert_pending after normal ingest = %d, want 1", got)
	}
}
