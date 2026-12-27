package model

// SeriesStatus is a series and its most recent stored round.
type SeriesStatus struct {
	Meta   SeriesMeta
	Latest *Round
}
