package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/settings"
)

func presentationDoc(block string) []byte {
	return []byte(validServerConfig + "\n" + block)
}

func TestPresentationDefaults(t *testing.T) {
	rt, err := Parse([]byte(validServerConfig), "defaults.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p := rt.Presentation
	if p.Overview.Width != 600 || p.Overview.Height != 50 || p.Overview.Range != 10*time.Hour {
		t.Fatalf("unexpected overview defaults: %+v", p.Overview)
	}
	if p.Detail.Width != 600 || p.Detail.Height != 200 || p.Detail.UnisonTolerance != 2 {
		t.Fatalf("unexpected detail defaults: %+v", p.Detail)
	}
	if p.Detail.Logarithmic || p.Detail.LossBackground || p.Detail.UptimeBackground {
		t.Fatalf("detail booleans must default to false: %+v", p.Detail)
	}
	if p.Detail.MaxRTT != nil || p.Detail.NodataColor != "" {
		t.Fatalf("optional detail values must default to unset: %+v", p.Detail)
	}
	if p.Detail.LossColors != nil {
		t.Fatalf("loss_colors must stay unset so the built-in per-sample default applies: %+v", p.Detail.LossColors)
	}
	if len(p.Detail.UptimeColors) != 8 || p.Detail.UptimeColors[0].Threshold != 3600 ||
		p.Detail.UptimeColors[0].Color != "FFD3D3" || p.Detail.UptimeColors[0].Label != "<1h" ||
		p.Detail.UptimeColors[7].Threshold != 1e100 || p.Detail.UptimeColors[7].Label != ">1m" {
		t.Fatalf("unexpected uptime colour defaults: %+v", p.Detail.UptimeColors)
	}
	wantRanges := []settings.DetailRange{
		{Description: "Last 3 Hours", Range: 3 * time.Hour},
		{Description: "Last 30 Hours", Range: 30 * time.Hour},
		{Description: "Last 10 Days", Range: 10 * 24 * time.Hour},
		{Description: "Last 360 Days", Range: 360 * 24 * time.Hour},
	}
	if !reflect.DeepEqual(p.Detail.Ranges, wantRanges) {
		t.Fatalf("unexpected detail ranges: %+v", p.Detail.Ranges)
	}
	wantColors := []string{
		"004586", "ff420e", "ffde20", "579d1c", "7e0021", "83caff",
		"314004", "aecf00", "4b1f6f", "ff950e", "c5000b", "0084d1",
	}
	if !reflect.DeepEqual(p.Multihost.Colors, wantColors) {
		t.Fatalf("unexpected multihost palette: %+v", p.Multihost.Colors)
	}
}

func TestPresentationCustomTables(t *testing.T) {
	doc := presentationDoc(`
presentation:
  overview:
    width: 640
    height: 60
    range: 2d
  detail:
    width: 800
    height: 240
    unison_tolerance: 1.5
    logarithmic: true
    loss_background: true
    uptime_background: true
    max_rtt: 2.5
    nodata_color: "aabbcc"
    loss_colors:
      - {threshold: 5, color: "ff0000", label: "5/5"}
      - {threshold: 0, color: "26ff00", label: "0"}
      - {threshold: 5, color: "aa0000", label: "5/5 again"}
    uptime_colors:
      - {threshold: 60, color: "ffd3d3", label: "<1m"}
    ranges:
      - {description: "Last Hour", range: "1h"}
      - {description: "Last Year", range: "1y"}
  multihost:
    colors: ["123456", "abcdef"]
`)
	rt, err := Parse(doc, "custom.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	p := rt.Presentation
	if p.Overview.Width != 640 || p.Overview.Height != 60 || p.Overview.Range != 2*24*time.Hour {
		t.Fatalf("unexpected overview: %+v", p.Overview)
	}
	if p.Detail.Width != 800 || p.Detail.Height != 240 || p.Detail.UnisonTolerance != 1.5 ||
		!p.Detail.Logarithmic || !p.Detail.LossBackground || !p.Detail.UptimeBackground ||
		p.Detail.NodataColor != "aabbcc" {
		t.Fatalf("unexpected detail: %+v", p.Detail)
	}
	if p.Detail.MaxRTT == nil || *p.Detail.MaxRTT != 2.5 {
		t.Fatalf("max_rtt = %v, want 2.5", p.Detail.MaxRTT)
	}
	if len(p.Detail.LossColors) != 2 {
		t.Fatalf("loss_colors = %+v", p.Detail.LossColors)
	}
	if p.Detail.LossColors[0].Threshold != 0 || p.Detail.LossColors[0].Color != "26ff00" ||
		p.Detail.LossColors[0].Label != "0" {
		t.Fatalf("first loss colour = %+v", p.Detail.LossColors[0])
	}
	// A duplicate threshold follows the upstream hash semantics: last wins.
	if p.Detail.LossColors[1].Threshold != 5 || p.Detail.LossColors[1].Color != "aa0000" ||
		p.Detail.LossColors[1].Label != "5/5 again" {
		t.Fatalf("duplicate loss threshold = %+v", p.Detail.LossColors[1])
	}
	if len(p.Detail.UptimeColors) != 1 || p.Detail.UptimeColors[0].Threshold != 60 ||
		p.Detail.UptimeColors[0].Color != "ffd3d3" || p.Detail.UptimeColors[0].Label != "<1m" {
		t.Fatalf("uptime_colors = %+v", p.Detail.UptimeColors)
	}
	wantRanges := []settings.DetailRange{
		{Description: "Last Hour", Range: time.Hour},
		{Description: "Last Year", Range: 365 * 24 * time.Hour},
	}
	if !reflect.DeepEqual(p.Detail.Ranges, wantRanges) {
		t.Fatalf("ranges = %+v", p.Detail.Ranges)
	}
	if !reflect.DeepEqual(p.Multihost.Colors, []string{"123456", "abcdef"}) {
		t.Fatalf("multihost colours = %+v", p.Multihost.Colors)
	}
}

func TestPresentationSpanUnits(t *testing.T) {
	units := map[string]time.Duration{
		"1s":   time.Second,
		"2m":   2 * time.Minute,
		"3h":   3 * time.Hour,
		"4d":   4 * 24 * time.Hour,
		"5w":   5 * 7 * 24 * time.Hour,
		"6y":   6 * 365 * 24 * time.Hour,
		"10h":  10 * time.Hour,
		"360d": 360 * 24 * time.Hour,
	}
	for span, want := range units {
		doc := presentationDoc(fmt.Sprintf("presentation:\n  overview:\n    range: %q\n", span))
		rt, err := Parse(doc, "span.yaml", ModeServer)
		if err != nil {
			t.Fatalf("range %q: %v", span, err)
		}
		if got := rt.Presentation.Overview.Range; got != want {
			t.Fatalf("range %q = %v, want %v", span, got, want)
		}
	}
	for _, span := range []string{"", "10", "1.5h", "10H", "10z", "0s", "-1h", "1h30m", " 1h", "999999999999999999999y"} {
		doc := presentationDoc(fmt.Sprintf("presentation:\n  overview:\n    range: %q\n", span))
		if _, err := Parse(doc, "bad-span.yaml", ModeServer); err == nil {
			t.Errorf("range %q should be rejected", span)
		}
	}
}

func TestPresentationRejectsInvalidValuesAndUnknownKeys(t *testing.T) {
	cases := map[string]string{
		"unknown presentation key": `presentation:
  bogus: 1
`,
		"unknown overview key": `presentation:
  overview:
    bogus: 1
`,
		"unknown detail key": `presentation:
  detail:
    bogus: 1
`,
		"unknown multihost key": `presentation:
  multihost:
    bogus: 1
`,
		"unknown range row key": `presentation:
  detail:
    ranges:
      - {description: "Last Hour", range: "1h", bogus: 1}
`,
		"overview width too small":  "presentation:\n  overview:\n    width: 9\n",
		"overview height too small": "presentation:\n  overview:\n    height: 9\n",
		"detail width too small":    "presentation:\n  detail:\n    width: 9\n",
		"detail height too small":   "presentation:\n  detail:\n    height: 9\n",
		"unison tolerance one": `presentation:
  detail:
    unison_tolerance: 1
`,
		"unison tolerance below one": `presentation:
  detail:
    unison_tolerance: 0.5
`,
		"max rtt zero": `presentation:
  detail:
    max_rtt: 0
`,
		"max rtt negative": `presentation:
  detail:
    max_rtt: -1
`,
		"nodata colour short": `presentation:
  detail:
    nodata_color: "12345"
`,
		"nodata colour hash": `presentation:
  detail:
    nodata_color: "#aabbcc"
`,
		"nodata colour uppercase": `presentation:
  detail:
    nodata_color: "AABBCC"
`,
		"empty loss colours": `presentation:
  detail:
    loss_colors: []
`,
		"loss colour missing threshold": `presentation:
  detail:
    loss_colors:
      - {color: "26ff00", label: "0"}
`,
		"loss colour negative threshold": `presentation:
  detail:
    loss_colors:
      - {threshold: -1, color: "26ff00", label: "0"}
`,
		"loss colour bad hex": `presentation:
  detail:
    loss_colors:
      - {threshold: 0, color: "26ff0", label: "0"}
`,
		"loss colour missing label": `presentation:
  detail:
    loss_colors:
      - {threshold: 0, color: "26ff00", label: ""}
`,
		"empty uptime colours": `presentation:
  detail:
    uptime_colors: []
`,
		"empty ranges": `presentation:
  detail:
    ranges: []
`,
		"range missing description": `presentation:
  detail:
    ranges:
      - {description: "", range: "1h"}
`,
		"range missing span": `presentation:
  detail:
    ranges:
      - {description: "Last Hour", range: "1"}
`,
		"empty multihost colours": `presentation:
  multihost:
    colors: []
`,
		"multihost colour bad hex": `presentation:
  multihost:
    colors: ["12345"]
`,
		"multihost colour uppercase": `presentation:
  multihost:
    colors: ["AABBCC"]
`,
	}
	for name, block := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse(presentationDoc(block), "bad-presentation.yaml", ModeServer); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestPresentationValidationReportsFieldNames(t *testing.T) {
	_, err := Parse(presentationDoc("presentation:\n  overview:\n    width: 5\n  detail:\n    max_rtt: 0\n"), "bad.yaml", ModeServer)
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"presentation:", "overview.width", "detail.max_rtt"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err.Error(), want)
		}
	}
}

