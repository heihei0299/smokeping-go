package assets

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func testAssets(t *testing.T) *Assets {
	t.Helper()
	a, err := New(os.DirFS("../static"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return a
}

func serve(t *testing.T, a *Assets, name, encoding string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/static/"+name, nil)
	req.SetPathValue("path", name)
	if encoding != "" {
		req.Header.Set("Accept-Encoding", encoding)
	}
	rec := httptest.NewRecorder()
	a.ServeStatic(rec, req)
	return rec
}

func TestStaticAssetsArePrecompressed(t *testing.T) {
	a := testAssets(t)
	if got := a.AssetURL("app.css"); !strings.HasPrefix(got, "/static/app.css?v=") {
		t.Fatalf("AssetURL = %q", got)
	}
	plain := serve(t, a, "app.css", "")
	if plain.Code != http.StatusOK {
		t.Fatalf("plain status = %d", plain.Code)
	}
	if got := plain.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("plain Content-Encoding = %q", got)
	}
	if cc := plain.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("unversioned Cache-Control = %q", cc)
	}
	if !strings.Contains(plain.Body.String(), "--bg:") {
		t.Fatal("app.css does not look like the stylesheet")
	}

	gz := serve(t, a, "app.css", "gzip")
	if gz.Code != http.StatusOK {
		t.Fatalf("gzip status = %d", gz.Code)
	}
	if got := gz.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("static Content-Encoding = %q", got)
	}
	zr, err := gzip.NewReader(gz.Body)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != plain.Body.String() {
		t.Fatal("gzip app.css does not decode to the plain asset")
	}
}

func TestStaticDistServesOnlyPrecompressedAssets(t *testing.T) {
	a := testAssets(t)
	for _, name := range []string{
		"dist/.vite/manifest.json",
		"dist/other.txt",
		"dist/assets/../../.vite/manifest.json",
		"dist/assets/..%2f..%2f.vite/manifest.json",
		"/app.css",
		"",
		"missing.js",
	} {
		if rec := serve(t, a, name, ""); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %q status = %d, want 404", name, rec.Code)
		}
	}

	entryFile, ok := a.vite["src/entries/overview.tsx"]
	if !ok || entryFile.File == "" {
		t.Fatal("embedded manifest has no overview entry")
	}
	name := "dist/" + entryFile.File
	if _, ok := a.distGzip[name]; !ok {
		t.Fatalf("embedded asset %s has no precompressed gzip body", name)
	}
	if _, ok := a.distBrotli[name]; !ok {
		t.Fatalf("embedded asset %s has no precompressed brotli body", name)
	}

	plain := serve(t, a, name, "")
	if plain.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d", name, plain.Code)
	}
	if cc := plain.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Fatalf("%s Cache-Control = %q", name, cc)
	}
	gz := serve(t, a, name, "gzip")
	if gz.Code != http.StatusOK || gz.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("gzip %s status=%d encoding=%q", name, gz.Code, gz.Header().Get("Content-Encoding"))
	}
	zr, err := gzip.NewReader(gz.Body)
	if err != nil {
		t.Fatalf("gzip response %s: %v", name, err)
	}
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("read gzip response %s: %v", name, err)
	}
	if string(decoded) != plain.Body.String() {
		t.Fatalf("gzip response %s does not decode to the embedded asset", name)
	}
	br := serve(t, a, name, "br, gzip")
	if br.Code != http.StatusOK || br.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("brotli %s status=%d encoding=%q", name, br.Code, br.Header().Get("Content-Encoding"))
	}
	if br.Body.Len() > plain.Body.Len() {
		t.Fatalf("brotli %s body=%d larger than plain=%d", name, br.Body.Len(), plain.Body.Len())
	}
	if rec := serve(t, a, name+".br", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("sidecar %s.br status = %d, want 404", name, rec.Code)
	}
}

func TestViteEntryProductionAndDev(t *testing.T) {
	a := testAssets(t)
	entry := string(a.ViteEntry("overview"))
	if !strings.Contains(entry, `<script type="module" src="/static/dist/assets/`) {
		t.Fatalf("overview entry = %q", entry)
	}
	if a.DevOrigin() != "" {
		t.Fatalf("production DevOrigin = %q", a.DevOrigin())
	}

	t.Setenv("SMOKEPING_WEB_DEV_SERVER", "http://localhost:5173")
	dev := testAssets(t)
	devEntry := string(dev.ViteEntry("overview"))
	for _, want := range []string{
		`src="http://localhost:5173/static/dist/@vite/client"`,
		`src="http://localhost:5173/static/dist/src/entries/overview.tsx"`,
	} {
		if !strings.Contains(devEntry, want) {
			t.Fatalf("dev entry missing %q: %s", want, devEntry)
		}
	}
}

func TestWebDevOriginIsLoopbackOnly(t *testing.T) {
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
}

func TestNewRejectsBrokenEmbeddedManifest(t *testing.T) {
	if _, err := New(os.DirFS(t.TempDir())); err == nil || !strings.Contains(err.Error(), "embedded Vite manifest") {
		t.Fatalf("New error = %v, want embedded Vite manifest failure", err)
	}
}
