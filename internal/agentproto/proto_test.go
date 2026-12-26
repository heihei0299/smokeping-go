package agentproto

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

func TestRoundPingsWireCompatibility(t *testing.T) {
	scheduled := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	// Payload produced by an older agent: no pings_us field at all.
	oldPayload := []byte(`{"protocol":1,"agent_id":"old-agent","results":[` +
		`{"series_key":"k","scheduled_at":"2026-01-01T12:00:00Z","sent":2,"received":2,"rtt_min_us":1000,"rtt_max_us":2000,"duration_ms":5}]}`)
	var req SyncRequest
	if err := json.Unmarshal(oldPayload, &req); err != nil {
		t.Fatalf("old payload rejected: %v", err)
	}
	if req.Protocol != ProtocolVersion || len(req.Results) != 1 {
		t.Fatalf("old payload decoded as %+v", req)
	}
	roundModel := req.Results[0].ToModel()
	if roundModel.PingsUS != nil || roundModel.ResolvedSet != nil ||
		roundModel.Sent != 2 || roundModel.Received != 2 {
		t.Fatalf("old round decoded as %+v", roundModel)
	}

	// A new round keeps pings and the resolved address set through the wire
	// representation, and the JSON carries the opt-in fields only when present.
	round := Round{
		SeriesKey: "k", ScheduledAt: scheduled, Sent: 2, Received: 2,
		PingsUS:     []uint32{1000, 2000},
		ResolvedSet: []string{"192.0.2.1", "192.0.2.2"},
	}
	raw, err := json.Marshal(round)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Round
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.PingsUS, []uint32{1000, 2000}) {
		t.Fatalf("pings after roundtrip = %v", decoded.PingsUS)
	}
	if !reflect.DeepEqual(decoded.ResolvedSet, []string{"192.0.2.1", "192.0.2.2"}) {
		t.Fatalf("resolved_set after roundtrip = %v", decoded.ResolvedSet)
	}
	// A server built before these fields existed uses DisallowUnknownFields,
	// so it rejects a payload from a new agent instead of ignoring the field.
	var oldServer struct {
		SeriesKey   string    `json:"series_key"`
		ScheduledAt time.Time `json:"scheduled_at"`
		Sent        int       `json:"sent"`
		Received    int       `json:"received"`
	}
	oldDec := json.NewDecoder(bytes.NewReader(raw))
	oldDec.DisallowUnknownFields()
	if err := oldDec.Decode(&oldServer); err == nil {
		t.Fatalf("legacy strict server accepted new payload: %+v", oldServer)
	}
	// A current (strict) server still accepts an older agent payload.
	var current SyncRequest
	curDec := json.NewDecoder(bytes.NewReader(oldPayload))
	curDec.DisallowUnknownFields()
	if err := curDec.Decode(&current); err != nil {
		t.Fatalf("new strict server rejected old payload: %v", err)
	}
	if current.Protocol != ProtocolVersion || len(current.Results) != 1 {
		t.Fatalf("old payload decoded as %+v", current)
	}

	empty, err := json.Marshal(Round{SeriesKey: "k"})
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(empty, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["pings_us"]; ok {
		t.Fatalf("empty pings must be omitted: %s", empty)
	}
	if _, ok := fields["resolved_set"]; ok {
		t.Fatalf("empty resolved set must be omitted: %s", empty)
	}
}
