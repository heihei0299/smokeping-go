package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentapi"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// TestSyncResponseConfigVersionMatchesAssignmentsAcrossReload swaps the
// runtime between the handler's entry snapshot and SyncAgent's snapshot. The
// response's config_version and assignments must come from the same runtime.
func TestSyncResponseConfigVersionMatchesAssignmentsAcrossReload(t *testing.T) {
	dataDir := t.TempDir()
	const token = "edge1-token-1234567890-abcdef"
	rt1 := testConfig(t, dataDir, fmt.Sprintf(`
agents:
  edge1:
    token: %q
targets:
  - id: remote-one
    title: Remote One
    host: 192.0.2.10
    probes: [icmp]
    agent: edge1
`, token))
	rt2 := testConfig(t, dataDir, fmt.Sprintf(`
agents:
  edge1:
    token: %q
targets:
  - id: remote-one
    title: Remote One
    host: 192.0.2.11
    probes: [icmp]
    agent: edge1
`, token))
	if rt1.Version == rt2.Version {
		t.Fatalf("test configs produced the same version %q", rt1.Version)
	}

	app, err := New("test.yaml", rt1, "test-version", testLogger())
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	if err := app.store.RegisterAssignments(context.Background(), rt2.Assignments); err != nil {
		t.Fatalf("register reloaded assignments: %v", err)
	}

	// The handler captures rt1 at request entry. Swap in rt2 inside the Sync
	// callback, before SyncAgent snapshots assignments, to simulate a reload
	// arriving while the sync is in flight.
	app.agentAPI = agentapi.New(agentapi.Deps{
		Config: app.currentAgentConfig,
		Store:  app.store,
		Sync: func(ctx context.Context, agentID string, req agentproto.SyncRequest) (agentproto.SyncResponse, error) {
			app.runtime.state.Store(newRuntimeState(rt2))
			return app.SyncAgent(ctx, agentID, req)
		},
		Signer:      app.agentSigner,
		RecordAudit: app.RecordAgentAuth,
		Logger:      app.logger,
	})
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	body, err := json.Marshal(agentproto.SyncRequest{
		Protocol: agentproto.WireProtocolVersion,
		AgentID:  "edge1",
	})
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agent/sync", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("sync status = %d, want 200", resp.StatusCode)
	}
	var syncResp agentproto.SyncResponse
	if err := json.NewDecoder(resp.Body).Decode(&syncResp); err != nil {
		t.Fatalf("decode sync response: %v", err)
	}

	if syncResp.ConfigVersion != rt2.Version {
		t.Fatalf("config_version = %q, want reloaded runtime version %q",
			syncResp.ConfigVersion, rt2.Version)
	}
	want := rt2.ActiveAssignments("edge1")
	if len(syncResp.Config) != len(want) {
		t.Fatalf("assignments len = %d, want %d", len(syncResp.Config), len(want))
	}
	for i := range want {
		if syncResp.Config[i].SeriesKey != want[i].SeriesKey ||
			syncResp.Config[i].Host != want[i].Host ||
			syncResp.Config[i].AgentID != want[i].AgentID {
			t.Fatalf("assignment %d = %+v, want %+v", i, syncResp.Config[i], want[i])
		}
	}
}

// TestAgentSyncReportsConflictsInRejected verifies that a same-key upload
// with different content is reported as a conflict rejection, leaves the
// stored row intact, and that an identical retry still counts as a duplicate.
func TestAgentSyncReportsConflictsInRejected(t *testing.T) {
	dataDir := t.TempDir()
	const token = "edge1-token-1234567890-abcdef"
	rt := testConfig(t, dataDir, fmt.Sprintf(`
agents:
  edge1:
    token: %q
targets:
  - id: remote-one
    title: Remote One
    host: 192.0.2.10
    probes: [icmp]
    agent: edge1
`, token))
	app, err := New("test.yaml", rt, "test-version", testLogger())
	if err != nil {
		t.Fatalf("new app: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	post := func(wire agentproto.Round) agentproto.SyncResponse {
		t.Helper()
		body, err := json.Marshal(agentproto.SyncRequest{
			Protocol: agentproto.WireProtocolVersion,
			AgentID:  "edge1",
			Results:  []agentproto.Round{wire},
		})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/api/v1/agent/sync", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("sync status = %d, want 200", resp.StatusCode)
		}
		var syncResp agentproto.SyncResponse
		if err := json.NewDecoder(resp.Body).Decode(&syncResp); err != nil {
			t.Fatalf("decode sync response: %v", err)
		}
		return syncResp
	}

	assignment := rt.ActiveAssignments("edge1")[0]
	scheduled := time.Now().UTC().Truncate(time.Second)
	wire := agentproto.Round{
		SeriesKey: assignment.SeriesKey, ScheduledAt: scheduled, Sent: 2, Received: 1,
		RTTMinUS: 9000, RTTMedianUS: 9000, RTTAvgUS: 9000, RTTMaxUS: 9000,
		DurationMS: 20, Resolved: "192.0.2.10",
	}
	first := post(wire)
	if first.Accepted != 1 || first.Duplicates != 0 || len(first.Rejected) != 0 {
		t.Fatalf("first upload accounting: %+v", first)
	}

	conflict := wire
	conflict.RTTMaxUS = 12000
	second := post(conflict)
	if second.Accepted != 0 || second.Duplicates != 0 || len(second.Rejected) != 1 {
		t.Fatalf("conflict upload accounting: %+v", second)
	}
	rej := second.Rejected[0]
	if rej.Reason != storage.RejectConflict || rej.SeriesKey != wire.SeriesKey ||
		!rej.ScheduledAt.Equal(scheduled) {
		t.Fatalf("conflict rejection = %+v, want reason %q", rej, storage.RejectConflict)
	}

	statuses, err := app.store.ListSeriesStatuses(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, st := range statuses {
		if st.Meta.Key != assignment.SeriesKey {
			continue
		}
		found = true
		if st.Latest == nil || st.Latest.Received != 1 || st.Latest.RTTMaxUS != wire.RTTMaxUS {
			t.Fatalf("conflict overwrote stored row: %+v", st.Latest)
		}
	}
	if !found {
		t.Fatalf("series %s missing from statuses", assignment.SeriesKey)
	}

	retry := post(wire)
	if retry.Accepted != 0 || retry.Duplicates != 1 || len(retry.Rejected) != 0 {
		t.Fatalf("identical retry accounting: %+v", retry)
	}
}
