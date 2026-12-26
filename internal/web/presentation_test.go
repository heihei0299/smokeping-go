package web

import (
	"encoding/json"
	"html"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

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
	rt.Storage = settings.StorageConfig{Raw: ret.Raw, Rollup5m: ret.Rollup5m, Rollup1h: ret.Rollup1h}
	p := settings.DefaultPresentation()
	p.Overview.Width = 640
	p.Overview.Height = 60
	p.Overview.Range = 2 * time.Hour
	p.Detail.Width = 700
	p.Detail.Height = 220
	p.Detail.Logarithmic = true
	p.Detail.LossBackground = true
	p.Detail.UptimeBackground = true
	p.Detail.NodataColor = "aabbcc"
	p.Detail.LossColors = []settings.ColorThreshold{
		{Threshold: 0, Color: "112233", Label: "zero"},
		{Threshold: 2, Color: "445566", Label: "two"},
	}
	p.Multihost.Colors = []string{"abcdef", "123456"}
	rt.Presentation = p
	s := New(Deps{Store: store, Config: func() *contract.Snapshot { return rt }, Version: "test", Logger: testLogger()})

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
	s := newTestServer(testRuntime())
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
	s := newTestServer(testRuntime())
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
