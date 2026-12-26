package scheduler

import (
	"container/heap"
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/resolve"
)

type testHandler struct {
	rounds  chan model.Round
	started chan struct{}
	block   bool
	infra   chan string
}

func (h *testHandler) Round(ctx context.Context, asg model.Assignment, r model.Round) {
	if h.started != nil {
		select {
		case h.started <- struct{}{}:
		default:
		}
	}
	if h.block {
		<-ctx.Done()
		return
	}
	select {
	case h.rounds <- r:
	case <-ctx.Done():
	}
}

func (h *testHandler) Infra(_ context.Context, _ model.Assignment, _ time.Time, detail string) {
	if h.infra != nil {
		select {
		case h.infra <- detail:
		default:
		}
	}
}

func localTCPAssignment(key string, port int, interval time.Duration) model.Assignment {
	target := model.TargetSpec{ID: "target", Title: "Target", Group: "Test", Host: "127.0.0.1", Probes: []string{"tcp"}}
	ps := model.ProbeSpec{
		Name: "tcp", Type: model.ProbeTCP, Family: model.FamilyIPv4,
		Samples: 1, Spacing: 100 * time.Millisecond, Timeout: 300 * time.Millisecond,
		Interval: interval, PayloadSize: 56, Port: port,
	}
	a := model.AssignmentFor(target, ps)
	a.SeriesKey = key
	return a
}

func startTCPTarget(t *testing.T) (int, func()) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, func() { _ = ln.Close() }
}

func TestRunWithNoAssignmentsShutsDown(t *testing.T) {
	s := New(2, "", nil, &testHandler{}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx, nil)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler with no assignments did not exit after cancellation (busy loop/deadlock)")
	}
}

func TestDispatchUpdateAndCancel(t *testing.T) {
	port, closeTarget := startTCPTarget(t)
	defer closeTarget()
	handler := &testHandler{rounds: make(chan model.Round, 8), infra: make(chan string, 2)}
	s := New(2, "", resolve.New(60*time.Second), handler, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx, []model.Assignment{localTCPAssignment("first", port, 400*time.Millisecond)})
		close(done)
	}()

	var first model.Round
	select {
	case first = <-handler.rounds:
	case detail := <-handler.infra:
		cancel()
		t.Fatalf("unexpected infrastructure failure: %s", detail)
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("first round was not dispatched")
	}
	if first.SeriesKey != "first" || first.Sent != 1 || first.Received != 1 || first.Error != "" {
		cancel()
		t.Fatalf("unexpected round: %+v", first)
	}
	if first.ScheduledAt.Nanosecond() != 0 {
		cancel()
		t.Fatalf("round timestamp was not truncated to seconds: %v", first.ScheduledAt)
	}

	uctx, ucancel := context.WithTimeout(context.Background(), time.Second)
	if err := s.Update(uctx, nil); err != nil {
		ucancel()
		cancel()
		t.Fatalf("update empty: %v", err)
	}
	ucancel()
	// Ensure no new round for the removed assignment.
	select {
	case r := <-handler.rounds:
		cancel()
		t.Fatalf("removed assignment still produced a round: %+v", r)
	case <-time.After(700 * time.Millisecond):
	}

	uctx, ucancel = context.WithTimeout(context.Background(), time.Second)
	if err := s.Update(uctx, []model.Assignment{localTCPAssignment("second", port, 400*time.Millisecond)}); err != nil {
		ucancel()
		cancel()
		t.Fatalf("update new assignment: %v", err)
	}
	ucancel()
	select {
	case r := <-handler.rounds:
		if r.SeriesKey != "second" || r.Received != 1 {
			cancel()
			t.Fatalf("unexpected replacement round: %+v", r)
		}
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("replacement assignment was not dispatched")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not shut down")
	}
}

func TestCancelDuringBlockedHandlerDoesNotDeadlock(t *testing.T) {
	port, closeTarget := startTCPTarget(t)
	defer closeTarget()
	handler := &testHandler{started: make(chan struct{}, 1), block: true}
	s := New(2, "", nil, handler, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		s.Run(ctx, []model.Assignment{localTCPAssignment("block", port, 100*time.Millisecond)})
		close(done)
	}()
	select {
	case <-handler.started:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("handler was not called")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduler deadlocked while shutting down a blocked handler")
	}
}

