package api

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

type smokePoint struct {
	Time    int64      `json:"t"`
	SmokeUS []*float64 `json:"smoke_us"`
	UptimeS *int64     `json:"uptime_s"`
	HasData bool       `json:"has_data"`
	LossPct *float64   `json:"loss_pct"`
}

func TestGraphAPIReturnsMultipleSeriesAndStats(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	store, err := storage.Open(filepath.Join(t.TempDir(), "graph.db"), storage.Retention{
		Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	s := newTestAPI(rt, store)

	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	mk := func(id string) model.Assignment {
		return model.AssignmentFor(model.TargetSpec{ID: id, Title: id, Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	}
	a, b := mk("alpha"), mk("beta")
	rt.Assignments = []model.Assignment{a, b}
	if err := store.RegisterAssignments(ctx, []model.Assignment{a, b}); err != nil {
		t.Fatal(err)
	}
	rounds := []model.Round{
		{SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 4, Received: 3, RTTMinUS: 1000, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 3000, RTTStddevUS: 500, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Minute), Sent: 2, Received: 1, RTTMinUS: 4000, RTTMedianUS: 4000, RTTAvgUS: 4000, RTTMaxUS: 4000, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: b.SeriesKey, ScheduledAt: base, Sent: 2, Received: 2, RTTMinUS: 9000, RTTMedianUS: 9000, RTTAvgUS: 9000, RTTMaxUS: 9000, RTTStddevUS: 1000, DurationMS: 10, Resolved: "192.0.2.1"},
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return base.Add(3 * time.Hour) })

	from := base.Format(time.RFC3339)
	to := base.Add(5 * time.Minute).Format(time.RFC3339)
	path := "/api/v1/graph?step=5m&from=" + from + "&to=" + to + "&series_key=" + a.SeriesKey + "&series_key=" + b.SeriesKey
	rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("graph status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		StepSeconds int64 `json:"step_seconds"`
		Series      []struct {
			SeriesKey string        `json:"series_key"`
			Points    []model.Point `json:"points"`
			Stats     struct {
				AvMdMS        *float64 `json:"av_md_ms"`
				AvLsPct       *float64 `json:"av_ls_pct"`
				AvSdMS        *float64 `json:"av_sd_ms"`
				AmAs          *float64 `json:"am_as"`
				Samples       int      `json:"samples"`
				TotalSent     int64    `json:"total_sent"`
				TotalReceived int64    `json:"total_received"`
				TotalLossPct  *float64 `json:"total_loss_pct"`
			} `json:"stats"`
		} `json:"series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode graph response: %v", err)
	}
	if payload.StepSeconds != 300 || len(payload.Series) != 2 {
		t.Fatalf("unexpected graph payload: %+v", payload)
	}
	first := payload.Series[0]
	if first.SeriesKey != a.SeriesKey || len(first.Points) != 1 || first.Points[0].RTTStddev == nil || *first.Points[0].RTTStddev != 0.25 {
		t.Fatalf("unexpected first series: %+v", first)
	}
	if first.Stats.AvMdMS == nil || *first.Stats.AvMdMS != 3 {
		t.Fatalf("av md = %v, want 3", first.Stats.AvMdMS)
	}
	if first.Stats.AvSdMS == nil || *first.Stats.AvSdMS != 0.25 {
		t.Fatalf("av sd = %v, want 0.25", first.Stats.AvSdMS)
	}
	if first.Stats.AmAs == nil || *first.Stats.AmAs != 12 {
		t.Fatalf("am/as = %v, want 12", first.Stats.AmAs)
	}
	if first.Stats.TotalSent != 6 || first.Stats.TotalReceived != 4 ||
		first.Stats.TotalLossPct == nil || math.Abs(*first.Stats.TotalLossPct-100.0/3) > 1e-9 {
		t.Fatalf("first window loss = sent %d recv %d pct %v, want 6/4 and 33.33%%",
			first.Stats.TotalSent, first.Stats.TotalReceived, first.Stats.TotalLossPct)
	}
	if second := payload.Series[1]; second.SeriesKey != b.SeriesKey || second.Stats.AvMdMS == nil || *second.Stats.AvMdMS != 9 {
		t.Fatalf("unexpected second series: %+v", second)
	}

	seriesRec := doRequest(s, http.MethodGet,
		"/api/v1/series?step=5m&from="+from+"&to="+to+"&series_key="+a.SeriesKey, nil, "", "", false)
	if seriesRec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", seriesRec.Code, seriesRec.Body.String())
	}
	var seriesPayload struct {
		TotalSent     int64    `json:"total_sent"`
		TotalReceived int64    `json:"total_received"`
		TotalLossPct  *float64 `json:"total_loss_pct"`
	}
	if err := json.Unmarshal(seriesRec.Body.Bytes(), &seriesPayload); err != nil {
		t.Fatalf("decode series response: %v", err)
	}
	if seriesPayload.TotalSent != 6 || seriesPayload.TotalReceived != 4 ||
		seriesPayload.TotalLossPct == nil || math.Abs(*seriesPayload.TotalLossPct-100.0/3) > 1e-9 {
		t.Fatalf("series window loss = %+v, want 6/4 and 33.33%%", seriesPayload)
	}

	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h", nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing key status = %d", rec.Code)
	}
	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=bogus&series_key=x", nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad range status = %d", rec.Code)
	}
	for _, rng := range []string{"1h", "3h", "6h", "24h", "7d", "1w", "30d", "1y"} {
		rec := doRequest(s, http.MethodGet, "/api/v1/graph?range="+rng+"&series_key="+a.SeriesKey, nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("range %s status = %d body=%s", rng, rec.Code, rec.Body.String())
		}
		var stepPayload struct {
			StepSeconds int64 `json:"step_seconds"`
			Series      []struct {
				IntervalSeconds int64 `json:"interval_seconds"`
			} `json:"series"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &stepPayload); err != nil {
			t.Fatalf("range %s decode: %v", rng, err)
		}
		if len(stepPayload.Series) != 1 || stepPayload.Series[0].IntervalSeconds != 60 ||
			stepPayload.StepSeconds%stepPayload.Series[0].IntervalSeconds != 0 {
			t.Fatalf("range %s step=%d interval=%+v, want aligned to 60s",
				rng, stepPayload.StepSeconds, stepPayload.Series)
		}
	}
	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key=nope", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown series status = %d", rec.Code)
	}
}

