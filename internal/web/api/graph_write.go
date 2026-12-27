package api

import (
	"bufio"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

const (
	graphJSONWriteBuffer = 32 * 1024
	graphJSONScratchKeep = 512 << 10
	graphJSONBufferCount = 8
)

type graphJSONBuffer struct {
	out     *bufio.Writer
	scratch []byte
}

// The channel keeps a small bounded set of write buffers alive across GCs;
// sync.Pool drops large buffers at every collection, which made repeated
// graph responses reallocate their per-series scratch and 32 KiB writer.
var graphJSONBuffers = make(chan *graphJSONBuffer, graphJSONBufferCount)

func acquireGraphJSONBuffer() *graphJSONBuffer {
	select {
	case b := <-graphJSONBuffers:
		return b
	default:
		return &graphJSONBuffer{out: bufio.NewWriterSize(io.Discard, graphJSONWriteBuffer)}
	}
}

func releaseGraphJSONBuffer(b *graphJSONBuffer) {
	b.out.Reset(io.Discard)
	if cap(b.scratch) > graphJSONScratchKeep {
		b.scratch = nil
	} else {
		b.scratch = b.scratch[:0]
	}
	select {
	case graphJSONBuffers <- b:
	default:
	}
}

// writeGraphJSON streams the multi-series graph response. Graph point arrays
// dominate the body, so they are encoded with a small append writer instead
// of reflection for every one of the roughly fifty thousand
// scalar fields in a 48-series response. Metadata and stats keep the standard
// v1-compatible JSON encoding so string escaping and time formatting stay
// identical to the rest of the API.
func writeGraphJSON(w http.ResponseWriter, from, to time.Time, step time.Duration, series []graphSeries) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	buf := acquireGraphJSONBuffer()
	out := buf.out
	out.Reset(w)
	scratch := buf.scratch
	defer func() {
		_ = out.Flush()
		buf.scratch = scratch
		releaseGraphJSONBuffer(buf)
	}()
	scratchCap := 1024
	for i := range series {
		if est := len(series[i].Points)*pointJSONSizeHint(series[i].compact, series[i].overlay) + 512; est > scratchCap {
			scratchCap = est
		}
	}
	if cap(scratch) < scratchCap {
		scratch = make([]byte, 0, scratchCap)
	} else {
		scratch = scratch[:0]
	}

	_, _ = out.WriteString(`{"from":`)
	var err error
	if scratch, err = appendJSONTime(scratch[:0], from); err != nil {
		return
	}
	_, _ = out.Write(scratch)
	_, _ = out.WriteString(`,"series":[`)
	for i := range series {
		if i > 0 {
			_ = out.WriteByte(',')
		}
		if scratch, err = appendGraphSeriesJSON(scratch[:0], series[i]); err != nil {
			return
		}
		if _, err = out.Write(scratch); err != nil {
			return
		}
	}
	_, _ = out.WriteString(`],"step_seconds":`)
	scratch = strconv.AppendInt(scratch[:0], int64(step/time.Second), 10)
	_, _ = out.Write(scratch)
	_, _ = out.WriteString(`,"to":`)
	if scratch, err = appendJSONTime(scratch[:0], to); err != nil {
		return
	}
	_, _ = out.Write(scratch)
	_, _ = out.WriteString(",\"unit\":\"ms\"}\n")
}

// pointJSONSizeHint is the typical encoded byte count of one point. It sizes
// the reusable per-series scratch buffer so the common 360-point series grows
// it at most once; unusual long numbers still grow it through append.
func pointJSONSizeHint(compact, overlay bool) int {
	switch {
	case overlay:
		return 80
	case compact:
		return 128
	default:
		return 192
	}
}

