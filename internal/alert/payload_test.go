package alert

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

// payloadJSONKeys is the webhook/mail JSON contract for alert.Payload. The
// keys are ordered only for review; tests compare them as sets. Changing a
// struct tag, adding a field or removing a field fails here.
var payloadJSONKeys = []string{
	"event",
	"rule",
	"series_key",
	"target_id",
	"target_title",
	"group",
	"probe",
	"probe_type",
	"agent_id",
	"host",
	"scheduled_at",
	"observed_at",
	"sent",
	"received",
	"loss_pct",
	"values",
	"link",
	"text",
}

// payloadOptionalKeys are the keys tagged omitempty; they are absent from a
// zero Payload but present in the fully populated payload.
var payloadOptionalKeys = map[string]bool{
	"agent_id": true,
	"link":     true,
}

func sortedSet(keys []string) []string {
	out := append([]string(nil), keys...)
	sort.Strings(out)
	return out
}

func payloadJSONKeySet(t *testing.T, raw []byte) []string {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatalf("decode alert.Payload JSON: %v", err)
	}
	keys := make([]string, 0, len(object))
	for key := range object {
		keys = append(keys, key)
	}
	return sortedSet(keys)
}

func TestAlertPayloadJSONKeysStable(t *testing.T) {
	// Struct-tag contract: every declared JSON key is accounted for, even if
	// the value is empty and omitted from a particular payload.
	declared := make([]string, 0, len(payloadJSONKeys))
	typ := reflect.TypeOf(Payload{})
	for i := 0; i < typ.NumField(); i++ {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			t.Errorf("alert.Payload.%s has no exported json tag", field.Name)
			continue
		}
		declared = append(declared, name)
	}
	if got, want := sortedSet(declared), sortedSet(payloadJSONKeys); !reflect.DeepEqual(got, want) {
		t.Fatalf("alert.Payload declared JSON keys = %v, want %v", got, want)
	}

	// Wire contract: a fully populated payload carries exactly the golden keys.
	scheduled := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	observed := time.Date(2020, 1, 2, 3, 5, 5, 0, time.UTC)
	full := Payload{
		Event:       EventFiring,
		Rule:        "loss",
		SeriesKey:   "series-key",
		TargetID:    "target-id",
		TargetTitle: "Target Title",
		Group:       "Internet/Core",
		Probe:       "icmp",
		ProbeType:   "ping",
		AgentID:     "edge-1",
		Host:        "192.0.2.1",
		ScheduledAt: scheduled,
		ObservedAt:  observed,
		Sent:        5,
		Received:    3,
		LossPct:     40,
		Values:      map[string]float64{"loss_pct": 40},
		Link:        "https://monitor.example.com/target/target-id?probe=icmp",
		Text:        "[FIRING] alert loss",
	}
	raw, err := json.Marshal(full)
	if err != nil {
		t.Fatalf("marshal full alert.Payload: %v", err)
	}
	if got, want := payloadJSONKeySet(t, raw), sortedSet(payloadJSONKeys); !reflect.DeepEqual(got, want) {
		t.Fatalf("full alert.Payload JSON keys = %v, want %v", got, want)
	}

	// omitempty contract: a zero payload keeps every required key and omits
	// exactly agent_id and link.
	zeroRaw, err := json.Marshal(Payload{})
	if err != nil {
		t.Fatalf("marshal zero alert.Payload: %v", err)
	}
	var required []string
	for _, key := range payloadJSONKeys {
		if !payloadOptionalKeys[key] {
			required = append(required, key)
		}
	}
	if got, want := payloadJSONKeySet(t, zeroRaw), sortedSet(required); !reflect.DeepEqual(got, want) {
		t.Fatalf("zero alert.Payload JSON keys = %v, want %v", got, want)
	}
}