func TestGraphAPIOmitsSmokeAndUptimeWhenRequested(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "graph-omit.db"), ret)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 2, Interval: time.Minute}
	target := model.TargetSpec{ID: "alpha", Title: "alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}
	a := model.AssignmentFor(target, probe)
	rt.Targets = []model.TargetSpec{target}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Assignments = []model.Assignment{a}
	if err := store.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.IngestRounds(ctx, []model.Round{{
		SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 2, Received: 2,
		RTTMinUS: 1000, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 3000,
		RTTStddevUS: 500, DurationMS: 10, Resolved: "192.0.2.1",
		PingsUS: []uint32{1000, 3000},
	}}); err != nil {
		t.Fatal(err)
	}
	s := newTestAPI(rt, store)
	from := base.Format(time.RFC3339)
	to := base.Add(time.Minute).Format(time.RFC3339)
	type payload struct {
		Series []struct {
			Points []map[string]any `json:"points"`
		} `json:"series"`
	}
	load := func(extra string) payload {
		t.Helper()
		path := "/api/v1/graph?step=1m&from=" + from + "&to=" + to + "&series_key=" + a.SeriesKey + extra
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("graph status = %d body=%s", rec.Code, rec.Body.String())
		}
		var out payload
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if len(out.Series) != 1 || len(out.Series[0].Points) != 1 {
			t.Fatalf("unexpected response: %s", rec.Body.String())
		}
		return out
	}
	full := load("").Series[0].Points[0]
	if full["smoke_us"] == nil || full["uptime_s"] == nil {
		t.Fatalf("full graph point missing smoke/uptime: %+v", full)
	}
	lean := load("&smoke=0&uptime=0").Series[0].Points[0]
	if _, ok := lean["smoke_us"]; ok {
		t.Fatalf("smoke=0 still returned smoke_us: %+v", lean)
	}
	if lean["uptime_s"] != nil {
		t.Fatalf("uptime=0 still returned uptime_s: %+v", lean)
	}
	if lean["rtt_median_ms"] != full["rtt_median_ms"] {
		t.Fatalf("lean median changed: %+v vs %+v", lean, full)
	}
}

