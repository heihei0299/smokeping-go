package api

import (
	"encoding/json"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/heihei0299/smokeping-go/internal/graph"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
	"github.com/heihei0299/smokeping-go/internal/web/views"
)

// tsTypesPath is the TypeScript contract file relative to this package.
const tsTypesPath = "../../../web/src/api/types.ts"

// contractMapping ties one Go JSON shape to one TypeScript interface. Exact
// mappings require the two field sets to be identical; subset mappings require
// every Go JSON field to exist in the TS interface but let TS carry the union
// of fields from several Go shapes.
type contractMapping struct {
	goName   string
	goType   reflect.Type
	tsName   string
	subset   bool
	tsExtras []string // TS-only fields documented on the mapping (e.g. client-side)
}

// contractMappings is the Go DTO <-> TS interface table for /api/v1 responses
// and the view models they embed. tsExtras entries are TS fields the Go
// JSON never contains; the reason is noted at each entry.
var contractMappings = []contractMapping{
	{goName: "model.SeriesMeta", goType: reflect.TypeOf(model.SeriesMeta{}), tsName: "SeriesMeta"},
	{goName: "views.SeriesView", goType: reflect.TypeOf(views.SeriesView{}), tsName: "SeriesView"},
	{goName: "views.TargetView", goType: reflect.TypeOf(views.TargetView{}), tsName: "TargetView"},
	{goName: "views.DetailRangeView", goType: reflect.TypeOf(views.DetailRangeView{}), tsName: "DetailRangeView"},
	{goName: "views.AlertRecord", goType: reflect.TypeOf(views.AlertRecord{}), tsName: "AlertRecord"},
	{goName: "views.NotificationRecord", goType: reflect.TypeOf(views.NotificationRecord{}), tsName: "NotificationRecord"},
	{goName: "api.TargetsResponse", goType: reflect.TypeOf(TargetsResponse{}), tsName: "TargetsResponse"},
	{goName: "api.TargetDetailResponse", goType: reflect.TypeOf(TargetDetailResponse{}), tsName: "TargetDetailResponse"},
	{goName: "api.NotificationsResponse", goType: reflect.TypeOf(NotificationsResponse{}), tsName: "NotificationsResponse"},
	{goName: "api.GraphResponse", goType: reflect.TypeOf(GraphResponse{}), tsName: "GraphResponse"},
	{goName: "model.Point", goType: reflect.TypeOf(model.Point{}), tsName: "GraphPoint"},
	{goName: "graph.Stats", goType: reflect.TypeOf(graph.Stats{}), tsName: "GraphStats"},
	{
		goName: "api.graphSeries", goType: reflect.TypeOf(graphSeries{}), tsName: "GraphSeries",
		// Attached by web/src/api/client.ts after a batched overview fetch.
		tsExtras: []string{"_from", "_to"},
	},
	{
		goName: "api.compactGraphSeries", goType: reflect.TypeOf(compactGraphSeries{}), tsName: "GraphSeries",
	},
	{
		goName: "api.overlayGraphSeries", goType: reflect.TypeOf(overlayGraphSeries{}), tsName: "GraphSeries",
	},
	{goName: "api.compactPoint", goType: reflect.TypeOf(compactPoint{}), tsName: "GraphPoint", subset: true},
	{goName: "api.overlayPoint", goType: reflect.TypeOf(overlayPoint{}), tsName: "GraphPoint", subset: true},
}

// tsNonAPITypes are TypeScript interfaces that describe no /api/v1 response
// and therefore have no Go DTO mapping. Every other `export interface` in
// types.ts must appear in contractMappings, so adding a response interface
// without wiring its Go side fails TestTypeScriptAPIContractMatchesGo.
var tsNonAPITypes = map[string]string{
	"ColorThreshold":     "presentation config, delivered in the page's data-presentation attribute (views.PresentationJSON), not an /api/v1 body",
	"DetailRangeConfig":  "presentation config (data-presentation), not an /api/v1 body",
	"PresentationDetail": "presentation config (data-presentation), covered by internal/web/views TestPresentationJSON",
	"PresentationConfig": "presentation config (data-presentation), covered by internal/web/views TestPresentationJSON",
	"GraphQuery":         "client request parameters for fetchGraph, never a response",
}

