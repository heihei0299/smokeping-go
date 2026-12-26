package config

import (
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// reloadClass states whether changing one Runtime leaf can be applied to a
// running process without a restart.
type reloadClass string

const (
	reloadable  reloadClass = "Reloadable"
	restartOnly reloadClass = "RestartOnly"
)

// runtimeReloadClasses is the authoritative leaf-by-leaf classification used
// by the tests below. Path notation:
//
//   - "A.B" is field B of struct A.
//   - "A[].B" is field B of the element type of slice, array, or map A.
//   - Pointer-to-struct fields are transparent: "AgentClient.ID" addresses the
//     ID field of the pointed-to AgentClientConfig.
//   - Collections of scalars (for example []string or map[string]bool) are
//     leaves and are classified at the collection path itself.
//
// Structs and collections of structs are never classified as a whole here:
// every leaf has its own entry so that adding a field to a nested value type
// makes TestRuntimeReloadClassificationCoversEveryField fail until the new
// field is classified. ReloadSafe must agree with every entry: changing a
// RestartOnly leaf returns false, changing a Reloadable leaf is ignored. Keep
// this table in sync with ReloadSafe in reload.go.
var runtimeReloadClasses = map[string]reloadClass{
	"Source":  reloadable,
	"Version": reloadable,

	"Server.Listen":              restartOnly,
	"Server.DataDir":             restartOnly,
	"Server.Workers":             restartOnly,
	"Server.TLSCert":             restartOnly,
	"Server.TLSKey":              restartOnly,
	"Server.TLSClientCA":         restartOnly,
	"Server.BaseURL":             reloadable,
	"Server.Freshness":           reloadable,
	"Server.AllowInsecureAgents": reloadable,

	"Storage.Raw":      restartOnly,
	"Storage.Rollup5m": restartOnly,
	"Storage.Rollup1h": restartOnly,

	"Presentation.Overview.Width":  reloadable,
	"Presentation.Overview.Height": reloadable,
	"Presentation.Overview.Range":  reloadable,

	"Presentation.Detail.Width":                    reloadable,
	"Presentation.Detail.Height":                   reloadable,
	"Presentation.Detail.UnisonTolerance":          reloadable,
	"Presentation.Detail.Logarithmic":              reloadable,
	"Presentation.Detail.LossBackground":           reloadable,
	"Presentation.Detail.UptimeBackground":         reloadable,
	"Presentation.Detail.MaxRTT":                   reloadable,
	"Presentation.Detail.NodataColor":              reloadable,
	"Presentation.Detail.LossColors[].Threshold":   reloadable,
	"Presentation.Detail.LossColors[].Color":       reloadable,
	"Presentation.Detail.LossColors[].Label":       reloadable,
	"Presentation.Detail.UptimeColors[].Threshold": reloadable,
	"Presentation.Detail.UptimeColors[].Color":     reloadable,
	"Presentation.Detail.UptimeColors[].Label":     reloadable,
	"Presentation.Detail.Ranges[].Description":     reloadable,
	"Presentation.Detail.Ranges[].Range":           reloadable,

	"Presentation.Multihost.Colors": reloadable,

	"Probes[].Name":        reloadable,
	"Probes[].Type":        reloadable,
	"Probes[].Family":      reloadable,
	"Probes[].Samples":     reloadable,
	"Probes[].Spacing":     reloadable,
	"Probes[].Timeout":     reloadable,
	"Probes[].Interval":    reloadable,
	"Probes[].PayloadSize": reloadable,
	"Probes[].Port":        reloadable,
	"Probes[].Mode":        reloadable,

	"Targets[].ID":     reloadable,
	"Targets[].Group":  reloadable,
	"Targets[].Title":  reloadable,
	"Targets[].Host":   reloadable,
	"Targets[].Probes": reloadable,
	"Targets[].Agent":  reloadable,

	"Assignments[].SeriesKey":         reloadable,
	"Assignments[].TargetID":          reloadable,
	"Assignments[].TargetTitle":       reloadable,
	"Assignments[].Group":             reloadable,
	"Assignments[].ProbeName":         reloadable,
	"Assignments[].AgentID":           reloadable,
	"Assignments[].Probe.Name":        reloadable,
	"Assignments[].Probe.Type":        reloadable,
	"Assignments[].Probe.Family":      reloadable,
	"Assignments[].Probe.Samples":     reloadable,
	"Assignments[].Probe.Spacing":     reloadable,
	"Assignments[].Probe.Timeout":     reloadable,
	"Assignments[].Probe.Interval":    reloadable,
	"Assignments[].Probe.PayloadSize": reloadable,
	"Assignments[].Probe.Port":        reloadable,
	"Assignments[].Probe.Mode":        reloadable,
	"Assignments[].Host":              reloadable,

	"Alerts[].Name":               reloadable,
	"Alerts[].On.Groups":          reloadable,
	"Alerts[].On.Targets":         reloadable,
	"Alerts[].On.Probes":          reloadable,
	"Alerts[].Conditions[].Field": reloadable,
	"Alerts[].Conditions[].Op":    reloadable,
	"Alerts[].Conditions[].Value": reloadable,
	"Alerts[].For":                reloadable,
	"Alerts[].ClearFor":           reloadable,
	"Alerts[].Repeat":             reloadable,
	"Alerts[].Notify":             reloadable,

	"Notifiers[].Name":          reloadable,
	"Notifiers[].Type":          reloadable,
	"Notifiers[].URL":           reloadable,
	"Notifiers[].Secret":        reloadable,
	"Notifiers[].Headers":       reloadable,
	"Notifiers[].AllowInsecure": reloadable,
	"Notifiers[].Timeout":       reloadable,
	"Notifiers[].Host":          reloadable,
	"Notifiers[].From":          reloadable,
	"Notifiers[].To":            reloadable,
	"Notifiers[].Username":      reloadable,
	"Notifiers[].Password":      reloadable,
	"Notifiers[].TLS":           reloadable,

	"Agents[].TokenHash":  reloadable,
	"Agents[].PublicKey":  reloadable,
	"Agents[].Host":       reloadable,
	"Agents[].Enrollment": reloadable,

	"AgentClient.ID":              reloadable,
	"AgentClient.ServerURL":       reloadable,
	"AgentClient.Token":           reloadable,
	"AgentClient.EnrollmentToken": reloadable,
	"AgentClient.KeyFile":         reloadable,
	"AgentClient.StateDir":        reloadable,
	"AgentClient.PollInterval":    reloadable,
	"AgentClient.MaxOffline":      reloadable,
	"AgentClient.AllowInsecure":   reloadable,
	"AgentClient.AttestationFile": reloadable,
	"AgentClient.ServerPublicKey": reloadable,
	"AgentClient.ClientCert":      reloadable,
	"AgentClient.ClientKey":       reloadable,

	"AgentAuth.ClockSkew":        reloadable,
	"AgentAuth.MaxNoncePerAgent": reloadable,
	"AgentAuth.RevokedHosts":     reloadable,
	"AgentAuth.SigningKeyFile":   restartOnly,
	"AgentAuth.SessionTTL":       reloadable,
	"AgentAuth.EnrollmentTTL":    reloadable,

	"AgentAuth.Attestation.Mode":                  reloadable,
	"AgentAuth.Attestation.K8sIssuer":             reloadable,
	"AgentAuth.Attestation.K8sAudience":           reloadable,
	"AgentAuth.Attestation.K8sJWKSURL":            reloadable,
	"AgentAuth.Attestation.K8sJWKSFile":           reloadable,
	"AgentAuth.Attestation.K8sNamespace":          reloadable,
	"AgentAuth.Attestation.CloudIssuer":           reloadable,
	"AgentAuth.Attestation.CloudAudience":         reloadable,
	"AgentAuth.Attestation.CloudJWKSURL":          reloadable,
	"AgentAuth.Attestation.CloudJWKSFile":         reloadable,
	"AgentAuth.Attestation.CloudSubject":          reloadable,
	"AgentAuth.Attestation.TPMAKPublicKeyFile":    reloadable,
	"AgentAuth.Attestation.TPMExpectedPCRDigests": reloadable,
}

// collectionExemptions names whole-field classifications that skip walking
// into a nested struct type. None is needed today: every collection of
// structs in Runtime is handled by entering its element type through "[]"
// and comparing one synthetic element leaf, so the walker expands it.
//
// A field belongs here only when its value genuinely cannot be compared leaf
// by leaf. Each entry must carry a non-empty reason and the rule for new
// fields in the nested type (for example: "expand its fields into
// runtimeReloadClasses; revisit this exemption when a field is added").
// TestReloadClassificationIsLeafLevel enforces both requirements.
var collectionExemptions = map[string]string{}

// reloadCoverageFixture is a small type tree used to prove that the walker
// reports an unclassified field in nested value, slice, map, and pointer
// positions. It mirrors the shapes found in Runtime.
type reloadCoverageFixture struct {
	Value reloadCoverageNested
	Items []reloadCoverageNested
	Table map[string]reloadCoverageNested
	Ptr   *reloadCoverageNested
}

type reloadCoverageNested struct {
	Known string
	Added bool
}

// TestUnclassifiedRuntimeFieldsReportsAddedLeaf confirms that adding a field
// without a classification entry is reported at its full nested path.
func TestUnclassifiedRuntimeFieldsReportsAddedLeaf(t *testing.T) {
	classes := map[string]reloadClass{
		"Value.Known":   reloadable,
		"Items[].Known": reloadable,
		"Table[].Known": reloadable,
		"Ptr.Known":     reloadable,
	}
	missing := unclassifiedRuntimeFields(reflect.TypeOf(reloadCoverageFixture{}), "", classes)
	sort.Strings(missing)
	want := []string{"Items[].Added", "Ptr.Added", "Table[].Added", "Value.Added"}
	if !reflect.DeepEqual(missing, want) {
		t.Errorf("unclassifiedRuntimeFields = %v, want %v", missing, want)
	}
}

func indirectType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Ptr {
		t = t.Elem()
	}
	return t
}

