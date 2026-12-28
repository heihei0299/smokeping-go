package storage

import (
	"context"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// The read revision must advance for every mutation the read-only web views
// can observe, stay put for a duplicate upload, and report the store as
// unavailable after Close.
func TestReadRevisionTracksReadVisibleMutations(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	s := testStore(t, testRetention(), base)
	a := testAssignment("target", "https", "192.0.2.1")
	revision := func() uint64 {
		t.Helper()
		v, ok := s.ReadRevision()
		if !ok {
			t.Fatal("open store reported no revision")
		}
		return v
	}
	expectAdvance := func(what string, prev uint64) uint64 {
		t.Helper()
		next := revision()
		if next <= prev {
			t.Fatalf("%s: revision %d did not advance past %d", what, next, prev)
		}
		return next
	}

	prev := revision()
	if err := s.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	prev = expectAdvance("register assignments", prev)

	round := roundAt(a, base, 2, 2, 1000, 1000, 1000, 1000, 0)
	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	prev = expectAdvance("ingest", prev)

	if _, err := s.IngestRounds(ctx, []model.Round{round}); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != prev {
		t.Fatalf("duplicate upload moved revision from %d to %d", prev, got)
	}

	state := AlertState{RuleName: "rule", SeriesKey: a.SeriesKey, State: "firing", Since: base.Unix(), UpdatedAt: base.Unix()}
	msg := OutboxMessage{DedupeKey: "k1", Notifier: "hook", Event: "firing", Payload: "{}", CreatedAt: base.Unix()}
	if applied, err := s.SaveAlertEvaluation(ctx, "rule", a.SeriesKey, 100, &state, []OutboxMessage{msg}); err != nil || !applied {
		t.Fatalf("save alert evaluation: applied=%v err=%v", applied, err)
	}
	prev = expectAdvance("save alert evaluation", prev)

	state2 := AlertState{RuleName: "rule2", SeriesKey: a.SeriesKey, State: "ok", Since: base.Unix(), UpdatedAt: base.Unix()}
	msg2 := OutboxMessage{DedupeKey: "k2", Notifier: "hook", Event: "resolved", Payload: "{}", CreatedAt: base.Unix()}
	if err := s.SaveAlertStateAndOutbox(ctx, state2, []OutboxMessage{msg2}); err != nil {
		t.Fatal(err)
	}
	prev = expectAdvance("save alert state and outbox", prev)

	records, err := s.ListOutbox(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 {
		t.Fatalf("outbox records = %d, want 2", len(records))
	}
	if err := s.MarkOutboxDelivered(ctx, records[0].ID, base); err != nil {
		t.Fatal(err)
	}
	prev = expectAdvance("mark outbox delivered", prev)
	if err := s.RetryOutbox(ctx, records[1].ID, 1, base.Add(time.Minute), "retry"); err != nil {
		t.Fatal(err)
	}
	prev = expectAdvance("retry outbox", prev)
	if err := s.FailOutbox(ctx, records[1].ID, 2, "failed"); err != nil {
		t.Fatal(err)
	}
	prev = expectAdvance("fail outbox", prev)

	pruned, err := s.PruneAlertStates(ctx, map[string]bool{}, map[string]bool{})
	if err != nil {
		t.Fatal(err)
	}
	if pruned == 0 {
		t.Fatal("prune deleted no alert state")
	}
	prev = expectAdvance("prune alert states", prev)

	s.SetClock(func() time.Time { return base.Add(60 * 24 * time.Hour) })
	stats, err := s.Maintain(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.RawDeleted+stats.Rollup5mDel+stats.Rollup1hDel == 0 {
		t.Fatalf("maintenance deleted nothing: %+v", stats)
	}
	expectAdvance("maintenance retention", prev)

	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ReadRevision(); ok {
		t.Fatal("closed store still reports a revision")
	}
}
