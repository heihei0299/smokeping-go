package storage

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func testRetention() Retention {
	return Retention{Raw: 48 * time.Hour, Rollup5m: 30 * 24 * time.Hour, Rollup1h: 365 * 24 * time.Hour}
}

// explainQueryPlan returns the joined detail lines of EXPLAIN QUERY PLAN for
// query with args.
func explainQueryPlan(t *testing.T, s *Store, query string, args ...any) string {
	t.Helper()
	rows, err := s.DB().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		lines = append(lines, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate query plan: %v", err)
	}
	return strings.Join(lines, "\n")
}

// The target detail page reads alert state by series key only. The primary
// key (rule_name, series_key) cannot be searched by series_key, so the
// dedicated index must serve that read instead of a full table scan.
func TestAlertStateSeriesIndexServesTargetAlertReads(t *testing.T) {
	s := testStore(t, testRetention(), time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	plan := explainQueryPlan(t, s, `
		SELECT rule_name, series_key, state, fail_count, ok_count, since,
			last_notified, updated_at, value_json
		FROM alert_state WHERE series_key IN (?,?)
		ORDER BY rule_name, series_key`, "series-a", "series-b")
	if !strings.Contains(plan, "alert_state_series_idx") {
		t.Fatalf("alert state lookup does not use alert_state_series_idx:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN alert_state") {
		t.Fatalf("alert state lookup scans alert_state:\n%s", plan)
	}
}

// A database created before the index existed gains it when opened again; the
// current schema statement runs CREATE INDEX IF NOT EXISTS on every Open.
func TestOpenAddsAlertStateSeriesIndexToExistingDatabase(t *testing.T) {
	path := t.TempDir() + "/existing.db"
	s, err := Open(path, testRetention())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := s.DB().ExecContext(context.Background(), `DROP INDEX alert_state_series_idx`); err != nil {
		t.Fatalf("drop index: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	reopened, err := Open(path, testRetention())
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	var count int
	if err := reopened.DB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM sqlite_master WHERE type='index' AND name='alert_state_series_idx'`).Scan(&count); err != nil {
		t.Fatalf("inspect index: %v", err)
	}
	if count != 1 {
		t.Fatalf("alert_state_series_idx count = %d, want 1", count)
	}
	plan := explainQueryPlan(t, reopened,
		`SELECT rule_name, series_key FROM alert_state WHERE series_key IN (?)`, "series-a")
	if !strings.Contains(plan, "alert_state_series_idx") {
		t.Fatalf("reopened database does not use alert_state_series_idx:\n%s", plan)
	}
}

// Open records planner statistics once tables have data and no statistics
// exist yet, so the query planner does not rely on defaults forever.
func TestOptimizeSchemaRecordsPlannerStatistics(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := testStore(t, testRetention(), base)
	a := testAssignment("target", "https", "192.0.2.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rounds := make([]model.Round, 200)
	for i := range rounds {
		rounds[i] = roundAt(a, base.Add(time.Duration(i-200)*time.Minute), 3, 3, 1000, 2000, 3000, 4000, 500)
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	if err := optimizeSchema(ctx, s.db); err != nil {
		t.Fatalf("optimize schema: %v", err)
	}
	var stats int
	if err := s.DB().QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_stat1 WHERE tbl='rounds'`).Scan(&stats); err != nil {
		t.Fatalf("sqlite_stat1: %v", err)
	}
	if stats == 0 {
		t.Fatal("optimizeSchema did not record planner statistics for rounds")
	}
}

// A passive checkpoint leaves the WAL file at its high-water size. Once the WAL
// exceeds the truncate threshold, maintenance truncates it so a long-running
// deployment does not keep a large WAL file forever.
func TestCheckpointWALTruncatesWALAboveThreshold(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/wal.db"
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s, err := Open(path, testRetention())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	s.SetClock(func() time.Time { return base })
	a := testAssignment("target", "https", "192.0.2.1")
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rounds := make([]model.Round, 200)
	for i := range rounds {
		rounds[i] = roundAt(a, base.Add(time.Duration(i-200)*time.Minute), 3, 3, 1000, 2000, 3000, 4000, 500)
	}
	if _, err := s.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	previous := walTruncateThresholdPages
	walTruncateThresholdPages = 1
	defer func() { walTruncateThresholdPages = previous }()
	s.checkpointWAL(ctx)
	info, err := os.Stat(path + "-wal")
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("stat wal: %v", err)
	}
	if err == nil && info.Size() != 0 {
		t.Fatalf("wal size after truncate = %d, want 0", info.Size())
	}
}
