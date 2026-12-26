package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

const (
	localIngestMaxBatch = 256
	localIngestDelay    = 2 * time.Millisecond
	localIngestQueue    = 4096
)

var errBatcherClosed = errors.New("server: local ingest batcher is closed")

type localRoundRequest struct {
	round      model.Round
	waitAlerts bool
	done       chan error
}

// roundBatcher groups scheduler rounds into a small number of storage
// transactions. Storage ingestion already accepts a slice of rounds; the
// scheduler produces one round per assignment, so without grouping each
// probe completion pays its own commit and SQLite write lock.
type roundBatcher struct {
	app *App

	startOnce sync.Once
	stopOnce  sync.Once

	// lifeMu lets submit hold a read lock across the queue send while stop
	// closes the queue to new producers. The flusher keeps draining the queue
	// until stop is signaled, so a blocked send always makes progress.
	lifeMu sync.RWMutex
	closed bool

	queue chan localRoundRequest
	stop  chan struct{}
	done  chan struct{}
}

// scheduledRoundHandler is the scheduler-facing view of App. Scheduler
// completions are queued and return immediately; alert evaluation runs behind
// the persisted alert_pending queue. App.Round remains the synchronous entry
// point used by tests and direct callers.
type scheduledRoundHandler struct {
	app *App
}

func (h scheduledRoundHandler) Round(ctx context.Context, asg model.Assignment, round model.Round) {
	if round.SeriesKey == "" {
		round.SeriesKey = asg.SeriesKey
	}
	if err := h.app.batcher.submit(ctx, round, false); err != nil && ctx.Err() == nil {
		h.app.logger.Error("queue local round", "series", asg.SeriesKey, "err", err)
	}
}

func (h scheduledRoundHandler) Infra(ctx context.Context, asg model.Assignment, at time.Time, detail string) {
	h.app.Infra(ctx, asg, at, detail)
}

func newRoundBatcher(app *App) *roundBatcher {
	return &roundBatcher{
		app:   app,
		queue: make(chan localRoundRequest, localIngestQueue),
		stop:  make(chan struct{}),
		done:  make(chan struct{}),
	}
}

func (b *roundBatcher) start() {
	b.startOnce.Do(func() { go b.run() })
}

// submit enqueues one round. With waitAlerts, the caller waits for the batch
// to be committed and its alert queue drained, preserving the synchronous
// contract of App.Round. Scheduler traffic uses waitAlerts=false: it is
// committed by the flusher and alerts are evaluated by the dedicated worker.
func (b *roundBatcher) submit(ctx context.Context, round model.Round, waitAlerts bool) error {
	req := localRoundRequest{round: round, waitAlerts: waitAlerts}
	if waitAlerts {
		req.done = make(chan error, 1)
	}

	b.start()
	b.lifeMu.RLock()
	if b.closed {
		b.lifeMu.RUnlock()
		return errBatcherClosed
	}
	select {
	case b.queue <- req:
		b.lifeMu.RUnlock()
	case <-b.stop:
		b.lifeMu.RUnlock()
		return errBatcherClosed
	case <-ctx.Done():
		b.lifeMu.RUnlock()
		return ctx.Err()
	}
	if req.done == nil {
		return nil
	}
	select {
	case err := <-req.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-b.done:
		// The flusher always resolves waiters before closing done. A closed
		// done without a result means the batcher stopped before this batch.
		select {
		case err := <-req.done:
			return err
		default:
			return errBatcherClosed
		}
	}
}

func (b *roundBatcher) stopAndWait() {
	b.stopOnce.Do(func() {
		b.lifeMu.Lock()
		b.closed = true
		close(b.stop)
		b.lifeMu.Unlock()
	})
	b.startOnce.Do(func() {
		// Nothing ever started; ensure done is closed for any late caller.
		close(b.done)
	})
	<-b.done
}

func (b *roundBatcher) run() {
	defer close(b.done)
	batch := make([]localRoundRequest, 0, localIngestMaxBatch)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		b.flush(batch)
		batch = batch[:0]
	}
	timer := time.NewTimer(localIngestDelay)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	for {
		select {
		case <-b.stop:
			b.drainInto(&batch)
			flush()
			return
		case req := <-b.queue:
			batch = append(batch, req)
		}

		timer.Reset(localIngestDelay)
		stopping := false
	collect:
		for len(batch) < localIngestMaxBatch {
			select {
			case <-b.stop:
				stopping = true
				break collect
			case req := <-b.queue:
				batch = append(batch, req)
			case <-timer.C:
				break collect
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		if stopping {
			b.drainInto(&batch)
		}
		flush()
		if stopping {
			return
		}
	}
}

// drainInto moves every queued request into batch (flushing full chunks) so
// shutdown never leaves buffered measurement rounds unpersisted.
func (b *roundBatcher) drainInto(batch *[]localRoundRequest) {
	for {
		select {
		case req := <-b.queue:
			*batch = append(*batch, req)
			if len(*batch) >= localIngestMaxBatch {
				b.flush(*batch)
				*batch = (*batch)[:0]
			}
		default:
			return
		}
	}
}

func (b *roundBatcher) flush(batch []localRoundRequest) {
	rounds := make([]model.Round, len(batch))
	waitAlerts := false
	hasWaiter := false
	for i := range batch {
		rounds[i] = batch[i].round
		if batch[i].done != nil {
			hasWaiter = true
		}
		if batch[i].waitAlerts {
			waitAlerts = true
		}
	}
	_, err := b.app.ingestRounds(context.Background(), rounds, waitAlerts)
	if err != nil && !hasWaiter {
		b.app.logger.Error("ingest local rounds", "count", len(rounds), "err", err)
	}
	for i := range batch {
		if batch[i].done != nil {
			batch[i].done <- err
		}
	}
}
