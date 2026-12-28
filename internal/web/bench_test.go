package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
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

// BenchmarkGraphAPI48SeriesGzip measures the same 48 series request for a
// client that accepts gzip, covering the response compression path end to end.
func BenchmarkGraphAPI48SeriesGzip(b *testing.B) {
	s, path := benchmarkGraphServer(b, 48)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "gzip" {
			b.Fatalf("status=%d encoding=%q", rec.Code, rec.Header().Get("Content-Encoding"))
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

// benchmarkTargetsServer builds 1000 single-probe targets with one stored
// round each and two alert-state rows per series, the shape the overview and
// target detail APIs read.
func benchmarkTargetsServer(b *testing.B, series int) *Server {
	b.Helper()
	now := time.Now().UTC().Truncate(time.Minute)
	ret := storage.Retention{
		Raw:      48 * time.Hour,
		Rollup5m: 30 * 24 * time.Hour,
		Rollup1h: 365 * 24 * time.Hour,
	}
	store, err := storage.Open(filepath.Join(b.TempDir(), "targets-bench.db"), ret)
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
	ctx := context.Background()
	if err := store.RegisterAssignments(ctx, rt.Assignments); err != nil {
		b.Fatal(err)
	}
	rounds := make([]model.Round, len(rt.Assignments))
	for i, a := range rt.Assignments {
		rounds[i] = model.Round{
			SeriesKey: a.SeriesKey, ScheduledAt: now.Add(-time.Minute),
			Sent: 5, Received: 5, RTTMinUS: 11000, RTTMedianUS: 13000,
			RTTAvgUS: 13500, RTTMaxUS: 18000, RTTStddevUS: 2000,
			DurationMS: 10, Resolved: "192.0.2.1",
		}
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		b.Fatal(err)
	}
	tx, err := store.DB().Begin()
	if err != nil {
		b.Fatal(err)
	}
	insertAlert, err := tx.PrepareContext(ctx, `
		INSERT INTO alert_state(rule_name,series_key,state,fail_count,ok_count,
			since,last_notified,updated_at,value_json)
		VALUES(?,?,'ok',0,0,?,0,?,'{}')`)
	if err != nil {
		tx.Rollback()
		b.Fatal(err)
	}
	for _, a := range rt.Assignments {
		for r := 0; r < 2; r++ {
			if _, err := insertAlert.ExecContext(ctx, fmt.Sprintf("rule-%d", r), a.SeriesKey, now.Unix(), now.Unix()); err != nil {
				insertAlert.Close()
				tx.Rollback()
				b.Fatal(err)
			}
		}
	}
	insertAlert.Close()
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	s := New(Deps{Store: store, Config: func() *contract.Snapshot { return rt }, Version: "bench", Logger: testLogger()})
	s.readLimiter = httplimit.NewKeyedLimiter(1e9, 1e9)
	return s
}

// BenchmarkTargetsAPI1000Series measures repeated overview loads of 1000
// targets and their aggregate alert state.
func BenchmarkTargetsAPI1000Series(b *testing.B) {
	s := benchmarkTargetsServer(b, 1000)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rec := doRequest(s, http.MethodGet, "/api/v1/targets", nil, "", "", false)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	}
}

// BenchmarkTargetDetailAPI1000Series measures repeated detail loads for one
// target in a 1000 series deployment.
func BenchmarkTargetDetailAPI1000Series(b *testing.B) {
	s := benchmarkTargetsServer(b, 1000)
	b.ResetTimer()
	for n := 0; n < b.N; n++ {
		rec := doRequest(s, http.MethodGet, "/api/v1/targets/target-0000", nil, "", "", false)
		if rec.Code != http.StatusOK {
			b.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
	}
}
