package agentproto

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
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
	if !bytes.Contains(raw, []byte(`"pings_us":[1000,2000]`)) {
		t.Fatalf("new round is missing pings_us: %s", raw)
	}
	if !bytes.Contains(raw, []byte(`"resolved_set":["192.0.2.1","192.0.2.2"]`)) {
		t.Fatalf("new round is missing resolved_set: %s", raw)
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
	} else if !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("legacy strict server failed for an unexpected reason: %v", err)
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

// TestGoldenWireContract pins the exact JSON key set and omitempty behavior of
// every agentproto wire type against golden files in testdata. A renamed,
// added or removed JSON tag breaks this test even when both ends compile.
func TestGoldenWireContract(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	sent := base.Add(5 * time.Second)
	fullRound := Round{
		SeriesKey: "series-1", ScheduledAt: base, Sent: 4, Received: 3,
		RTTMinUS: 1200.5, RTTMedianUS: 1500, RTTAvgUS: 1450.25, RTTMaxUS: 2000,
		RTTStddevUS: 210.5, Error: "1 of 4 probes lost", DurationMS: 320,
		Resolved:    "192.0.2.1",
		ResolvedSet: []string{"192.0.2.1", "192.0.2.2"},
		PingsUS:     []uint32{1200, 1400, 1700},
	}
	rejection := Rejection{SeriesKey: "series-2", ScheduledAt: base, Reason: "stale"}
	assignment := model.Assignment{
		SeriesKey: "series-1", TargetID: "target-1", TargetTitle: "Web",
		Group: "core", ProbeName: "icmp", AgentID: "agent-1",
		Probe: model.ProbeSpec{
			Name: "icmp", Type: "icmp", Family: "ipv4", Samples: 4,
			Spacing: 50 * time.Millisecond, Timeout: time.Second,
			Interval: time.Minute, PayloadSize: 56,
		},
		Host: "192.0.2.1",
	}
	cases := []struct {
		name      string
		value     any
		golden    string
		keys      []string
		minValue  any
		minGolden string
		minKeys   []string
	}{
		{
			name:      "SyncRequest",
			value:     SyncRequest{Protocol: ProtocolVersion, AgentID: "agent-1", Version: "1.4.0", Results: []Round{fullRound}},
			golden:    "sync_request.json",
			keys:      []string{"agent_id", "protocol", "results", "version"},
			minValue:  SyncRequest{Protocol: ProtocolVersion, AgentID: "agent-1"},
			minGolden: "sync_request_min.json",
			minKeys:   []string{"agent_id", "protocol"},
		},
		{
			name: "SyncResponse",
			value: SyncResponse{
				Protocol: ProtocolVersion, ServerTime: sent,
				ServerReceivedAt: base, ServerSentAt: sent,
				ConfigVersion: "cfg-42", Config: []model.Assignment{assignment},
				Accepted: 3, Duplicates: 1,
				Rejected:             []Rejection{rejection},
				AssignmentsSignature: "c2lnbmF0dXJl",
			},
			golden: "sync_response.json",
			keys: []string{
				"accepted", "assignments", "assignments_signature",
				"config_version", "duplicates", "protocol", "rejected",
				"server_received_at", "server_sent_at", "server_time",
			},
			minValue:  SyncResponse{Protocol: ProtocolVersion, ServerTime: base, ConfigVersion: "cfg-42"},
			minGolden: "sync_response_min.json",
			minKeys: []string{
				"accepted", "assignments", "config_version", "duplicates",
				"protocol", "server_received_at", "server_sent_at", "server_time",
			},
		},
		{
			name:      "Rejection",
			value:     rejection,
			golden:    "rejection.json",
			keys:      []string{"reason", "scheduled_at", "series_key"},
			minValue:  Rejection{},
			minGolden: "rejection_zero.json",
			minKeys:   []string{"reason", "scheduled_at", "series_key"},
		},
		{
			name:   "Round",
			value:  fullRound,
			golden: "round.json",
			keys: []string{
				"duration_ms", "error", "pings_us", "received", "resolved_addr",
				"resolved_set", "rtt_avg_us", "rtt_max_us", "rtt_median_us",
				"rtt_min_us", "rtt_stddev_us", "scheduled_at", "sent", "series_key",
			},
			minValue:  Round{SeriesKey: "series-1", ScheduledAt: base, Sent: 4, Received: 3, DurationMS: 320},
			minGolden: "round_min.json",
			minKeys:   []string{"duration_ms", "received", "scheduled_at", "sent", "series_key"},
		},
		{
			name: "EnrollRequest",
			value: EnrollRequest{
				Protocol: ProtocolVersion, AgentID: "agent-1",
				PublicKey: "MCowBQYDK2VwAyEAexamplekey", Host: "agent-host-1",
				Attestation: "attestation-token",
			},
			golden: "enroll_request.json",
			keys:   []string{"agent_id", "attestation", "host", "protocol", "public_key"},
			minValue: EnrollRequest{
				Protocol: ProtocolVersion, AgentID: "agent-1",
				PublicKey: "MCowBQYDK2VwAyEAexamplekey",
			},
			minGolden: "enroll_request_min.json",
			minKeys:   []string{"agent_id", "protocol", "public_key"},
		},
		{
			name: "CredentialResponse",
			value: CredentialResponse{
				Protocol: ProtocolVersion, AgentID: "agent-1",
				Session: "session-token", ExpiresAt: base.Add(15 * time.Minute),
				SessionTTLSeconds: 900, ServerPublicKey: "MCowBQYDK2VwAyEAserverkey",
			},
			golden: "credential_response.json",
			keys: []string{
				"agent_id", "expires_at", "protocol", "server_public_key",
				"session", "session_ttl_seconds",
			},
			minValue: CredentialResponse{
				Protocol: ProtocolVersion, AgentID: "agent-1",
				Session: "session-token", ExpiresAt: base.Add(15 * time.Minute),
				SessionTTLSeconds: 900,
			},
			minGolden: "credential_response_min.json",
			minKeys:   []string{"agent_id", "expires_at", "protocol", "session", "session_ttl_seconds"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertGoldenJSON(t, tc.golden, tc.value, tc.keys)
			assertGoldenJSON(t, tc.minGolden, tc.minValue, tc.minKeys)
		})
	}
}

