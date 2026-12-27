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

// PointQueryOptions lets callers omit data that their consumer never reads.
// The zero value preserves the full raw/rollup and uptime payload used by
// detail charts and the single-series API.
type PointQueryOptions struct {
	OmitSmoke  bool
	OmitUptime bool
}