func TestNextTickAndDeterministicJitter(t *testing.T) {
	now := time.Unix(100, 500_000_000).UTC()
	got := nextTick(now, 5*time.Second)
	want := time.Unix(105, 0).UTC()
	if !got.Equal(want) {
		t.Fatalf("nextTick = %v, want %v", got, want)
	}
	exact := time.Unix(105, 0).UTC()
	if got := nextTick(exact, 5*time.Second); !got.Equal(time.Unix(110, 0).UTC()) {
		t.Fatalf("nextTick at exact boundary = %v", got)
	}
	port, closeTarget := startTCPTarget(t)
	defer closeTarget()
	s := New(1, "", nil, &testHandler{}, nil)
	a := localTCPAssignment("key", port, time.Hour)
	e := &entry{asg: a, scheduled: exact}
	j1 := s.dispatchAt(e)
	j2 := s.dispatchAt(e)
	if !j1.Equal(j2) {
		t.Fatalf("jitter is not deterministic: %v vs %v", j1, j2)
	}
	if j1.Before(exact) || j1.Sub(exact) >= 2*time.Second {
		t.Fatalf("jitter out of range: %v", j1.Sub(exact))
	}
}

func TestUpdatePreservesPendingTickOnlyForUnchangedAssignments(t *testing.T) {
	s := New(1, "", nil, &testHandler{}, nil)
	a := localTCPAssignment("keep", 1, 10*time.Second)
	scheduled := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	pending := &entry{asg: a, scheduled: scheduled, next: scheduled.Add(500 * time.Millisecond)}
	h := entryHeap{pending}
	heap.Init(&h)
	now := scheduled.Add(100 * time.Millisecond) // after boundary, before jitter

	s.applyUpdate(&h, updateRequest{assignments: []model.Assignment{a}}, now)
	if len(h) != 1 || h[0] != pending {
		t.Fatalf("unchanged assignment replaced its pending entry: %+v", h)
	}
	if !h[0].scheduled.Equal(scheduled) || !h[0].next.Equal(scheduled.Add(500*time.Millisecond)) {
		t.Fatalf("pending tick was moved: scheduled=%v next=%v", h[0].scheduled, h[0].next)
	}

	changed := a
	changed.TargetTitle = "changed"
	s.applyUpdate(&h, updateRequest{assignments: []model.Assignment{changed}}, now)
	if len(h) != 1 || h[0] == pending || h[0].asg != changed {
		t.Fatalf("changed assignment was not re-armed: %+v", h)
	}
	if !h[0].scheduled.Equal(nextTick(now, 10*time.Second)) {
		t.Fatalf("changed scheduled = %v", h[0].scheduled)
	}

	// An explicit clock realignment must re-arm a future pending tick for an
	// unchanged assignment. An already-due tick is covered separately and is
	// preserved once to avoid losing it on a forward clock jump.
	future := scheduled.Add(10 * time.Second)
	rearmed := &entry{asg: changed, scheduled: future, next: future.Add(500 * time.Millisecond)}
	h = entryHeap{rearmed}
	heap.Init(&h)
	s.applyUpdate(&h, updateRequest{assignments: []model.Assignment{changed}, realign: true}, now)
	if len(h) != 1 || h[0] == rearmed {
		t.Fatalf("realign did not rebuild entry: %+v", h)
	}
	if !h[0].scheduled.Equal(nextTick(now, 10*time.Second)) {
		t.Fatalf("realigned scheduled = %v", h[0].scheduled)
	}
}

func TestRealignClampsRollbackToFirstUndispatchedTick(t *testing.T) {
	s := New(1, "", nil, &testHandler{}, nil)
	a := localTCPAssignment("rollback", 1, 10*time.Second)
	dispatched := time.Date(2026, 1, 1, 10, 0, 10, 0, time.UTC)
	s.lastScheduled[a.SeriesKey] = dispatched
	pending := dispatched.Add(10 * time.Second)
	old := &entry{asg: a, scheduled: pending, next: pending}
	h := entryHeap{old}
	heap.Init(&h)

	now := time.Date(2026, 1, 1, 9, 30, 0, 0, time.UTC) // large clock rollback
	s.applyUpdate(&h, updateRequest{assignments: []model.Assignment{a}, realign: true}, now)
	if len(h) != 1 {
		t.Fatalf("realign heap length = %d", len(h))
	}
	if !h[0].scheduled.After(dispatched) {
		t.Fatalf("realign reused dispatched scheduled_at: %v <= %v", h[0].scheduled, dispatched)
	}
	if want := dispatched.Add(10 * time.Second); !h[0].scheduled.Equal(want) {
		t.Fatalf("clamped scheduled_at = %v, want %v", h[0].scheduled, want)
	}
	if h[0].reanchor {
		t.Fatal("future pending entry should not keep a due-tick reanchor marker")
	}
}

