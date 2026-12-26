package views

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

// webPresentation is embedded in the page's data-presentation attribute. The
// CSP allows only same-origin scripts, so the presentation configuration is
// passed as data rather than inline JavaScript. Colours are CSS-ready
// "#rrggbb" strings; durations are whole seconds.
type webPresentation struct {
	Overview  webOverviewPresentation  `json:"overview"`
	Detail    webDetailPresentation    `json:"detail"`
	Multihost webMultihostPresentation `json:"multihost"`
}

type webOverviewPresentation struct {
	Width        int   `json:"width"`
	Height       int   `json:"height"`
	RangeSeconds int64 `json:"range_seconds"`
}

type webDetailRange struct {
	Description  string `json:"description"`
	RangeSeconds int64  `json:"range_seconds"`
}

type webColorThreshold struct {
	Threshold float64 `json:"threshold"`
	Color     string  `json:"color"`
	Label     string  `json:"label"`
}

type webDetailPresentation struct {
	Width            int                 `json:"width"`
	Height           int                 `json:"height"`
	UnisonTolerance  float64             `json:"unison_tolerance"`
	Logarithmic      bool                `json:"logarithmic"`
	LossBackground   bool                `json:"loss_background"`
	UptimeBackground bool                `json:"uptime_background"`
	MaxRTTSec        *float64            `json:"max_rtt_seconds"`
	NodataColor      *string             `json:"nodata_color"`
	LossColors       []webColorThreshold `json:"loss_colors"`
	UptimeColors     []webColorThreshold `json:"uptime_colors"`
	Ranges           []webDetailRange    `json:"ranges"`
}

type webMultihostPresentation struct {
	Colors []string `json:"colors"`
}

func cssColor(color string) string {
	return "#" + strings.ToLower(strings.TrimPrefix(color, "#"))
}

func webColorThresholds(rows []settings.ColorThreshold) []webColorThreshold {
	if rows == nil {
		return nil
	}
	out := make([]webColorThreshold, 0, len(rows))
	for _, row := range rows {
		out = append(out, webColorThreshold{
			Threshold: row.Threshold,
			Color:     cssColor(row.Color),
			Label:     row.Label,
		})
	}
	return out
}

// PresentationJSON encodes the presentation configuration for the page shell's
// data-presentation attribute.
func PresentationJSON(p settings.PresentationConfig) string {
	payload := webPresentation{
		Overview: webOverviewPresentation{
			Width:        p.Overview.Width,
			Height:       p.Overview.Height,
			RangeSeconds: int64(p.Overview.Range / time.Second),
		},
		Detail: webDetailPresentation{
			Width:            p.Detail.Width,
			Height:           p.Detail.Height,
			UnisonTolerance:  p.Detail.UnisonTolerance,
			Logarithmic:      p.Detail.Logarithmic,
			LossBackground:   p.Detail.LossBackground,
			UptimeBackground: p.Detail.UptimeBackground,
			MaxRTTSec:        p.Detail.MaxRTT,
			LossColors:       webColorThresholds(p.Detail.LossColors),
			UptimeColors:     webColorThresholds(p.Detail.UptimeColors),
			Ranges:           make([]webDetailRange, 0, len(p.Detail.Ranges)),
		},
		Multihost: webMultihostPresentation{Colors: make([]string, 0, len(p.Multihost.Colors))},
	}
	if p.Detail.NodataColor != "" {
		c := cssColor(p.Detail.NodataColor)
		payload.Detail.NodataColor = &c
	}
	for _, row := range p.Detail.Ranges {
		payload.Detail.Ranges = append(payload.Detail.Ranges, webDetailRange{
			Description:  row.Description,
			RangeSeconds: int64(row.Range / time.Second),
		})
	}
	for _, color := range p.Multihost.Colors {
		payload.Multihost.Colors = append(payload.Multihost.Colors, cssColor(color))
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return "{}"
	}
	return string(encoded)
}

// ProbeDescription is the stable human-readable description of what the Go
// probe measures. It is used in graph footers and legends.
func ProbeDescription(p model.ProbeSpec) string {
	switch p.Type {
	case model.ProbePing:
		return withPayload("ICMP Echo Pings", p.PayloadSize)
	case model.ProbeTCP:
		return "TCP Connect"
	case model.ProbeUDP:
		if p.Mode == model.UDPClosed {
			return withPayload("UDP Closed Port", p.PayloadSize)
		}
		return withPayload("UDP Echo Pings", p.PayloadSize)
	default:
		return p.Type
	}
}

func withPayload(base string, payload int) string {
	if payload <= 0 {
		return base
	}
	return fmt.Sprintf("%s (%d Bytes)", base, payload)
}
