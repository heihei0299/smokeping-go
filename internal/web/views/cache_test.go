package views

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// revisionedFakeStore adds a store revision to the counting fake, matching
// the read-revision contract the real store implements.
type revisionedFakeStore struct {
	*fakeStore
	revision atomic.Uint64
	closed   atomic.Bool
}

func (s *revisionedFakeStore) ReadRevision() (uint64, bool) {
	if s.closed.Load() {
		return 0, false
	}
	return s.revision.Load(), true
}

func fakeCounts(f *fakeStore) (statuses, alerts, targetStatuses, seriesAlerts int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusCalls, f.alertCalls, f.targetStatusCalls, f.seriesAlertCalls
}

func TestSharedViewsCachesReadsUntilRevisionChanges(t *testing.T) {
	rt := testSnapshot()
	store := &revisionedFakeStore{fakeStore: &fakeStore{}}
	b := New(store)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if _, _, err := b.SharedViews(ctx, rt); err != nil {
			t.Fatalf("SharedViews: %v", err)
		}
	}
	statuses, alerts, _, _ := fakeCounts(store.fakeStore)
	if statuses != 1 || alerts != 1 {
		t.Fatalf("store reads = statuses %d alerts %d, want 1 and 1", statuses, alerts)
	}

	store.revision.Add(1)
	if _, _, err := b.SharedViews(ctx, rt); err != nil {
		t.Fatalf("SharedViews after revision: %v", err)
	}
	statuses, alerts, _, _ = fakeCounts(store.fakeStore)
	if statuses != 2 || alerts != 2 {
		t.Fatalf("store reads after revision = statuses %d alerts %d, want 2 and 2", statuses, alerts)
	}

	// A closed store report must bypass the cache so the store error surfaces.
	store.closed.Store(true)
	if _, _, err := b.SharedViews(ctx, rt); err != nil {
		t.Fatalf("SharedViews with closed store: %v", err)
	}
	statuses, alerts, _, _ = fakeCounts(store.fakeStore)
	if statuses != 3 || alerts != 3 {
		t.Fatalf("store reads with closed store = statuses %d alerts %d, want 3 and 3", statuses, alerts)
	}
}

func TestTargetPageViewCachesInputsUntilRevisionChanges(t *testing.T) {
	rt := testSnapshot()
	store := &revisionedFakeStore{fakeStore: &fakeStore{}}
	b := New(store)
	ctx := context.Background()
	target := rt.Targets[0]
	for i := 0; i < 2; i++ {
		if _, _, err := b.TargetPageView(ctx, rt, target); err != nil {
			t.Fatalf("TargetPageView: %v", err)
		}
	}
	_, _, targetStatuses, seriesAlerts := fakeCounts(store.fakeStore)
	if targetStatuses != 1 || seriesAlerts != 1 {
		t.Fatalf("target reads = statuses %d alerts %d, want 1 and 1", targetStatuses, seriesAlerts)
	}
	store.revision.Add(1)
	if _, _, err := b.TargetPageView(ctx, rt, target); err != nil {
		t.Fatalf("TargetPageView after revision: %v", err)
	}
	_, _, targetStatuses, seriesAlerts = fakeCounts(store.fakeStore)
	if targetStatuses != 2 || seriesAlerts != 2 {
		t.Fatalf("target reads after revision = statuses %d alerts %d, want 2 and 2", targetStatuses, seriesAlerts)
	}
}

func TestBuilderCachesStayBounded(t *testing.T) {
	store := &revisionedFakeStore{fakeStore: &fakeStore{}}
	b := New(store)
	ctx := context.Background()
	for i := 0; i < maxStatusCacheEntries*3; i++ {
		if _, err := b.seriesStatuses(ctx, false, fmt.Sprintf("target-%03d", i)); err != nil {
			t.Fatalf("seriesStatuses: %v", err)
		}
	}
	for i := 0; i < maxTargetCacheEntries*3; i++ {
		if _, _, err := b.targetInputs(ctx, fmt.Sprintf("target-%03d", i)); err != nil {
			t.Fatalf("targetInputs: %v", err)
		}
	}
	b.inputMu.Lock()
	statuses, targets := len(b.statuses), len(b.targetCache)
	b.inputMu.Unlock()
	if statuses > maxStatusCacheEntries || targets > maxTargetCacheEntries {
		t.Fatalf("cache sizes = statuses %d targets %d, want <= %d and <= %d",
			statuses, targets, maxStatusCacheEntries, maxTargetCacheEntries)
	}
}

// AlertRecords uses the same revision-keyed caches for its full alert state
// and retired-inclusive status list.
func TestAlertRecordsReusesCachedReads(t *testing.T) {
	store := &revisionedFakeStore{fakeStore: &fakeStore{alerts: []model.AlertState{
		{RuleName: "r", SeriesKey: "s", State: model.AlertStateFiring, ValueJSON: "{}"},
	}}}
	b := New(store)
	ctx := context.Background()
	for i := 0; i < 2; i++ {
		if _, err := b.AlertRecords(ctx); err != nil {
			t.Fatalf("AlertRecords: %v", err)
		}
	}
	statuses, alerts, _, _ := fakeCounts(store.fakeStore)
	if statuses != 1 || alerts != 1 {
		t.Fatalf("AlertRecords reads = statuses %d alerts %d, want 1 and 1", statuses, alerts)
	}
}
