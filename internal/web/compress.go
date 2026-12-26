package web

import (
	"bytes"
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
)

const gzipMinSize = 1024

// encodingQuality returns the accepted q value for token, honoring an
// explicit q=0 and falling back to a wildcard entry.
func encodingQuality(r *http.Request, token string) float64 {
	if r == nil {
		return 0
	}
	token = strings.ToLower(token)
	explicitQ := -1.0
	starQ := -1.0
	for _, header := range r.Header.Values("Accept-Encoding") {
		for _, part := range strings.Split(header, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			rawToken, params, _ := strings.Cut(part, ";")
			name := strings.ToLower(strings.TrimSpace(rawToken))
			if name != token && name != "*" {
				continue
			}
			q := 1.0
			for _, param := range strings.Split(params, ";") {
				k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
				if !ok || !strings.EqualFold(strings.TrimSpace(k), "q") {
					continue
				}
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					q = parsed
				}
			}
			if name == token {
				explicitQ = q
			} else if starQ < 0 {
				starQ = q
			}
		}
	}
	if explicitQ >= 0 {
		return explicitQ
	}
	if starQ >= 0 {
		return starQ
	}
	return 0
}

// acceptsGzip reports whether the request explicitly allows gzip content
// coding. A gzip entry with q=0 is honored even if a wildcard is present.
func acceptsGzip(r *http.Request) bool {
	return encodingQuality(r, "gzip") > 0
}

func acceptsBrotli(r *http.Request) bool {
	return encodingQuality(r, "br") > 0
}

func compressibleContentType(ct string) bool {
	ct, _, _ = strings.Cut(ct, ";")
	ct = strings.ToLower(strings.TrimSpace(ct))
	switch ct {
	case "application/json", "text/html", "text/css", "text/plain",
		"text/javascript", "application/javascript", "image/svg+xml":
		return true
	default:
		return false
	}
}

func gzipBytes(data []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// compressWriter buffers a response until it is large enough to benefit from
// gzip or the handler finishes. Small API errors and health responses are
// therefore emitted unchanged.
type compressWriter struct {
	http.ResponseWriter
	req         *http.Request
	status      int
	wroteHeader bool
	decided     bool
	buf         bytes.Buffer
	zw          *gzip.Writer
}

func newCompressWriter(w http.ResponseWriter, r *http.Request) *compressWriter {
	return &compressWriter{ResponseWriter: w, req: r}
}

func (w *compressWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.status = code
	w.wroteHeader = true
	if code < 200 || code == http.StatusNoContent || code == http.StatusNotModified ||
		code == http.StatusPartialContent {
		w.decided = true
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *compressWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.decided {
		if w.zw != nil {
			return w.zw.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	n, err := w.buf.Write(p)
	if w.buf.Len() >= gzipMinSize {
		w.decide()
	}
	return n, err
}

func (w *compressWriter) Flush() {
	if !w.decided {
		w.decide()
	}
	if w.zw != nil {
		_ = w.zw.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *compressWriter) decide() {
	if w.decided {
		return
	}
	w.decided = true
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	h := w.Header()
	if w.buf.Len() < gzipMinSize || h.Get("Content-Encoding") != "" || !acceptsGzip(w.req) {
		w.ResponseWriter.WriteHeader(status)
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		}
		w.buf.Reset()
		return
	}
	ct := h.Get("Content-Type")
	if ct == "" && w.buf.Len() > 0 {
		ct = http.DetectContentType(w.buf.Bytes())
		h.Set("Content-Type", ct)
	}
	if !compressibleContentType(ct) {
		w.ResponseWriter.WriteHeader(status)
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		}
		w.buf.Reset()
		return
	}
	zw, err := gzip.NewWriterLevel(w.ResponseWriter, gzip.BestSpeed)
	if err != nil {
		w.ResponseWriter.WriteHeader(status)
		if w.buf.Len() > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		}
		w.buf.Reset()
		return
	}
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	h.Del("Content-Length")
	w.ResponseWriter.WriteHeader(status)
	w.zw = zw
	if w.buf.Len() > 0 {
		_, _ = w.zw.Write(w.buf.Bytes())
	}
	w.buf.Reset()
}

func (w *compressWriter) finish() {
	if !w.wroteHeader {
		if w.buf.Len() == 0 {
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	if !w.decided {
		w.decide()
	}
	if w.zw != nil {
		_ = w.zw.Close()
		w.zw = nil
	}
}
