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