func TestGraphAPIStatsSamplesAndValidation(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "graph-stats.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	s := newTestAPI(rt, store)

	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute}
	mk := func(id string) model.Assignment {
		return model.AssignmentFor(model.TargetSpec{ID: id, Title: id, Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	}
	a, b, c := mk("alpha"), mk("beta"), mk("gamma")
	if err := store.RegisterAssignments(ctx, []model.Assignment{a, b, c}); err != nil {
		t.Fatal(err)
	}
	rt.Assignments = []model.Assignment{a, b, c}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rounds := []model.Round{
		{SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5, RTTMinUS: 1500, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 2500, RTTStddevUS: 500, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Minute), Sent: 5, Received: 5, RTTMinUS: 3500, RTTMedianUS: 4000, RTTAvgUS: 4000, RTTMaxUS: 4500, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(5 * time.Minute), Sent: 5, Received: 5, RTTMinUS: 9500, RTTMedianUS: 10000, RTTAvgUS: 10000, RTTMaxUS: 10500, RTTStddevUS: 1000, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: b.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5, RTTMinUS: 1000, RTTMedianUS: 1000, RTTAvgUS: 1000, RTTMaxUS: 1000, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
		{SeriesKey: c.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5, RTTMinUS: 7000, RTTMedianUS: 7000, RTTAvgUS: 7000, RTTMaxUS: 7000, RTTStddevUS: 0, DurationMS: 10, Resolved: "192.0.2.1"},
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	store.SetClock(func() time.Time { return base.Add(3 * time.Hour) })

	from := base.Format(time.RFC3339)
	to := base.Add(10 * time.Minute).Format(time.RFC3339)
	path := "/api/v1/graph?step=5m&from=" + from + "&to=" + to + "&series_key=" + a.SeriesKey + "," + b.SeriesKey
	rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("graph status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Series []struct {
			SeriesKey string `json:"series_key"`
			Samples   int    `json:"samples"`
			Stats     struct {
				AvMdMS     *float64 `json:"av_md_ms"`
				AvSdMS     *float64 `json:"av_sd_ms"`
				MedianSdMS *float64 `json:"median_sd_ms"`
				AmAs       *float64 `json:"am_as"`
			} `json:"stats"`
		} `json:"series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode graph response: %v", err)
	}
	if len(payload.Series) != 2 {
		t.Fatalf("comma-separated series_key returned %d series, want 2", len(payload.Series))
	}
	sa, sb := payload.Series[0], payload.Series[1]
	if sa.SeriesKey != a.SeriesKey || sb.SeriesKey != b.SeriesKey || sa.Samples != 5 {
		t.Fatalf("unexpected series: %+v %+v", sa, sb)
	}
	closeTo := func(got *float64, want float64) bool { return got != nil && math.Abs(*got-want) < 1e-9 }
	if !closeTo(sa.Stats.AvMdMS, 6.5) || !closeTo(sa.Stats.AvSdMS, 0.625) {
		t.Fatalf("av md/av sd = %v/%v, want 6.5/0.625", sa.Stats.AvMdMS, sa.Stats.AvSdMS)
	}
	if !closeTo(sa.Stats.MedianSdMS, 3.5) {
		t.Fatalf("median sd = %v, want 3.5", sa.Stats.MedianSdMS)
	}
	if !closeTo(sa.Stats.AmAs, 10.4) {
		t.Fatalf("am/as = %v, want 10.4", sa.Stats.AmAs)
	}
	if !closeTo(sb.Stats.AvSdMS, 0) || sb.Stats.AmAs != nil {
		t.Fatalf("zero sd must leave am/as null: av sd=%v am/as=%v", sb.Stats.AvSdMS, sb.Stats.AmAs)
	}

	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key="+a.SeriesKey+"&from="+from, nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("from without to status = %d", rec.Code)
	}
	const secretKey = "unknown-secret-series-key"
	rec = doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key="+secretKey, nil, "", "", false)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown series status = %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretKey) {
		t.Fatalf("404 response must not echo the unknown series_key: %s", rec.Body.String())
	}
	many := make([]string, 49)
	for i := range many {
		many[i] = fmt.Sprintf("key-%02d", i)
	}
	if rec := doRequest(s, http.MethodGet, "/api/v1/graph?range=24h&series_key="+strings.Join(many, ","), nil, "", "", false); rec.Code != http.StatusBadRequest {
		t.Fatalf("49 series keys status = %d, want 400", rec.Code)
	}
}

func TestGraphAndSeriesAPIsReturnProbeDesc(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "probe-desc.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })

	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probes := []model.ProbeSpec{
		{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute, PayloadSize: 56},
		{Name: "tcp", Type: model.ProbeTCP, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute, Port: 443},
		{Name: "echo", Type: model.ProbeUDP, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute, Port: 7, Mode: model.UDPReply, PayloadSize: 32},
		{Name: "closed", Type: model.ProbeUDP, Family: model.FamilyIPv4, Samples: 5, Interval: time.Minute, Port: 9, Mode: model.UDPClosed, PayloadSize: 48},
	}
	want := map[string]string{
		"icmp":   "ICMP Echo Pings (56 Bytes)",
		"tcp":    "TCP Connect",
		"echo":   "UDP Echo Pings (32 Bytes)",
		"closed": "UDP Closed Port (48 Bytes)",
	}
	var assignments []model.Assignment
	var keys []string
	for _, probe := range probes {
		a := model.AssignmentFor(model.TargetSpec{
			ID: probe.Name, Title: probe.Name, Group: "Test", Host: "192.0.2.1", Probes: []string{probe.Name},
		}, probe)
		assignments = append(assignments, a)
		keys = append(keys, a.SeriesKey)
	}
	if err := store.RegisterAssignments(ctx, assignments); err != nil {
		t.Fatal(err)
	}
	rounds := make([]model.Round, 0, len(assignments))
	for _, a := range assignments {
		rounds = append(rounds, model.Round{
			SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 5, Received: 5,
			RTTMinUS: 1000, RTTMedianUS: 2000, RTTAvgUS: 2000, RTTMaxUS: 3000,
			DurationMS: 10, Resolved: "192.0.2.1",
		})
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	rt.Assignments = assignments
	rt.Probes = map[string]model.ProbeSpec{}
	for _, probe := range probes {
		rt.Probes[probe.Name] = probe
	}
	s := newTestAPI(rt, store)

	from := url.QueryEscape(base.Format(time.RFC3339))
	to := url.QueryEscape(base.Add(time.Minute).Format(time.RFC3339))
	q := url.Values{}
	for _, key := range keys {
		q.Add("series_key", key)
	}
	q.Set("from", base.Format(time.RFC3339))
	q.Set("to", base.Add(time.Minute).Format(time.RFC3339))
	q.Set("step", "1m")
	rec := doRequest(s, http.MethodGet, "/api/v1/graph?"+q.Encode(), nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("graph status = %d body=%s", rec.Code, rec.Body.String())
	}
	var graphPayload struct {
		Series []struct {
			SeriesKey       string `json:"series_key"`
			ProbeDesc       string `json:"probe_desc"`
			IntervalSeconds int64  `json:"interval_seconds"`
		} `json:"series"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &graphPayload); err != nil {
		t.Fatalf("decode graph: %v", err)
	}
	if len(graphPayload.Series) != len(assignments) {
		t.Fatalf("got %d series, want %d", len(graphPayload.Series), len(assignments))
	}
	byKey := make(map[string]string, len(graphPayload.Series))
	intervalByKey := make(map[string]int64, len(graphPayload.Series))
	for _, series := range graphPayload.Series {
		byKey[series.SeriesKey] = series.ProbeDesc
		intervalByKey[series.SeriesKey] = series.IntervalSeconds
	}
	for i, probe := range probes {
		if got := byKey[assignments[i].SeriesKey]; got != want[probe.Name] {
			t.Fatalf("%s probe_desc = %q, want %q", probe.Name, got, want[probe.Name])
		}
		if got := intervalByKey[assignments[i].SeriesKey]; got != 60 {
			t.Fatalf("%s interval_seconds = %d, want 60", probe.Name, got)
		}
	}

	seriesRec := doRequest(s, http.MethodGet,
		"/api/v1/series?series_key="+assignments[0].SeriesKey+"&from="+from+"&to="+to+"&step=1m",
		nil, "", "", false)
	if seriesRec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", seriesRec.Code, seriesRec.Body.String())
	}
	var seriesPayload struct {
		ProbeDesc string `json:"probe_desc"`
	}
	if err := json.Unmarshal(seriesRec.Body.Bytes(), &seriesPayload); err != nil {
		t.Fatalf("decode series: %v", err)
	}
	if seriesPayload.ProbeDesc != want["icmp"] {
		t.Fatalf("series probe_desc = %q, want %q", seriesPayload.ProbeDesc, want["icmp"])
	}
}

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
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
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
	s := newTestAPI(rt, store)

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

