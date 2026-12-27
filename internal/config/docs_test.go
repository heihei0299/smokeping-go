package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// yamlConfigField describes one effective key of the YAML configuration DTO.
type yamlConfigField struct {
	// Path is the dotted field path from rawConfig, e.g.
	// "agent_auth.attestation.k8s_issuer" or "probes.<name>.type".
	Path string
	// Key is the bare key name taken from the yaml tag.
	Key string
	// Owner is the struct type that declares the key.
	Owner string
}

// hasYAMLOption reports whether a yaml tag option list contains opt.
func hasYAMLOption(opts, opt string) bool {
	for _, o := range strings.Split(opts, ",") {
		if strings.TrimSpace(o) == opt {
			return true
		}
	}
	return false
}

// collectYAMLFields walks the YAML DTO rooted at root and returns every
// effective configuration key. Fields tagged `yaml:"-"`, unexported fields and
// inline fields themselves are excluded; the children of an inline struct keep
// their parent path because yaml.v3 promotes them to the parent mapping.
// Pointer, slice, array and map element types are traversed so nested structs
// (including map values such as probes.<name> and agents.<name>) are covered.
func collectYAMLFields(t *testing.T, root reflect.Type) []yamlConfigField {
	t.Helper()
	var fields []yamlConfigField
	visiting := map[reflect.Type]bool{}
	var walkStruct func(typ reflect.Type, path string)
	var walkValue func(typ reflect.Type, path string)
	walkValue = func(typ reflect.Type, path string) {
		typ = indirectType(typ)
		switch typ.Kind() {
		case reflect.Struct:
			walkStruct(typ, path)
		case reflect.Slice, reflect.Array:
			walkValue(typ.Elem(), path+"[]")
		case reflect.Map:
			walkValue(typ.Elem(), path+".<name>")
		}
	}
	walkStruct = func(typ reflect.Type, path string) {
		if visiting[typ] {
			t.Fatalf("recursive YAML DTO type %s", typ.Name())
		}
		visiting[typ] = true
		defer delete(visiting, typ)
		owner := typ.Name()
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			tag, ok := f.Tag.Lookup("yaml")
			if !ok {
				t.Errorf("%s.%s: exported configuration field has no yaml tag", owner, f.Name)
				continue
			}
			key, opts, _ := strings.Cut(tag, ",")
			if hasYAMLOption(opts, "inline") {
				walkValue(f.Type, path)
				continue
			}
			if key == "-" {
				continue
			}
			if key == "" {
				// yaml.v3 falls back to the lowercased field name.
				key = strings.ToLower(f.Name)
			}
			childPath := key
			if path != "" {
				childPath = path + "." + key
			}
			fields = append(fields, yamlConfigField{Path: childPath, Key: key, Owner: owner})
			walkValue(f.Type, childPath)
		}
	}
	walkValue(root, "")
	return fields
}