// unclassifiedRuntimeFields walks t recursively and reports every leaf field
// path that has no entry in classes. A classified path stops the walk.
// Struct fields, pointer-to-struct fields, and the element types of
// slice/array/map-of-struct fields are all expanded; collections of scalars
// are leaves.
func unclassifiedRuntimeFields(t reflect.Type, prefix string, classes map[string]reloadClass) []string {
	t = indirectType(t)
	if t.Kind() != reflect.Struct {
		return []string{prefix}
	}
	var missing []string
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		path := field.Name
		if prefix != "" {
			path = prefix + "." + field.Name
		}
		if _, ok := classes[path]; ok {
			continue
		}
		ft := indirectType(field.Type)
		switch ft.Kind() {
		case reflect.Struct:
			missing = append(missing, unclassifiedRuntimeFields(ft, path, classes)...)
		case reflect.Slice, reflect.Array, reflect.Map:
			elem := indirectType(ft.Elem())
			if elem.Kind() == reflect.Struct {
				missing = append(missing, unclassifiedRuntimeFields(elem, path+"[]", classes)...)
			} else {
				missing = append(missing, path)
			}
		default:
			missing = append(missing, path)
		}
	}
	return missing
}

// containsStructField reports whether t is, points to, or collects a struct
// whose fields would need their own leaf classification.
func containsStructField(t reflect.Type) bool {
	t = indirectType(t)
	switch t.Kind() {
	case reflect.Struct:
		return true
	case reflect.Slice, reflect.Array, reflect.Map:
		return containsStructField(t.Elem())
	default:
		return false
	}
}

