package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

func benchmarkGraphServer(b *testing.B, series int) (*Server, string) {
	b.Helper()
	now := time.Now().UTC().Truncate(time.Minute)
	base := now.Add(-6 * time.Hour)
	ret := storage.Retention{
		Raw:      48 * time.Hour,
		Rollup5m: 30 * 24 * time.Hour,
		Rollup1h: 365 * 24 * time.Hour,
	}
	store, err := storage.Open(filepath.Join(b.TempDir(), "graph-bench.db"), ret)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return now })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	rt.Probes = make(map[string]model.ProbeSpec, series)
	rt.Targets = make([]model.TargetSpec, 0, series)
	rt.Assignments = make([]model.Assignment, 0, series)
	for i := 0; i < series; i++ {
		pname := fmt.Sprintf("p%02d", i)
		probe := model.ProbeSpec{
			Name: pname, Type: model.ProbePing, Family: model.FamilyIPv4,
			Samples: 5, Interval: time.Minute,
		}
		target := model.TargetSpec{
			ID: fmt.Sprintf("target-%02d", i), Title: fmt.Sprintf("target-%02d", i),
			Group: "Bench", Host: "192.0.2.1", Probes: []string{pname},
		}
		rt.Probes[pname] = probe
		rt.Targets = append(rt.Targets, target)
		rt.Assignments = append(rt.Assignments, model.AssignmentFor(target, probe))
	}
	ctx := context.Background()
	if err := store.RegisterAssignments(ctx, rt.Assignments); err != nil {
		b.Fatal(err)
	}
	minutes := int(now.Sub(base) / time.Minute)
	rounds := make([]model.Round, 0, series*minutes)
	for i, a := range rt.Assignments {
		addr := fmt.Sprintf("192.0.2.%d", i%250+1)
		for m := 0; m < minutes; m++ {
			rounds = append(rounds, model.Round{
				SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Duration(m) * time.Minute),
				Sent: 5, Received: 5, RTTMinUS: 11000, RTTMedianUS: 13000,
				RTTAvgUS: 13500, RTTMaxUS: 18000, RTTStddevUS: 2000,
				DurationMS: 10, Resolved: addr,
				PingsUS: []uint32{11000, 12000, 13000, 14000, 16000},
			})
		}
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		b.Fatal(err)
	}
	s := New(Deps{Store: store, Config: func() *contract.Snapshot { return rt }, Version: "bench", Logger: testLogger()})
	// Benchmarks issue far more requests per second than the production read
	// limiter allows; raise the limit so measured requests always reach the
	// graph handler instead of turning into 429 responses mid-benchmark.
	s.readLimiter = httplimit.NewKeyedLimiter(1e9, 1e9)
	keys := make([]string, 0, len(rt.Assignments))
	for _, a := range rt.Assignments {
		keys = append(keys, a.SeriesKey)
	}
	q := make(url.Values)
	q.Set("from", base.Format(time.RFC3339))
	q.Set("to", now.Format(time.RFC3339))
	q.Set("step", "1m")
	q.Set("series_key", strings.Join(keys, ","))
	q.Set("uptime", "0")
	q.Set("smoke", "0")
	return s, "/api/v1/graph?" + q.Encode()
}

// BenchmarkGraphAPI24Series measures one overview/compare-sized multi-series
// request with smoke/uptime omitted.
func BenchmarkGraphAPI24Series(b *testing.B) {
	s, path := benchmarkGraphServer(b, 24)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	}
}

// BenchmarkGraphAPI48Series measures the larger overview batch used for
// 1000-target pages (halved request count with the same per-request fields).
func BenchmarkGraphAPI48Series(b *testing.B) {
	s, path := benchmarkGraphServer(b, 48)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	}
}

// BenchmarkGraphAPIOverlay48Series measures the overview/compare request
// shape: 48 series, compact overlay points, smoke and uptime omitted.
func BenchmarkGraphAPIOverlay48Series(b *testing.B) {
	s, path := benchmarkGraphServer(b, 48)
	path += "&compact=1&fields=overlay"
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	}
}

func BenchmarkGraphAPI1Series(b *testing.B) {
	s, path := benchmarkGraphServer(b, 1)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	}
}

// BenchmarkHome1000Series measures the overview page's status queries and
// template rendering with 1000 configured series.
func BenchmarkHome1000Series(b *testing.B) {
	const series = 1000
	now := time.Now().UTC().Truncate(time.Minute)
	ret := storage.Retention{
		Raw:      48 * time.Hour,
		Rollup5m: 30 * 24 * time.Hour,
		Rollup1h: 365 * 24 * time.Hour,
	}
	store, err := storage.Open(filepath.Join(b.TempDir(), "home-bench.db"), ret)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return now })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	rt.Probes = make(map[string]model.ProbeSpec, series)
	rt.Targets = make([]model.TargetSpec, 0, series)
	rt.Assignments = make([]model.Assignment, 0, series)
	for i := 0; i < series; i++ {
		pname := fmt.Sprintf("p%04d", i)
		probe := model.ProbeSpec{
			Name: pname, Type: model.ProbePing, Family: model.FamilyIPv4,
			Samples: 5, Interval: time.Minute,
		}
		target := model.TargetSpec{
			ID: fmt.Sprintf("target-%04d", i), Title: fmt.Sprintf("target-%04d", i),
			Group: "Bench", Host: "192.0.2.1", Probes: []string{pname},
		}
		rt.Probes[pname] = probe
		rt.Targets = append(rt.Targets, target)
		rt.Assignments = append(rt.Assignments, model.AssignmentFor(target, probe))
	}
	if err := store.RegisterAssignments(context.Background(), rt.Assignments); err != nil {
		b.Fatal(err)
	}
	s := New(Deps{Store: store, Config: func() *contract.Snapshot { return rt }, Version: "bench", Logger: testLogger()})
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rec := doRequest(s, http.MethodGet, "/", nil, "", "", false)
		if rec.Code != http.StatusOK {
			b.Fatalf("home status = %d body=%s", rec.Code, rec.Body.String())
		}
	}
}
