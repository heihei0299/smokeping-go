package web

import (
	"context"
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func TestProbeDescription(t *testing.T) {
	cases := []struct {
		name string
		spec model.ProbeSpec
		want string
	}{
		{"ping", model.ProbeSpec{Type: model.ProbePing, PayloadSize: 56}, "ICMP Echo Pings (56 Bytes)"},
		{"ping without payload", model.ProbeSpec{Type: model.ProbePing}, "ICMP Echo Pings"},
		{"tcping", model.ProbeSpec{Type: model.ProbeTCP, Port: 443, PayloadSize: 56}, "TCP Connect"},
		{"udping echo", model.ProbeSpec{Type: model.ProbeUDP, Mode: model.UDPReply, PayloadSize: 32}, "UDP Echo Pings (32 Bytes)"},
		{"udping empty mode is echo", model.ProbeSpec{Type: model.ProbeUDP, PayloadSize: 32}, "UDP Echo Pings (32 Bytes)"},
		{"udping closed", model.ProbeSpec{Type: model.ProbeUDP, Mode: model.UDPClosed, PayloadSize: 48}, "UDP Closed Port (48 Bytes)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := probeDescription(tc.spec); got != tc.want {
				t.Fatalf("probeDescription = %q, want %q", got, tc.want)
			}
		})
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
	rt.Storage = config.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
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
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})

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

type renderedPresentation struct {
	Overview struct {
		Width        int   `json:"width"`
		Height       int   `json:"height"`
		RangeSeconds int64 `json:"range_seconds"`
	} `json:"overview"`
	Detail struct {
		Width            int     `json:"width"`
		Height           int     `json:"height"`
		Logarithmic      bool    `json:"logarithmic"`
		LossBackground   bool    `json:"loss_background"`
		UptimeBackground bool    `json:"uptime_background"`
		NodataColor      *string `json:"nodata_color"`
		LossColors       []struct {
			Threshold float64 `json:"threshold"`
			Color     string  `json:"color"`
			Label     string  `json:"label"`
		} `json:"loss_colors"`
		Ranges []struct {
			Description  string `json:"description"`
			RangeSeconds int64  `json:"range_seconds"`
		} `json:"ranges"`
		UptimeColors []struct {
			Threshold float64 `json:"threshold"`
			Color     string  `json:"color"`
			Label     string  `json:"label"`
		} `json:"uptime_colors"`
	} `json:"detail"`
	Multihost struct {
		Colors []string `json:"colors"`
	} `json:"multihost"`
}

func extractPresentation(t *testing.T, body string) renderedPresentation {
	t.Helper()
	const marker = `data-presentation="`
	start := strings.Index(body, marker)
	if start < 0 {
		t.Fatalf("page is missing the data-presentation attribute")
	}
	start += len(marker)
	end := strings.Index(body[start:], `"`)
	if end < 0 {
		t.Fatalf("unterminated data-presentation attribute")
	}
	raw := html.UnescapeString(body[start : start+end])
	var payload renderedPresentation
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode data-presentation %q: %v", raw, err)
	}
	return payload
}

func TestPresentationDataAttributeOnPages(t *testing.T) {
	ret := storage.Retention{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	store, err := storage.Open(filepath.Join(t.TempDir(), "pages.db"), ret)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	p := config.DefaultPresentation()
	p.Overview.Width = 640
	p.Overview.Height = 60
	p.Overview.Range = 2 * time.Hour
	p.Detail.Width = 700
	p.Detail.Height = 220
	p.Detail.Logarithmic = true
	p.Detail.LossBackground = true
	p.Detail.UptimeBackground = true
	p.Detail.NodataColor = "aabbcc"
	p.Detail.LossColors = []config.ColorThreshold{
		{Threshold: 0, Color: "112233", Label: "zero"},
		{Threshold: 2, Color: "445566", Label: "two"},
	}
	p.Multihost.Colors = []string{"abcdef", "123456"}
	rt.Presentation = p
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})

	for _, path := range []string{"/", "/compare"} {
		rec := doRequest(s, http.MethodGet, path, nil, "", "", false)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d body=%s", path, rec.Code, rec.Body.String())
		}
		payload := extractPresentation(t, rec.Body.String())
		if payload.Overview.Width != 640 || payload.Overview.Height != 60 || payload.Overview.RangeSeconds != 7200 {
			t.Fatalf("GET %s overview payload = %+v", path, payload.Overview)
		}
		if payload.Detail.Width != 700 || payload.Detail.Height != 220 {
			t.Fatalf("GET %s detail payload = %+v", path, payload.Detail)
		}
		if !payload.Detail.Logarithmic || !payload.Detail.LossBackground || !payload.Detail.UptimeBackground {
			t.Fatalf("GET %s detail options payload = %+v", path, payload.Detail)
		}
		if payload.Detail.NodataColor == nil || *payload.Detail.NodataColor != "#aabbcc" {
			t.Fatalf("GET %s nodata color payload = %+v", path, payload.Detail.NodataColor)
		}
		if len(payload.Detail.LossColors) != 2 || payload.Detail.LossColors[0].Threshold != 0 ||
			payload.Detail.LossColors[0].Color != "#112233" || payload.Detail.LossColors[1].Label != "two" {
			t.Fatalf("GET %s loss colors payload = %+v", path, payload.Detail.LossColors)
		}
		if len(payload.Detail.Ranges) != 4 || payload.Detail.Ranges[0].Description != "Last 3 Hours" ||
			payload.Detail.Ranges[0].RangeSeconds != 10800 {
			t.Fatalf("GET %s ranges payload = %+v", path, payload.Detail.Ranges)
		}
		if len(payload.Detail.UptimeColors) != 8 || payload.Detail.UptimeColors[0].Color != "#ffd3d3" {
			t.Fatalf("GET %s uptime colours payload = %+v", path, payload.Detail.UptimeColors)
		}
		if len(payload.Multihost.Colors) != 2 || payload.Multihost.Colors[0] != "#abcdef" ||
			payload.Multihost.Colors[1] != "#123456" {
			t.Fatalf("GET %s multihost colours payload = %+v", path, payload.Multihost.Colors)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "script-src 'self'") {
			t.Fatalf("GET %s CSP = %q", path, csp)
		}
	}
}