type reloadPathSegment struct {
	name       string
	collection bool
}

func parseReloadPath(path string) []reloadPathSegment {
	parts := strings.Split(path, ".")
	segs := make([]reloadPathSegment, 0, len(parts))
	for _, part := range parts {
		seg := reloadPathSegment{name: part}
		if strings.HasSuffix(part, "[]") {
			seg.name = strings.TrimSuffix(part, "[]")
			seg.collection = true
		}
		segs = append(segs, seg)
	}
	return segs
}

// runtimeFieldAtPath resolves a dotted leaf path against the Runtime type and
// reports whether it names a real field.
func runtimeFieldAtPath(path string) (reflect.StructField, bool) {
	t := reflect.TypeOf(Runtime{})
	var last reflect.StructField
	for _, seg := range parseReloadPath(path) {
		t = indirectType(t)
		if t.Kind() != reflect.Struct {
			return reflect.StructField{}, false
		}
		field, ok := t.FieldByName(seg.name)
		if !ok {
			return reflect.StructField{}, false
		}
		last = field
		t = field.Type
		if seg.collection {
			t = indirectType(t)
			switch t.Kind() {
			case reflect.Slice, reflect.Array, reflect.Map:
				t = t.Elem()
			default:
				return reflect.StructField{}, false
			}
		}
	}
	return last, true
}

