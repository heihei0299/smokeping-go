package api

import "github.com/heihei0299/smokeping-go/internal/model"

// maxSmokeValues caps the total number of per-rank smoke values returned by
// one API response. With the existing 2000 point limit and the 100 sample
// limit the worst case would be 200000 values, so responses that exceed this
// budget degrade by omitting smoke_us for every point (the other point fields
// stay intact). The front end treats omitted smoke as unknown and falls back
// to its [min,max] band.
const maxSmokeValues = 60000

// normalizeSmoke pads or truncates each point's smoke array to the probe's
// sample count. Points without smoke (nil/omitted) stay omitted. A zero
// sample count (retired series) keeps the stored array length unchanged.
func normalizeSmoke(points []model.Point, samples int) {
	if samples <= 0 {
		return
	}
	for i := range points {
		p := &points[i]
		if len(p.SmokeUS) == 0 {
			continue
		}
		if len(p.SmokeUS) > samples {
			p.SmokeUS = p.SmokeUS[:samples]
		}
		for len(p.SmokeUS) < samples {
			p.SmokeUS = append(p.SmokeUS, nil)
		}
	}
}

func countSmoke(points []model.Point) int {
	n := 0
	for i := range points {
		n += len(points[i].SmokeUS)
	}
	return n
}

func clearSmoke(points []model.Point) {
	for i := range points {
		points[i].SmokeUS = nil
	}
}
