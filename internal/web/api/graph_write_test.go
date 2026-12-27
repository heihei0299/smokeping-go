package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func float64Ptr(v float64) *float64 { return &v }

func compactPointFrom(p model.Point) compactPoint {
	return compactPoint{
		Time:       p.Time,
		HasData:    p.HasData,
		RTTMedian:  p.RTTMedian,
		RTTAvg:     p.RTTAvg,
		RTTMin:     p.RTTMin,
		RTTMax:     p.RTTMax,
		RTTStddev:  p.RTTStddev,
		LossPct:    p.LossPct,
		RoundCount: p.RoundCount,
		SmokeUS:    p.SmokeUS,
		UptimeS:    p.UptimeS,
	}
}

func overlayPointFrom(p model.Point) overlayPoint {
	return overlayPoint{
		Time:      p.Time,
		HasData:   p.HasData,
		RTTMedian: p.RTTMedian,
		RTTStddev: p.RTTStddev,
	}
}

func TestAppendPointJSONMatchesStandardEncoding(t *testing.T) {
	cases := []struct {
		name  string
		point model.Point
	}{
		{
			name: "full and smoke with gap",
			point: model.Point{
				Time: 1700000000, HasData: true,
				RTTMedian: float64Ptr(12.5), RTTAvg: float64Ptr(13.25),
				RTTMin: float64Ptr(11), RTTMax: float64Ptr(14),
				RTTStddev: float64Ptr(0.75), LossPct: float64Ptr(20),
				RoundCount: 5,
				SmokeUS:    []*float64{float64Ptr(1000), nil, float64Ptr(3000)},
				UptimeS:    int64Ptr(0),
			},
		},
		{
			name: "zero pointer values stay present where not omitempty",
			point: model.Point{
				Time: 1, HasData: true,
				RTTMedian: float64Ptr(0), RTTAvg: float64Ptr(0),
				RTTMin: float64Ptr(0), RTTMax: float64Ptr(0),
				RTTStddev: float64Ptr(0), LossPct: float64Ptr(0),
				UptimeS: int64Ptr(0),
			},
		},
		{
			name: "empty point with omitted optional fields",
			point: model.Point{
				Time: 60, HasData: false,
				SmokeUS: []*float64{},
			},
		},
		{
			name: "exponent and negative zero formatting",
			point: model.Point{
				Time: 2, HasData: true,
				RTTMedian: float64Ptr(math.Copysign(0, -1)),
				RTTAvg:    float64Ptr(1e21),
				RTTMin:    float64Ptr(1e-7),
				RTTMax:    float64Ptr(1e20),
				LossPct:   float64Ptr(33.333333333333336),
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name+"/default", func(t *testing.T) {
			checkPointJSON(t, tc.point, false, false, tc.point)
		})
		t.Run(tc.name+"/compact", func(t *testing.T) {
			checkPointJSON(t, tc.point, true, false, compactPointFrom(tc.point))
		})
		t.Run(tc.name+"/overlay", func(t *testing.T) {
			checkPointJSON(t, tc.point, true, true, overlayPointFrom(tc.point))
		})
	}
}

func checkPointJSON(t *testing.T, p model.Point, compact, overlay bool, wantValue any) {
	t.Helper()
	got, err := appendPointJSON(nil, &p, compact, overlay)
	if err != nil {
		t.Fatalf("appendPointJSON: %v", err)
	}
	want, err := json.Marshal(wantValue)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("point JSON mismatch:\n got %s\nwant %s", got, want)
	}
}

func TestAppendJSONFloatMatchesStandardEncoding(t *testing.T) {
	values := []float64{
		0, math.Copysign(0, -1), 1, -1, 0.5, 123.456789012345,
		3, -123456789, 999999999999999, 1e15, -1e15, 1.5e15,
		1e-7, 1e-6, 1e20, 1e21, 1e22, math.SmallestNonzeroFloat64,
		math.MaxFloat64, math.Pi,
		0.001, 0.01, 0.999, 1.001, 12.345, -0.001, -123.456,
		999.999, 123456.789,
	}
	for _, v := range values {
		got, err := appendJSONFloat(nil, v)
		if err != nil {
			t.Fatalf("appendJSONFloat(%v): %v", v, err)
		}
		want, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%v): %v", v, err)
		}
		if string(got) != string(want) {
			t.Fatalf("float JSON mismatch for %v: got %s want %s", v, got, want)
		}
	}
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := appendJSONFloat(nil, v); err == nil {
			t.Fatalf("appendJSONFloat(%v) did not report an unsupported value", v)
		}
		if _, err := json.Marshal(v); err == nil {
			t.Fatalf("json.Marshal(%v) did not report an unsupported value", v)
		}
	}
}