// appendGraphSeriesJSON appends one graphSeries object in its struct field
// order. probe_desc is omitted when empty, matching its omitempty tag.
func appendGraphSeriesJSON(dst []byte, s graphSeries) ([]byte, error) {
	dst = append(dst, `{"series_key":`...)
	var err error
	if dst, err = appendJSONValue(dst, s.SeriesKey); err != nil {
		return dst, err
	}
	dst = append(dst, `,"meta":`...)
	if dst, err = appendJSONValue(dst, s.Meta); err != nil {
		return dst, err
	}
	dst = append(dst, `,"points":`...)
	if s.Points == nil && (s.compact || s.overlay) {
		// The compact and overlay DTOs materialize a non-nil slice even when
		// the source point slice is nil, so they encode [] rather than null.
		dst = append(dst, '[', ']')
	} else if s.Points == nil {
		dst = append(dst, "null"...)
	} else {
		dst = append(dst, '[')
		for i := range s.Points {
			if i > 0 {
				dst = append(dst, ',')
			}
			if dst, err = appendPointJSON(dst, &s.Points[i], s.compact, s.overlay); err != nil {
				return dst, err
			}
		}
		dst = append(dst, ']')
	}
	if s.ProbeDesc != "" {
		dst = append(dst, `,"probe_desc":`...)
		if dst, err = appendJSONValue(dst, s.ProbeDesc); err != nil {
			return dst, err
		}
	}
	dst = append(dst, `,"samples":`...)
	dst = strconv.AppendInt(dst, int64(s.Samples), 10)
	dst = append(dst, `,"interval_seconds":`...)
	dst = strconv.AppendInt(dst, s.IntervalSeconds, 10)
	dst = append(dst, `,"stats":`...)
	if dst, err = appendJSONValue(dst, s.Stats); err != nil {
		return dst, err
	}
	return append(dst, '}'), nil
}

func appendJSONValue(dst []byte, v any) ([]byte, error) {
	b, err := jsonv2.Marshal(v, json.DefaultOptionsV1())
	if err != nil {
		return dst, err
	}
	return append(dst, b...), nil
}

func appendJSONTime(dst []byte, t time.Time) ([]byte, error) {
	b, err := t.MarshalJSON()
	if err != nil {
		return dst, err
	}
	return append(dst, b...), nil
}

// appendPointJSON mirrors the json tags of model.Point, compactPoint and
// overlayPoint. The field order and omitempty rules must stay in lockstep with
// those declarations; graph golden snapshots cover all three shapes.
func appendPointJSON(dst []byte, p *model.Point, compact, overlay bool) ([]byte, error) {
	dst = append(dst, `{"t":`...)
	dst = strconv.AppendInt(dst, p.Time, 10)
	dst = append(dst, `,"has_data":`...)
	if p.HasData {
		dst = append(dst, "true"...)
	} else {
		dst = append(dst, "false"...)
	}
	var err error
	if overlay {
		if p.RTTMedian != nil {
			dst = append(dst, `,"rtt_median_ms":`...)
			if dst, err = appendJSONFloat(dst, *p.RTTMedian); err != nil {
				return dst, err
			}
		}
		if p.RTTStddev != nil {
			dst = append(dst, `,"rtt_stddev_ms":`...)
			if dst, err = appendJSONFloat(dst, *p.RTTStddev); err != nil {
				return dst, err
			}
		}
		return append(dst, '}'), nil
	}
	if compact {
		if p.RTTMedian != nil {
			dst = append(dst, `,"rtt_median_ms":`...)
			if dst, err = appendJSONFloat(dst, *p.RTTMedian); err != nil {
				return dst, err
			}
		}
		if p.RTTAvg != nil {
			dst = append(dst, `,"rtt_avg_ms":`...)
			if dst, err = appendJSONFloat(dst, *p.RTTAvg); err != nil {
				return dst, err
			}
		}
		if p.RTTMin != nil {
			dst = append(dst, `,"rtt_min_ms":`...)
			if dst, err = appendJSONFloat(dst, *p.RTTMin); err != nil {
				return dst, err
			}
		}
		if p.RTTMax != nil {
			dst = append(dst, `,"rtt_max_ms":`...)
			if dst, err = appendJSONFloat(dst, *p.RTTMax); err != nil {
				return dst, err
			}
		}
		if p.RTTStddev != nil {
			dst = append(dst, `,"rtt_stddev_ms":`...)
			if dst, err = appendJSONFloat(dst, *p.RTTStddev); err != nil {
				return dst, err
			}
		}
		if p.LossPct != nil {
			dst = append(dst, `,"loss_pct":`...)
			if dst, err = appendJSONFloat(dst, *p.LossPct); err != nil {
				return dst, err
			}
		}
		if p.RoundCount != 0 {
			dst = append(dst, `,"round_count":`...)
			dst = strconv.AppendInt(dst, int64(p.RoundCount), 10)
		}
		if len(p.SmokeUS) > 0 {
			if dst, err = appendSmokeJSON(dst, p.SmokeUS); err != nil {
				return dst, err
			}
		}
		if p.UptimeS != nil {
			dst = append(dst, `,"uptime_s":`...)
			dst = strconv.AppendInt(dst, *p.UptimeS, 10)
		}
		return append(dst, '}'), nil
	}

	dst = append(dst, `,"rtt_median_ms":`...)
	if dst, err = appendNullableJSONFloat(dst, p.RTTMedian); err != nil {
		return dst, err
	}
	dst = append(dst, `,"rtt_avg_ms":`...)
	if dst, err = appendNullableJSONFloat(dst, p.RTTAvg); err != nil {
		return dst, err
	}
	dst = append(dst, `,"rtt_min_ms":`...)
	if dst, err = appendNullableJSONFloat(dst, p.RTTMin); err != nil {
		return dst, err
	}
	dst = append(dst, `,"rtt_max_ms":`...)
	if dst, err = appendNullableJSONFloat(dst, p.RTTMax); err != nil {
		return dst, err
	}
	if p.RTTStddev != nil {
		dst = append(dst, `,"rtt_stddev_ms":`...)
		if dst, err = appendJSONFloat(dst, *p.RTTStddev); err != nil {
			return dst, err
		}
	}
	dst = append(dst, `,"loss_pct":`...)
	if dst, err = appendNullableJSONFloat(dst, p.LossPct); err != nil {
		return dst, err
	}
	if p.RoundCount != 0 {
		dst = append(dst, `,"round_count":`...)
		dst = strconv.AppendInt(dst, int64(p.RoundCount), 10)
	}
	if len(p.SmokeUS) > 0 {
		if dst, err = appendSmokeJSON(dst, p.SmokeUS); err != nil {
			return dst, err
		}
	}
	dst = append(dst, `,"uptime_s":`...)
	if p.UptimeS == nil {
		dst = append(dst, "null"...)
	} else {
		dst = strconv.AppendInt(dst, *p.UptimeS, 10)
	}
	return append(dst, '}'), nil
}