func assertGoldenJSON(t *testing.T, file string, value any, wantKeys []string) {
	t.Helper()
	got, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal %s: %v", file, err)
	}
	raw, err := os.ReadFile(filepath.Join("testdata", file))
	if err != nil {
		t.Fatalf("read golden %s: %v", file, err)
	}
	var gotDoc, goldenDoc any
	if err := json.Unmarshal(got, &gotDoc); err != nil {
		t.Fatalf("unmarshal marshaled %s: %v", file, err)
	}
	if err := json.Unmarshal(raw, &goldenDoc); err != nil {
		t.Fatalf("unmarshal golden %s: %v", file, err)
	}
	if !reflect.DeepEqual(gotDoc, goldenDoc) {
		t.Fatalf("golden mismatch for %s\n got: %s\nwant: %s", file, got, bytes.TrimSpace(raw))
	}
	if keys := sortedJSONKeys(t, got); !slices.Equal(keys, wantKeys) {
		t.Fatalf("marshaled keys for %s = %v, want %v", file, keys, wantKeys)
	}
	if keys := sortedJSONKeys(t, raw); !slices.Equal(keys, wantKeys) {
		t.Fatalf("golden %s keys = %v, want %v", file, keys, wantKeys)
	}
}

func sortedJSONKeys(t *testing.T, data []byte) []string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatalf("expected a JSON object: %v", err)
	}
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// legacy* types mirror the older wire shape: only the fields that existed
// before the optional fields (pings_us, resolved_set, server_received_at,
// server_sent_at, assignments_signature, host, attestation,
// server_public_key) were added. Older peers decode with
// json.Decoder.DisallowUnknownFields.
type legacyRound struct {
	SeriesKey   string    `json:"series_key"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Sent        int       `json:"sent"`
	Received    int       `json:"received"`
	RTTMinUS    float64   `json:"rtt_min_us,omitempty"`
	RTTMedianUS float64   `json:"rtt_median_us,omitempty"`
	RTTAvgUS    float64   `json:"rtt_avg_us,omitempty"`
	RTTMaxUS    float64   `json:"rtt_max_us,omitempty"`
	RTTStddevUS float64   `json:"rtt_stddev_us,omitempty"`
	Error       string    `json:"error,omitempty"`
	DurationMS  int64     `json:"duration_ms"`
	Resolved    string    `json:"resolved_addr,omitempty"`
}

type legacySyncRequest struct {
	Protocol int           `json:"protocol"`
	AgentID  string        `json:"agent_id"`
	Version  string        `json:"version,omitempty"`
	Results  []legacyRound `json:"results,omitempty"`
}

type legacySyncResponse struct {
	Protocol      int                `json:"protocol"`
	ServerTime    time.Time          `json:"server_time"`
	ConfigVersion string             `json:"config_version"`
	Config        []model.Assignment `json:"assignments"`
	Accepted      int                `json:"accepted"`
	Duplicates    int                `json:"duplicates"`
	Rejected      []Rejection        `json:"rejected,omitempty"`
}

type legacyEnrollRequest struct {
	Protocol  int    `json:"protocol"`
	AgentID   string `json:"agent_id"`
	PublicKey string `json:"public_key"`
}

type legacyCredentialResponse struct {
	Protocol          int       `json:"protocol"`
	AgentID           string    `json:"agent_id"`
	Session           string    `json:"session"`
	ExpiresAt         time.Time `json:"expires_at"`
	SessionTTLSeconds int64     `json:"session_ttl_seconds"`
}

type legacyRejection struct {
	SeriesKey   string    `json:"series_key"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Reason      string    `json:"reason"`
}