func TestWriteGraphJSONConcurrentBufferReuse(t *testing.T) {
	from := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	step := time.Minute
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 8; i++ {
				points := []model.Point{
					{
						Time: from.Unix(), HasData: true,
						RTTMedian: float64Ptr(1.001 + float64(g) + float64(i)/1000),
						RTTAvg:    float64Ptr(2.002 + float64(g)),
						RTTMin:    float64Ptr(0.5), RTTMax: float64Ptr(4.25),
						RTTStddev: float64Ptr(0.125), LossPct: float64Ptr(0),
					},
					{Time: from.Add(time.Minute).Unix()},
				}
				series := []graphSeries{{
					SeriesKey: "key", Points: points, Samples: 5,
					IntervalSeconds: 60, Stats: computeGraphStats(points),
				}}
				rec := httptest.NewRecorder()
				writeGraphJSON(rec, from, to, step, series)
				wantRec := httptest.NewRecorder()
				writeJSON(wantRec, http.StatusOK, map[string]any{
					"from":         from,
					"to":           to,
					"step_seconds": int64(step / time.Second),
					"unit":         "ms",
					"series":       series,
				})
				if rec.Body.String() != wantRec.Body.String() {
					errs <- fmt.Errorf("response mismatch for worker %d iteration %d", g, i)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

func TestWriteGraphJSONMatchesStandardResponseEncoding(t *testing.T) {
	from := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	to := from.Add(time.Hour)
	step := time.Minute
	points := []model.Point{
		{
			Time: from.Unix(), HasData: true,
			RTTMedian: float64Ptr(12.5), RTTAvg: float64Ptr(13.25),
			RTTMin: float64Ptr(11), RTTMax: float64Ptr(14),
			RTTStddev: float64Ptr(0.75), LossPct: float64Ptr(0),
			SmokeUS: []*float64{float64Ptr(1000), nil},
			UptimeS: int64Ptr(300),
		},
		{Time: from.Add(time.Minute).Unix(), HasData: false},
	}
	shapes := []struct {
		name             string
		compact, overlay bool
	}{
		{"default", false, false},
		{"compact", true, false},
		{"overlay", true, true},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			series := []graphSeries{{
				SeriesKey: "key-<&>", Meta: model.SeriesMeta{
					ID: 1, Key: "key-<&>", TargetID: "target", ProbeName: "ping",
					Host: "192.0.2.1", ProbeType: "ping", Family: "ipv4",
					TargetTitle: "Title <&>", Group: "Group", CreatedAt: from,
				},
				Points: points, ProbeDesc: "ICMP <echo>", Samples: 5,
				IntervalSeconds: 60, Stats: computeGraphStats(points),
				compact: shape.compact, overlay: shape.overlay,
			}}
			rec := httptest.NewRecorder()
			writeGraphJSON(rec, from, to, step, series)
			wantRec := httptest.NewRecorder()
			writeJSON(wantRec, http.StatusOK, map[string]any{
				"from":         from,
				"to":           to,
				"step_seconds": int64(step / time.Second),
				"unit":         "ms",
				"series":       series,
			})
			if rec.Code != http.StatusOK || wantRec.Code != http.StatusOK {
				t.Fatalf("status codes = %d/%d", rec.Code, wantRec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
				t.Fatalf("Content-Type = %q", ct)
			}
			if rec.Body.String() != wantRec.Body.String() {
				t.Fatalf("graph response mismatch:\n got %s\nwant %s", rec.Body.String(), wantRec.Body.String())
			}
		})
	}
}