func TestRealignPreservesDuePendingTickThenReanchors(t *testing.T) {
	s := New(1, "", nil, &testHandler{}, nil)
	a := localTCPAssignment("forward", 1, 10*time.Second)
	last := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	due := last.Add(10 * time.Second)
	now := time.Date(2026, 1, 1, 10, 1, 0, 0, time.UTC) // clock jumped past due tick
	s.lastScheduled[a.SeriesKey] = last
	jittered := due.Add(500 * time.Millisecond)
	old := &entry{asg: a, scheduled: due, next: jittered}
	h := entryHeap{old}
	heap.Init(&h)

	s.applyUpdate(&h, updateRequest{assignments: []model.Assignment{a}, realign: true}, now)
	if len(h) != 1 || h[0] != old {
		t.Fatalf("due pending tick was not preserved: %+v", h)
	}
	if !h[0].reanchor || !h[0].scheduled.Equal(due) || !h[0].next.Equal(jittered) {
		t.Fatalf("preserved due tick changed: %+v", h[0])
	}

	// Simulate dispatch of the preserved tick and check the following phase.
	s.lastScheduled[a.SeriesKey] = due
	s.advanceAfterDispatch(h[0], now)
	if want := nextTick(now, 10*time.Second); !h[0].scheduled.Equal(want) {
		t.Fatalf("post-realign scheduled_at = %v, want %v", h[0].scheduled, want)
	}
	if h[0].reanchor {
		t.Fatal("reanchor marker was not cleared after dispatch")
	}
}

func TestRealignDiscardsFuturePendingTick(t *testing.T) {
	s := New(1, "", nil, &testHandler{}, nil)
	a := localTCPAssignment("future", 1, 10*time.Second)
	last := time.Date(2026, 1, 1, 10, 0, 10, 0, time.UTC)
	future := last.Add(10 * time.Second)
	s.lastScheduled[a.SeriesKey] = last
	old := &entry{asg: a, scheduled: future, next: future}
	h := entryHeap{old}
	heap.Init(&h)

	now := last.Add(-5 * time.Second) // rollback; future tick not due yet
	s.applyUpdate(&h, updateRequest{assignments: []model.Assignment{a}, realign: true}, now)
	if len(h) != 1 || h[0] == old {
		t.Fatalf("future pending tick was not rebuilt: %+v", h)
	}
	if !h[0].scheduled.After(last) {
		t.Fatalf("rebuilt tick does not advance past last dispatch: %v", h[0].scheduled)
	}
}

func TestApplyUpdatePrunesLastScheduledForRemovedSeries(t *testing.T) {
	s := New(1, "", nil, &testHandler{}, nil)
	keep := localTCPAssignment("keep", 1, time.Second)
	gone := localTCPAssignment("gone", 1, time.Second)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.lastScheduled[keep.SeriesKey] = base
	s.lastScheduled[gone.SeriesKey] = base

	h := entryHeap{}
	s.applyUpdate(&h, updateRequest{assignments: []model.Assignment{keep}}, base.Add(time.Second))
	if _, ok := s.lastScheduled[keep.SeriesKey]; !ok {
		t.Fatal("active series lost its lastScheduled record")
	}
	if _, ok := s.lastScheduled[gone.SeriesKey]; ok {
		t.Fatal("removed series kept its lastScheduled record")
	}

	h = nil
	s.applyUpdate(&h, updateRequest{assignments: nil}, base.Add(2*time.Second))
	if len(s.lastScheduled) != 0 {
		t.Fatalf("empty update kept lastScheduled records: %+v", s.lastScheduled)
	}
}

type zeroAttemptProber struct{}

func (zeroAttemptProber) Measure(context.Context, model.ProbeRequest) model.Outcome {
	return model.Outcome{Sent: 0, Received: 0, Error: model.ErrorTimeout}
}

