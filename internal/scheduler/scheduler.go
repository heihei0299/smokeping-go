// Package scheduler aligns measurement rounds, bounds concurrency, reloads the
// immutable assignment set, and dispatches results to a Handler.
package scheduler

import (
	"container/heap"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"log/slog"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/probe"
	"github.com/heihei0299/smokeping-go/internal/resolve"
)

// Handler receives completed target observations. Round is only called for
// non-infrastructure rounds. Infra is called for collector-local failures,
// which must not be stored as packet loss.
type Handler interface {
	Round(ctx context.Context, asg model.Assignment, round model.Round)
	Infra(ctx context.Context, asg model.Assignment, at time.Time, detail string)
}

// Stats is a point-in-time scheduler counter snapshot.
type Stats struct {
	Dispatched     int64
	Completed      int64
	Infrastructure int64
	SkippedOverlap int64
	HandlerErrors  int64
}

type job struct {
	asg       model.Assignment
	scheduled time.Time
}

type doneEvent struct {
	key string
}

type entry struct {
	asg       model.Assignment
	scheduled time.Time
	next      time.Time
}

type entryHeap []*entry

func (h entryHeap) Len() int           { return len(h) }
func (h entryHeap) Less(i, j int) bool { return h[i].next.Before(h[j].next) }
func (h entryHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *entryHeap) Push(x any)        { *h = append(*h, x.(*entry)) }
func (h *entryHeap) Pop() any {
	old := *h
	n := len(old)
	e := old[n-1]
	*h = old[:n-1]
	return e
}

// Scheduler runs the locally executed assignments.
type Scheduler struct {
	workers  int
	agentID  string
	resolver *resolve.Resolver
	handler  Handler
	logger   *slog.Logger

	now      func() time.Time
	newTimer func(time.Duration) *time.Timer

	updates chan []model.Assignment
	jobs    chan job
	done    chan doneEvent

	dispatched    atomic.Int64
	completed     atomic.Int64
	infra         atomic.Int64
	skipped       atomic.Int64
	handlerErrors atomic.Int64

	mu      sync.Mutex
	started bool
	cancel  context.CancelFunc
}

