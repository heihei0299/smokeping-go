package web

import (
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/web/contract"
)

// wantMetricNames is the exported /metrics name contract, without the
// smokeping_ prefix, in output order. It is written out independently of
// metricNames so a rename in metrics.go fails this test.
var wantMetricNames = []string{
	"rounds_inserted_total",
	"rounds_duplicate_total",
	"rounds_rejected_total",
	"probe_infrastructure_failures_total",
	"agent_sync_requests_total",
	"agent_results_rejected_total",
	"agent_auth_success_total",
	"agent_auth_failures_total",
	"agent_enrollments_total",
	"agent_renewals_total",
	"notifications_delivered_total",
	"notifications_failed_total",
	"alert_rounds_skipped_out_of_order_total",
	"scheduler_dispatched",
	"scheduler_completed",
	"scheduler_infrastructure_failures",
	"scheduler_skipped_overlap",
	"scheduler_handler_errors",
	"started_at_seconds",
}

type parsedMetric struct {
	help        string
	helpCount   int
	typeName    string
	typeCount   int
	sample      string
	sampleCount int
}

func parseMetricsText(t *testing.T, body string) map[string]*parsedMetric {
	t.Helper()
	out := map[string]*parsedMetric{}
	get := func(name string) *parsedMetric {
		m := out[name]
		if m == nil {
			m = &parsedMetric{}
			out[name] = m
		}
		return m
	}
	for _, line := range strings.Split(strings.TrimSuffix(body, "\n"), "\n") {
		switch {
		case strings.HasPrefix(line, "# HELP smokeping_"):
			rest := strings.TrimPrefix(line, "# HELP smokeping_")
			name, help, ok := strings.Cut(rest, " ")
			if !ok || help == "" {
				t.Errorf("malformed HELP line %q", line)
				continue
			}
			m := get(name)
			m.help = help
			m.helpCount++
		case strings.HasPrefix(line, "# TYPE smokeping_"):
			rest := strings.TrimPrefix(line, "# TYPE smokeping_")
			name, typ, ok := strings.Cut(rest, " ")
			if !ok || typ == "" {
				t.Errorf("malformed TYPE line %q", line)
				continue
			}
			m := get(name)
			m.typeName = typ
			m.typeCount++
		case strings.HasPrefix(line, "smokeping_"):
			rest := strings.TrimPrefix(line, "smokeping_")
			name, value, ok := strings.Cut(rest, " ")
			if !ok || value == "" {
				t.Errorf("malformed sample line %q", line)
				continue
			}
			m := get(name)
			m.sample = value
			m.sampleCount++
		default:
			t.Errorf("unexpected /metrics line %q", line)
		}
	}
	return out
}

func metricsServer(stats contract.Stats) *Server {
	return New(Deps{
		Config:  func() *contract.Snapshot { return testRuntime() },
		Stats:   func() contract.Stats { return stats },
		Version: "test",
		Logger:  testLogger(),
	})
}

func TestMetricsNamesContract(t *testing.T) {
	if !reflect.DeepEqual(metricNames, wantMetricNames) {
		t.Fatalf("metricNames = %v\nwant %v", metricNames, wantMetricNames)
	}

	startedAt := time.Unix(1577934245, 0).UTC()
	stats := contract.Stats{
		SchedulerDispatched:     101,
		SchedulerCompleted:      102,
		SchedulerInfrastructure: 103,
		SchedulerSkippedOverlap: 104,
		SchedulerHandlerErrors:  105,
		AlertOutOfOrderSkipped:  13,
		StartedAt:               startedAt,
		Counters: contract.Counters{
			RoundsInserted:         1,
			RoundsDuplicate:        2,
			RoundsRejected:         3,
			ProbeInfrastructure:    4,
			AgentSyncRequests:      5,
			AgentResultsRejected:   6,
			AgentAuthSuccess:       7,
			AgentAuthFailures:      8,
			AgentEnrollments:       9,
			AgentRenewals:          10,
			NotificationsDelivered: 11,
			NotificationsFailed:    12,
		},
	}
	rec := doRequest(metricsServer(stats), http.MethodGet, "/metrics", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d", rec.Code)
	}
	got := parseMetricsText(t, rec.Body.String())

	var gotNames []string
	for name := range got {
		gotNames = append(gotNames, name)
	}
	sort.Strings(gotNames)
	wantSorted := append([]string(nil), wantMetricNames...)
	sort.Strings(wantSorted)
	if !reflect.DeepEqual(gotNames, wantSorted) {
		t.Fatalf("emitted metric names = %v\nwant %v", gotNames, wantSorted)
	}

	wantValues := map[string]string{
		"rounds_inserted_total":                   "1",
		"rounds_duplicate_total":                  "2",
		"rounds_rejected_total":                   "3",
		"probe_infrastructure_failures_total":     "4",
		"agent_sync_requests_total":               "5",
		"agent_results_rejected_total":            "6",
		"agent_auth_success_total":                "7",
		"agent_auth_failures_total":               "8",
		"agent_enrollments_total":                 "9",
		"agent_renewals_total":                    "10",
		"notifications_delivered_total":           "11",
		"notifications_failed_total":              "12",
		"alert_rounds_skipped_out_of_order_total": "13",
		"scheduler_dispatched":                    "101",
		"scheduler_completed":                     "102",
		"scheduler_infrastructure_failures":       "103",
		"scheduler_skipped_overlap":               "104",
		"scheduler_handler_errors":                "105",
		"started_at_seconds":                      "1577934245",
	}
	wantTypes := map[string]string{}
	for _, name := range wantMetricNames {
		wantTypes[name] = "gauge"
	}
	for _, name := range wantMetricNames[:13] {
		wantTypes[name] = "counter"
	}
	for _, name := range wantMetricNames {
		m := got[name]
		if m == nil {
			t.Errorf("metric %s missing from /metrics output", name)
			continue
		}
		if m.helpCount != 1 || m.help == "" {
			t.Errorf("metric %s HELP lines = %d (text %q)", name, m.helpCount, m.help)
		}
		if m.typeCount != 1 || m.typeName != wantTypes[name] {
			t.Errorf("metric %s TYPE = %q count %d, want %q", name, m.typeName, m.typeCount, wantTypes[name])
		}
		if m.sampleCount != 1 {
			t.Errorf("metric %s sample lines = %d", name, m.sampleCount)
		}
		if m.sample != wantValues[name] {
			t.Errorf("metric %s value = %q, want %q", name, m.sample, wantValues[name])
		}
	}
}

func TestMetricsOmitStartedAtWithoutStartTime(t *testing.T) {
	rec := doRequest(metricsServer(contract.Stats{}), http.MethodGet, "/metrics", nil, "", "", false)
	if rec.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d", rec.Code)
	}
	got := parseMetricsText(t, rec.Body.String())
	want := wantMetricNames[:len(wantMetricNames)-1]
	if len(got) != len(want) {
		t.Fatalf("emitted %d metrics without StartedAt, want %d", len(got), len(want))
	}
	for _, name := range want {
		if got[name] == nil {
			t.Errorf("metric %s missing from /metrics output", name)
		}
	}
	if _, ok := got["started_at_seconds"]; ok {
		t.Error("started_at_seconds emitted for zero StartedAt")
	}
	if strings.Contains(rec.Body.String(), "started_at_seconds") {
		t.Error("/metrics body mentions started_at_seconds for zero StartedAt")
	}
}
