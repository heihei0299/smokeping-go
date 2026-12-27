package agent

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

func testClient() *Client {
	return &Client{
		cfg:    settings.AgentClientConfig{ID: "edge1"},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// ntpTimes builds a four-timestamp exchange with equal one-way network delays
// so the expected offset is exactly serverOffset independently of processing.
func ntpTimes(t1 time.Time, serverOffset, oneWay, process time.Duration) (agentproto.SyncResponse, time.Time) {
	t2 := t1.Add(oneWay).Add(serverOffset)
	t3 := t2.Add(process)
	t4 := t1.Add(oneWay + process + oneWay)
	return agentproto.SyncResponse{
		Protocol:         agentproto.WireProtocolVersion,
		ServerTime:       t2,
		ServerReceivedAt: t2,
		ServerSentAt:     t3,
	}, t4
}

func TestObserveServerTimeThresholdAndSmoothing(t *testing.T) {
	c := testClient()
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// Initial calibration inside the deadband is applied.
	resp, t4 := ntpTimes(t1, 100*time.Millisecond, 2*time.Millisecond, 120*time.Millisecond)
	// The legacy field must not override the NTP pair when it is present.
	resp.ServerTime = t1.Add(10 * time.Hour)
	if realign := c.observeServerTime(resp, t1, t4); realign {
		t.Fatal("small initial offset should not force realignment")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 100*time.Millisecond {
		t.Fatalf("initial offset = %v", got)
	}
	if !c.offsetInitialized.Load() {
		t.Fatal("first successful sample did not initialize the offset")
	}

	// Noise below the deadband leaves the schedule clock untouched.
	resp, t4 = ntpTimes(t1, 105*time.Millisecond, 2*time.Millisecond, 600*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); realign {
		t.Fatal("noise should not force realignment")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 100*time.Millisecond {
		t.Fatalf("noise moved offset to %v", got)
	}

	// A moderate difference is slewed, not jumped.
	resp, t4 = ntpTimes(t1, 200*time.Millisecond, 2*time.Millisecond, 600*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); realign {
		t.Fatal("moderate offset should be slewed")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 125*time.Millisecond {
		t.Fatalf("slewed offset = %v, want 125ms", got)
	}

	// A large clock correction explicitly requests scheduler realignment.
	resp, t4 = ntpTimes(t1, 600*time.Millisecond, 2*time.Millisecond, 20*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); !realign {
		t.Fatal("large offset should request realignment")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 600*time.Millisecond {
		t.Fatalf("realigned offset = %v", got)
	}
	if c.observeServerTime(agentproto.SyncResponse{}, t1, t4) {
		t.Fatal("zero server time must be ignored")
	}
}

func TestLegacyServerTimeFallbackIsMarked(t *testing.T) {
	c := testClient()
	started := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	finished := started.Add(100 * time.Millisecond)
	mid := started.Add(finished.Sub(started) / 2)
	resp := agentproto.SyncResponse{
		Protocol:   agentproto.WireProtocolVersion,
		ServerTime: mid.Add(100 * time.Millisecond),
	}
	if realign := c.observeServerTime(resp, started, finished); realign {
		t.Fatal("small legacy offset should not force realignment")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 100*time.Millisecond {
		t.Fatalf("legacy offset = %v", got)
	}
	if !c.legacyClockLogged.Load() {
		t.Fatal("legacy server_time fallback was not marked")
	}
}

func TestOffsetInitializationAndSmoothingAfterZero(t *testing.T) {
	c := testClient()
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	resp, t4 := ntpTimes(t1, 0, time.Millisecond, 50*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); realign {
		t.Fatal("zero initial offset should not realign")
	}
	if !c.offsetInitialized.Load() {
		t.Fatal("zero offset did not initialize the clock estimator")
	}

	// 0 -> 200ms must go through the deadband and 1/4 smoothing, not the old
	// old==0 sentinel jump.
	resp, t4 = ntpTimes(t1, 200*time.Millisecond, time.Millisecond, 50*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); realign {
		t.Fatal("200ms change should be slewed")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 50*time.Millisecond {
		t.Fatalf("0->200ms offset = %v, want 50ms", got)
	}

	// Return to zero via a large correction, then move to 200ms again.
	resp, t4 = ntpTimes(t1, 500*time.Millisecond, time.Millisecond, 50*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); !realign {
		t.Fatal("large correction should realign")
	}
	resp, t4 = ntpTimes(t1, 0, time.Millisecond, 50*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); !realign {
		t.Fatal("large correction back to zero should realign")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 0 {
		t.Fatalf("offset after return to zero = %v", got)
	}
	resp, t4 = ntpTimes(t1, 200*time.Millisecond, time.Millisecond, 50*time.Millisecond)
	if realign := c.observeServerTime(resp, t1, t4); realign {
		t.Fatal("200ms change after zero should be slewed")
	}
	if got := time.Duration(c.offsetNS.Load()); got != 50*time.Millisecond {
		t.Fatalf("zero->200ms offset = %v, want 50ms", got)
	}
}

func TestNTPOffsetIgnoresServerProcessingDelay(t *testing.T) {
	t1 := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	const serverOffset = 120 * time.Millisecond
	for _, process := range []time.Duration{0, 20 * time.Millisecond, 100 * time.Millisecond, 600 * time.Millisecond} {
		resp, t4 := ntpTimes(t1, serverOffset, 3*time.Millisecond, process)
		measured, legacy, ok := measureServerOffset(resp, t1, t4)
		if !ok {
			t.Fatalf("processing %v: sample rejected", process)
		}
		if legacy {
			t.Fatalf("processing %v: NTP sample reported as legacy", process)
		}
		if measured != serverOffset {
			t.Fatalf("processing %v: offset = %v, want %v", process, measured, serverOffset)
		}
	}
}

func TestSyncClockSampleIgnoresEmptyPollProcessingAndSlowUpload(t *testing.T) {
	cases := []struct {
		name       string
		process    time.Duration
		slowUpload bool
	}{
		{name: "0ms", process: 0},
		{name: "20ms", process: 20 * time.Millisecond},
		{name: "100ms", process: 100 * time.Millisecond},
		{name: "600ms", process: 600 * time.Millisecond},
		{name: "slow upload", process: 50 * time.Millisecond, slowUpload: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t2 := time.Now().UTC()
				if tc.slowUpload {
					buf := make([]byte, 4096)
					for {
						n, err := r.Body.Read(buf)
						if n > 0 {
							time.Sleep(2 * time.Millisecond)
						}
						if err != nil {
							break
						}
					}
				} else {
					_, _ = io.Copy(io.Discard, r.Body)
				}
				time.Sleep(tc.process)
				t3 := time.Now().UTC()
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(agentproto.SyncResponse{
					Protocol:         agentproto.WireProtocolVersion,
					ServerTime:       t2,
					ServerReceivedAt: t2,
					ServerSentAt:     t3,
				})
			}))
			defer srv.Close()

			c := testClient()
			c.cfg.ServerURL = srv.URL
			c.cfg.Token = "test-token"
			c.version = "test"
			c.http = srv.Client()
			req := agentproto.SyncRequest{Protocol: agentproto.WireProtocolVersion, AgentID: "edge1"}
			if tc.slowUpload {
				req.Results = make([]agentproto.Round, 256)
				for i := range req.Results {
					req.Results[i] = agentproto.Round{
						SeriesKey:   strings.Repeat("x", 2048),
						ScheduledAt: time.Now().UTC(),
					}
				}
			}
			resp, started, finished, err := c.postSyncTimed(context.Background(), req)
			if err != nil {
				t.Fatalf("post sync: %v", err)
			}
			if realign := c.observeServerTime(resp, started, finished); realign {
				t.Fatalf("processing/upload delay caused false realignment (offset=%v)",
					time.Duration(c.offsetNS.Load()))
			}
			if got := absDuration(time.Duration(c.offsetNS.Load())); got > 50*time.Millisecond {
				t.Fatalf("offset polluted by delay: %v", got)
			}
		})
	}
}

func TestAssignmentsEqualIgnoresOrderAndDetectsChanges(t *testing.T) {
	a := model.Assignment{SeriesKey: "one", TargetID: "t", ProbeName: "p", Host: "h", AgentID: "edge1"}
	b := model.Assignment{SeriesKey: "two", TargetID: "t2", ProbeName: "p", Host: "h2", AgentID: "edge1"}
	if !assignmentsEqual([]model.Assignment{a, b}, []model.Assignment{b, a}) {
		t.Fatal("same assignments in a different order should compare equal")
	}
	changed := a
	changed.TargetTitle = "new title"
	if assignmentsEqual([]model.Assignment{a}, []model.Assignment{changed}) {
		t.Fatal("assignment parameter change was not detected")
	}
	if assignmentsEqual([]model.Assignment{a}, nil) {
		t.Fatal("removed assignment was not detected")
	}
}
