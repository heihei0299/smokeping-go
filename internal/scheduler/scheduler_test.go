package scheduler

import (
	"context"
	"net"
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