func TestSeriesAndGraphAPIReturnSmokeAndUptime(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "smoke.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 3, Interval: time.Minute}
	a := model.AssignmentFor(model.TargetSpec{ID: "alpha", Title: "alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	rt.Assignments = []model.Assignment{a}
	s := newTestAPI(rt, store)
	if err := store.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	rounds := []model.Round{
		{SeriesKey: a.SeriesKey, ScheduledAt: base, Sent: 3, Received: 2, RTTMinUS: 1000, RTTMaxUS: 3000, RTTMedianUS: 2000, RTTAvgUS: 2000, PingsUS: []uint32{1000, 3000}, Resolved: "192.0.2.1"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Minute), Sent: 3, Received: 3, RTTMinUS: 2000, RTTMaxUS: 6000, RTTMedianUS: 4000, RTTAvgUS: 4000, PingsUS: []uint32{2000, 4000, 6000}, Resolved: "192.0.2.2"},
		{SeriesKey: a.SeriesKey, ScheduledAt: base.Add(2 * time.Minute), Sent: 3, Received: 0, Resolved: "192.0.2.2"},
	}
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}

	from := url.QueryEscape(base.Format(time.RFC3339))
	to := url.QueryEscape(base.Add(3 * time.Minute).Format(time.RFC3339))
	check := func(label string, points []smokePoint) {
		t.Helper()
		if len(points) != 3 {
			t.Fatalf("%s: got %d points, want 3", label, len(points))
		}
		wantSmoke := [][]*float64{
			{ptrFloat(1000), ptrFloat(3000), nil},
			{ptrFloat(2000), ptrFloat(4000), ptrFloat(6000)},
			nil,
		}
		for i := range wantSmoke {
			got := points[i].SmokeUS
			if wantSmoke[i] == nil {
				if got != nil {
					t.Fatalf("%s: point %d smoke = %v, want omitted", label, i, got)
				}
			} else {
				if len(got) != 3 {
					t.Fatalf("%s: point %d smoke = %v, want 3 ranks", label, i, got)
				}
				for j := range wantSmoke[i] {
					if wantSmoke[i][j] == nil {
						if got[j] != nil {
							t.Fatalf("%s: point %d rank %d = %v, want null", label, i, j, *got[j])
						}
						continue
					}
					if got[j] == nil || math.Abs(*got[j]-*wantSmoke[i][j]) > 1e-9 {
						t.Fatalf("%s: point %d rank %d = %v, want %v", label, i, j, got[j], *wantSmoke[i][j])
					}
				}
			}
		}
		wantUptime := []*int64{ptrInt(0), ptrInt(0), ptrInt(60)}
		for i := range wantUptime {
			if points[i].UptimeS == nil || *points[i].UptimeS != *wantUptime[i] {
				t.Fatalf("%s: point %d uptime = %v, want %d", label, i, points[i].UptimeS, *wantUptime[i])
			}
		}
	}

	seriesRec := doRequest(s, http.MethodGet, "/api/v1/series?series_key="+a.SeriesKey+"&from="+from+"&to="+to+"&step=1m", nil, "", "", false)
	if seriesRec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", seriesRec.Code, seriesRec.Body.String())
	}
	var seriesPayload struct {
		Samples int          `json:"samples"`
		Points  []smokePoint `json:"points"`
	}
	if err := json.Unmarshal(seriesRec.Body.Bytes(), &seriesPayload); err != nil {
		t.Fatalf("decode series: %v", err)
	}
	if seriesPayload.Samples != 3 {
		t.Fatalf("series samples = %d, want 3", seriesPayload.Samples)
	}
	check("series", seriesPayload.Points)

	graphRec := doRequest(s, http.MethodGet, "/api/v1/graph?series_key="+a.SeriesKey+"&from="+from+"&to="+to+"&step=1m", nil, "", "", false)
	if graphRec.Code != http.StatusOK {
		t.Fatalf("graph status = %d body=%s", graphRec.Code, graphRec.Body.String())
	}
	var graphPayload struct {
		Series []struct {
			SampleCount int          `json:"samples"`
			Points      []smokePoint `json:"points"`
		} `json:"series"`
	}
	if err := json.Unmarshal(graphRec.Body.Bytes(), &graphPayload); err != nil {
		t.Fatalf("decode graph: %v", err)
	}
	if len(graphPayload.Series) != 1 || graphPayload.Series[0].SampleCount != 3 {
		t.Fatalf("unexpected graph payload: %+v", graphPayload)
	}
	check("graph", graphPayload.Series[0].Points)
}

