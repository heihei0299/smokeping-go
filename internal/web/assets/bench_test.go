package assets

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func benchmarkAssets(b *testing.B) *Assets {
	b.Helper()
	a, err := New(os.DirFS("../static"))
	if err != nil {
		b.Fatalf("New: %v", err)
	}
	return a
}

// BenchmarkServeStatic measures one static response through ServeStatic for
// the representations the web server actually serves.
func BenchmarkServeStatic(b *testing.B) {
	a := benchmarkAssets(b)
	entry, ok := a.vite["src/entries/overview.tsx"]
	if !ok || entry.File == "" {
		b.Fatal("embedded manifest has no overview entry")
	}
	distName := "dist/" + entry.File
	cases := []struct {
		name, path, encoding string
	}{
		{"static_plain", "app.css", ""},
		{"static_gzip", "app.css", "gzip"},
		{"dist_plain", distName, ""},
		{"dist_gzip", distName, "gzip"},
		{"dist_brotli", distName, "br, gzip"},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, "/static/"+tc.path, nil)
			req.SetPathValue("path", tc.path)
			if tc.encoding != "" {
				req.Header.Set("Accept-Encoding", tc.encoding)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				a.ServeStatic(rec, req)
				if rec.Code != http.StatusOK {
					b.Fatalf("status = %d", rec.Code)
				}
			}
		})
	}
}

// BenchmarkCompressWriter measures a graph-sized JSON response through the
// response wrapper for gzip and identity clients.
func BenchmarkCompressWriter(b *testing.B) {
	body := []byte(strings.Repeat(`{"t":1700000000,"v":12.5},`, 2000))
	for _, tc := range []struct {
		name, encoding string
		gzip           bool
	}{
		{"gzip", "gzip", true},
		{"identity", "", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				_, _ = w.Write(body)
			})
			req := httptest.NewRequest(http.MethodGet, "/api/v1/graph", nil)
			if tc.encoding != "" {
				req.Header.Set("Accept-Encoding", tc.encoding)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				rec := httptest.NewRecorder()
				cw := NewCompressWriter(rec, req)
				handler.ServeHTTP(cw, req)
				cw.Finish()
				if tc.gzip && rec.Header().Get("Content-Encoding") != "gzip" {
					b.Fatal("response was not compressed")
				}
			}
		})
	}
}