func TestDefaultLossColors(t *testing.T) {
	type row struct {
		threshold float64
		color     string
		label     string
	}
	cases := []struct {
		pings int
		want  []row
	}{
		{5, []row{
			{0, "26ff00", "0"},
			{1, "00b8ff", "1"},
			{2, "0059ff", "2"},
			{3, "7e00ff", "3"},
			{4, "ff0000", "4"},
			{5, "a00000", "5/5"},
		}},
		{20, []row{
			{0, "26ff00", "0"},
			{1, "00b8ff", "1"},
			{2, "0059ff", "2"},
			{3, "7e00ff", "3"},
			{5, "ff00ff", "4-5"},
			{10, "ff5500", "6-10"},
			{19, "ff0000", "11-19"},
			{20, "a00000", "20/20"},
		}},
	}
	for _, tc := range cases {
		got := settings.DefaultLossColors(tc.pings)
		if len(got) != len(tc.want) {
			t.Fatalf("pings=%d: got %+v, want %+v", tc.pings, got, tc.want)
		}
		for i, want := range tc.want {
			if got[i].Threshold != want.threshold || got[i].Color != want.color || got[i].Label != want.label {
				t.Fatalf("pings=%d row %d: got %+v, want %+v", tc.pings, i, got[i], want)
			}
		}
	}
	if settings.DefaultLossColors(0) != nil {
		t.Fatal("DefaultLossColors(0) must be nil")
	}
}
