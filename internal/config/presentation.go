package config

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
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

type overviewPresentationYAML struct {
	Width  *int    `yaml:"width"`
	Height *int    `yaml:"height"`
	Range  *string `yaml:"range"`
}

type detailRangeYAML struct {
	Description string `yaml:"description"`
	Range       string `yaml:"range"`
}

type colorThresholdYAML struct {
	Threshold *float64 `yaml:"threshold"`
	Color     string   `yaml:"color"`
	Label     string   `yaml:"label"`
}

type detailPresentationYAML struct {
	Width            *int                 `yaml:"width"`
	Height           *int                 `yaml:"height"`
	UnisonTolerance  *float64             `yaml:"unison_tolerance"`
	Logarithmic      bool                 `yaml:"logarithmic"`
	LossBackground   bool                 `yaml:"loss_background"`
	UptimeBackground bool                 `yaml:"uptime_background"`
	MaxRTT           *float64             `yaml:"max_rtt"`
	NodataColor      *string              `yaml:"nodata_color"`
	LossColors       []colorThresholdYAML `yaml:"loss_colors"`
	UptimeColors     []colorThresholdYAML `yaml:"uptime_colors"`
	Ranges           []detailRangeYAML    `yaml:"ranges"`
}

type multihostPresentationYAML struct {
	Colors []string `yaml:"colors"`
}

type presentationYAML struct {
	Overview  overviewPresentationYAML  `yaml:"overview"`
	Detail    detailPresentationYAML    `yaml:"detail"`
	Multihost multihostPresentationYAML `yaml:"multihost"`
}

var (
	presentationSpanPattern = regexp.MustCompile(`^([0-9]+)([smhdwy])$`)
	presentationHexPattern  = regexp.MustCompile(`^[0-9a-f]{6}$`)
)

