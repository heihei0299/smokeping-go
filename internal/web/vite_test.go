package web

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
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

func TestStaticDistServesOnlyPrecompressedAssets(t *testing.T) {
	s := newTestServer(testRuntime(), nil)
	for _, path := range []string{
		"/static/dist/.vite/manifest.json",
		"/static/dist/other.txt",
		"/static/dist/assets/..%2f..%2f.vite/manifest.json",
	} {
		if rec := doRequest(s, http.MethodGet, path, nil, "", "", false); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status = %d, want 404", path, rec.Code)
		}
	}
	// Clean-path requests containing ".." are redirected by ServeMux to the
	// cleaned path; following it must still hit the 404 above.
	if rec := doRequest(s, http.MethodGet, "/static/dist/assets/../.vite/manifest.json", nil, "", "", false); rec.Code != http.StatusTemporaryRedirect {
		t.Fatalf("dirty traversal path status = %d, want 307", rec.Code)
	}

	home := doRequest(s, http.MethodGet, "/", nil, "", "", false)
	scriptRe := regexp.MustCompile(`<script type="module" src="(/static/dist/assets/[^"]+\.js)"></script>`)
	match := scriptRe.FindStringSubmatch(home.Body.String())
	if len(match) != 2 {
		t.Fatalf("home page entry script not found: %s", home.Body.String())
	}
	scriptPath := match[1]
	embeddedName := strings.TrimPrefix(scriptPath, "/static/")
	if _, ok := s.distGzip[embeddedName]; !ok {
		t.Fatalf("embedded asset %s has no precompressed gzip body", embeddedName)
	}
	plain := doRequest(s, http.MethodGet, scriptPath, nil, "", "", false)
	if plain.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d", scriptPath, plain.Code)
	}
	req := httptest.NewRequest(http.MethodGet, scriptPath, nil)
	req.Header.Set("Accept-Encoding", "gzip")
	gzRec := httptest.NewRecorder()
	s.ServeHTTP(gzRec, req)
	if gzRec.Code != http.StatusOK || gzRec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip %s status=%d encoding=%q", scriptPath, gzRec.Code, gzRec.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(gzRec.Body)
	if err != nil {
		t.Fatalf("gzip response %s: %v", scriptPath, err)
	}
	defer zr.Close()
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip response %s: %v", scriptPath, err)
	}
	if string(decoded) != plain.Body.String() {
		t.Fatalf("gzip response %s does not decode to the embedded asset", scriptPath)
	}
	if _, ok := s.distBrotli[embeddedName]; !ok {
		t.Fatalf("embedded asset %s has no precompressed brotli body", embeddedName)
	}
	brReq := httptest.NewRequest(http.MethodGet, scriptPath, nil)
	brReq.Header.Set("Accept-Encoding", "br, gzip")
	brRec := httptest.NewRecorder()
	s.ServeHTTP(brRec, brReq)
	if brRec.Code != http.StatusOK || brRec.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("brotli %s status=%d encoding=%q", scriptPath, brRec.Code, brRec.Header().Get("Content-Encoding"))
	}
	if brRec.Body.Len() > plain.Body.Len() {
		t.Fatalf("brotli %s body=%d larger than plain=%d", scriptPath, brRec.Body.Len(), plain.Body.Len())
	}
	if rec := doRequest(s, http.MethodGet, scriptPath+".br", nil, "", "", false); rec.Code != http.StatusNotFound {
		t.Fatalf("sidecar %s.br status = %d, want 404", scriptPath, rec.Code)
	}
}

func TestWebDevServerModeIsLoopbackOnly(t *testing.T) {
	for _, raw := range []string{
		"http://127.0.0.1:5173", "http://localhost:5173", "http://[::1]:5173",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Setenv("SMOKEPING_WEB_DEV_SERVER", raw)
			if got := webDevOrigin(); got != raw {
				t.Fatalf("webDevOrigin(%q) = %q", raw, got)
			}
		})
	}
	for _, raw := range []string{
		"https://cdn.example.test", "http://192.0.2.1:5173", "http://user@localhost:5173",
		"ftp://127.0.0.1:21", "http://127.0.0.1:5173/path",
	} {
		t.Run("reject_"+raw, func(t *testing.T) {
			t.Setenv("SMOKEPING_WEB_DEV_SERVER", raw)
			defer func() {
				if recover() == nil {
					t.Fatalf("webDevOrigin(%q) did not reject non-loopback or malformed origin", raw)
				}
			}()
			_ = webDevOrigin()
		})
	}

	t.Setenv("SMOKEPING_WEB_DEV_SERVER", "http://localhost:5173")
	dev := newTestServer(testRuntime(), nil)
	rec := doRequest(dev, http.MethodGet, "/", nil, "", "", false)
	body := rec.Body.String()
	for _, want := range []string{
		`src="http://localhost:5173/static/dist/@vite/client"`,
		`src="http://localhost:5173/static/dist/src/entries/overview.tsx"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("dev home page missing %q", want)
		}
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"script-src 'self' http://localhost:5173",
		"connect-src 'self' http://localhost:5173 ws://localhost:5173",
	} {
		if !strings.Contains(csp, want) {
			t.Fatalf("dev CSP = %q, missing %q", csp, want)
		}
	}

	t.Setenv("SMOKEPING_WEB_DEV_SERVER", "")
	prod := newTestServer(testRuntime(), nil)
	prodRec := doRequest(prod, http.MethodGet, "/", nil, "", "", false)
	prodCSP := prodRec.Header().Get("Content-Security-Policy")
	if !strings.HasPrefix(prodCSP, "default-src 'self'; script-src 'self';") || strings.Contains(prodCSP, "localhost:5173") {
		t.Fatalf("production CSP = %q", prodCSP)
	}
}
