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

type updateRequest struct {
	assignments []model.Assignment
	realign     bool
}

type entry struct {
	asg       model.Assignment
	scheduled time.Time
	next      time.Time
	reanchor  bool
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

	updates chan updateRequest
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

	// lastScheduled is owned by the scheduler loop. It records the newest
	// scheduled_at already dispatched for each series so a clock rollback
	// cannot reissue a timestamp that the server would deduplicate.
	lastScheduled map[string]time.Time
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
		workers:       workers,
		agentID:       agentID,
		resolver:      resolver,
		handler:       handler,
		logger:        logger,
		now:           func() time.Time { return time.Now().UTC() },
		newTimer:      func(d time.Duration) *time.Timer { return time.NewTimer(d) },
		updates:       make(chan updateRequest, 1),
		jobs:          make(chan job, workers),
		done:          make(chan doneEvent, workers),
		lastScheduled: make(map[string]time.Time),
	}
}

// SetClock replaces the wall clock used for tick alignment. It must be called
// before Run; the supplied function may read an atomic offset internally.
func (s *Scheduler) SetClock(now func() time.Time) {
	if now != nil {
		s.now = now
	}
}

// Update atomically replaces the scheduled assignment set. Entries whose
// assignment is unchanged keep their original scheduled/next times, including
// a due tick that is only waiting for its deterministic jitter delay. Only
// added or changed entries are armed against the current clock.
func (s *Scheduler) Update(ctx context.Context, assignments []model.Assignment) error {
	return s.sendUpdate(ctx, updateRequest{assignments: assignments})
}

// Realign replaces the scheduled set and re-arms every entry against the
// supplied clock. It is intended for explicit clock calibration where the
// schedule phase itself has changed, not for ordinary assignment sync.
func (s *Scheduler) Realign(ctx context.Context, assignments []model.Assignment) error {
	return s.sendUpdate(ctx, updateRequest{assignments: assignments, realign: true})
}