func TestZeroAttemptOutcomeIsInfraNotPacketLoss(t *testing.T) {
	asg := localTCPAssignment("zero", 1, time.Second)
	exec := executeRoundWithProber(
		context.Background(),
		resolve.New(time.Second),
		asg,
		time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		func(string) (model.Prober, error) { return zeroAttemptProber{}, nil },
	)
	if !exec.Infra {
		t.Fatalf("zero-attempt round was not marked infra: %+v", exec)
	}
	if exec.Round.Sent != 0 {
		t.Fatalf("zero-attempt round fabricated Sent=%d", exec.Round.Sent)
	}
	if !strings.Contains(exec.Detail, "no probe attempts") || !strings.Contains(exec.Detail, model.ErrorTimeout) {
		t.Fatalf("zero-attempt detail = %q", exec.Detail)
	}
}

func TestExpiredContextComputesNoSentSamples(t *testing.T) {
	asg := localTCPAssignment("expired", 1, time.Second)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	exec := ExecuteRound(ctx, resolve.New(time.Second), asg, time.Now().UTC())
	if !exec.Infra {
		t.Fatalf("expired context should be infra: %+v", exec)
	}
	if exec.Round.Sent != 0 {
		t.Fatalf("expired context fabricated Sent=%d", exec.Round.Sent)
	}
}

type fixedProber struct{}

func (fixedProber) Measure(context.Context, model.ProbeRequest) model.Outcome {
	return model.Outcome{Sent: 1, Received: 1, RTTs: []time.Duration{2 * time.Millisecond}}
}

func TestExecuteRoundRecordsStableResolvedSetAcrossRotation(t *testing.T) {
	res := &resolve.Resolver{
		TTL: time.Minute,
		Lookup: func(context.Context, string) ([]net.IPAddr, error) {
			return []net.IPAddr{
				{IP: net.ParseIP("192.0.2.2")},
				{IP: net.ParseIP("192.0.2.1")},
			}, nil
		},
	}
	asg := model.Assignment{
		SeriesKey: "multi",
		Host:      "example.test",
		Probe: model.ProbeSpec{
			Name: "ping", Type: model.ProbePing, Family: model.FamilyIPv4,
			Samples: 1, Timeout: time.Second, Interval: time.Minute,
		},
	}
	newProber := func(string) (model.Prober, error) { return fixedProber{}, nil }
	wantSet := []string{"192.0.2.1", "192.0.2.2"}
	for i, wantAddr := range []string{"192.0.2.2", "192.0.2.1"} {
		exec := executeRoundWithProber(context.Background(), res, asg,
			time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC), newProber)
		if exec.Infra {
			t.Fatalf("round %d marked infra: %s", i, exec.Detail)
		}
		if exec.Round.Resolved != wantAddr {
			t.Fatalf("round %d resolved = %q, want %q", i, exec.Round.Resolved, wantAddr)
		}
		if len(exec.Round.ResolvedSet) != len(wantSet) {
			t.Fatalf("round %d resolved set = %v, want %v", i, exec.Round.ResolvedSet, wantSet)
		}
		for j := range wantSet {
			if exec.Round.ResolvedSet[j] != wantSet[j] {
				t.Fatalf("round %d resolved set = %v, want %v", i, exec.Round.ResolvedSet, wantSet)
			}
		}
	}
}

func TestResolvedSetForFallsBackToSingleAddress(t *testing.T) {
	addr1 := resolve.Address{IP: net.ParseIP("192.0.2.1")}
	addr2 := resolve.Address{IP: net.ParseIP("192.0.2.2")}
	if got := resolvedSetFor(addr1, []resolve.Address{addr2, addr1}, nil); len(got) != 2 || got[0] != "192.0.2.1" || got[1] != "192.0.2.2" {
		t.Fatalf("successful set = %v", got)
	}
	if got := resolvedSetFor(addr1, []resolve.Address{addr2, addr1}, context.DeadlineExceeded); len(got) != 1 || got[0] != "192.0.2.1" {
		t.Fatalf("fallback set = %v, want single resolved address", got)
	}
	if got := resolvedSetFor(addr1, nil, nil); len(got) != 1 || got[0] != "192.0.2.1" {
		t.Fatalf("empty set fallback = %v, want single resolved address", got)
	}
	if got := resolvedSetFor(resolve.Address{}, nil, context.DeadlineExceeded); got != nil {
		t.Fatalf("no address fallback = %v, want nil", got)
	}
}
