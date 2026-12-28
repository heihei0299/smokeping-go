// Package assets serves the embedded static files and Vite build output and
// implements the HTTP response compression used by the web layer.
//
// The //go:embed directive lives in package web (it also embeds the page
// templates, and Vite writes its build under internal/web/static/dist);
// package web subtracts static/ and hands the filesystem to New.
package assets

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
)

type viteManifestEntry struct {
	File    string   `json:"file"`
	Src     string   `json:"src"`
	IsEntry bool     `json:"isEntry"`
	Imports []string `json:"imports"`
	Css     []string `json:"css"`
}

type viteManifest map[string]viteManifestEntry

// Assets holds the immutable embedded static resources, their content hashes,
// precompressed variants and the parsed Vite manifest.
type Assets struct {
	assetHash  map[string]string
	staticData map[string][]byte
	staticGzip map[string][]byte
	distData   map[string][]byte
	distGzip   map[string][]byte
	distBrotli map[string][]byte
	// etags holds the strong ETag per served representation. Encodings
	// produce different bytes, so each variant needs its own validator for
	// conditional requests.
	etags     map[string]assetETags
	staticFS  fs.FS
	vite      viteManifest
	devOrigin string
}

// assetETags is the set of ETag validators of one asset name: one per content
// coding the asset is served with. Empty strings mean the variant is absent.
type assetETags struct {
	identity string
	gzip     string
	brotli   string
}

func contentETag(data []byte) string {
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:8]) + `"`
}

func loadViteManifest(staticFS fs.FS) (viteManifest, error) {
	data, err := fs.ReadFile(staticFS, "dist/.vite/manifest.json")
	if err != nil {
		return nil, fmt.Errorf("read dist/.vite/manifest.json: %w", err)
	}
	var manifest viteManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("parse dist/.vite/manifest.json: %w", err)
	}
	for _, page := range []string{"overview", "target", "compare"} {
		key := "src/entries/" + page + ".tsx"
		entry, ok := manifest[key]
		if !ok || !entry.IsEntry || entry.File == "" {
			return nil, fmt.Errorf("manifest is missing the %s entry", key)
		}
	}
	if err := validateViteManifest(staticFS, manifest); err != nil {
		return nil, err
	}
	return manifest, nil
}

func validateViteManifest(staticFS fs.FS, manifest viteManifest) error {
	for key, chunk := range manifest {
		if chunk.File == "" || !fs.ValidPath(chunk.File) || !strings.HasPrefix(chunk.File, "assets/") {
			return fmt.Errorf("manifest %q has invalid or unserved file %q", key, chunk.File)
		}
		files := append([]string{chunk.File}, chunk.Css...)
		for _, file := range files {
			if !fs.ValidPath(file) || !strings.HasPrefix(file, "assets/") {
				return fmt.Errorf("manifest %q references invalid or unserved asset %q", key, file)
			}
			if _, err := fs.Stat(staticFS, path.Join("dist", file)); err != nil {
				return fmt.Errorf("manifest %q references missing dist/%s: %w", key, file, err)
			}
		}
		for _, imp := range chunk.Imports {
			if _, ok := manifest[imp]; !ok {
				return fmt.Errorf("manifest %q imports missing chunk %q", key, imp)
			}
		}
	}
	return nil
}

func webDevOrigin() string {
	raw := strings.TrimSpace(os.Getenv("SMOKEPING_WEB_DEV_SERVER"))
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		panic("web: SMOKEPING_WEB_DEV_SERVER must be a loopback origin like http://127.0.0.1:5173")
	}
	switch strings.ToLower(u.Hostname()) {
	case "localhost", "127.0.0.1", "::1":
	default:
		panic("web: SMOKEPING_WEB_DEV_SERVER must use a loopback host (localhost, 127.0.0.1 or ::1)")
	}
	return u.Scheme + "://" + u.Host
}

