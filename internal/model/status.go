package model

// SeriesStatus is a series and its most recent stored observation.
type SeriesStatus struct {
	Meta   SeriesMeta
	Latest *Round
	// LatestAggregate marks Latest as a rollup bucket aggregate rather than a
	// raw round. When true, Latest only carries bucket-level aggregates: its
	// timestamps are the bucket boundary, Sent/Received are sums over the
	// bucket, RTT* are bucket aggregates (RTTStddevUS is not maintained),
	// Error is empty and there is no per-round or per-sample semantics.
	LatestAggregate bool
}
