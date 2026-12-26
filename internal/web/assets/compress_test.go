package assets

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAcceptsGzip(t *testing.T) {
	cases := []struct {
		header string
		want   bool
	}{
		{"", false},
		{"gzip", true},
		{"gzip;q=0", false},
		{"br, gzip;q=0.5", true},
		{"*", true},
		{"br", false},
		{"gzip;q=0, *", false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		if tc.header != "" {
			req.Header.Set("Accept-Encoding", tc.header)
		}
		if got := AcceptsGzip(req); got != tc.want {
			t.Fatalf("AcceptsGzip(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestCompressWriterCompressesLargeResponses(t *testing.T) {
	body := strings.Repeat("latency-data-", 300)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(body))
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/graph", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	cw := NewCompressWriter(rec, req)
	handler.ServeHTTP(cw, req)
	cw.Finish()
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q", got)
	}
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Fatalf("decompressed body mismatch (%d/%d bytes)", len(got), len(body))
	}
}

func TestCompressWriterLeavesSmallResponsesPlain(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"error":"bad request"}`))
	})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/graph", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	cw := NewCompressWriter(rec, req)
	handler.ServeHTTP(cw, req)
	cw.Finish()
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("small response Content-Encoding = %q", got)
	}
	if rec.Body.String() != `{"error":"bad request"}` {
		t.Fatalf("small response body = %q", rec.Body.String())
	}
}
