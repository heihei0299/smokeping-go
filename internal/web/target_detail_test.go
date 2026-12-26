package web

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func TestTargetPageRendersConfiguredDetailRanges(t *testing.T) {
	store, err := storage.Open(filepath.Join(t.TempDir(), "target-detail.db"), storage.Retention{
		Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour,
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	rt := testRuntime()
	rt.Storage = config.StorageConfig{Raw: time.Hour, Rollup5m: 2 * time.Hour, Rollup1h: 3 * time.Hour}
	probe := model.ProbeSpec{
		Name: "icmp", Type: model.ProbePing, Family: model.FamilyIPv4,
		Samples: 5, Interval: time.Minute, PayloadSize: 56,
	}
	rt.Probes = map[string]model.ProbeSpec{"icmp": probe}
	rt.Targets = []model.TargetSpec{{
		ID: "alpha", Title: "Alpha", Group: "Test", Host: "192.0.2.1", Probes: []string{"icmp"},
	}}
	rt.Assignments = []model.Assignment{model.AssignmentFor(rt.Targets[0], probe)}
	p := config.DefaultPresentation()
	p.Detail.UnisonTolerance = 3
	p.Detail.Ranges = []config.DetailRange{
		{Description: "Last 6 Hours", Range: 6 * time.Hour},
		{Description: "Last 45 Days", Range: 45 * 24 * time.Hour},
	}
	rt.Presentation = p
	s := New(Deps{Store: store, Config: func() *config.Runtime { return rt }, Version: "test", Logger: testLogger()})

	rec := doRequest(s, http.MethodGet, "/target/alpha", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("target status = %d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`id="detail-ranges"`,
		`class="detail-range" data-range-seconds="21600" data-description="Last 6 Hours"`,
		`class="detail-range" data-range-seconds="3888000" data-description="Last 45 Days"`,
		`data-series-key="` + rt.Assignments[0].SeriesKey + `"`,
		`id="chart-message"`,
		`id="series-table"`,
		`当前告警`,
		`class="detail-title"`,
		`class="detail-plot"`,
		`class="detail-legend"`,
		`id="time-navigator"`,
		`id="navigator-form"`,
		`action="/target/alpha"`,
		`name="probe" value="icmp"`,
		`name="start" id="navigator-start"`,
		`name="end" id="navigator-end"`,
		`id="navigator-error"`,
		`id="detail-navigator"`,
		`data-description="Navigator Graph"`,
		`id="detail-range-buttons"`,
		`id="detail-quick"`,
		`data-range="3h">3 小时`,
		`data-range="6h">6 小时`,
		`data-range="24h">24 小时`,
		`data-range="1w">1 周`,
		`data-range="30d">30 天`,
		`id="data-table-summary"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("target page missing %q", want)
		}
	}
	for _, absent := range []string{`Last 360 Days`, `id="chart-stats"`} {
		if strings.Contains(body, absent) {
			t.Fatalf("target page still contains old detail markup %q", absent)
		}
	}
}