func TestRuntimeReloadClassificationCoversEveryField(t *testing.T) {
	for _, path := range unclassifiedRuntimeFields(reflect.TypeOf(Runtime{}), "", runtimeReloadClasses) {
		t.Errorf("Runtime field %s has no explicit reload classification", path)
	}
	for path := range runtimeReloadClasses {
		if _, ok := runtimeFieldAtPath(path); !ok {
			t.Errorf("reload classification %q does not name a Runtime field", path)
		}
	}
}

// TestReloadClassificationIsLeafLevel prevents a nested struct or a
// collection of structs from being classified wholesale by accident: such an
// entry would hide fields added to the nested type. Whole-field entries are
// only accepted when collectionExemptions records the reason.
func TestReloadClassificationIsLeafLevel(t *testing.T) {
	for path := range runtimeReloadClasses {
		field, ok := runtimeFieldAtPath(path)
		if !ok {
			continue // reported by TestRuntimeReloadClassificationCoversEveryField
		}
		if !containsStructField(field.Type) {
			continue
		}
		if _, exempt := collectionExemptions[path]; exempt {
			continue
		}
		t.Errorf("reload classification %q covers composite field of type %s; classify its leaves or add an explicit exemption with a reason", path, field.Type)
	}
	for path, reason := range collectionExemptions {
		if _, ok := runtimeReloadClasses[path]; !ok {
			t.Errorf("collection exemption %q is not in runtimeReloadClasses", path)
		}
		if strings.TrimSpace(reason) == "" {
			t.Errorf("collection exemption %q has no reason", path)
		}
		if field, ok := runtimeFieldAtPath(path); ok && !containsStructField(field.Type) {
			t.Errorf("collection exemption %q names leaf field of type %s, not a collection of structs", path, field.Type)
		}
	}
}

// walkReloadPath descends a dotted path in a settable Runtime value,
// allocating nil pointers and inserting one zero element into empty
// collections on the way. It calls leaf on the addressed field. Errors are
// returned rather than panicking so malformed paths and unsupported values
// fail the test clearly.
func walkReloadPath(v reflect.Value, segs []reloadPathSegment, leaf func(reflect.Value) error) error {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			if !v.CanSet() {
				return fmt.Errorf("cannot allocate nil %s", v.Type())
			}
			v.Set(reflect.New(v.Type().Elem()))
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return fmt.Errorf("expected struct, got %s", v.Kind())
	}
	seg := segs[0]
	field := v.FieldByName(seg.name)
	if !field.IsValid() {
		return fmt.Errorf("no field %q in %s", seg.name, v.Type())
	}
	if len(segs) == 1 {
		if seg.collection {
			return fmt.Errorf("collection marker [] on leaf %q is not supported", seg.name)
		}
		if !field.CanSet() {
			return fmt.Errorf("field %q of %s is not settable", seg.name, v.Type())
		}
		return leaf(field)
	}
	if !seg.collection {
		return walkReloadPath(field, segs[1:], leaf)
	}
	switch field.Kind() {
	case reflect.Slice:
		if field.IsNil() || field.Len() == 0 {
			field.Set(reflect.MakeSlice(field.Type(), 1, 1))
		}
		return walkReloadPath(field.Index(0), segs[1:], leaf)
	case reflect.Array:
		if field.Len() == 0 {
			return fmt.Errorf("array field %q has no elements", seg.name)
		}
		return walkReloadPath(field.Index(0), segs[1:], leaf)
	case reflect.Map:
		if field.IsNil() {
			field.Set(reflect.MakeMap(field.Type()))
		}
		key := reflect.Zero(field.Type().Key())
		elem := reflect.New(field.Type().Elem()).Elem()
		if existing := field.MapIndex(key); existing.IsValid() {
			elem.Set(existing)
		}
		if err := walkReloadPath(elem, segs[1:], leaf); err != nil {
			return err
		}
		field.SetMapIndex(key, elem)
		return nil
	default:
		return fmt.Errorf("field %q of type %s is not a collection", seg.name, field.Type())
	}
}

