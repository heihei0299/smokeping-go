package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/model"
)

type fakeScheduler struct {
	mu           sync.Mutex
	updates      int
	realigns     int
	failUpdates  int
	failRealigns int
}

func (f *fakeScheduler) Run(context.Context, []model.Assignment) {}

func (f *fakeScheduler) Update(context.Context, []model.Assignment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updates++
	if f.failUpdates > 0 {
		f.failUpdates--
		return errors.New("update failed")
	}
	return nil
}

func (f *fakeScheduler) Realign(context.Context, []model.Assignment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.realigns++
	if f.failRealigns > 0 {
		f.failRealigns--
		return errors.New("realign failed")
	}
	return nil
}

func (f *fakeScheduler) counts() (updates, realigns int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.updates, f.realigns
}

func (f *fakeScheduler) setFailRealign(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failRealigns = n
}

func testAgentAssignment() model.Assignment {
	target := model.TargetSpec{
		ID: "target", Title: "Target", Group: "Test",
		Host: "127.0.0.1", Probes: []string{"tcp"}, Agent: "edge1",
	}
	probe := model.ProbeSpec{
		Name: "tcp", Type: model.ProbeTCP, Family: model.FamilyIPv4,
		Samples: 1, Spacing: time.Millisecond, Timeout: 100 * time.Millisecond,
		Interval: time.Second, PayloadSize: 56, Port: 80,
	}
	return model.AssignmentFor(target, probe)
}

func TestApplyAssignmentsCommitsOnlyAfterSchedulerSuccess(t *testing.T) {
	c := testClient()
	f := &fakeScheduler{failUpdates: 1}
	c.sched = f
	a := testAgentAssignment()
	ctx := context.Background()

	if err := c.applyAssignmentsMode(ctx, []model.Assignment{a}, false); err == nil {
		t.Fatal("expected scheduler update failure")
	}
	if len(c.assigned) != 0 {
		t.Fatalf("failed update committed assignments: %+v", c.assigned)
	}
	if updates, _ := f.counts(); updates != 1 {
		t.Fatalf("update calls = %d, want 1", updates)
	}

	if err := c.applyAssignmentsMode(ctx, []model.Assignment{a}, false); err != nil {
		t.Fatalf("retry update: %v", err)
	}
	if !assignmentsEqual(c.assigned, []model.Assignment{a}) {
		t.Fatalf("retry did not commit assignments: %+v", c.assigned)
	}
	if updates, _ := f.counts(); updates != 2 {
		t.Fatalf("retry update calls = %d, want 2", updates)
	}

	f.setFailRealign(1)
	if err := c.applyAssignmentsMode(ctx, []model.Assignment{a}, true); err == nil {
		t.Fatal("expected scheduler realign failure")
	}
	if _, realigns := f.counts(); realigns != 1 {
		t.Fatalf("realign calls = %d, want 1", realigns)
	}
	if err := c.applyAssignmentsMode(ctx, []model.Assignment{a}, true); err != nil {
		t.Fatalf("retry realign: %v", err)
	}
	if _, realigns := f.counts(); realigns != 2 {
		t.Fatalf("retry realign calls = %d, want 2", realigns)
	}
}

func TestSyncOnceRetainsPendingRealignAcrossBatchFailure(t *testing.T) {
	sp, err := openSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sp.Close() })

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 2 {
			http.Error(w, "second batch failed", http.StatusInternalServerError)
			return
		}
		t2 := time.Now().UTC().Add(time.Second)
		t3 := t2.Add(time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(agentproto.SyncResponse{
			Protocol:         agentproto.ProtocolVersion,
			ServerTime:       t2,
			ServerReceivedAt: t2,
			ServerSentAt:     t3,
		})
	}))
	defer srv.Close()

	f := &fakeScheduler{}
	c := testClient()
	c.cfg.ServerURL = srv.URL
	c.cfg.Token = "test-token"
	c.version = "test"
	c.spool = sp
	c.http = srv.Client()
	c.sched = f

	payload, err := json.Marshal(agentproto.Round{SeriesKey: "series", ScheduledAt: time.Now().UTC()})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < agentproto.MaxRoundsPerSync+1; i++ {
		if err := sp.add(context.Background(), string(payload), time.Now()); err != nil {
			t.Fatalf("add spool row %d: %v", i, err)
		}
	}

	ctx := context.Background()
	if err := c.syncOnce(ctx); err == nil {
		t.Fatal("expected second batch failure")
	}
	if !c.realignPending {
		t.Fatal("realign request was lost after batch failure")
	}
	if _, realigns := f.counts(); realigns != 0 {
		t.Fatalf("realign called before a complete sync: %d", realigns)
	}
	if remaining, err := sp.count(ctx); err != nil || remaining != 1 {
		t.Fatalf("spool after failed batch = (%d, %v), want (1, nil)", remaining, err)
	}

	if err := c.syncOnce(ctx); err != nil {
		t.Fatalf("retry sync: %v", err)
	}
	if c.realignPending {
		t.Fatal("realign request was not cleared after successful apply")
	}
	if _, realigns := f.counts(); realigns != 1 {
		t.Fatalf("retry realign calls = %d, want 1", realigns)
	}
	if remaining, err := sp.count(ctx); err != nil || remaining != 0 {
		t.Fatalf("spool after retry = (%d, %v), want (0, nil)", remaining, err)
	}
}

func TestPendingRealignSurvivesApplyFailure(t *testing.T) {
	sp, err := openSpool(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sp.Close() })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(agentproto.SyncResponse{Protocol: agentproto.ProtocolVersion})
	}))
	defer srv.Close()

	f := &fakeScheduler{failRealigns: 1}
	c := testClient()
	c.cfg.ServerURL = srv.URL
	c.cfg.Token = "test-token"
	c.version = "test"
	c.spool = sp
	c.http = srv.Client()
	c.sched = f
	c.realignPending = true

	ctx := context.Background()
	if err := c.syncOnce(ctx); err == nil {
		t.Fatal("expected realign apply failure")
	}
	if !c.realignPending {
		t.Fatal("realign request was lost after apply failure")
	}
	if err := c.syncOnce(ctx); err != nil {
		t.Fatalf("retry sync: %v", err)
	}
	if c.realignPending {
		t.Fatal("realign request was not cleared after successful retry")
	}
	if _, realigns := f.counts(); realigns != 2 {
		t.Fatalf("realign calls = %d, want 2", realigns)
	}
}
