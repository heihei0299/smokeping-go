package web

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func TestGraphAPICompactOmitsMissingFieldsOnly(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "compact.db"), ret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	a := model.AssignmentFor(model.TargetSpec{ID: "alpha", Title: "Alpha", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	if err := store.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rt.Assignments = []model.Assignment{a}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	if _, err := store.IngestRounds(ctx, []model.Round{{
		SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5,
		RTTMinUS: 1500, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 2500,
		RTTStddevUS: 500, DurationMS: 10, Resolved: "192.0.2.1",
	}}); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return base.Add(15 * time.Minute) })
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})

	from := base.Format(time.RFC3339)
	to := base.Add(15 * time.Minute).Format(time.RFC3339)
	load := func(extra string) []map[string]any {
		t.Helper()
		rec := doRequest(s, http.MethodGet,
			"/api/v1/graph?step=5m&from="+from+"&to="+to+"&series_key="+a.SeriesKey+extra,
			nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Series []struct {
				Points []map[string]any `json:"points"`
			} `json:"series"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatal(err)
		}
		if len(payload.Series) != 1 {
			t.Fatalf("series = %d body=%s", len(payload.Series), rec.Body.String())
		}
		return payload.Series[0].Points
	}

	full := load("")
	compact := load("&compact=1")
	if len(full) != len(compact) || len(full) == 0 {
		t.Fatalf("point counts differ: full=%d compact=%d", len(full), len(compact))
	}
	emptySeen := 0
	for i := range full {
		f, c := full[i], compact[i]
		if f["t"] != c["t"] || f["has_data"] != c["has_data"] {
			t.Fatalf("point %d identity changed: full=%v compact=%v", i, f, c)
		}
		if f["has_data"] != true {
			emptySeen++
			for _, field := range []string{"rtt_median_ms", "rtt_avg_ms", "rtt_min_ms", "rtt_max_ms", "loss_pct", "uptime_s"} {
				want, exists := f[field]
				if !exists {
					t.Fatalf("full empty point %d missing %s: %v", i, field, f)
				}
				got, ok := c[field]
				if want == nil && ok {
					t.Fatalf("compact empty point %d still has null %s: %v", i, field, c)
				}
				if want != nil && (!ok || got != want) {
					t.Fatalf("compact empty point %d changed %s: got=%v want=%v", i, field, got, want)
				}
			}
			continue
		}
		for field, want := range f {
			if got, ok := c[field]; !ok || got != want {
				// smoke_us and other nested values are deep-compared by JSON.
				gb, _ := json.Marshal(got)
				wb, _ := json.Marshal(want)
				if string(gb) != string(wb) {
					t.Fatalf("compact point %d field %s = %s, want %s", i, field, gb, wb)
				}
			}
		}
	}
	if emptySeen == 0 {
		t.Fatalf("fixture did not produce an empty bucket: %v", full)
	}
	overlay := load("&compact=1&fields=overlay")
	if len(overlay) != len(full) {
		t.Fatalf("overlay point count = %d, want %d", len(overlay), len(full))
	}
	for i := range overlay {
		o, f := overlay[i], full[i]
		for key := range o {
			switch key {
			case "t", "has_data", "rtt_median_ms", "rtt_stddev_ms":
			default:
				t.Fatalf("overlay point %d contains non-chart field %q: %v", i, key, o)
			}
		}
		if o["t"] != f["t"] || o["has_data"] != f["has_data"] {
			t.Fatalf("overlay point %d identity changed: %v != %v", i, o, f)
		}
		for _, field := range []string{"rtt_median_ms", "rtt_stddev_ms"} {
			want, exists := f[field]
			got, ok := o[field]
			if exists && want != nil {
				if !ok || got != want {
					t.Fatalf("overlay point %d %s = %v, want %v", i, field, got, want)
				}
			} else if ok {
				t.Fatalf("overlay point %d has unexpected %s: %v", i, field, got)
			}
		}
	}
}