// New builds the asset index from the embedded static filesystem: the Vite
// manifest, static content hashes and the gzip/brotli variants of the static
// and dist assets.
func New(staticFS fs.FS) (*Assets, error) {
	manifest, err := loadViteManifest(staticFS)
	if err != nil {
		return nil, fmt.Errorf("embedded Vite manifest: %w", err)
	}
	hashes := make(map[string]string)
	staticData := make(map[string][]byte)
	staticGzip := make(map[string][]byte)
	distData := make(map[string][]byte)
	distGzip := make(map[string][]byte)
	distBrotli := make(map[string][]byte)
	etags := make(map[string]assetETags)
	entries, err := fs.ReadDir(staticFS, ".")
	if err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			b, err := fs.ReadFile(staticFS, e.Name())
			if err != nil {
				continue
			}
			staticData[e.Name()] = b
			sum := sha256.Sum256(b)
			hashes[e.Name()] = hex.EncodeToString(sum[:4])
			tags := assetETags{identity: contentETag(b)}
			if compressibleContentType(mime.TypeByExtension(path.Ext(e.Name()))) {
				if gz, gerr := gzipBytes(b); gerr == nil {
					staticGzip[e.Name()] = gz
					tags.gzip = contentETag(gz)
				}
			}
			etags[e.Name()] = tags
		}
	}
	distAssets, err := fs.ReadDir(staticFS, "dist/assets")
	if err != nil {
		return nil, fmt.Errorf("embedded Vite assets: %w", err)
	}
	for _, e := range distAssets {
		if e.IsDir() {
			return nil, fmt.Errorf("unexpected directory in dist/assets: %s", e.Name())
		}
		if strings.HasSuffix(e.Name(), ".gz") || strings.HasSuffix(e.Name(), ".br") {
			continue
		}
		name := "dist/assets/" + e.Name()
		b, err := fs.ReadFile(staticFS, name)
		if err != nil {
			return nil, fmt.Errorf("read embedded Vite asset %s: %w", name, err)
		}
		distData[name] = b
		tags := assetETags{identity: contentETag(b)}
		if compressibleContentType(mime.TypeByExtension(path.Ext(name))) && len(b) >= gzipMinSize {
			gz, gerr := fs.ReadFile(staticFS, name+".gz")
			if gerr != nil {
				gz, gerr = gzipBytes(b)
				if gerr != nil {
					return nil, fmt.Errorf("gzip embedded Vite asset %s: %w", name, gerr)
				}
			}
			distGzip[name] = gz
			tags.gzip = contentETag(gz)
			if br, berr := fs.ReadFile(staticFS, name+".br"); berr == nil {
				distBrotli[name] = br
				tags.brotli = contentETag(br)
			}
		}
		etags[name] = tags
	}
	return &Assets{
		assetHash: hashes, staticData: staticData, staticGzip: staticGzip,
		distData: distData, distGzip: distGzip, distBrotli: distBrotli,
		etags: etags, staticFS: staticFS,
		vite: manifest, devOrigin: webDevOrigin(),
	}, nil
}

// DevOrigin is the loopback Vite dev server origin, or "" in production.
func (a *Assets) DevOrigin() string {
	return a.devOrigin
}

// AssetURL renders the content-hashed URL of a static file.
func (a *Assets) AssetURL(name string) string {
	if h, ok := a.assetHash[name]; ok {
		return "/static/" + name + "?v=" + h
	}
	return "/static/" + name
}

func distAssetURL(file string) string {
	return "/static/dist/" + strings.TrimPrefix(file, "/")
}

