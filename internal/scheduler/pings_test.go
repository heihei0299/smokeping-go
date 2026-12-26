package scheduler

import (
	"reflect"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

func TestApplyRTTStatsRecordsSortedPings(t *testing.T) {
	var r model.Round
	applyRTTStats(&r, []time.Duration{
		3000 * time.Microsecond,
		1000 * time.Microsecond,
		2000 * time.Microsecond,
	})
	if !reflect.DeepEqual(r.PingsUS, []uint32{1000, 2000, 3000}) {
		t.Fatalf("pings = %v, want sorted microseconds", r.PingsUS)
	}
	if r.RTTMedianUS != 2000 || r.RTTMinUS != 1000 || r.RTTMaxUS != 3000 {
		t.Fatalf("summary metrics changed: %+v", r)
	}
}
