package settings

import (
	"fmt"
	"sort"
	"strconv"
	"time"
)

// ColorThreshold is one row of the detail graph loss/uptime colour tables.
// Configured colours are stored as bare six-digit lowercase hex, without a
// leading '#', matching the upstream configuration format; the built-in
// default tables keep the upstream source values.
type ColorThreshold struct {
	Threshold float64
	Color     string
	Label     string
}

// DetailRange is one time tier of the detail graph. It is the YAML form of a
// row in the upstream Presentation.detail table (description + time span).
type DetailRange struct {
	Description string
	Range       time.Duration
}

// OverviewPresentation configures the small overview graphs.
type OverviewPresentation struct {
	Width  int
	Height int
	Range  time.Duration
}

// DetailPresentation configures the detail graph and the multihost graph that
// reuses its dimensions, limits and time tiers.
type DetailPresentation struct {
	Width           int
	Height          int
	UnisonTolerance float64
	Logarithmic     bool
	LossBackground  bool
	// UptimeBackground draws the full-height uptime bands and the Link Up
	// legend row. It is off by default so charts stay free of the coloured
	// background unless explicitly requested.
	UptimeBackground bool
	// MaxRTT is the optional upper limit in seconds; nil means unlimited.
	MaxRTT *float64
	// NodataColor is an optional bare six-digit lowercase hex colour.
	NodataColor string
	// LossColors is nil when the table is not configured. The upstream
	// default bins depend on the probe's sample count; use DefaultLossColors.
	LossColors []ColorThreshold
	// UptimeColors is expanded to the built-in default table when unset.
	UptimeColors []ColorThreshold
	Ranges       []DetailRange
}

// MultihostPresentation configures the shared multihost colour palette.
type MultihostPresentation struct {
	// Colors are bare six-digit lowercase hex strings, cycling per series.
	Colors []string
}

// PresentationConfig is the defaulted Presentation configuration block.
type PresentationConfig struct {
	Overview  OverviewPresentation
	Detail    DetailPresentation
	Multihost MultihostPresentation
}

var defaultMultihostColors = []string{
	"004586", "ff420e", "ffde20", "579d1c", "7e0021", "83caff",
	"314004", "aecf00", "4b1f6f", "ff950e", "c5000b", "0084d1",
}

var defaultUptimeColors = []ColorThreshold{
	{Threshold: 3600, Color: "FFD3D3", Label: "<1h"},
	{Threshold: 7200, Color: "FFE4C7", Label: "<2h"},
	{Threshold: 21600, Color: "FFF9BA", Label: "<6h"},
	{Threshold: 43200, Color: "F3FFC0", Label: "<12h"},
	{Threshold: 86400, Color: "E1FFCC", Label: "<1d"},
	{Threshold: 604800, Color: "BBFFCB", Label: "<1w"},
	{Threshold: 2592000, Color: "BAFFF5", Label: "<1m"},
	{Threshold: 1e100, Color: "DAECFF", Label: ">1m"},
}

// DefaultMultihostColors returns a copy of the upstream 12-colour palette.
func DefaultMultihostColors() []string {
	return append([]string(nil), defaultMultihostColors...)
}

// DefaultUptimeColors returns a copy of the upstream built-in uptime colour
// table. Thresholds are compared against uptime seconds.
func DefaultUptimeColors() []ColorThreshold {
	return append([]ColorThreshold(nil), defaultUptimeColors...)
}

// DefaultDetailRanges returns the four upstream config.dist detail time tiers.
func DefaultDetailRanges() []DetailRange {
	return []DetailRange{
		{Description: "Last 3 Hours", Range: 3 * time.Hour},
		{Description: "Last 30 Hours", Range: 30 * time.Hour},
		{Description: "Last 10 Days", Range: 10 * 24 * time.Hour},
		{Description: "Last 360 Days", Range: 360 * 24 * time.Hour},
	}
}

// DefaultPresentation returns the defaulted Presentation block.
func DefaultPresentation() PresentationConfig {
	return PresentationConfig{
		Overview: OverviewPresentation{Width: 600, Height: 50, Range: 10 * time.Hour},
		Detail: DetailPresentation{
			Width:           600,
			Height:          200,
			UnisonTolerance: 2,
			UptimeColors:    DefaultUptimeColors(),
			Ranges:          DefaultDetailRanges(),
		},
		Multihost: MultihostPresentation{Colors: DefaultMultihostColors()},
	}
}

// DefaultLossColors reproduces the upstream default loss-colour bins for a
// probe that takes pings samples per round. Entries use the upstream
// display_range labels and later duplicate thresholds overwrite earlier ones.
func DefaultLossColors(pings int) []ColorThreshold {
	if pings < 1 {
		return nil
	}
	per01 := maxInt(int(0.01*float64(pings)), 1)
	per05 := maxInt(int(0.05*float64(pings)), 2)
	per10 := maxInt(int(0.10*float64(pings)), 3)
	per25 := maxInt(int(0.25*float64(pings)), 4)
	per50 := maxInt(int(0.50*float64(pings)), 5)
	entries := make(map[float64]ColorThreshold)
	put := func(threshold float64, color, label string) {
		entries[threshold] = ColorThreshold{Threshold: threshold, Color: color, Label: label}
	}
	put(0, "26ff00", "0")
	put(float64(per01), "00b8ff", displayLossRange(1, per01))
	put(float64(per05), "0059ff", displayLossRange(per01+1, per05))
	put(float64(per10), "7e00ff", displayLossRange(per05+1, per10))
	put(float64(per25), "ff00ff", displayLossRange(per10+1, per25))
	put(float64(per50), "ff5500", displayLossRange(per25+1, per50))
	put(float64(pings-1), "ff0000", displayLossRange(per50+1, pings-1))
	put(float64(pings), "a00000", fmt.Sprintf("%d/%d", pings, pings))
	out := make([]ColorThreshold, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Threshold < out[j].Threshold })
	return out
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func displayLossRange(lower, upper int) string {
	if upper < lower {
		return strconv.Itoa(upper)
	}
	if upper > lower {
		return strconv.Itoa(lower) + "-" + strconv.Itoa(upper)
	}
	return strconv.Itoa(lower)
}