// ViteEntry renders the hashed entry script, its stylesheets and module
// preloads from the embedded Vite manifest. In development mode it points at
// the Vite dev server instead, which supplies HMR and on-demand transforms.
func (a *Assets) ViteEntry(page string) template.HTML {
	if a.devOrigin != "" {
		client := template.HTMLEscapeString(a.devOrigin + "/static/dist/@vite/client")
		entry := template.HTMLEscapeString(
			a.devOrigin + "/static/dist/src/entries/" + page + ".tsx")
		return template.HTML(`<script type="module" src="` + client + `"></script>` + "\n" +
			`<script type="module" src="` + entry + `"></script>`)
	}
	entryKey := "src/entries/" + page + ".tsx"
	entry, ok := a.vite[entryKey]
	if !ok {
		panic(fmt.Sprintf("web: Vite manifest has no entry %q", entryKey))
	}
	seen := make(map[string]bool)
	cssSeen := make(map[string]bool)
	cssFiles := make([]string, 0, 2)
	preloadFiles := make([]string, 0, 4)
	var collect func(key string)
	collect = func(key string) {
		if seen[key] {
			return
		}
		chunk, ok := a.vite[key]
		if !ok {
			panic(fmt.Sprintf("web: Vite manifest has no chunk %q", key))
		}
		seen[key] = true
		for _, imp := range chunk.Imports {
			collect(imp)
		}
		for _, css := range chunk.Css {
			if !cssSeen[css] {
				cssSeen[css] = true
				cssFiles = append(cssFiles, css)
			}
		}
		if key != entryKey && chunk.File != "" {
			preloadFiles = append(preloadFiles, chunk.File)
		}
	}
	collect(entryKey)
	var b strings.Builder
	for _, css := range cssFiles {
		fmt.Fprintf(&b, `<link rel="stylesheet" href="%s">`+"\n",
			template.HTMLEscapeString(distAssetURL(css)))
	}
	for _, file := range preloadFiles {
		fmt.Fprintf(&b, `<link rel="modulepreload" href="%s">`+"\n",
			template.HTMLEscapeString(distAssetURL(file)))
	}
	fmt.Fprintf(&b, `<script type="module" src="%s"></script>`+"\n",
		template.HTMLEscapeString(distAssetURL(entry.File)))
	return template.HTML(b.String())
}

// ServeStatic serves whitelisted top-level static files and the Vite dist
// assets. It is mounted at GET /static/{path...}.
func (a *Assets) ServeStatic(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("path")
	if name == "" || strings.Contains(name, "..") || strings.HasPrefix(name, "/") {
		http.NotFound(w, r)
		return
	}
	if strings.HasPrefix(name, "dist/") {
		if strings.HasPrefix(name, "dist/assets/") {
			a.serveDistAsset(w, r, name)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	if strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	if _, ok := a.assetHash[name]; !ok {
		http.NotFound(w, r)
		return
	}
	data, ok := a.staticData[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("v") != "" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	if ct := mime.TypeByExtension(path.Ext(name)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	tag := a.etags[name].identity
	if gz, ok := a.staticGzip[name]; ok && ParseEncodings(r).AcceptsGzip() {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		data = gz
		tag = a.etags[name].gzip
	}
	if tag != "" {
		w.Header().Set("ETag", tag)
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
}

func (a *Assets) serveDistAsset(w http.ResponseWriter, r *http.Request, name string) {
	if !strings.HasPrefix(name, "dist/assets/") {
		http.NotFound(w, r)
		return
	}
	clean := path.Clean(name)
	if clean != name {
		http.NotFound(w, r)
		return
	}
	if strings.HasSuffix(name, ".gz") || strings.HasSuffix(name, ".br") {
		http.NotFound(w, r)
		return
	}
	data, ok := a.distData[name]
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	ct := mime.TypeByExtension(path.Ext(name))
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	enc := ParseEncodings(r)
	qbr, qgz := enc.Brotli, enc.Gzip
	br, hasBr := a.distBrotli[name]
	gz, hasGz := a.distGzip[name]
	tag := a.etags[name].identity
	if hasBr && qbr > 0 && (!hasGz || qgz <= 0 || qbr >= qgz) {
		w.Header().Set("Content-Encoding", "br")
		w.Header().Add("Vary", "Accept-Encoding")
		data = br
		tag = a.etags[name].brotli
	} else if hasGz && qgz > 0 {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		data = gz
		tag = a.etags[name].gzip
	}
	if tag != "" {
		w.Header().Set("ETag", tag)
	}
	http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(data))
}
