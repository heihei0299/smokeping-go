package model

import "time"

// PointResult carries all buckets in the requested window, including empty
// buckets where HasData is false.
type PointResult struct {
	SeriesKey     string
	From          time.Time
	To            time.Time
	Step          time.Duration
	Points        []Point
	TotalSent     int64
	TotalReceived int64
}

// PointScratch holds caller-owned slices that a store may reuse for a point
// query. The returned PointResult aliases both slices and the numeric fields
// of its points point into Values, so a scratch buffer must not be reused
// until the caller is done reading the result.
type PointScratch struct {
	Points []Point
	Values []float64
}

// PointQueryOptions lets callers omit data that their consumer never reads.
// The zero value preserves the full raw/rollup and uptime payload used by
// detail charts and the single-series API.
type PointQueryOptions struct {
	OmitSmoke  bool
	OmitUptime bool
	// OverlayOnly asks for the minimal point shape used by overview and
	// compare overlays: median and standard deviation only. RTT average, min
	// and max are not computed, and smoke and uptime are omitted regardless
	// of the other flags.
	OverlayOnly bool
}