func TestSmokeBudgetDropsOnlySmokeWhenExceeded(t *testing.T) {
	points := make([]model.Point, 2000)
	for i := range points {
		smoke := make([]*float64, 31)
		for j := range smoke {
			smoke[j] = ptrFloat(float64(i + j))
		}
		points[i].SmokeUS = smoke
		points[i].HasData = true
		points[i].LossPct = ptrFloat(1)
	}
	if got := countSmoke(points); got != 62000 || got <= maxSmokeValues {
		t.Fatalf("countSmoke = %d, want 62000 above cap %d", got, maxSmokeValues)
	}
	// This is the exact degradation applied by both handlers after the count
	// check: only smoke is dropped; the remaining point fields are untouched.
	clearSmoke(points)
	if got := countSmoke(points); got != 0 {
		t.Fatalf("smoke values after clear = %d, want 0", got)
	}
	for i := range points {
		if !points[i].HasData || points[i].LossPct == nil {
			t.Fatalf("point %d lost non-smoke fields during degradation", i)
		}
	}
}

func TestSeriesAPISmokeBudgetDegradesWholeResponse(t *testing.T) {
	ctx := context.Background()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ret := storage.Retention{Raw: 2 * time.Hour, Rollup5m: 24 * time.Hour, Rollup1h: 7 * 24 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "smoke-cap.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	store.SetClock(func() time.Time { return base })
	rt := testRuntime()
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	probe := model.ProbeSpec{Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4, Samples: 31, Interval: time.Second}
	a := model.AssignmentFor(model.TargetSpec{ID: "alpha", Title: "alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"}}, probe)
	rt.Assignments = []model.Assignment{a}
	s := newTestAPI(rt, store)
	if err := store.RegisterAssignments(ctx, []model.Assignment{a}); err != nil {
		t.Fatal(err)
	}
	const points = 2000
	rounds := make([]model.Round, 0, points)
	pings := make([]uint32, 31)
	for i := range pings {
		pings[i] = uint32(1000 + i)
	}
	for i := 0; i < points; i++ {
		rounds = append(rounds, model.Round{
			SeriesKey: a.SeriesKey, ScheduledAt: base.Add(time.Duration(i) * time.Second),
			Sent: 31, Received: 31, PingsUS: pings,
		})
	}
	// Ingest at the end of the window so no round is rejected as future.
	store.SetClock(func() time.Time { return base.Add(points * time.Second) })
	if _, err := store.IngestRounds(ctx, rounds); err != nil {
		t.Fatal(err)
	}
	from := url.QueryEscape(base.Format(time.RFC3339))
	to := url.QueryEscape(base.Add(points * time.Second).Format(time.RFC3339))
	rec := doRequest(s, http.MethodGet, "/api/v1/series?series_key="+a.SeriesKey+"&from="+from+"&to="+to+"&step=1s", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("series status = %d body=%s", rec.Code, rec.Body.String())
	}
	var payload struct {
		Points []smokePoint `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode series: %v", err)
	}
	if len(payload.Points) != points {
		t.Fatalf("points = %d, want %d", len(payload.Points), points)
	}
	for i := range payload.Points {
		p := payload.Points[i]
		if len(p.SmokeUS) != 0 {
			t.Fatalf("point %d kept %d smoke values above the budget", i, len(p.SmokeUS))
		}
		if !p.HasData || p.LossPct == nil {
			t.Fatalf("point %d lost non-smoke data during degradation", i)
		}
	}
}

func TestNormalizeSmokePadsAndTruncatesToSamples(t *testing.T) {
	short := []model.Point{{SmokeUS: []*float64{ptrFloat(1)}}, {}}
	normalizeSmoke(short, 3)
	if len(short[0].SmokeUS) != 3 || short[0].SmokeUS[0] == nil || short[0].SmokeUS[1] != nil || short[0].SmokeUS[2] != nil {
		t.Fatalf("padded smoke = %v", short[0].SmokeUS)
	}
	if short[1].SmokeUS != nil {
		t.Fatalf("unknown point gained smoke: %v", short[1].SmokeUS)
	}
	long := []model.Point{{SmokeUS: []*float64{ptrFloat(1), ptrFloat(2), ptrFloat(3)}}}
	normalizeSmoke(long, 2)
	if len(long[0].SmokeUS) != 2 {
		t.Fatalf("truncated smoke = %v", long[0].SmokeUS)
	}
	// A zero sample count (retired series) leaves the stored array alone.
	retired := []model.Point{{SmokeUS: []*float64{ptrFloat(1)}}}
	normalizeSmoke(retired, 0)
	if len(retired[0].SmokeUS) != 1 {
		t.Fatalf("retired series smoke changed: %v", retired[0].SmokeUS)
	}
}
func ptrFloat(v float64) *float64 { return &v }
func ptrInt(v int64) *int64       { return &v }
