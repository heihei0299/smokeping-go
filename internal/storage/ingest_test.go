package storage

import (
	"context"
	"database/sql"
	"errors"
	"reflect"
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