// goldenDTOMappings asserts that the response DTOs declared in dto.go list
// exactly the top-level keys the real handlers emit in the golden snapshots.
// A handler key added without updating its DTO fails here.
var goldenDTOMappings = []struct {
	goName string
	goType reflect.Type
	golden string
	path   string // dotted path inside the golden JSON document
}{
	{"api.TargetsResponse", reflect.TypeOf(TargetsResponse{}), "targets.golden.json", ""},
	{"api.TargetDetailResponse", reflect.TypeOf(TargetDetailResponse{}), "target_detail.golden.json", ""},
	{"api.SeriesResponse", reflect.TypeOf(SeriesResponse{}), "series.golden.json", ""},
	{"api.GraphResponse", reflect.TypeOf(GraphResponse{}), "graph.golden.json", ""},
	{"api.GraphResponse", reflect.TypeOf(GraphResponse{}), "graph_compact.golden.json", ""},
	{"api.GraphResponse", reflect.TypeOf(GraphResponse{}), "graph_overlay.golden.json", ""},
	{"api.AlertsResponse", reflect.TypeOf(AlertsResponse{}), "alerts.golden.json", ""},
	{"api.NotificationsResponse", reflect.TypeOf(NotificationsResponse{}), "notifications.golden.json", ""},
	{"api.StatusResponse", reflect.TypeOf(StatusResponse{}), "status.golden.json", ""},
	{"api.StatusScheduler", reflect.TypeOf(StatusScheduler{}), "status.golden.json", "scheduler"},
	{"api.StatusCounters", reflect.TypeOf(StatusCounters{}), "status.golden.json", "counters"},
}

// goJSONFields collects the JSON object keys encoding/json emits for a struct
// type: json:"-" and unexported fields are skipped, embedded structs with no
// explicit name are flattened, and untagged fields keep their Go name.
func goJSONFields(t reflect.Type) map[string]bool {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	out := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name := strings.Split(tag, ",")[0]
		if f.Anonymous && name == "" {
			for key := range goJSONFields(f.Type) {
				out[key] = true
			}
			continue
		}
		if name == "" {
			name = f.Name
		}
		out[name] = true
	}
	return out
}

var tsInterfaceRE = regexp.MustCompile(`(?m)^export interface ([A-Za-z_$][A-Za-z0-9_$]*)[^{]*\{`)
var tsFieldRE = regexp.MustCompile(`^\s*([A-Za-z_$][A-Za-z0-9_$]*)\??\s*:`)

// parseTSInterfaces returns the top-level field names of every exported
// interface in the TypeScript source. Nested object literal fields (for
// example PresentationConfig.overview) are not reported as top-level fields.
func parseTSInterfaces(t *testing.T, src string) map[string][]string {
	t.Helper()
	noComments := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(src, "")
	noComments = regexp.MustCompile(`(?m)//.*$`).ReplaceAllString(noComments, "")
	out := map[string][]string{}
	for _, loc := range tsInterfaceRE.FindAllStringSubmatchIndex(noComments, -1) {
		name := noComments[loc[2]:loc[3]]
		bodyStart := loc[1]
		depth := 1
		end := bodyStart
		for ; end < len(noComments); end++ {
			switch noComments[end] {
			case '{':
				depth++
			case '}':
				depth--
			}
			if depth == 0 {
				break
			}
		}
		if depth != 0 {
			t.Fatalf("unterminated TS interface %s", name)
		}
		body := noComments[bodyStart:end]
		var fields []string
		braces := 0
		for _, line := range strings.Split(body, "\n") {
			if braces == 0 {
				if m := tsFieldRE.FindStringSubmatch(line); m != nil {
					fields = append(fields, m[1])
				}
			}
			braces += strings.Count(line, "{") - strings.Count(line, "}")
		}
		out[name] = fields
	}
	return out
}

