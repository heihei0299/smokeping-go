package assets

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

const gzipMinSize = 1024

// Encodings is the parsed Accept-Encoding quality for the content codings
// served by this package. Both qualities come from one header walk so the
// response wrapper and the static handler do not parse the header separately.
type Encodings struct {
	Gzip   float64
	Brotli float64
}

// AcceptsGzip reports whether these encodings explicitly allow gzip.
func (e Encodings) AcceptsGzip() bool { return e.Gzip > 0 }

func resolveQuality(explicit, wildcard float64) float64 {
	if explicit >= 0 {
		return explicit
	}
	if wildcard >= 0 {
		return wildcard
	}
	return 0
}

// ParseEncodings parses the request's Accept-Encoding headers in one pass. An
// explicit token quality wins over a wildcard, the last explicit entry wins,
// and a token with q=0 stays rejected even when a wildcard is present.
func ParseEncodings(r *http.Request) Encodings {
	if r == nil {
		return Encodings{}
	}
	values := r.Header.Values("Accept-Encoding")
	if len(values) == 1 {
		if e, ok := commonEncodings(strings.TrimSpace(values[0])); ok {
			return e
		}
	}
	gzipQ, brotliQ, wildcardQ := -1.0, -1.0, -1.0
	for _, header := range values {
		for _, part := range strings.Split(header, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			rawToken, params, _ := strings.Cut(part, ";")
			name := strings.ToLower(strings.TrimSpace(rawToken))
			if name != "gzip" && name != "br" && name != "*" {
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
			switch name {
			case "gzip":
				gzipQ = q
			case "br":
				brotliQ = q
			case "*":
				if wildcardQ < 0 {
					wildcardQ = q
				}
			}
		}
	}
	return Encodings{
		Gzip:   resolveQuality(gzipQ, wildcardQ),
		Brotli: resolveQuality(brotliQ, wildcardQ),
	}
}

// commonEncodings is a fast path for the Accept-Encoding values popular
// clients send. Every case must agree with the general parser.
func commonEncodings(value string) (Encodings, bool) {
	switch value {
	case "gzip":
		return Encodings{Gzip: 1}, true
	case "gzip, deflate":
		return Encodings{Gzip: 1}, true
	case "gzip, deflate, br", "br, gzip", "gzip, deflate, br, zstd":
		return Encodings{Gzip: 1, Brotli: 1}, true
	case "br":
		return Encodings{Brotli: 1}, true
	}
	return Encodings{}, false
}

// AcceptsGzip reports whether the request explicitly allows gzip content
// coding. A gzip entry with q=0 is honored even if a wildcard is present.
func AcceptsGzip(r *http.Request) bool {
	return ParseEncodings(r).AcceptsGzip()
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

const (
	// pooledBufferBytes is the largest response prefix buffer returned to the
	// pool. The buffer only holds bytes until the compression decision at
	// gzipMinSize; an unusually large single Write is not retained.
	pooledBufferBytes = 64 << 10
)

var (
	bufferPool = sync.Pool{
		New: func() any { return bytes.NewBuffer(make([]byte, 0, gzipMinSize*2)) },
	}
	gzipWriterPool = sync.Pool{
		New: func() any {
			zw, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			if err != nil {
				panic(err)
			}
			return zw
		},
	}
)

func acquireGzipWriter(dst io.Writer) *gzip.Writer {
	zw := gzipWriterPool.Get().(*gzip.Writer)
	zw.Reset(dst)
	return zw
}

// releaseGzipWriter detaches the writer from the response before pooling it so
// the pool never retains a ResponseWriter.
func releaseGzipWriter(zw *gzip.Writer) {
	zw.Reset(io.Discard)
	gzipWriterPool.Put(zw)
}

// CompressWriter buffers a response until it is large enough to benefit from
// gzip or the handler finishes. Small API errors and health responses are
// therefore emitted unchanged.
type CompressWriter struct {
	http.ResponseWriter
	enc         Encodings
	status      int
	wroteHeader bool
	decided     bool
	buf         *bytes.Buffer
	zw          *gzip.Writer
}

// NewCompressWriter wraps w so large compressible responses are gzipped.
func NewCompressWriter(w http.ResponseWriter, r *http.Request) *CompressWriter {
	return NewCompressWriterWithEncodings(w, ParseEncodings(r))
}

// NewCompressWriterWithEncodings is NewCompressWriter for callers that already
// parsed the request's Accept-Encoding header.
func NewCompressWriterWithEncodings(w http.ResponseWriter, enc Encodings) *CompressWriter {
	return &CompressWriter{ResponseWriter: w, enc: enc}
}

func (w *CompressWriter) buffer() *bytes.Buffer {
	if w.buf == nil {
		w.buf = bufferPool.Get().(*bytes.Buffer)
		w.buf.Reset()
	}
	return w.buf
}

func (w *CompressWriter) releaseBuffer() {
	if w.buf == nil {
		return
	}
	if w.buf.Cap() <= pooledBufferBytes {
		w.buf.Reset()
		bufferPool.Put(w.buf)
	}
	w.buf = nil
}

func (w *CompressWriter) WriteHeader(code int) {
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

func (w *CompressWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.decided {
		if w.zw != nil {
			return w.zw.Write(p)
		}
		return w.ResponseWriter.Write(p)
	}
	n, err := w.buffer().Write(p)
	if w.buf.Len() >= gzipMinSize {
		w.decide()
	}
	return n, err
}

func (w *CompressWriter) Flush() {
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

func (w *CompressWriter) decide() {
	if w.decided {
		return
	}
	w.decided = true
	status := w.status
	if status == 0 {
		status = http.StatusOK
	}
	h := w.Header()
	buffered := 0
	if w.buf != nil {
		buffered = w.buf.Len()
	}
	if buffered < gzipMinSize || h.Get("Content-Encoding") != "" || !w.enc.AcceptsGzip() {
		w.ResponseWriter.WriteHeader(status)
		if buffered > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		}
		w.releaseBuffer()
		return
	}
	ct := h.Get("Content-Type")
	if ct == "" && buffered > 0 {
		ct = http.DetectContentType(w.buf.Bytes())
		h.Set("Content-Type", ct)
	}
	if !compressibleContentType(ct) {
		w.ResponseWriter.WriteHeader(status)
		if buffered > 0 {
			_, _ = w.ResponseWriter.Write(w.buf.Bytes())
		}
		w.releaseBuffer()
		return
	}
	zw := acquireGzipWriter(w.ResponseWriter)
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	h.Del("Content-Length")
	w.ResponseWriter.WriteHeader(status)
	w.zw = zw
	if buffered > 0 {
		_, _ = w.zw.Write(w.buf.Bytes())
	}
	w.releaseBuffer()
}

// Finish flushes and closes the response, deciding on compression if the
// handler did not write enough data to trigger it earlier.
func (w *CompressWriter) Finish() {
	if !w.wroteHeader {
		if w.buf == nil || w.buf.Len() == 0 {
			w.releaseBuffer()
			return
		}
		w.WriteHeader(http.StatusOK)
	}
	if !w.decided {
		w.decide()
	}
	if w.zw != nil {
		_ = w.zw.Close()
		releaseGzipWriter(w.zw)
		w.zw = nil
	}
	w.releaseBuffer()
}