// New creates a scheduler. agentID is empty for the central process.
func New(workers int, agentID string, resolver *resolve.Resolver, handler Handler, logger *slog.Logger) *Scheduler {
	if workers < 1 {
		workers = 1
	}
	if resolver == nil {
		resolver = resolve.New(60 * time.Second)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Scheduler{
		workers:  workers,
		agentID:  agentID,
		resolver: resolver,
		handler:  handler,
		logger:   logger,
		now:      func() time.Time { return time.Now().UTC() },
		newTimer: func(d time.Duration) *time.Timer { return time.NewTimer(d) },
		updates:  make(chan []model.Assignment, 1),
		jobs:     make(chan job, workers),
		done:     make(chan doneEvent, workers),
	}
}

// SetClock replaces the wall clock used for tick alignment. It must be called
// before Run; the supplied function may read an atomic offset internally.
func (s *Scheduler) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// Update atomically replaces the scheduled assignment set. It wakes a running
// scheduler without waiting for the next tick.
func (s *Scheduler) Update(ctx context.Context, assignments []model.Assignment) error {
	copied := append([]model.Assignment(nil), assignments...)
	select {
	case s.updates <- copied:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Stats returns the scheduler counters.
func (s *Scheduler) Stats() Stats {
	return Stats{
		Dispatched:     s.dispatched.Load(),
		Completed:      s.completed.Load(),
		Infrastructure: s.infra.Load(),
		SkippedOverlap: s.skipped.Load(),
		HandlerErrors:  s.handlerErrors.Load(),
	}
}

// Run blocks until ctx is cancelled and all in-flight jobs have finished.
// The initial assignment set must be supplied through initial.
func (s *Scheduler) Run(ctx context.Context, initial []model.Assignment) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.cancel = cancel
	s.mu.Unlock()

	var wg sync.WaitGroup
	for i := 0; i < s.workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range s.jobs {
				if ctx.Err() != nil {
					continue
				}
				s.execute(ctx, j)
				select {
				case s.done <- doneEvent{key: j.asg.SeriesKey}:
				case <-ctx.Done():
				}
			}
		}()
	}

	now := s.now()
	h := make(entryHeap, 0, len(initial))
	running := make(map[string]bool)
	for _, a := range initial {
		if a.AgentID != s.agentID {
			continue
		}
		e := s.makeEntry(a, now)
		h = append(h, e)
	}
	heap.Init(&h)
	timer := s.newTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	stopTimer := func() {
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
	defer stopTimer()

	inFlight := 0
runLoop:
	for {
		now = s.now()
		// Apply completions before deciding whether a due series is still
		// running. This closes the race where a timer and completion become
		// ready together and a finished round would be skipped as an overlap.
		for {
			select {
			case d := <-s.done:
				delete(running, d.key)
				inFlight--
				continue
			default:
			}
			break
		}
		if inFlight < 0 {
			inFlight = 0
		}
		dispatched := 0
		for h.Len() > 0 && !h[0].next.After(now) {
			e := heap.Pop(&h).(*entry)
			interval := e.asg.Probe.Interval
			if interval <= 0 {
				interval = time.Minute
			}
			if running[e.asg.SeriesKey] {
				s.skipped.Add(1)
				e.scheduled = e.scheduled.Add(interval)
				e.next = s.dispatchAt(e)
				heap.Push(&h, e)
				continue
			}
			if inFlight >= s.workers {
				heap.Push(&h, e)
				break
			}
			running[e.asg.SeriesKey] = true
			inFlight++
			dispatched++
			s.dispatched.Add(1)
			s.jobs <- job{asg: e.asg, scheduled: e.scheduled}
			e.scheduled = e.scheduled.Add(interval)
			e.next = s.dispatchAt(e)
			heap.Push(&h, e)
		}
		_ = dispatched

		if ctx.Err() != nil {
			break
		}
		if h.Len() == 0 && inFlight == 0 {
			// No assignments. Keep the scheduler alive for Update calls.
			select {
			case <-ctx.Done():
				break runLoop
			case upd := <-s.updates:
				now = s.now()
				for _, a := range upd {
					if a.AgentID != s.agentID {
						continue
					}
					heap.Push(&h, s.makeEntry(a, now))
				}
			case d := <-s.done:
				delete(running, d.key)
				inFlight--
			}
			continue
		}

		var timerC <-chan time.Time
		if h.Len() > 0 && inFlight < s.workers {
			d := h[0].next.Sub(now)
			if d < 0 {
				d = 0
			}
			stopTimer()
			timer = s.newTimer(d)
			timerC = timer.C
		}
		select {
		case <-ctx.Done():
			stopTimer()
			goto shutdown
		case upd := <-s.updates:
			stopTimer()
			now = s.now()
			h = h[:0]
			for _, a := range upd {
				if a.AgentID != s.agentID {
					continue
				}
				heap.Push(&h, s.makeEntry(a, now))
			}
			heap.Init(&h)
		case <-timerC:
		case d := <-s.done:
			delete(running, d.key)
			inFlight--
			if inFlight < 0 {
				inFlight = 0
			}
		}
	}
shutdown:
	// Cancel is deferred; closing jobs lets workers exit. Stop dispatching
	// immediately so queued jobs are discarded by workers.
	close(s.jobs)
	wg.Wait()
	s.drainDone()
}

func (s *Scheduler) drainDone() {
	for {
		select {
		case <-s.done:
		default:
			return
		}
	}
}

func (s *Scheduler) safeExecute(ctx context.Context, asg model.Assignment, scheduled time.Time) (ex Execution) {
	defer func() {
		if r := recover(); r != nil {
			ex = Execution{Infra: true, Detail: "probe panic"}
		}
	}()
	return ExecuteRound(ctx, s.resolver, asg, scheduled)
}

func (s *Scheduler) makeEntry(a model.Assignment, now time.Time) *entry {
	interval := a.Probe.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	scheduled := nextTick(now, interval)
	e := &entry{asg: a, scheduled: scheduled}
	e.next = s.dispatchAt(e)
	return e
}

func (s *Scheduler) dispatchAt(e *entry) time.Time {
	interval := e.asg.Probe.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	maxJitter := interval / 10
	if maxJitter > 2*time.Second {
		maxJitter = 2 * time.Second
	}
	if maxJitter <= 0 {
		return e.scheduled
	}
	sum := sha256.Sum256([]byte(e.asg.SeriesKey + "\x00" + e.scheduled.Format(time.RFC3339Nano)))
	n := binary.BigEndian.Uint64(sum[:8])
	j := time.Duration(n % uint64(maxJitter))
	return e.scheduled.Add(j)
}

func nextTick(now time.Time, interval time.Duration) time.Time {
	if interval <= 0 {
		interval = time.Minute
	}
	n := now.UnixNano()
	iv := int64(interval)
	t := (n/iv + 1) * iv
	return time.Unix(0, t).UTC()
}

func (s *Scheduler) execute(ctx context.Context, j job) {
	defer func() {
		if r := recover(); r != nil {
			s.infra.Add(1)
			s.logger.Error("probe panic", "assignment", j.asg.SeriesKey, "panic", r)
			s.safeInfra(ctx, j.asg, j.scheduled, "probe panic")
		}
	}()
	done := s.safeExecute(ctx, j.asg, j.scheduled)
	s.completed.Add(1)
	if done.Infra {
		s.infra.Add(1)
		s.safeInfra(ctx, j.asg, j.scheduled, done.Detail)
		return
	}
	if s.handler != nil {
		func() {
			defer func() {
				if r := recover(); r != nil {
					s.handlerErrors.Add(1)
					s.logger.Error("round handler panic", "assignment", j.asg.SeriesKey, "panic", r)
				}
			}()
			s.handler.Round(ctx, j.asg, done.Round)
		}()
	}
}

func (s *Scheduler) safeInfra(ctx context.Context, asg model.Assignment, at time.Time, detail string) {
	if s.handler == nil {
		return
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				s.handlerErrors.Add(1)
				s.logger.Error("infra handler panic", "assignment", asg.SeriesKey, "panic", r)
			}
		}()
		s.handler.Infra(ctx, asg, at.UTC(), detail)
	}()
}