func appendNullableJSONFloat(dst []byte, v *float64) ([]byte, error) {
	if v == nil {
		return append(dst, "null"...), nil
	}
	return appendJSONFloat(dst, *v)
}

func appendSmokeJSON(dst []byte, smoke []*float64) ([]byte, error) {
	dst = append(dst, `,"smoke_us":[`...)
	var err error
	for i, v := range smoke {
		if i > 0 {
			dst = append(dst, ',')
		}
		if dst, err = appendNullableJSONFloat(dst, v); err != nil {
			return dst, err
		}
	}
	return append(dst, ']'), nil
}

// appendJSONFloat matches encoding/json's number formatting: fixed notation
// except for magnitudes below 1e-6 or at least 1e21, with exponent leading
// zeros trimmed (e.g. 1e-09 becomes 1e-9).
func appendJSONFloat(dst []byte, v float64) ([]byte, error) {
	if !(v >= -math.MaxFloat64 && v <= math.MaxFloat64) {
		return dst, fmt.Errorf("json: unsupported value: %v", v)
	}
	if v == 0 {
		if math.Signbit(v) {
			return append(dst, "-0"...), nil
		}
		return append(dst, '0'), nil
	}
	abs := math.Abs(v)
	// Whole millisecond values are common and int64 conversion is exact well
	// below the largest exactly representable integer. Strconv's integer
	// formatter avoids the general shortest-float path for those values.
	if abs < 1e15 {
		if i := int64(v); float64(i) == v {
			return strconv.AppendInt(dst, i, 10), nil
		}
	}
	// RTT values are usually microsecond integers divided by 1000 on the way
	// to milliseconds, so most stored points are exact thousandths. Format
	// those with integer arithmetic instead of the general shortest-float
	// path; the round-trip check keeps this byte-identical to strconv.
	if abs < 1e12 {
		scaled := v * 1000
		if i := int64(scaled); float64(i) == scaled && float64(i)/1000 == v {
			return appendThousandths(dst, i), nil
		}
	}
	format := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	dst = strconv.AppendFloat(dst, v, format, -1, 64)
	if format == 'e' {
		n := len(dst)
		if n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst, nil
}

func appendThousandths(dst []byte, i int64) []byte {
	if i < 0 {
		dst = append(dst, '-')
		i = -i
	}
	whole := i / 1000
	frac := i % 1000
	dst = strconv.AppendInt(dst, whole, 10)
	if frac == 0 {
		return dst
	}
	dst = append(dst, '.')
	if frac < 100 {
		dst = append(dst, '0')
	}
	if frac < 10 {
		dst = append(dst, '0')
	}
	start := len(dst)
	dst = strconv.AppendInt(dst, frac, 10)
	for len(dst) > start && dst[len(dst)-1] == '0' {
		dst = dst[:len(dst)-1]
	}
	return dst
}