// yamlKeyPattern matches key as a standalone identifier in the documentation.
// A dot is allowed next to the key so paths such as "on.groups" count as
// covering "groups"; letters, digits, "_" and "-" are not, so "to" does not
// match inside another identifier.
func yamlKeyPattern(key string) *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^A-Za-z0-9_-])` + regexp.QuoteMeta(key) + `(?:[^A-Za-z0-9_-]|$)`)
}

// missingYAMLFields returns the field entries whose key is not mentioned in
// doc, sorted by path.
func missingYAMLFields(fields []yamlConfigField, doc string) []yamlConfigField {
	seen := map[string]bool{}
	var missing []yamlConfigField
	for _, f := range fields {
		if seen[f.Key] {
			continue
		}
		seen[f.Key] = true
		if yamlKeyPattern(f.Key).MatchString(doc) {
			continue
		}
		for _, g := range fields {
			if g.Key == f.Key {
				missing = append(missing, g)
			}
		}
	}
	sort.Slice(missing, func(i, j int) bool {
		return missing[i].Path < missing[j].Path
	})
	return missing
}

// TestConfigurationDocsCoverEveryYAMLField fails when a key accepted by the
// strict YAML decoder is absent from docs/configuration.md. Add new fields to
// the documentation table for their block (field, type, default, behavior).
func TestConfigurationDocsCoverEveryYAMLField(t *testing.T) {
	docPath := filepath.Join("..", "..", "docs", "configuration.md")
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	doc := string(data)

	fields := collectYAMLFields(t, reflect.TypeOf(rawConfig{}))
	if len(fields) == 0 {
		t.Fatal("collected no YAML configuration fields from rawConfig")
	}
	keys := map[string]bool{}
	for _, f := range fields {
		keys[f.Key] = true
	}
	for _, top := range []string{"server", "storage", "presentation", "probes", "targets", "alerts", "notifiers", "agents", "agent", "agent_auth"} {
		if !keys[top] {
			t.Errorf("collectYAMLFields did not find top-level key %q", top)
		}
	}
	if missing := missingYAMLFields(fields, doc); len(missing) > 0 {
		var lines []string
		for _, f := range missing {
			lines = append(lines, fmt.Sprintf("  - %s (key %q, declared by %s)", f.Path, f.Key, f.Owner))
		}
		t.Errorf("docs/configuration.md does not document %d YAML config key(s):\n%s\nDocument the field, its type, default and behavior in docs/configuration.md.",
			len(missing), strings.Join(lines, "\n"))
		return
	}
	t.Logf("docs/configuration.md covers all %d YAML keys across %d DTO fields", len(keys), len(fields))
}

// TestConfigurationDocsCheckerDetectsUndocumentedField proves the coverage
// check fails for a new undocumented key and ignores internal and inline keys.
func TestConfigurationDocsCheckerDetectsUndocumentedField(t *testing.T) {
	type innerFixture struct {
		Known string `yaml:"known_inner"`
	}
	type rootFixture struct {
		Known    string                  `yaml:"known_field"`
		Missing  string                  `yaml:"undocumented_field"`
		Internal string                  `yaml:"-"`
		Inline   innerFixture            `yaml:",inline"`
		Map      map[string]innerFixture `yaml:"nested_map"`
		List     []innerFixture          `yaml:"nested_list"`
		Optional string                  `yaml:"optional_field,omitempty"`
	}
	fields := collectYAMLFields(t, reflect.TypeOf(rootFixture{}))
	var gotPaths []string
	for _, f := range fields {
		gotPaths = append(gotPaths, f.Path)
	}
	sort.Strings(gotPaths)
	wantPaths := []string{
		"known_field",
		"known_inner",
		"nested_list",
		"nested_list[].known_inner",
		"nested_map",
		"nested_map.<name>.known_inner",
		"optional_field",
		"undocumented_field",
	}
	if strings.Join(gotPaths, "\n") != strings.Join(wantPaths, "\n") {
		t.Fatalf("collected paths:\n%s\nwant:\n%s", strings.Join(gotPaths, "\n"), strings.Join(wantPaths, "\n"))
	}

	doc := "`known_field` `known_inner` `nested_list` `nested_map` `optional_field`"
	missing := missingYAMLFields(fields, doc)
	if len(missing) != 1 || missing[0].Path != "undocumented_field" || missing[0].Owner != "rootFixture" {
		t.Fatalf("missing = %+v, want exactly undocumented_field owned by rootFixture", missing)
	}
}

// docDefaultTokenRE matches the first backticked literal in a Markdown table's
// default cell, e.g. "`720h`（30 天）" -> "720h".
var docDefaultTokenRE = regexp.MustCompile("`([^`]+)`")

// docTableDefaults extracts documented defaults from docs/configuration.md.
// The result is keyed by the nearest Markdown heading and by table rows whose
// first cell names exactly one field in backticks. Rows listing several
// fields, required fields without a literal default, and tables inside fenced
// code blocks are ignored.
func docTableDefaults(doc string) map[string]map[string]string {
	out := map[string]map[string]string{}
	heading := ""
	inFence := false
	for _, line := range strings.Split(doc, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") {
			inFence = !inFence
			continue
		}
		if inFence {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			heading = strings.TrimSpace(strings.TrimLeft(trimmed, "#"))
			continue
		}
		if heading == "" || !strings.HasPrefix(trimmed, "|") {
			continue
		}
		cells := strings.Split(trimmed, "|")
		if len(cells) < 4 {
			continue
		}
		keyCell := strings.TrimSpace(cells[1])
		if len(keyCell) < 3 || keyCell[0] != '`' || keyCell[len(keyCell)-1] != '`' {
			continue
		}
		key := keyCell[1 : len(keyCell)-1]
		if key == "" || strings.ContainsAny(key, "` \t") {
			continue
		}
		match := docDefaultTokenRE.FindStringSubmatch(strings.TrimSpace(cells[2]))
		if match == nil {
			continue
		}
		if out[heading] == nil {
			out[heading] = map[string]string{}
		}
		out[heading][key] = match[1]
	}
	return out
}

// TestConfigurationDocsDefaultsMatchCompiler pins the documented default
// values to the values the compiler actually produces for a minimal config.
// Updating a default requires changing the documentation, the compiler and
// this table together.
func TestConfigurationDocsDefaultsMatchCompiler(t *testing.T) {
	docPath := filepath.Join("..", "..", "docs", "configuration.md")
	data, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatalf("read %s: %v", docPath, err)
	}
	documented := docTableDefaults(string(data))
	if len(documented) == 0 {
		t.Fatal("parsed no default rows from docs/configuration.md")
	}

	const serverConfig = `
probes:
  icmp:
    type: ping
targets:
  - id: loopback
    host: 127.0.0.1
    probes: [icmp]
`
	server, err := Parse([]byte(serverConfig), "docs-defaults.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse minimal server config: %v", err)
	}
	const agentConfig = `
agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  state_dir: /var/lib/smokeping-agent
`
	agent, err := Parse([]byte(agentConfig), "docs-defaults-agent.yaml", ModeAgent)
	if err != nil {
		t.Fatalf("parse minimal agent config: %v", err)
	}

	probe := server.Probes["icmp"]
	cases := []struct {
		heading    string
		key        string
		docDefault string
		want       any
		got        func(*Runtime, *Runtime) any
	}{
		{"server", "listen", "127.0.0.1:8080", "127.0.0.1:8080", func(s, _ *Runtime) any { return s.Server.Listen }},
		{"server", "data_dir", "./data", "./data", func(s, _ *Runtime) any { return s.Server.DataDir }},
		{"server", "workers", "64", 64, func(s, _ *Runtime) any { return s.Server.Workers }},
		{"server", "freshness", "10m", 10 * time.Minute, func(s, _ *Runtime) any { return s.Server.Freshness }},
		{"storage", "raw", "48h", 48 * time.Hour, func(s, _ *Runtime) any { return s.Storage.Raw }},
		{"storage", "rollup_5m", "720h", 720 * time.Hour, func(s, _ *Runtime) any { return s.Storage.Rollup5m }},
		{"storage", "rollup_1h", "17520h", 17520 * time.Hour, func(s, _ *Runtime) any { return s.Storage.Rollup1h }},
		{"probes", "family", "auto", "auto", func(s, _ *Runtime) any { return s.Probes["icmp"].Family }},
		{"probes", "samples", "5", 5, func(s, _ *Runtime) any { return s.Probes["icmp"].Samples }},
		{"probes", "spacing", "1s", time.Second, func(s, _ *Runtime) any { return s.Probes["icmp"].Spacing }},
		{"probes", "timeout", "2s", 2 * time.Second, func(s, _ *Runtime) any { return s.Probes["icmp"].Timeout }},
		{"probes", "interval", "60s", time.Minute, func(s, _ *Runtime) any { return s.Probes["icmp"].Interval }},
		{"probes", "payload_size", "56", 56, func(s, _ *Runtime) any { return s.Probes["icmp"].PayloadSize }},
		{"中心节点注册", "clock_skew", "5m", 5 * time.Minute, func(s, _ *Runtime) any { return s.AgentAuth.ClockSkew }},
		{"中心节点注册", "max_nonce_per_agent", "1024", 1024, func(s, _ *Runtime) any { return s.AgentAuth.MaxNoncePerAgent }},
		{"中心节点注册", "session_ttl", "1h", time.Hour, func(s, _ *Runtime) any { return s.AgentAuth.SessionTTL }},
		{"中心节点注册", "enrollment_ttl", "10m", 10 * time.Minute, func(s, _ *Runtime) any { return s.AgentAuth.EnrollmentTTL }},
		{"agent 客户端", "poll_interval", "30s", 30 * time.Second, func(_, a *Runtime) any { return a.AgentClient.PollInterval }},
		{"agent 客户端", "max_offline", "24h", 24 * time.Hour, func(_, a *Runtime) any { return a.AgentClient.MaxOffline }},
		{"overview", "width", "600", 600, func(s, _ *Runtime) any { return s.Presentation.Overview.Width }},
		{"overview", "height", "50", 50, func(s, _ *Runtime) any { return s.Presentation.Overview.Height }},
		{"overview", "range", "10h", 10 * time.Hour, func(s, _ *Runtime) any { return s.Presentation.Overview.Range }},
		{"detail", "width", "600", 600, func(s, _ *Runtime) any { return s.Presentation.Detail.Width }},
		{"detail", "height", "200", 200, func(s, _ *Runtime) any { return s.Presentation.Detail.Height }},
		{"detail", "unison_tolerance", "2", 2.0, func(s, _ *Runtime) any { return s.Presentation.Detail.UnisonTolerance }},
	}
	if probe.Name != "icmp" {
		t.Fatalf("minimal probe was not compiled: %+v", probe)
	}

	for _, tc := range cases {
		t.Run(tc.heading+"/"+tc.key, func(t *testing.T) {
			gotDoc, ok := documented[tc.heading][tc.key]
			if !ok {
				t.Fatalf("docs/configuration.md table %q has no row for %q", tc.heading, tc.key)
			}
			if gotDoc != tc.docDefault {
				t.Errorf("docs/configuration.md default for %s.%s = %q, want %q", tc.heading, tc.key, gotDoc, tc.docDefault)
			}
			got := tc.got(server, agent)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("compiled default for %s.%s = %v (%T), want %v (%T)", tc.heading, tc.key, got, got, tc.want, tc.want)
			}
		})
	}
}