func sortedKeys(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func fieldSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

func TestTypeScriptAPIContractMatchesGo(t *testing.T) {
	raw, err := os.ReadFile(tsTypesPath)
	if err != nil {
		t.Fatalf("read %s: %v", tsTypesPath, err)
	}
	tsInterfaces := parseTSInterfaces(t, string(raw))
	if len(tsInterfaces) == 0 {
		t.Fatalf("no interfaces parsed from %s", tsTypesPath)
	}

	// Every interface must be classified: mapped to a Go type or listed as a
	// documented non-API type.
	mapped := map[string]bool{}
	for _, m := range contractMappings {
		mapped[m.tsName] = true
		if _, ok := tsInterfaces[m.tsName]; !ok {
			t.Errorf("%s: TS interface %s not found in %s", m.goName, m.tsName, tsTypesPath)
		}
	}
	for name := range tsInterfaces {
		if mapped[name] {
			continue
		}
		if _, ok := tsNonAPITypes[name]; !ok {
			t.Errorf("TS interface %s is not mapped to a Go DTO and not in tsNonAPITypes; "+
				"add it to contractMappings or document it as a non-API type", name)
		}
	}
	for name := range tsNonAPITypes {
		if _, ok := tsInterfaces[name]; !ok {
			t.Errorf("tsNonAPITypes lists %s, which no longer exists in %s", name, tsTypesPath)
		}
	}

	// TS-only fields documented on one mapping apply to every Go shape that
	// shares that TS interface (e.g. graphSeries, compactGraphSeries and
	// overlayGraphSeries all map to GraphSeries).
	allowedByTS := map[string]map[string]bool{}
	for _, m := range contractMappings {
		if len(m.tsExtras) == 0 {
			continue
		}
		if allowedByTS[m.tsName] == nil {
			allowedByTS[m.tsName] = map[string]bool{}
		}
		for _, extra := range m.tsExtras {
			if !fieldSet(tsInterfaces[m.tsName])[extra] {
				t.Errorf("%s: documented TS-only field %q missing from TS %s", m.goName, extra, m.tsName)
			}
			allowedByTS[m.tsName][extra] = true
		}
	}

	for _, m := range contractMappings {
		goFields := goJSONFields(m.goType)
		tsFields := fieldSet(tsInterfaces[m.tsName])
		allowed := allowedByTS[m.tsName]
		var missingInTS, extraInTS []string
		for field := range goFields {
			if !tsFields[field] {
				missingInTS = append(missingInTS, field)
			}
		}
		for field := range tsFields {
			if !goFields[field] && !allowed[field] {
				extraInTS = append(extraInTS, field)
			}
		}
		sort.Strings(missingInTS)
		sort.Strings(extraInTS)
		if len(missingInTS) > 0 || (!m.subset && len(extraInTS) > 0) {
			t.Errorf("%s <-> TS %s field drift:\n  Go JSON fields missing from TS: %v\n  TS fields not returned by Go: %v",
				m.goName, m.tsName, missingInTS, extraInTS)
		}
	}
}

// goldenKeysAt decodes a golden snapshot and returns the object keys at path
// ("" for the top level). Only object nodes are valid targets.
func goldenKeysAt(t *testing.T, file, path string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatalf("read golden %s: %v", file, err)
	}
	var root any
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	if err := dec.Decode(&root); err != nil {
		t.Fatalf("decode golden %s: %v", file, err)
	}
	node := root
	if path != "" {
		for _, part := range strings.Split(path, ".") {
			obj, ok := node.(map[string]any)
			if !ok {
				t.Fatalf("golden %s: path %q is not an object at %q", file, path, part)
			}
			node, ok = obj[part]
			if !ok {
				t.Fatalf("golden %s: path %q missing segment %q", file, path, part)
			}
		}
	}
	obj, ok := node.(map[string]any)
	if !ok {
		t.Fatalf("golden %s: path %q is not a JSON object", file, path)
	}
	keys := make(map[string]bool, len(obj))
	for key := range obj {
		keys[key] = true
	}
	return keys
}