func strictDecode[T any](data []byte) (T, error) {
	var v T
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	err := dec.Decode(&v)
	return v, err
}

func strictDecodeInto(dst any, data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	return dec.Decode(dst)
}

type wireCompatCase struct {
	name          string
	oldPayload    string
	checkOld      func(t *testing.T, data []byte)
	newPayload    string
	newTarget     func() any
	legacyTarget  func() any
	legacyRejects bool
}

// TestWireCompatMatrix checks the v1 wire compatibility contract in both
// directions: a current strict decoder accepts payloads from older agents
// (missing optional fields), a legacy strict decoder accepts old payloads, and
// a legacy strict decoder rejects a new payload carrying the added fields.
func TestWireCompatMatrix(t *testing.T) {
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	cases := []wireCompatCase{
		{
			name: "SyncRequest",
			oldPayload: `{"protocol":1,"agent_id":"old-agent","results":[` +
				`{"series_key":"k","scheduled_at":"2026-01-01T12:00:00Z","sent":2,"received":2,"rtt_min_us":1000,"rtt_max_us":2000,"duration_ms":5}]}`,
			checkOld: func(t *testing.T, data []byte) {
				got, err := strictDecode[SyncRequest](data)
				if err != nil {
					t.Fatalf("current SyncRequest rejected old payload: %v", err)
				}
				if got.Protocol != ProtocolVersion || got.AgentID != "old-agent" || got.Version != "" || len(got.Results) != 1 {
					t.Fatalf("old SyncRequest decoded as %+v", got)
				}
				r := got.Results[0]
				if r.SeriesKey != "k" || !r.ScheduledAt.Equal(base) || r.Sent != 2 || r.Received != 2 ||
					r.RTTMinUS != 1000 || r.RTTMaxUS != 2000 || r.DurationMS != 5 {
					t.Fatalf("old Round decoded as %+v", r)
				}
				if r.PingsUS != nil || r.ResolvedSet != nil || r.Resolved != "" || r.Error != "" {
					t.Fatalf("old Round gained opt-in fields: %+v", r)
				}
			},
			newPayload: `{"protocol":1,"agent_id":"new-agent","version":"1.4.0","results":[` +
				`{"series_key":"k","scheduled_at":"2026-01-01T12:00:00Z","sent":2,"received":2,"duration_ms":5,` +
				`"resolved_set":["192.0.2.1"],"pings_us":[1000,2000]}]}`,
			newTarget:     func() any { return &SyncRequest{} },
			legacyTarget:  func() any { return &legacySyncRequest{} },
			legacyRejects: true,
		},
		{
			name:       "SyncResponse",
			oldPayload: `{"protocol":1,"server_time":"2026-01-01T12:00:05Z","config_version":"cfg-42","assignments":[],"accepted":3,"duplicates":1}`,
			checkOld: func(t *testing.T, data []byte) {
				got, err := strictDecode[SyncResponse](data)
				if err != nil {
					t.Fatalf("current SyncResponse rejected old payload: %v", err)
				}
				if got.Protocol != ProtocolVersion || !got.ServerTime.Equal(base.Add(5*time.Second)) ||
					got.ConfigVersion != "cfg-42" || got.Config == nil || len(got.Config) != 0 ||
					got.Accepted != 3 || got.Duplicates != 1 {
					t.Fatalf("old SyncResponse decoded as %+v", got)
				}
				if !got.ServerReceivedAt.IsZero() || !got.ServerSentAt.IsZero() ||
					got.AssignmentsSignature != "" || got.Rejected != nil {
					t.Fatalf("old SyncResponse gained new fields: %+v", got)
				}
			},
			newPayload: `{"protocol":1,"server_time":"2026-01-01T12:00:05Z",` +
				`"server_received_at":"2026-01-01T12:00:00Z","server_sent_at":"2026-01-01T12:00:05Z",` +
				`"config_version":"cfg-42","assignments":[],"accepted":3,"duplicates":1,` +
				`"rejected":[{"series_key":"series-2","scheduled_at":"2026-01-01T12:00:00Z","reason":"stale"}],` +
				`"assignments_signature":"c2lnbmF0dXJl"}`,
			newTarget:     func() any { return &SyncResponse{} },
			legacyTarget:  func() any { return &legacySyncResponse{} },
			legacyRejects: true,
		},
		{
			name:       "Round",
			oldPayload: `{"series_key":"k","scheduled_at":"2026-01-01T12:00:00Z","sent":2,"received":2,"rtt_min_us":1000,"rtt_max_us":2000,"duration_ms":5}`,
			checkOld: func(t *testing.T, data []byte) {
				got, err := strictDecode[Round](data)
				if err != nil {
					t.Fatalf("current Round rejected old payload: %v", err)
				}
				if got.SeriesKey != "k" || !got.ScheduledAt.Equal(base) || got.Sent != 2 || got.Received != 2 ||
					got.RTTMinUS != 1000 || got.RTTMaxUS != 2000 || got.DurationMS != 5 {
					t.Fatalf("old Round decoded as %+v", got)
				}
				if got.PingsUS != nil || got.ResolvedSet != nil {
					t.Fatalf("old Round gained opt-in fields: %+v", got)
				}
			},
			newPayload: `{"series_key":"k","scheduled_at":"2026-01-01T12:00:00Z","sent":2,"received":2,` +
				`"rtt_min_us":1000,"rtt_max_us":2000,"duration_ms":5,` +
				`"resolved_set":["192.0.2.1","192.0.2.2"],"pings_us":[1000,2000]}`,
			newTarget:     func() any { return &Round{} },
			legacyTarget:  func() any { return &legacyRound{} },
			legacyRejects: true,
		},
		{
			name:       "EnrollRequest",
			oldPayload: `{"protocol":1,"agent_id":"agent-1","public_key":"MCowBQYDK2VwAyEAexamplekey"}`,
			checkOld: func(t *testing.T, data []byte) {
				got, err := strictDecode[EnrollRequest](data)
				if err != nil {
					t.Fatalf("current EnrollRequest rejected old payload: %v", err)
				}
				if got.Protocol != ProtocolVersion || got.AgentID != "agent-1" ||
					got.PublicKey != "MCowBQYDK2VwAyEAexamplekey" {
					t.Fatalf("old EnrollRequest decoded as %+v", got)
				}
				if got.Host != "" || got.Attestation != "" {
					t.Fatalf("old EnrollRequest gained new fields: %+v", got)
				}
			},
			newPayload: `{"protocol":1,"agent_id":"agent-1","public_key":"MCowBQYDK2VwAyEAexamplekey",` +
				`"host":"agent-host-1","attestation":"attestation-token"}`,
			newTarget:     func() any { return &EnrollRequest{} },
			legacyTarget:  func() any { return &legacyEnrollRequest{} },
			legacyRejects: true,
		},
		{
			name:       "CredentialResponse",
			oldPayload: `{"protocol":1,"agent_id":"agent-1","session":"session-token","expires_at":"2026-01-01T12:15:00Z","session_ttl_seconds":900}`,
			checkOld: func(t *testing.T, data []byte) {
				got, err := strictDecode[CredentialResponse](data)
				if err != nil {
					t.Fatalf("current CredentialResponse rejected old payload: %v", err)
				}
				if got.Protocol != ProtocolVersion || got.AgentID != "agent-1" || got.Session != "session-token" ||
					!got.ExpiresAt.Equal(base.Add(15*time.Minute)) || got.SessionTTLSeconds != 900 {
					t.Fatalf("old CredentialResponse decoded as %+v", got)
				}
				if got.ServerPublicKey != "" {
					t.Fatalf("old CredentialResponse gained new fields: %+v", got)
				}
			},
			newPayload: `{"protocol":1,"agent_id":"agent-1","session":"session-token",` +
				`"expires_at":"2026-01-01T12:15:00Z","session_ttl_seconds":900,` +
				`"server_public_key":"MCowBQYDK2VwAyEAserverkey"}`,
			newTarget:     func() any { return &CredentialResponse{} },
			legacyTarget:  func() any { return &legacyCredentialResponse{} },
			legacyRejects: true,
		},
		{
			name:       "Rejection",
			oldPayload: `{"series_key":"series-2","scheduled_at":"2026-01-01T12:00:00Z","reason":"stale"}`,
			checkOld: func(t *testing.T, data []byte) {
				got, err := strictDecode[Rejection](data)
				if err != nil {
					t.Fatalf("current Rejection rejected old payload: %v", err)
				}
				if got.SeriesKey != "series-2" || !got.ScheduledAt.Equal(base) || got.Reason != "stale" {
					t.Fatalf("old Rejection decoded as %+v", got)
				}
			},
			newPayload:    `{"series_key":"series-2","scheduled_at":"2026-01-01T12:00:00Z","reason":"stale"}`,
			newTarget:     func() any { return &Rejection{} },
			legacyTarget:  func() any { return &legacyRejection{} },
			legacyRejects: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.checkOld(t, []byte(tc.oldPayload))
			if err := strictDecodeInto(tc.legacyTarget(), []byte(tc.oldPayload)); err != nil {
				t.Fatalf("legacy strict peer rejected old payload: %v", err)
			}
			if err := strictDecodeInto(tc.newTarget(), []byte(tc.newPayload)); err != nil {
				t.Fatalf("current strict type rejected new payload: %v", err)
			}
			err := strictDecodeInto(tc.legacyTarget(), []byte(tc.newPayload))
			if tc.legacyRejects {
				if err == nil {
					t.Fatalf("legacy strict peer accepted new payload: %s", tc.newPayload)
				}
				if !strings.Contains(err.Error(), "unknown field") {
					t.Fatalf("legacy strict peer rejected new payload for an unexpected reason: %v", err)
				}
			} else if err != nil {
				t.Fatalf("legacy strict peer rejected compatible payload: %v", err)
			}
		})
	}
}