func (s *Scheduler) sendUpdate(ctx context.Context, req updateRequest) error {
	req.assignments = append([]model.Assignment(nil), req.assignments...)
	select {
	case s.updates <- req:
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

	wg := s.startWorkers(ctx)

	now := s.now()
	h := s.initialHeap(initial, now)
	running := make(map[string]bool)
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
		inFlight = s.drainReadyDone(running, inFlight)
		var dispatched int
		inFlight, dispatched = s.dispatchDue(&h, running, inFlight, now)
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
				s.applyUpdate(&h, upd, now)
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
			s.applyUpdate(&h, upd, now)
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

func (s *Scheduler) startWorkers(ctx context.Context) *sync.WaitGroup {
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
	return &wg
}

func (s *Scheduler) initialHeap(initial []model.Assignment, now time.Time) entryHeap {
	h := make(entryHeap, 0, len(initial))
	for _, a := range initial {
		if a.AgentID != s.agentID {
			continue
		}
		e := s.makeEntry(a, now)
		h = append(h, e)
	}
	heap.Init(&h)
	return h
}

func (s *Scheduler) drainReadyDone(running map[string]bool, inFlight int) int {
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
	return inFlight
}

func (s *Scheduler) dispatchDue(h *entryHeap, running map[string]bool, inFlight int, now time.Time) (int, int) {
	dispatched := 0
	for h.Len() > 0 && !(*h)[0].next.After(now) {
		e := heap.Pop(h).(*entry)
		interval := e.asg.Probe.Interval
		if interval <= 0 {
			interval = time.Minute
		}
		if running[e.asg.SeriesKey] {
			s.skipped.Add(1)
			e.scheduled = e.scheduled.Add(interval)
			e.next = s.dispatchAt(e)
			heap.Push(h, e)
			continue
		}
		if inFlight >= s.workers {
			heap.Push(h, e)
			break
		}
		running[e.asg.SeriesKey] = true
		inFlight++
		dispatched++
		s.dispatched.Add(1)
		if last, ok := s.lastScheduled[e.asg.SeriesKey]; !ok || e.scheduled.After(last) {
			s.lastScheduled[e.asg.SeriesKey] = e.scheduled
		}
		s.jobs <- job{asg: e.asg, scheduled: e.scheduled}
		s.advanceAfterDispatch(e, now)
		heap.Push(h, e)
	}
	return inFlight, dispatched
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

// applyUpdate merges a new assignment set into the pending heap. It is only
// called from the scheduler loop, so the heap is not accessed concurrently.
// Unchanged assignments (including their parameters) keep the exact entry and
// phase already scheduled; changed entries are re-created. Realign discards
// future entries so an explicit clock correction re-anchors every series, but
// keeps one already-due pending tick per unchanged series to avoid losing it
// when the clock jumps forward. Already-running jobs are never restarted.
func (s *Scheduler) applyUpdate(h *entryHeap, upd updateRequest, now time.Time) {
	existing := make(map[string]*entry, h.Len())
	for _, e := range *h {
		existing[e.asg.SeriesKey] = e
	}
	merged := make(entryHeap, 0, len(upd.assignments))
	seen := make(map[string]bool, len(upd.assignments))
	for _, a := range upd.assignments {
		if a.AgentID != s.agentID || seen[a.SeriesKey] {
			continue
		}
		seen[a.SeriesKey] = true
		old, hasOld := existing[a.SeriesKey]
		if !upd.realign {
			if hasOld && old.asg == a {
				merged = append(merged, old)
				continue
			}
		} else if hasOld && old.asg == a && s.pendingTickDue(old, now) {
			// Preserve exactly the tick that the forward clock jump made due;
			// advanceAfterDispatch re-anchors the following tick to the new
			// clock so missed intervals are not replayed as a burst.
			old.reanchor = true
			merged = append(merged, old)
			continue
		}
		e := s.makeEntry(a, now)
		if last := s.lastScheduled[a.SeriesKey]; !last.IsZero() && !e.scheduled.After(last) {
			e.scheduled = firstTickAfter(now, intervalFor(a), last)
			e.next = s.dispatchAt(e)
		}
		merged = append(merged, e)
	}
	*h = merged
	heap.Init(h)
	for key := range s.lastScheduled {
		if !seen[key] {
			delete(s.lastScheduled, key)
		}
	}
}

func (s *Scheduler) pendingTickDue(e *entry, now time.Time) bool {
	if e.scheduled.After(now) {
		return false
	}
	if last, ok := s.lastScheduled[e.asg.SeriesKey]; ok && !e.scheduled.After(last) {
		return false
	}
	return true
}

func (s *Scheduler) advanceAfterDispatch(e *entry, now time.Time) {
	interval := intervalFor(e.asg)
	if e.reanchor {
		e.reanchor = false
		e.scheduled = firstTickAfter(now, interval, s.lastScheduled[e.asg.SeriesKey])
	} else {
		e.scheduled = e.scheduled.Add(interval)
	}
	e.next = s.dispatchAt(e)
}

func intervalFor(a model.Assignment) time.Duration {
	if a.Probe.Interval <= 0 {
		return time.Minute
	}
	return a.Probe.Interval
}

func firstTickAfter(now time.Time, interval time.Duration, last time.Time) time.Time {
	next := nextTick(now, interval)
	if last.IsZero() {
		return next
	}
	for !next.After(last) {
		next = next.Add(interval)
	}
	return next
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
	return executeRoundWithProber(ctx, res, asg, scheduled, probe.New)
}

func executeRoundWithProber(ctx context.Context, res *resolve.Resolver, asg model.Assignment, scheduled time.Time, newProber func(string) (model.Prober, error)) Execution {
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
		base.Sent = 0
		return Execution{Round: base, Infra: true, Detail: ctx.Err().Error()}
	}

	rctx, cancel := context.WithTimeout(ctx, p.Timeout)
	addr, err := res.Resolve(rctx, asg.Host, p.Family)
	var resolvedSet []string
	if err == nil {
		setAddrs, setErr := res.Set(rctx, asg.Host, p.Family)
		resolvedSet = resolvedSetFor(addr, setAddrs, setErr)
	}
	cancel()
	if err != nil {
		if ctx.Err() != nil {
			base.Sent = 0
			return Execution{Round: base, Infra: true, Detail: ctx.Err().Error()}
		}
		base.ReceivedAt = nowFn()
		base.Error = model.ErrorDNS
		base.DurationMS = time.Since(started).Milliseconds()
		return Execution{Round: base}
	}

	prober, err := newProber(p.Type)
	if err != nil {
		base.Sent = 0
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
		base.Sent = out.Sent
		detail := out.ErrorDetail
		if detail == "" {
			detail = "collector infrastructure failure"
		}
		return Execution{Round: base, Infra: true, Detail: detail}
	}
	if out.Sent <= 0 {
		// No sample entered its probe function (for example because the round
		// deadline expired first). Writing Sent=samples here would fabricate
		// packet loss, so explicitly report the zero-attempt round as infra.
		base.Sent = 0
		detail := "no probe attempts"
		if out.Error != "" {
			detail += ": " + out.Error
		}
		return Execution{Round: base, Infra: true, Detail: detail}
	}

	base.ReceivedAt = nowFn()
	base.DurationMS = time.Since(started).Milliseconds()
	base.Resolved = addr.String()
	base.ResolvedSet = resolvedSet
	base.Sent = out.Sent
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

// resolvedSetFor builds the canonical address-set field for a round. If the
// resolver's set lookup succeeds it is used; otherwise the round falls back
// to the single address that Resolve selected (or nil when none exists).
func resolvedSetFor(addr resolve.Address, addrs []resolve.Address, setErr error) []string {
	if setErr == nil && len(addrs) > 0 {
		seen := make(map[string]struct{}, len(addrs))
		set := make([]string, 0, len(addrs))
		for _, a := range addrs {
			s := a.String()
			if s == "" {
				continue
			}
			if _, ok := seen[s]; ok {
				continue
			}
			seen[s] = struct{}{}
			set = append(set, s)
		}
		if len(set) > 0 {
			sort.Strings(set)
			return set
		}
	}
	if len(addr.IP) > 0 {
		if s := addr.String(); s != "" {
			return []string{s}
		}
	}
	return nil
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
	r.PingsUS = make([]uint32, len(vals))
	for i, v := range vals {
		us := math.Round(v)
		if us > float64(model.MaxPingUS) {
			us = float64(model.MaxPingUS)
		}
		r.PingsUS[i] = uint32(us)
	}
}