func TestGoldenSnapshotsMatchResponseDTOs(t *testing.T) {
	for _, m := range goldenDTOMappings {
		label := m.goName
		if m.path != "" {
			label += "[" + m.path + "]"
		}
		t.Run(label+"/"+m.golden, func(t *testing.T) {
			goFields := goJSONFields(m.goType)
			goldenKeys := goldenKeysAt(t, m.golden, m.path)
			var missingInGolden, missingInDTO []string
			for field := range goFields {
				if !goldenKeys[field] {
					missingInGolden = append(missingInGolden, field)
				}
			}
			for field := range goldenKeys {
				if !goFields[field] {
					missingInDTO = append(missingInDTO, field)
				}
			}
			sort.Strings(missingInGolden)
			sort.Strings(missingInDTO)
			if len(missingInGolden) > 0 || len(missingInDTO) > 0 {
				t.Errorf("%s does not match %s: DTO fields absent from golden: %v; golden keys absent from DTO: %v",
					m.goName, m.golden, missingInGolden, missingInDTO)
			}
		})
	}
}

// countersUnpublished lists every contract.Counters field that /api/v1/status
// intentionally does not publish. Every other field must be mapped one-to-one
// into api.StatusCounters, either under the same name or through
// countersRenamed. The map value states why the field is omitted so removing
// the omission requires a deliberate edit here.
var countersUnpublished = map[string]string{
	"AgentAuthSuccess":  "only exposed by /metrics as agent_auth_success_total",
	"AgentAuthFailures": "only exposed by /metrics as agent_auth_failures_total",
	"AgentEnrollments":  "only exposed by /metrics as agent_enrollments_total",
	"AgentRenewals":     "only exposed by /metrics as agent_renewals_total",
}

// countersRenamed maps a contract.Counters field to the differently named
// api.StatusCounters field that publishes it. It is empty today; a rename
// must be recorded here instead of silently dropping the field.
var countersRenamed = map[string]string{}

func TestStatusCountersCoversContractCounters(t *testing.T) {
	counters := reflect.TypeOf(contract.Counters{})
	status := reflect.TypeOf(StatusCounters{})
	statusFields := make(map[string]reflect.StructField, status.NumField())
	for i := 0; i < status.NumField(); i++ {
		f := status.Field(i)
		if !f.IsExported() {
			t.Errorf("StatusCounters.%s is unexported", f.Name)
			continue
		}
		statusFields[f.Name] = f
	}

	publishedBy := map[string]string{}
	for i := 0; i < counters.NumField(); i++ {
		cf := counters.Field(i)
		if !cf.IsExported() {
			continue
		}
		target := cf.Name
		if renamed, ok := countersRenamed[cf.Name]; ok {
			target = renamed
		}
		sf, published := statusFields[target]
		if !published {
			reason, exempt := countersUnpublished[cf.Name]
			if !exempt {
				t.Errorf("contract.Counters.%s is neither published by api.StatusCounters nor listed in countersUnpublished", cf.Name)
			} else if strings.TrimSpace(reason) == "" {
				t.Errorf("countersUnpublished[%q] has no reason", cf.Name)
			}
			continue
		}
		if _, exempt := countersUnpublished[cf.Name]; exempt {
			t.Errorf("contract.Counters.%s is both mapped to StatusCounters.%s and listed in countersUnpublished", cf.Name, target)
		}
		if cf.Type != sf.Type {
			t.Errorf("contract.Counters.%s type %s != api.StatusCounters.%s type %s", cf.Name, cf.Type, target, sf.Type)
		}
		if previous, dup := publishedBy[target]; dup {
			t.Errorf("api.StatusCounters.%s is mapped from both contract.Counters.%s and %s", target, previous, cf.Name)
		}
		publishedBy[target] = cf.Name
	}
	for name := range statusFields {
		if _, ok := publishedBy[name]; !ok {
			t.Errorf("api.StatusCounters.%s has no contract.Counters source; remove it or map it via countersRenamed", name)
		}
	}
	for name := range countersUnpublished {
		if _, ok := counters.FieldByName(name); !ok {
			t.Errorf("countersUnpublished lists %q, which is not a contract.Counters field", name)
		}
	}
	for name, target := range countersRenamed {
		if _, ok := counters.FieldByName(name); !ok {
			t.Errorf("countersRenamed lists %q, which is not a contract.Counters field", name)
		}
		if _, ok := statusFields[target]; !ok {
			t.Errorf("countersRenamed maps %s to %q, which is not an api.StatusCounters field", name, target)
		}
	}
}