// Execution is the result of one round, including collector-local failures.
type Execution struct {
	Round  model.Round
	Infra  bool
	Detail string
}

// ExecuteRound resolves the target and performs exactly one measurement round.
// DNS resolution happens before RTT timing and DNS failures become loss, not
// infrastructure errors.
func ExecuteRound(ctx context.Context, res *resolve.Resolver, asg model.Assignment, scheduled time.Time) Execution {
	if res == nil {
		res = resolve.New(60 * time.Second)
	}
	p := asg.Probe
	nowFn := func() time.Time { return time.Now().UTC() }
	started := nowFn()
	samples := p.Samples
	if samples < 1 {
		samples = 1
	}
	base := model.Round{
		SeriesKey:   asg.SeriesKey,
		ScheduledAt: scheduled.UTC().Truncate(time.Second),
		Sent:        samples,
	}
	if ctx.Err() != nil {
		return Execution{Round: base, Infra: true, Detail: ctx.Err().Error()}
	}

	rctx, cancel := context.WithTimeout(ctx, p.Timeout)
	addr, err := res.Resolve(rctx, asg.Host, p.Family)
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			return Execution{Round: base, Infra: true, Detail: ctx.Err().Error()}
		}
		base.ReceivedAt = nowFn()
		base.Error = model.ErrorDNS
		base.DurationMS = time.Since(started).Milliseconds()
		return Execution{Round: base}
	}

	prober, err := probe.New(p.Type)
	if err != nil {
		return Execution{Round: base, Infra: true, Detail: err.Error()}
	}
	req := model.ProbeRequest{
		Host:         asg.Host,
		Family:       p.Family,
		Port:         p.Port,
		Mode:         p.Mode,
		Samples:      samples,
		Spacing:      p.Spacing,
		Timeout:      p.Timeout,
		PayloadSize:  p.PayloadSize,
		Resolved:     true,
		ResolvedIP:   addr.IP.String(),
		ResolvedZone: addr.Zone,
		ResolvedV6:   addr.V6,
	}
	out := prober.Measure(ctx, req)
	if ctx.Err() != nil || out.Infra {
		detail := out.ErrorDetail
		if detail == "" {
			detail = "collector infrastructure failure"
		}
		return Execution{Round: base, Infra: true, Detail: detail}
	}

	base.ReceivedAt = nowFn()
	base.DurationMS = time.Since(started).Milliseconds()
	base.Resolved = addr.String()
	base.Sent = out.Sent
	if base.Sent <= 0 {
		base.Sent = samples
	}
	base.Received = out.Received
	if base.Received < 0 {
		base.Received = 0
	}
	if base.Received > base.Sent {
		base.Received = base.Sent
	}
	base.Error = out.Error
	applyRTTStats(&base, out.RTTs)
	return Execution{Round: base}
}

func applyRTTStats(r *model.Round, rtts []time.Duration) {
	if len(rtts) == 0 {
		return
	}
	vals := make([]float64, 0, len(rtts))
	for _, d := range rtts {
		us := float64(d) / float64(time.Microsecond)
		if us < 0 {
			us = 0
		}
		vals = append(vals, us)
	}
	sort.Float64s(vals)
	r.RTTMinUS = vals[0]
	r.RTTMaxUS = vals[len(vals)-1]
	var sum float64
	for _, v := range vals {
		sum += v
	}
	r.RTTAvgUS = sum / float64(len(vals))
	mid := len(vals) / 2
	if len(vals)%2 == 1 {
		r.RTTMedianUS = vals[mid]
	} else {
		r.RTTMedianUS = (vals[mid-1] + vals[mid]) / 2
	}
	var sq float64
	for _, v := range vals {
		d := v - r.RTTAvgUS
		sq += d * d
	}
	r.RTTStddevUS = math.Sqrt(sq / float64(len(vals)))
}