func withReloadPath(rt *Runtime, path string, leaf func(reflect.Value) error) error {
	segs := parseReloadPath(path)
	if len(segs) == 0 {
		return fmt.Errorf("empty reload path")
	}
	return walkReloadPath(reflect.ValueOf(rt).Elem(), segs, leaf)
}

// differentReloadValue returns a value that is never reflect.DeepEqual to v.
// Unsupported kinds produce an error instead of a panic so a misclassified
// field fails the test with its path.
func differentReloadValue(v reflect.Value) (reflect.Value, error) {
	if !v.IsValid() {
		return reflect.Value{}, fmt.Errorf("invalid value")
	}
	out := reflect.New(v.Type()).Elem()
	switch v.Kind() {
	case reflect.String:
		out.SetString(v.String() + "-changed")
	case reflect.Bool:
		out.SetBool(!v.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		out.SetInt(v.Int() + 1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		out.SetUint(v.Uint() + 1)
	case reflect.Float32, reflect.Float64:
		out.SetFloat(v.Float() + 1)
	case reflect.Slice:
		out.Set(reflect.MakeSlice(v.Type(), 0, 0))
		// An empty non-nil slice is DeepEqual to another empty non-nil
		// slice, so extend it when the original already had that shape.
		if !v.IsNil() && v.Len() == 0 {
			out.Set(reflect.Append(out, reflect.Zero(v.Type().Elem())))
		}
	case reflect.Map:
		out.Set(reflect.MakeMap(v.Type()))
		if !v.IsNil() && v.Len() == 0 {
			out.SetMapIndex(reflect.Zero(v.Type().Key()), reflect.Zero(v.Type().Elem()))
		}
	case reflect.Array:
		out.Set(v)
		if v.Len() == 0 {
			return reflect.Value{}, fmt.Errorf("cannot construct a different value for empty array type %s", v.Type())
		}
		elem, err := differentReloadValue(out.Index(0))
		if err != nil {
			return reflect.Value{}, err
		}
		out.Index(0).Set(elem)
	case reflect.Ptr:
		if containsStructField(v.Type().Elem()) {
			return reflect.Value{}, fmt.Errorf("field type %s must be classified leaf by leaf", v.Type())
		}
		out.Set(reflect.New(v.Type().Elem()))
		if !v.IsNil() {
			elem, err := differentReloadValue(v.Elem())
			if err != nil {
				return reflect.Value{}, err
			}
			out.Elem().Set(elem)
		}
	case reflect.Struct:
		return reflect.Value{}, fmt.Errorf("field type %s must be classified leaf by leaf", v.Type())
	default:
		return reflect.Value{}, fmt.Errorf("unsupported field kind %s", v.Kind())
	}
	return out, nil
}

// flattenRuntimeLeaves maps every leaf path in v to its value. Collection
// elements are addressed with "[]". A nil pointer or an empty collection has
// no readable children and is recorded at its own path instead of being
// dereferenced. The synthetic runtimes built by the tests hold at most one
// element per collection, so "[]" is unambiguous.
func flattenRuntimeLeaves(v reflect.Value, prefix string, out map[string]reflect.Value) {
	for v.Kind() == reflect.Ptr {
		if v.IsNil() {
			out[prefix] = v
			return
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < v.NumField(); i++ {
			path := t.Field(i).Name
			if prefix != "" {
				path = prefix + "." + path
			}
			flattenRuntimeLeaves(v.Field(i), path, out)
		}
	case reflect.Slice, reflect.Array:
		elem := indirectType(v.Type().Elem())
		if elem.Kind() != reflect.Struct || v.Len() == 0 {
			out[prefix] = v
			return
		}
		flattenRuntimeLeaves(v.Index(0), prefix+"[]", out)
	case reflect.Map:
		elem := indirectType(v.Type().Elem())
		if elem.Kind() != reflect.Struct || v.Len() == 0 {
			out[prefix] = v
			return
		}
		iter := v.MapRange()
		iter.Next()
		flattenRuntimeLeaves(iter.Value(), prefix+"[]", out)
	default:
		out[prefix] = v
	}
}

func differingLeafPaths(old, changed map[string]reflect.Value) []string {
	var diffs []string
	for path, oldVal := range old {
		newVal, ok := changed[path]
		if !ok || !reflect.DeepEqual(oldVal.Interface(), newVal.Interface()) {
			diffs = append(diffs, path)
		}
	}
	for path := range changed {
		if _, ok := old[path]; !ok {
			diffs = append(diffs, path)
		}
	}
	sort.Strings(diffs)
	return diffs
}

// TestDifferentReloadValueEmptyCollections checks the empty and nil shapes
// that used to be the riskiest inputs for the comparison helper.
func TestDifferentReloadValueEmptyCollections(t *testing.T) {
	cases := []struct {
		name string
		v    reflect.Value
	}{
		{"nil []string", reflect.ValueOf([]string(nil))},
		{"empty []string", reflect.ValueOf([]string{})},
		{"nil []byte", reflect.ValueOf([]byte(nil))},
		{"empty []byte", reflect.ValueOf([]byte{})},
		{"nil map[string]bool", reflect.ValueOf(map[string]bool(nil))},
		{"empty map[string]bool", reflect.ValueOf(map[string]bool{})},
		{"array32", reflect.ValueOf([32]byte{})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := differentReloadValue(tc.v)
			if err != nil {
				t.Fatalf("differentReloadValue(%s): %v", tc.name, err)
			}
			if reflect.DeepEqual(tc.v.Interface(), got.Interface()) {
				t.Fatalf("differentReloadValue(%s) did not change the value", tc.name)
			}
		})
	}
}

// TestReloadHelpersHandleNilAndEmptyValues exercises every classification
// path on a zero Runtime (nil AgentClient pointer, nil collections) and on a
// Runtime whose collections are empty but non-nil. The helpers must allocate
// what they need and never panic.
func TestReloadHelpersHandleNilAndEmptyValues(t *testing.T) {
	emptyCollections := func(rt *Runtime) {
		v := reflect.ValueOf(rt).Elem()
		for i := 0; i < v.NumField(); i++ {
			field := v.Field(i)
			switch field.Kind() {
			case reflect.Slice:
				field.Set(reflect.MakeSlice(field.Type(), 0, 0))
			case reflect.Map:
				field.Set(reflect.MakeMap(field.Type()))
			}
		}
	}
	for _, prepare := range []func(*Runtime){
		func(*Runtime) {},
		emptyCollections,
	} {
		for path := range runtimeReloadClasses {
			rt := &Runtime{}
			prepare(rt)
			if err := withReloadPath(rt, path, func(reflect.Value) error { return nil }); err != nil {
				t.Errorf("prepare %s: %v", path, err)
			}
		}
	}
}

func TestReloadSafeMatchesClassificationForEveryField(t *testing.T) {
	for path, class := range runtimeReloadClasses {
		path, class := path, class
		t.Run(path, func(t *testing.T) {
			old := &Runtime{}
			changed := &Runtime{}
			if err := withReloadPath(old, path, func(reflect.Value) error { return nil }); err != nil {
				t.Fatalf("prepare old %s: %v", path, err)
			}
			if err := withReloadPath(changed, path, func(v reflect.Value) error {
				newVal, err := differentReloadValue(v)
				if err != nil {
					return err
				}
				v.Set(newVal)
				return nil
			}); err != nil {
				t.Fatalf("prepare changed %s: %v", path, err)
			}

			oldLeaves := map[string]reflect.Value{}
			newLeaves := map[string]reflect.Value{}
			flattenRuntimeLeaves(reflect.ValueOf(old).Elem(), "", oldLeaves)
			flattenRuntimeLeaves(reflect.ValueOf(changed).Elem(), "", newLeaves)
			diffs := differingLeafPaths(oldLeaves, newLeaves)
			if len(diffs) != 1 || diffs[0] != path {
				t.Fatalf("changing %s produced leaf differences %v, want only [%s]", path, diffs, path)
			}

			got := ReloadSafe(old, changed)
			want := class == reloadable
			if got != want {
				t.Errorf("ReloadSafe after changing %s = %v, want %v (classification %s)", path, got, want, class)
			}
		})
	}
}
