package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
)

func benchmarkApp64(b *testing.B) (*App, []model.Assignment, time.Time) {
	b.Helper()
	var doc strings.Builder
	fmt.Fprintln(&doc, `server:
  listen: "127.0.0.1:0"
  data_dir: "`+b.TempDir()+`"
  workers: 64
probes:
  icmp:
    type: ping
    samples: 1
    spacing: 100ms
    timeout: 1s
    interval: 10s
targets:`)
	for i := 0; i < 64; i++ {
		fmt.Fprintf(&doc, "  - id: target-%02d\n    title: target-%02d\n    group: Bench\n    host: 192.0.2.1\n    probes: [icmp]\n", i, i)
	}
	rt, err := config.Parse([]byte(doc.String()), "bench.yaml", config.ModeServer)
	if err != nil {
		b.Fatal(err)
	}
	app, err := New("bench.yaml", rt, "bench", testLogger())
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = app.Close() })
	base := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Minute)
	return app, rt.Assignments, base
}

// BenchmarkAppRound64Concurrent compares scheduler-style concurrent round
// persistence through the synchronous Round path. This fixture has no alert
// rules, so alert queue admission and draining are skipped; rule-driven
// evaluation is covered by the server alert tests.
func BenchmarkAppRound64Concurrent(b *testing.B) {
	app, assignments, base := benchmarkApp64(b)
	ctx := context.Background()
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		at := base.Add(time.Duration(n) * time.Second)
		var wg sync.WaitGroup
		for _, a := range assignments {
			wg.Add(1)
			go func(a model.Assignment) {
				defer wg.Done()
				app.Round(ctx, a, model.Round{
					SeriesKey: a.SeriesKey, ScheduledAt: at,
					Sent: 1, Received: 1, RTTMinUS: 1000, RTTMedianUS: 1000,
					RTTAvgUS: 1000, RTTMaxUS: 1000, DurationMS: 1,
				})
			}(a)
		}
		wg.Wait()
	}
}