func TestComparePageShellUsesCompareEntry(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	rec := doRequest(s, http.MethodGet, "/compare?series_key=any", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("compare status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="app" data-page="compare"`,
		`data-presentation="`,
		`src="/static/dist/assets/compare-`,
		`<link rel="preload" as="fetch" href="/api/v1/targets" crossorigin="anonymous">`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("compare shell missing %q", want)
		}
	}
	for _, absent := range []string{`id="navigator-form"`, `id="compare-panel"`, `src="/static/app.js"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("compare shell still contains client markup %q", absent)
		}
	}
}

func TestEmbeddedViteEntryAndDistAssets(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	rec := doRequest(s, http.MethodGet, "/", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("home status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	scriptRe := regexp.MustCompile(`<script type="module" src="(/static/dist/assets/[^"]+\.js)"></script>`)
	scriptMatches := scriptRe.FindAllStringSubmatch(body, -1)
	if len(scriptMatches) != 1 {
		t.Fatalf("home page should have exactly one module entry script, got %d: %s", len(scriptMatches), body)
	}
	if strings.Count(body, "<script") != strings.Count(body, `<script type="module" src="`) {
		t.Fatalf("home page contains an inline or non-module script: %s", body)
	}
	if !strings.Contains(body, `rel="modulepreload"`) {
		t.Fatal("home page is missing modulepreload links")
	}
	if !strings.Contains(body, `<link rel="preload" as="fetch" href="/api/v1/targets" crossorigin="anonymous">`) {
		t.Fatal("home page is missing the targets preload link")
	}
	// uPlot CSS travels with the lazily imported chart chunk; only the global
	// app stylesheet is linked synchronously from the page shell.
	if !strings.Contains(body, `rel="stylesheet" href="/static/app.css`) {
		t.Fatal("home page is missing the global stylesheet")
	}
	cssRe := regexp.MustCompile(`<link rel="stylesheet" href="(/static/dist/assets/[^"]+\.css)">`)
	if cssMatches := cssRe.FindAllStringSubmatch(body, -1); len(cssMatches) != 0 {
		t.Fatalf("home page eagerly links the async chart stylesheet: %v", cssMatches)
	}

	scriptPath := scriptMatches[0][1]
	js := doRequest(s, http.MethodGet, scriptPath, nil, "", "", false)
	if js.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d", scriptPath, js.Code)
	}
	if ct := js.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("%s content-type = %q", scriptPath, ct)
	}
	if cc := js.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("%s cache-control = %q", scriptPath, cc)
	}
	if js.Body.Len() < 1000 {
		t.Fatalf("%s body is only %d bytes", scriptPath, js.Body.Len())
	}

	req := httptest.NewRequest(http.MethodGet, scriptPath, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	gzRec := httptest.NewRecorder()
	s.ServeHTTP(gzRec, req)
	if gzRec.Code != http.StatusOK || gzRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip %s status=%d encoding=%q", scriptPath, gzRec.Code, gzRec.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(gzRec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("gzip %s missing Vary header", scriptPath)
	}

	missing := doRequest(s, http.MethodGet, "/static/dist/assets/missing.js", nil, "", "", false)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("missing dist asset status = %d", missing.Code)
	}
	if cc := missing.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("missing dist asset cache-control = %q", cc)
	}
}
