package assets

import (
	"encoding/json"
	"strings"
	"testing"
	"testing/fstest"
)

func testViteManifest() viteManifest {
	return viteManifest{
		"src/entries/overview.tsx": {
			File: "assets/overview-entry.js", IsEntry: true,
			Imports: []string{"_shared.js"}, Css: []string{"assets/app.css"},
		},
		"src/entries/target.tsx": {
			File: "assets/target-entry.js", IsEntry: true,
			Imports: []string{"_shared.js"}, Css: []string{"assets/app.css"},
		},
		"src/entries/compare.tsx": {
			File: "assets/compare-entry.js", IsEntry: true,
			Imports: []string{"_shared.js"}, Css: []string{"assets/app.css"},
		},
		"_shared.js": {File: "assets/shared.js"},
	}
}

func testViteFS(manifest viteManifest, files ...string) (fstest.MapFS, error) {
	encoded, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	fsys := fstest.MapFS{
		"dist/.vite/manifest.json": {Data: encoded},
	}
	for _, name := range files {
		fsys["dist/"+name] = &fstest.MapFile{Data: []byte("test asset")}
	}
	return fsys, nil
}

func TestLoadViteManifestValidatesEveryAssetAndImport(t *testing.T) {
	allFiles := []string{
		"assets/overview-entry.js", "assets/target-entry.js", "assets/compare-entry.js",
		"assets/shared.js", "assets/app.css",
	}
	validFS, err := testViteFS(testViteManifest(), allFiles...)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := loadViteManifest(validFS)
	if err != nil {
		t.Fatalf("valid manifest rejected: %v", err)
	}
	if len(manifest) != 4 {
		t.Fatalf("manifest entries = %d, want 4", len(manifest))
	}

	cases := []struct {
		name   string
		mutate func(viteManifest)
		files  []string
		want   string
	}{
		{
			name: "missing entry file",
			files: []string{
				"assets/target-entry.js", "assets/compare-entry.js",
				"assets/shared.js", "assets/app.css",
			},
			want: "missing dist/assets/overview-entry.js",
		},
		{
			name: "missing css file",
			files: []string{
				"assets/overview-entry.js", "assets/target-entry.js", "assets/compare-entry.js",
				"assets/shared.js",
			},
			want: "missing dist/assets/app.css",
		},
		{
			name: "missing imported chunk",
			mutate: func(m viteManifest) {
				entry := m["src/entries/target.tsx"]
				entry.Imports = append(entry.Imports, "_missing.js")
				m["src/entries/target.tsx"] = entry
			},
			files: allFiles,
			want:  `imports missing chunk "_missing.js"`,
		},
		{
			name: "missing imported chunk file",
			files: []string{
				"assets/overview-entry.js", "assets/target-entry.js", "assets/compare-entry.js",
				"assets/app.css",
			},
			want: "missing dist/assets/shared.js",
		},
		{
			name: "missing required entry key",
			mutate: func(m viteManifest) {
				delete(m, "src/entries/target.tsx")
			},
			files: allFiles,
			want:  "manifest is missing the src/entries/target.tsx entry",
		},
		{
			name: "unserved file path",
			mutate: func(m viteManifest) {
				entry := m["src/entries/overview.tsx"]
				entry.File = "../secret.js"
				m["src/entries/overview.tsx"] = entry
			},
			files: allFiles,
			want:  "invalid or unserved file",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manifest := testViteManifest()
			if tc.mutate != nil {
				tc.mutate(manifest)
			}
			fsys, err := testViteFS(manifest, tc.files...)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := loadViteManifest(fsys); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("loadViteManifest error = %v, want containing %q", err, tc.want)
			}
		})
	}

	malformed := fstest.MapFS{"dist/.vite/manifest.json": {Data: []byte("{")}}
	if _, err := loadViteManifest(malformed); err == nil || !strings.Contains(err.Error(), "parse dist/.vite/manifest.json") {
		t.Fatalf("malformed manifest error = %v", err)
	}
}
