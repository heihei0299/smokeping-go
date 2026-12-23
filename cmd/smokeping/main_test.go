package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/server"
)

type fakeSignal struct{}

func (fakeSignal) Signal()        {}
func (fakeSignal) String() string { return "fake" }

func TestReloadLoopCancelsInFlightReloadOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	sigs := make(chan os.Signal, 1)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	started := make(chan struct{})
	reloadDone := make(chan error, 1)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		runReloadLoop(ctx, sigs, logger, func(rctx context.Context) error {
			close(started)
			<-rctx.Done()
			reloadDone <- rctx.Err()
			return rctx.Err()
		})
	}()

	sigs <- fakeSignal{}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("reload was not triggered by signal")
	}
	cancel()
	select {
	case err := <-reloadDone:
		if err == nil {
			t.Fatal("in-flight reload context was not canceled")
		}
	case <-time.After(time.Second):
		t.Fatal("reload context did not follow shutdown")
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("reload loop did not stop after context cancellation")
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

func TestReloadLoopClassifiesPrunePending(t *testing.T) {
	cases := []struct {
		name    string
		err     error
		want    string
		notWant string
	}{
		{
			name:    "sentinel",
			err:     fmt.Errorf("reload: %w", server.ErrReloadPrunePending),
			want:    "configuration reload applied; alert state prune pending retry",
			notWant: "configuration reload failed",
		},
		{
			name:    "typed",
			err:     fmt.Errorf("reload: %w", &server.ReloadPruneError{Err: errors.New("prune failed")}),
			want:    "configuration reload applied; alert state prune pending retry",
			notWant: "configuration reload failed",
		},
		{
			name:    "other error",
			err:     errors.New("invalid configuration"),
			want:    "configuration reload failed; keeping previous configuration",
			notWant: "configuration reload applied",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			sigs := make(chan os.Signal, 1)
			var logs syncBuffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			reloadCalled := make(chan struct{}, 1)
			done := make(chan struct{})
			go func() {
				runReloadLoop(ctx, sigs, logger, func(context.Context) error {
					reloadCalled <- struct{}{}
					return tc.err
				})
				close(done)
			}()

			sigs <- fakeSignal{}
			select {
			case <-reloadCalled:
			case <-time.After(time.Second):
				t.Fatal("reload was not invoked")
			}
			deadline := time.Now().Add(time.Second)
			for !strings.Contains(logs.String(), tc.want) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("reload loop did not stop after context cancellation")
			}
			got := logs.String()
			if !strings.Contains(got, tc.want) {
				t.Fatalf("log missing %q: %s", tc.want, got)
			}
			if strings.Contains(got, tc.notWant) {
				t.Fatalf("log unexpectedly contains %q: %s", tc.notWant, got)
			}
			if !strings.Contains(got, tc.err.Error()) {
				t.Fatalf("log missing original error %q: %s", tc.err, got)
			}
		})
	}
}
