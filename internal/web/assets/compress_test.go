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

func TestParseEncodings(t *testing.T) {
	cases := []struct {
		headers []string
		gzip    float64
		brotli  float64
	}{
		{nil, 0, 0},
		{[]string{""}, 0, 0},
		{[]string{"gzip"}, 1, 0},
		{[]string{"gzip;q=0"}, 0, 0},
		{[]string{"br, gzip;q=0.5"}, 0.5, 1},
		{[]string{"*"}, 1, 1},
		{[]string{"*;q=0.5"}, 0.5, 0.5},
		{[]string{"gzip;q=0, *"}, 0, 1},
		{[]string{"br;q=0"}, 0, 0},
		{[]string{"gzip;q=0.5, gzip;q=1"}, 1, 0},
		{[]string{"br;q=0.5, *;q=0.8"}, 0.8, 0.5},
		{[]string{"GZIP"}, 1, 0},
		{[]string{"gzip, deflate, br, zstd"}, 1, 1},
		{[]string{"gzip, deflate, br"}, 1, 1},
		{[]string{"br, gzip"}, 1, 1},
		{[]string{"identity"}, 0, 0},
		{[]string{"gzip", "br;q=0.2"}, 1, 0.2},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		for _, h := range tc.headers {
			req.Header.Add("Accept-Encoding", h)
		}
		got := ParseEncodings(req)
		if got.Gzip != tc.gzip || got.Brotli != tc.brotli {
			t.Fatalf("ParseEncodings(%q) = {%v, %v}, want {%v, %v}",
				tc.headers, got.Gzip, got.Brotli, tc.gzip, tc.brotli)
		}
	}
	if got := ParseEncodings(nil); got.Gzip != 0 || got.Brotli != 0 {
		t.Fatalf("ParseEncodings(nil) = %+v", got)
	}
}

// Responses flow through pooled prefix buffers and gzip writers. Finishing
// twice must be harmless, pooled state must not leak between responses, and a
// later small response must still be emitted unchanged.
func TestCompressWriterPooledStateIsReusedCleanly(t *testing.T) {
	large := strings.Repeat("latency-data-", 400)
	second := strings.Repeat("other-body-", 400)
	small := `{"error":"bad request"}`
	responses := []struct {
		body string
		gzip bool
	}{
		{large, true},
		{second, true},
		{small, false},
		{large, true},
	}
	for i, tc := range responses {
		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			for _, chunk := range []string{tc.body[:min(len(tc.body), 700)], tc.body[min(len(tc.body), 700):]} {
				if chunk != "" {
					_, _ = w.Write([]byte(chunk))
				}
			}
		})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/graph", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		cw := NewCompressWriter(rec, req)
		handler.ServeHTTP(cw, req)
		cw.Finish()
		cw.Finish()
		if tc.gzip {
			if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("response %d Content-Encoding = %q", i, got)
			}
			zr, err := gzip.NewReader(rec.Body)
			if err != nil {
				t.Fatalf("response %d: %v", i, err)
			}
			got, err := io.ReadAll(zr)
			if err != nil {
				t.Fatalf("response %d read: %v", i, err)
			}
			if string(got) != tc.body {
				t.Fatalf("response %d body mismatch (%d/%d bytes)", i, len(got), len(tc.body))
			}
		} else {
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("response %d small Content-Encoding = %q", i, got)
			}
			if rec.Body.String() != tc.body {
				t.Fatalf("response %d small body = %q", i, rec.Body.String())
			}
		}
	}
}