var presentationSpanUnits = map[string]uint64{
	"s": 1,
	"m": 60,
	"h": 60 * 60,
	"d": 24 * 60 * 60,
	"w": 7 * 24 * 60 * 60,
	"y": 365 * 24 * 60 * 60,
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

func parsePresentationSpan(field, value string) (time.Duration, error) {
	m := presentationSpanPattern.FindStringSubmatch(value)
	if m == nil {
		return 0, fmt.Errorf("%s: must be <number><s|m|h|d|w|y>, got %q", field, value)
	}
	n, err := strconv.ParseUint(m[1], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q", field, value)
	}
	if n == 0 {
		return 0, fmt.Errorf("%s: must be greater than 0", field)
	}
	unit := presentationSpanUnits[m[2]]
	if n > math.MaxUint64/unit {
		return 0, fmt.Errorf("%s: duration is too large", field)
	}
	seconds := n * unit
	if seconds > uint64(math.MaxInt64)/uint64(time.Second) {
		return 0, fmt.Errorf("%s: duration is too large", field)
	}
	return time.Duration(seconds) * time.Second, nil
}

func validPresentationText(field, s string) error {
	if strings.TrimSpace(s) == "" {
		return fmt.Errorf("%s: must not be empty", field)
	}
	if len(s) > 256 {
		return fmt.Errorf("%s: must be at most 256 bytes", field)
	}
	if !utf8.ValidString(s) || hasControl(s) {
		return fmt.Errorf("%s: contains invalid characters", field)
	}
	return nil
}

func compilePresentation(y presentationYAML, rt *Runtime) error {
	p := DefaultPresentation()
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	if y.Overview.Width != nil {
		p.Overview.Width = *y.Overview.Width
	}
	if p.Overview.Width < 10 {
		add("overview.width: must be an integer of at least 10")
	}
	if y.Overview.Height != nil {
		p.Overview.Height = *y.Overview.Height
	}
	if p.Overview.Height < 10 {
		add("overview.height: must be an integer of at least 10")
	}
	if y.Overview.Range != nil {
		span, err := parsePresentationSpan("overview.range", *y.Overview.Range)
		if err != nil {
			add("%v", err)
		} else {
			p.Overview.Range = span
		}
	}

	if y.Detail.Width != nil {
		p.Detail.Width = *y.Detail.Width
	}
	if p.Detail.Width < 10 {
		add("detail.width: must be an integer of at least 10")
	}
	if y.Detail.Height != nil {
		p.Detail.Height = *y.Detail.Height
	}
	if p.Detail.Height < 10 {
		add("detail.height: must be an integer of at least 10")
	}
	if y.Detail.UnisonTolerance != nil {
		p.Detail.UnisonTolerance = *y.Detail.UnisonTolerance
	}
	if math.IsNaN(p.Detail.UnisonTolerance) || math.IsInf(p.Detail.UnisonTolerance, 0) || p.Detail.UnisonTolerance <= 1 {
		add("detail.unison_tolerance: must be a finite number greater than 1")
	}
	p.Detail.Logarithmic = y.Detail.Logarithmic
	p.Detail.LossBackground = y.Detail.LossBackground
	p.Detail.UptimeBackground = y.Detail.UptimeBackground
	if y.Detail.MaxRTT != nil {
		v := *y.Detail.MaxRTT
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			add("detail.max_rtt: must be a finite number of seconds greater than 0")
		} else {
			p.Detail.MaxRTT = &v
		}
	}
	if y.Detail.NodataColor != nil {
		if !presentationHexPattern.MatchString(*y.Detail.NodataColor) {
			add("detail.nodata_color: must be 6 lowercase hex digits")
		} else {
			p.Detail.NodataColor = *y.Detail.NodataColor
		}
	}
	if y.Detail.LossColors != nil {
		if len(y.Detail.LossColors) == 0 {
			add("detail.loss_colors: must contain at least one row")
		}
		p.Detail.LossColors = compileColorThresholds("detail.loss_colors", y.Detail.LossColors, add)
	}
	if y.Detail.UptimeColors != nil {
		if len(y.Detail.UptimeColors) == 0 {
			add("detail.uptime_colors: must contain at least one row")
		}
		p.Detail.UptimeColors = compileColorThresholds("detail.uptime_colors", y.Detail.UptimeColors, add)
	}
	if y.Detail.Ranges != nil {
		if len(y.Detail.Ranges) == 0 {
			add("detail.ranges: must contain at least one row")
		}
		ranges := make([]DetailRange, 0, len(y.Detail.Ranges))
		for i, row := range y.Detail.Ranges {
			where := fmt.Sprintf("detail.ranges[%d]", i)
			if err := validPresentationText(where+".description", row.Description); err != nil {
				add("%v", err)
			}
			span, err := parsePresentationSpan(where+".range", row.Range)
			if err != nil {
				add("%v", err)
			}
			ranges = append(ranges, DetailRange{Description: row.Description, Range: span})
		}
		if len(ranges) > 0 {
			p.Detail.Ranges = ranges
		}
	}

	if y.Multihost.Colors != nil {
		if len(y.Multihost.Colors) == 0 {
			add("multihost.colors: must contain at least one colour")
		}
		colors := make([]string, 0, len(y.Multihost.Colors))
		for i, color := range y.Multihost.Colors {
			if !presentationHexPattern.MatchString(color) {
				add("multihost.colors[%d]: must be 6 lowercase hex digits", i)
				continue
			}
			colors = append(colors, color)
		}
		if len(colors) > 0 {
			p.Multihost.Colors = colors
		}
	}

	if len(problems) > 0 {
		return fmt.Errorf("presentation: %s", strings.Join(problems, "; "))
	}
	rt.Presentation = p
	return nil
}

func compileColorThresholds(name string, rows []colorThresholdYAML, add func(string, ...any)) []ColorThreshold {
	byThreshold := make(map[float64]ColorThreshold)
	for i, row := range rows {
		where := fmt.Sprintf("%s[%d]", name, i)
		if row.Threshold == nil {
			add("%s.threshold: is required", where)
			continue
		}
		threshold := *row.Threshold
		if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold < 0 {
			add("%s.threshold: must be a finite number of at least 0", where)
			continue
		}
		if !presentationHexPattern.MatchString(row.Color) {
			add("%s.color: must be 6 lowercase hex digits", where)
			continue
		}
		if err := validPresentationText(where+".label", row.Label); err != nil {
			add("%v", err)
			continue
		}
		// Like the upstream Perl hash assignment, a later row with the same
		// threshold replaces the earlier one.
		byThreshold[threshold] = ColorThreshold{Threshold: threshold, Color: row.Color, Label: row.Label}
	}
	out := make([]ColorThreshold, 0, len(byThreshold))
	for _, entry := range byThreshold {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Threshold < out[j].Threshold })
	return out
}
