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

	"github.com/heihei0299/smokeping-go/internal/settings"
)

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
	p := settings.DefaultPresentation()
	var problems []string
	add := func(format string, args ...any) {
		problems = append(problems, fmt.Sprintf(format, args...))
	}

	compilePresentationOverview(y.Overview, &p, add)
	compilePresentationDetail(y.Detail, &p, add)
	compilePresentationMultihost(y.Multihost, &p, add)

	if len(problems) > 0 {
		return fmt.Errorf("presentation: %s", strings.Join(problems, "; "))
	}
	rt.Presentation = p
	return nil
}

// compilePresentationOverview applies the overview block to p and records
// validation problems through add.
func compilePresentationOverview(y overviewPresentationYAML, p *settings.PresentationConfig, add func(string, ...any)) {
	if y.Width != nil {
		p.Overview.Width = *y.Width
	}
	if p.Overview.Width < 10 {
		add("overview.width: must be an integer of at least 10")
	}
	if y.Height != nil {
		p.Overview.Height = *y.Height
	}
	if p.Overview.Height < 10 {
		add("overview.height: must be an integer of at least 10")
	}
	if y.Range != nil {
		span, err := parsePresentationSpan("overview.range", *y.Range)
		if err != nil {
			add("%v", err)
		} else {
			p.Overview.Range = span
		}
	}
}

// compilePresentationDetail applies the detail block to p and records
// validation problems through add.
func compilePresentationDetail(y detailPresentationYAML, p *settings.PresentationConfig, add func(string, ...any)) {
	if y.Width != nil {
		p.Detail.Width = *y.Width
	}
	if p.Detail.Width < 10 {
		add("detail.width: must be an integer of at least 10")
	}
	if y.Height != nil {
		p.Detail.Height = *y.Height
	}
	if p.Detail.Height < 10 {
		add("detail.height: must be an integer of at least 10")
	}
	if y.UnisonTolerance != nil {
		p.Detail.UnisonTolerance = *y.UnisonTolerance
	}
	if math.IsNaN(p.Detail.UnisonTolerance) || math.IsInf(p.Detail.UnisonTolerance, 0) || p.Detail.UnisonTolerance <= 1 {
		add("detail.unison_tolerance: must be a finite number greater than 1")
	}
	p.Detail.Logarithmic = y.Logarithmic
	p.Detail.LossBackground = y.LossBackground
	p.Detail.UptimeBackground = y.UptimeBackground
	if y.MaxRTT != nil {
		v := *y.MaxRTT
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			add("detail.max_rtt: must be a finite number of seconds greater than 0")
		} else {
			p.Detail.MaxRTT = &v
		}
	}
	if y.NodataColor != nil {
		if !presentationHexPattern.MatchString(*y.NodataColor) {
			add("detail.nodata_color: must be 6 lowercase hex digits")
		} else {
			p.Detail.NodataColor = *y.NodataColor
		}
	}
	if y.LossColors != nil {
		if len(y.LossColors) == 0 {
			add("detail.loss_colors: must contain at least one row")
		}
		p.Detail.LossColors = compileColorThresholds("detail.loss_colors", y.LossColors, add)
	}
	if y.UptimeColors != nil {
		if len(y.UptimeColors) == 0 {
			add("detail.uptime_colors: must contain at least one row")
		}
		p.Detail.UptimeColors = compileColorThresholds("detail.uptime_colors", y.UptimeColors, add)
	}
	if y.Ranges != nil {
		if len(y.Ranges) == 0 {
			add("detail.ranges: must contain at least one row")
		}
		ranges := make([]settings.DetailRange, 0, len(y.Ranges))
		for i, row := range y.Ranges {
			where := fmt.Sprintf("detail.ranges[%d]", i)
			if err := validPresentationText(where+".description", row.Description); err != nil {
				add("%v", err)
			}
			span, err := parsePresentationSpan(where+".range", row.Range)
			if err != nil {
				add("%v", err)
			}
			ranges = append(ranges, settings.DetailRange{Description: row.Description, Range: span})
		}
		if len(ranges) > 0 {
			p.Detail.Ranges = ranges
		}
	}
}

// compilePresentationMultihost applies the multihost block to p and records
// validation problems through add.
func compilePresentationMultihost(y multihostPresentationYAML, p *settings.PresentationConfig, add func(string, ...any)) {
	if y.Colors != nil {
		if len(y.Colors) == 0 {
			add("multihost.colors: must contain at least one colour")
		}
		colors := make([]string, 0, len(y.Colors))
		for i, color := range y.Colors {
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
}

func compileColorThresholds(name string, rows []colorThresholdYAML, add func(string, ...any)) []settings.ColorThreshold {
	byThreshold := make(map[float64]settings.ColorThreshold)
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
		byThreshold[threshold] = settings.ColorThreshold{Threshold: threshold, Color: row.Color, Label: row.Label}
	}
	out := make([]settings.ColorThreshold, 0, len(byThreshold))
	for _, entry := range byThreshold {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Threshold < out[j].Threshold })
	return out
}
