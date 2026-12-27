package settings

import (
	"reflect"
	"testing"
	"time"
)

func TestDefaultMultihostColors(t *testing.T) {
	want := []string{
		"004586", "ff420e", "ffde20", "579d1c", "7e0021", "83caff",
		"314004", "aecf00", "4b1f6f", "ff950e", "c5000b", "0084d1",
	}
	first := DefaultMultihostColors()
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("DefaultMultihostColors() = %v, want %v", first, want)
	}
	first[0] = "ffffff"
	if again := DefaultMultihostColors(); !reflect.DeepEqual(again, want) {
		t.Fatalf("DefaultMultihostColors() changed after mutating a returned slice: %v", again)
	}
}

func TestDefaultUptimeColors(t *testing.T) {
	want := []ColorThreshold{
		{Threshold: 3600, Color: "FFD3D3", Label: "<1h"},
		{Threshold: 7200, Color: "FFE4C7", Label: "<2h"},
		{Threshold: 21600, Color: "FFF9BA", Label: "<6h"},
		{Threshold: 43200, Color: "F3FFC0", Label: "<12h"},
		{Threshold: 86400, Color: "E1FFCC", Label: "<1d"},
		{Threshold: 604800, Color: "BBFFCB", Label: "<1w"},
		{Threshold: 2592000, Color: "BAFFF5", Label: "<1m"},
		{Threshold: 1e100, Color: "DAECFF", Label: ">1m"},
	}
	first := DefaultUptimeColors()
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("DefaultUptimeColors() = %v, want %v", first, want)
	}
	first[0].Color = "000000"
	if again := DefaultUptimeColors(); !reflect.DeepEqual(again, want) {
		t.Fatalf("DefaultUptimeColors() changed after mutating a returned slice: %v", again)
	}
}

func TestDefaultDetailRanges(t *testing.T) {
	want := []DetailRange{
		{Description: "Last 3 Hours", Range: 3 * time.Hour},
		{Description: "Last 30 Hours", Range: 30 * time.Hour},
		{Description: "Last 10 Days", Range: 10 * 24 * time.Hour},
		{Description: "Last 360 Days", Range: 360 * 24 * time.Hour},
	}
	first := DefaultDetailRanges()
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("DefaultDetailRanges() = %v, want %v", first, want)
	}
	first[0].Description = "changed"
	if again := DefaultDetailRanges(); !reflect.DeepEqual(again, want) {
		t.Fatalf("DefaultDetailRanges() changed after mutating a returned slice: %v", again)
	}
}

func TestDefaultPresentation(t *testing.T) {
	before := DefaultPresentation()
	p := DefaultPresentation()
	if p.Overview.Width != 600 || p.Overview.Height != 50 || p.Overview.Range != 10*time.Hour {
		t.Fatalf("overview defaults = %+v", p.Overview)
	}
	if p.Detail.Width != 600 || p.Detail.Height != 200 || p.Detail.UnisonTolerance != 2 {
		t.Fatalf("detail defaults = %+v", p.Detail)
	}
	if p.Detail.Logarithmic || p.Detail.LossBackground || p.Detail.UptimeBackground {
		t.Fatalf("detail boolean defaults = %+v", p.Detail)
	}
	if p.Detail.MaxRTT != nil || p.Detail.NodataColor != "" || p.Detail.LossColors != nil {
		t.Fatalf("detail optional defaults = %+v", p.Detail)
	}
	if !reflect.DeepEqual(p.Detail.UptimeColors, DefaultUptimeColors()) {
		t.Fatalf("detail uptime colors = %v", p.Detail.UptimeColors)
	}
	if !reflect.DeepEqual(p.Detail.Ranges, DefaultDetailRanges()) {
		t.Fatalf("detail ranges = %v", p.Detail.Ranges)
	}
	if !reflect.DeepEqual(p.Multihost.Colors, DefaultMultihostColors()) {
		t.Fatalf("multihost colors = %v", p.Multihost.Colors)
	}

	// Each call returns fresh tables; mutating one result must not leak into
	// later callers.
	p.Detail.UptimeColors[0].Color = "000000"
	p.Detail.Ranges[0].Description = "changed"
	p.Multihost.Colors[0] = "000000"
	if after := DefaultPresentation(); !reflect.DeepEqual(after, before) {
		t.Fatalf("DefaultPresentation() changed after mutating a returned value: %+v", after)
	}
}

func TestDefaultLossColors(t *testing.T) {
	cases := []struct {
		pings int
		want  []ColorThreshold
	}{
		{pings: 0, want: nil},
		{pings: -5, want: nil},
		{pings: 1, want: []ColorThreshold{
			{Threshold: 0, Color: "ff0000", Label: "0"},
			{Threshold: 1, Color: "a00000", Label: "1/1"},
			{Threshold: 2, Color: "0059ff", Label: "2"},
			{Threshold: 3, Color: "7e00ff", Label: "3"},
			{Threshold: 4, Color: "ff00ff", Label: "4"},
			{Threshold: 5, Color: "ff5500", Label: "5"},
		}},
		{pings: 5, want: []ColorThreshold{
			{Threshold: 0, Color: "26ff00", Label: "0"},
			{Threshold: 1, Color: "00b8ff", Label: "1"},
			{Threshold: 2, Color: "0059ff", Label: "2"},
			{Threshold: 3, Color: "7e00ff", Label: "3"},
			{Threshold: 4, Color: "ff0000", Label: "4"},
			{Threshold: 5, Color: "a00000", Label: "5/5"},
		}},
		{pings: 10, want: []ColorThreshold{
			{Threshold: 0, Color: "26ff00", Label: "0"},
			{Threshold: 1, Color: "00b8ff", Label: "1"},
			{Threshold: 2, Color: "0059ff", Label: "2"},
			{Threshold: 3, Color: "7e00ff", Label: "3"},
			{Threshold: 4, Color: "ff00ff", Label: "4"},
			{Threshold: 5, Color: "ff5500", Label: "5"},
			{Threshold: 9, Color: "ff0000", Label: "6-9"},
			{Threshold: 10, Color: "a00000", Label: "10/10"},
		}},
		{pings: 100, want: []ColorThreshold{
			{Threshold: 0, Color: "26ff00", Label: "0"},
			{Threshold: 1, Color: "00b8ff", Label: "1"},
			{Threshold: 5, Color: "0059ff", Label: "2-5"},
			{Threshold: 10, Color: "7e00ff", Label: "6-10"},
			{Threshold: 25, Color: "ff00ff", Label: "11-25"},
			{Threshold: 50, Color: "ff5500", Label: "26-50"},
			{Threshold: 99, Color: "ff0000", Label: "51-99"},
			{Threshold: 100, Color: "a00000", Label: "100/100"},
		}},
	}
	for _, tc := range cases {
		got := DefaultLossColors(tc.pings)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("DefaultLossColors(%d) = %+v, want %+v", tc.pings, got, tc.want)
			continue
		}
		if len(got) > 0 {
			got[0].Color = "000000"
			if again := DefaultLossColors(tc.pings); !reflect.DeepEqual(again, tc.want) {
				t.Errorf("DefaultLossColors(%d) changed after mutating a returned slice: %+v", tc.pings, again)
			}
		}
	}
}
