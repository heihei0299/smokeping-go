package web

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func (s *Server) handleAPITargets(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	targets, _, err := s.buildViewsShared(r.Context(), rt)
	if err != nil {
		s.deps.Logger.Error("api targets", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read measurement data")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":      time.Now().UTC(),
		"freshness_seconds": int64(rt.Server.Freshness / time.Second),
		"targets":           targets,
	})
}

// handleAPITargetDetail returns one target's series/status plus its alert
// state and configured detail ranges. It shares buildTargetPageView with the
// detail page path so the API and page display stay on one definition.
func (s *Server) handleAPITargetDetail(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	targetIdx := -1
	for i := range rt.Targets {
		if rt.Targets[i].ID == id {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		writeAPIError(w, http.StatusNotFound, "target not found")
		return
	}
	tv, alerts, err := s.buildTargetPageView(r.Context(), rt, rt.Targets[targetIdx])
	if err != nil {
		s.deps.Logger.Error("api target detail", "target", id, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read measurement data")
		return
	}
	if len(tv.Series) == 0 {
		writeAPIError(w, http.StatusNotFound, "target not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":      time.Now().UTC(),
		"freshness_seconds": int64(rt.Server.Freshness / time.Second),
		"target":            tv,
		"alerts":            alerts,
		"detail_ranges":     detailRangeViews(rt),
	})
}

func (s *Server) handleAPISeries(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	key := q.Get("series_key")
	if key == "" || len(key) > 128 {
		writeAPIError(w, http.StatusBadRequest, "series_key is required")
		return
	}
	fromRaw, toRaw := q.Get("from"), q.Get("to")
	if fromRaw == "" || toRaw == "" {
		writeAPIError(w, http.StatusBadRequest, "from and to are required in RFC3339 format")
		return
	}
	from, err := time.Parse(time.RFC3339, fromRaw)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid from timestamp")
		return
	}
	to, err := time.Parse(time.RFC3339, toRaw)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid to timestamp")
		return
	}
	now := time.Now().UTC()
	from = from.UTC()
	to = to.UTC()
	if to.After(now) {
		to = now
	}
	if !from.Before(to) {
		writeAPIError(w, http.StatusBadRequest, "from must be before to")
		return
	}
	var step time.Duration
	if raw := q.Get("step"); raw != "" {
		step, err = time.ParseDuration(raw)
		if err != nil || step < time.Second {
			writeAPIError(w, http.StatusBadRequest, "step must be a duration of at least 1s")
			return
		}
		if step%time.Second != 0 {
			writeAPIError(w, http.StatusBadRequest, "step must be a whole number of seconds")
			return
		}
	} else {
		step = autoStepWithCadence(rt.Storage, from, to, now, graphProbeCadence(rt, []string{key}))
	}
	meta, err := s.deps.Store.LookupSeries(r.Context(), key)
	if err != nil {
		if errors.Is(err, storage.ErrSeriesNotFound) {
			writeAPIError(w, http.StatusNotFound, "series not found")
		} else {
			s.deps.Logger.Error("lookup series", "err", err)
			writeAPIError(w, http.StatusInternalServerError, "failed to read series")
		}
		return
	}
	pointOpts := storage.PointQueryOptions{
		OmitSmoke:  q.Get("smoke") == "0",
		OmitUptime: q.Get("uptime") == "0",
	}
	res, err := s.deps.Store.QueryPointsForSeries(r.Context(), meta, from, to, step, pointOpts)
	if err != nil {
		switch {
		case errors.Is(err, storage.ErrSeriesNotFound):
			writeAPIError(w, http.StatusNotFound, "series not found")
		case errors.Is(err, storage.ErrBadRange),
			errors.Is(err, storage.ErrTooManyPoints),
			errors.Is(err, storage.ErrStepTooSmall),
			errors.Is(err, storage.ErrStepUnaligned),
			errors.Is(err, storage.ErrOutsideRetention):
			writeAPIError(w, http.StatusBadRequest, err.Error())
		default:
			s.deps.Logger.Error("query points", "err", err)
			writeAPIError(w, http.StatusInternalServerError, "failed to query series")
		}
		return
	}
	intervalSeconds := int64(0)
	samples := 0
	probeDesc := ""
	for i := range rt.Assignments {
		if rt.Assignments[i].SeriesKey == key {
			intervalSeconds = int64(rt.Assignments[i].Probe.Interval / time.Second)
			samples = rt.Assignments[i].Probe.Samples
			probeDesc = probeDescription(rt.Assignments[i].Probe)
			break
		}
	}
	if !pointOpts.OmitSmoke {
		normalizeSmoke(res.Points, samples)
		if countSmoke(res.Points) > maxSmokeValues {
			clearSmoke(res.Points)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"series":           meta,
		"from":             res.From,
		"to":               res.To,
		"step_seconds":     int64(res.Step / time.Second),
		"interval_seconds": intervalSeconds,
		"samples":          samples,
		"probe_desc":       probeDesc,
		"unit":             "ms",
		"total_sent":       res.TotalSent,
		"total_received":   res.TotalReceived,
		"total_loss_pct":   windowLossPct(res.TotalSent, res.TotalReceived),
		"points":           res.Points,
	})
}

func autoStep(storageCfg config.StorageConfig, from, to, now time.Time) time.Duration {
	return autoStepWithCadence(storageCfg, from, to, now, 0)
}

// graphProbeCadence returns the least common multiple of the probe intervals
// of the requested series. Auto-step buckets are aligned to this cadence so a
// bucket always holds the same integer number of probe rounds even when the
// range would otherwise pick a step smaller than (or not divisible by) the
// probe interval.
func graphProbeCadence(rt *config.Runtime, keys []string) time.Duration {
	if rt == nil || len(keys) == 0 {
		return 0
	}
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[key] = struct{}{}
	}
	seen := make(map[int64]struct{})
	var cadence int64
	for i := range rt.Assignments {
		a := &rt.Assignments[i]
		if _, ok := wanted[a.SeriesKey]; !ok {
			continue
		}
		interval := a.Probe.Interval
		if interval < time.Second || interval%time.Second != 0 {
			continue
		}
		sec := int64(interval / time.Second)
		if _, ok := seen[sec]; ok {
			continue
		}
		seen[sec] = struct{}{}
		if cadence == 0 {
			cadence = sec
			continue
		}
		g := gcdInt64(cadence, sec)
		if cadence/g > math.MaxInt64/sec {
			return 0
		}
		cadence = (cadence / g) * sec
		if cadence > int64(math.MaxInt64/time.Second) {
			return 0
		}
	}
	return time.Duration(cadence) * time.Second
}

func gcdInt64(a, b int64) int64 {
	if a < 0 {
		a = -a
	}
	if b < 0 {
		b = -b
	}
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func autoStepWithCadence(storageCfg config.StorageConfig, from, to, now time.Time, cadence time.Duration) time.Duration {
	from = from.UTC()
	now = now.UTC()
	raw, r5 := storageCfg.Raw, storageCfg.Rollup5m
	// Match the storage source boundaries with the same safety margin the
	// resolver historically used, but evaluate the aligned bucket start
	// (floor(from, step)) because storage chooses its source from that.
	rawCut := now.Add(-raw).Add(5 * time.Minute).Unix()
	r5Cut := now.Add(-r5).Add(5 * time.Minute).Unix()
	rangeSec := int64(to.Sub(from) / time.Second)
	if rangeSec < 1 {
		rangeSec = 1
	}
	const targetPoints = int64(600)
	cadenceSec := int64(cadence / time.Second)
	if cadence < 0 || cadence%time.Second != 0 {
		cadenceSec = 0
	}
	stepSec := int64(1)
	minSec := int64(1)
	for i := 0; i < 5; i++ {
		aligned := floorUnixSec(from.Unix(), stepSec)
		want := int64(1)
		if aligned < r5Cut {
			want = int64(time.Hour / time.Second)
		} else if aligned < rawCut {
			want = int64(5 * time.Minute / time.Second)
		}
		base := (rangeSec + targetPoints - 1) / targetPoints
		if base < 1 {
			base = 1
		}
		gran := want
		if cadenceSec > 0 {
			g := gcdInt64(want, cadenceSec)
			if want/g <= math.MaxInt64/cadenceSec {
				if cand := (want / g) * cadenceSec; cand > 0 && cand <= int64(math.MaxInt64/time.Second) {
					gran = cand
				}
			}
		}
		next := base
		if rem := next % gran; rem != 0 {
			next += gran - rem
		}
		if next == stepSec && want == minSec {
			return time.Duration(next) * time.Second
		}
		stepSec, minSec = next, want
	}
	return time.Duration(stepSec) * time.Second
}

func floorUnixSec(v, width int64) int64 {
	if width <= 0 {
		width = 1
	}
	q := v / width
	if v < 0 && v%width != 0 {
		q--
	}
	return q * width
}

func (s *Server) handleAPIAlerts(w http.ResponseWriter, r *http.Request) {
	records, err := s.buildAlertRecords(r.Context())
	if err != nil {
		s.deps.Logger.Error("api alerts", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read alert state")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at": time.Now().UTC(),
		"alerts":       records,
	})
}

func (s *Server) handleAPINotifications(w http.ResponseWriter, r *http.Request) {
	records, err := s.buildNotifications(r.Context())
	if err != nil {
		s.deps.Logger.Error("api notifications", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read notification state")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":  time.Now().UTC(),
		"notifications": records,
	})
}

func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	states, err := s.deps.Store.ListAlertStates(r.Context())
	if err != nil {
		s.deps.Logger.Error("api status alerts", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read state")
		return
	}
	st := Stats{}
	if s.deps.Stats != nil {
		st = s.deps.Stats()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server_time":       time.Now().UTC(),
		"version":           s.deps.Version,
		"config_version":    rt.Version,
		"started_at":        st.StartedAt,
		"targets":           len(rt.Targets),
		"series_active":     len(rt.Assignments),
		"alerts_firing":     alertFiringCount(states),
		"freshness_seconds": int64(rt.Server.Freshness / time.Second),
		"scheduler": map[string]int64{
			"dispatched":     st.SchedulerDispatched,
			"completed":      st.SchedulerCompleted,
			"infrastructure": st.SchedulerInfrastructure,
			"skipped":        st.SchedulerSkippedOverlap,
			"handler_errors": st.SchedulerHandlerErrors,
		},
		"counters": map[string]uint64{
			"rounds_inserted":         st.RoundsInserted,
			"rounds_duplicate":        st.RoundsDuplicate,
			"rounds_rejected":         st.RoundsRejected,
			"probe_infrastructure":    st.ProbeInfrastructure,
			"agent_sync_requests":     st.AgentSyncRequests,
			"agent_results_rejected":  st.AgentResultsRejected,
			"notifications_delivered": st.NotificationsDelivered,
			"notifications_failed":    st.NotificationsFailed,
		},
	})
}

// graphRanges maps the UI range names to durations for the multi-series graph API.
var graphRanges = map[string]time.Duration{
	"1h":  time.Hour,
	"3h":  3 * time.Hour,
	"6h":  6 * time.Hour,
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
	"1w":  7 * 24 * time.Hour,
	"30d": 30 * 24 * time.Hour,
	"1y":  365 * 24 * time.Hour,
}

// graphStats mirrors the legends printed by the original SmokePing graphs:
// av md (average median RTT), av ls (average loss), av sd (average stddev)
// and am/as (average median divided by average stddev).
type graphStats struct {
	AvMdMS  *float64 `json:"av_md_ms"`
	AvLsPct *float64 `json:"av_ls_pct"`
	AvSdMS  *float64 `json:"av_sd_ms"`
	// TotalSent/TotalReceived are summed over the same window as the points.
	// TotalLossPct is the sent-weighted loss of that whole window rather than
	// the average of the per-point percentages in AvLsPct.
	TotalSent     int64    `json:"total_sent"`
	TotalReceived int64    `json:"total_received"`
	TotalLossPct  *float64 `json:"total_loss_pct"`
	// MedianSdMS is the population standard deviation of the median series,
	// which is what the original graph legend prints as "sd".
	MedianSdMS *float64 `json:"median_sd_ms"`
	AmAs       *float64 `json:"am_as"`
	Samples    int      `json:"samples"`
}

type graphSeries struct {
	SeriesKey string           `json:"series_key"`
	Meta      model.SeriesMeta `json:"meta"`
	Points    []model.Point    `json:"points"`
	// ProbeDesc describes what the current probe measures for graph footers.
	ProbeDesc string `json:"probe_desc,omitempty"`
	// Samples is the number of ping samples per round for the probe; the
	// original detail graph derives its loss-colour bins from it.
	Samples int `json:"samples"`
	// IntervalSeconds is the probe interval; the detail graph prints it on
	// the "probe: <samples> <desc> every <interval>s" legend line.
	IntervalSeconds int64      `json:"interval_seconds"`
	Stats           graphStats `json:"stats"`
	compact         bool
	overlay         bool
}

// compactPoint keeps the default point shape for external callers, while
// compact=1 omits nil optional values (the frontend already treats missing
// and null as identical).
type compactPoint struct {
	Time       int64      `json:"t"`
	HasData    bool       `json:"has_data"`
	RTTMedian  *float64   `json:"rtt_median_ms,omitempty"`
	RTTAvg     *float64   `json:"rtt_avg_ms,omitempty"`
	RTTMin     *float64   `json:"rtt_min_ms,omitempty"`
	RTTMax     *float64   `json:"rtt_max_ms,omitempty"`
	RTTStddev  *float64   `json:"rtt_stddev_ms,omitempty"`
	LossPct    *float64   `json:"loss_pct,omitempty"`
	RoundCount int        `json:"round_count,omitempty"`
	SmokeUS    []*float64 `json:"smoke_us,omitempty"`
	UptimeS    *int64     `json:"uptime_s,omitempty"`
}

type compactGraphSeries struct {
	SeriesKey       string           `json:"series_key"`
	Meta            model.SeriesMeta `json:"meta"`
	Points          []compactPoint   `json:"points"`
	ProbeDesc       string           `json:"probe_desc,omitempty"`
	Samples         int              `json:"samples"`
	IntervalSeconds int64            `json:"interval_seconds"`
	Stats           graphStats       `json:"stats"`
}

// overlayPoint is the minimal point shape used by overview/compare charts.
// Those views only draw the median and its standard-deviation band; stats
// still reflect the full point set.
type overlayPoint struct {
	Time      int64    `json:"t"`
	HasData   bool     `json:"has_data"`
	RTTMedian *float64 `json:"rtt_median_ms,omitempty"`
	RTTStddev *float64 `json:"rtt_stddev_ms,omitempty"`
}

type overlayGraphSeries struct {
	SeriesKey       string           `json:"series_key"`
	Meta            model.SeriesMeta `json:"meta"`
	Points          []overlayPoint   `json:"points"`
	ProbeDesc       string           `json:"probe_desc,omitempty"`
	Samples         int              `json:"samples"`
	IntervalSeconds int64            `json:"interval_seconds"`
	Stats           graphStats       `json:"stats"`
}

func (s graphSeries) MarshalJSON() ([]byte, error) {
	if s.overlay {
		points := make([]overlayPoint, len(s.Points))
		for i, p := range s.Points {
			points[i] = overlayPoint{
				Time:      p.Time,
				HasData:   p.HasData,
				RTTMedian: p.RTTMedian,
				RTTStddev: p.RTTStddev,
			}
		}
		return json.Marshal(overlayGraphSeries{
			SeriesKey:       s.SeriesKey,
			Meta:            s.Meta,
			Points:          points,
			ProbeDesc:       s.ProbeDesc,
			Samples:         s.Samples,
			IntervalSeconds: s.IntervalSeconds,
			Stats:           s.Stats,
		})
	}
	if !s.compact {
		type plain graphSeries
		return json.Marshal(plain(s))
	}
	points := make([]compactPoint, len(s.Points))
	for i, p := range s.Points {
		points[i] = compactPoint{
			Time:       p.Time,
			HasData:    p.HasData,
			RTTMedian:  p.RTTMedian,
			RTTAvg:     p.RTTAvg,
			RTTMin:     p.RTTMin,
			RTTMax:     p.RTTMax,
			RTTStddev:  p.RTTStddev,
			LossPct:    p.LossPct,
			RoundCount: p.RoundCount,
			SmokeUS:    p.SmokeUS,
			UptimeS:    p.UptimeS,
		}
	}
	return json.Marshal(compactGraphSeries{
		SeriesKey:       s.SeriesKey,
		Meta:            s.Meta,
		Points:          points,
		ProbeDesc:       s.ProbeDesc,
		Samples:         s.Samples,
		IntervalSeconds: s.IntervalSeconds,
		Stats:           s.Stats,
	})
}

// maxGraphSeries bounds one /api/v1/graph request. Large overview requests
// use 48-series batches (URLs stay below common proxy limits while halving the
// round trips for large target sets); the compare picker keeps its 24 limit.
const maxGraphSeries = 48

// handleAPIGraph serves one or more series over a shared range for the
// overview, detail and multihost charts. series_key may be repeated or given
// as a comma-separated list; range is one of 1h, 3h, 6h, 24h, 7d, 1w, 30d or
// 1y and steps are chosen the same way as /api/v1/series unless step is
// provided.
func (s *Server) handleAPIGraph(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	var keys []string
	seen := make(map[string]bool)
	for _, raw := range q["series_key"] {
		for _, key := range strings.Split(raw, ",") {
			key = strings.TrimSpace(key)
			if key == "" || len(key) > 128 {
				writeAPIError(w, http.StatusBadRequest, "invalid series_key")
				return
			}
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	if len(keys) == 0 {
		writeAPIError(w, http.StatusBadRequest, "series_key is required")
		return
	}
	if len(keys) > maxGraphSeries {
		writeAPIError(w, http.StatusBadRequest, "too many series_key values")
		return
	}
	now := time.Now().UTC()
	from, to, err := parseGraphRange(q, now)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	var step time.Duration
	if raw := q.Get("step"); raw != "" {
		step, err = time.ParseDuration(raw)
		if err != nil || step < time.Second {
			writeAPIError(w, http.StatusBadRequest, "step must be a duration of at least 1s")
			return
		}
		if step%time.Second != 0 {
			writeAPIError(w, http.StatusBadRequest, "step must be a whole number of seconds")
			return
		}
	} else {
		step = autoStepWithCadence(rt.Storage, from, to, now, graphProbeCadence(rt, keys))
	}
	metas, err := s.deps.Store.LookupSeriesMany(r.Context(), keys)
	if err != nil {
		s.deps.Logger.Error("lookup series batch", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read series")
		return
	}
	for _, key := range keys {
		if _, ok := metas[key]; !ok {
			writeAPIError(w, http.StatusNotFound, "series not found")
			return
		}
	}

	type probeInfo struct {
		samples  int
		desc     string
		interval int64
	}
	probes := make(map[string]probeInfo, len(keys))
	for i := range rt.Assignments {
		a := &rt.Assignments[i]
		if _, ok := probes[a.SeriesKey]; ok {
			continue
		}
		probes[a.SeriesKey] = probeInfo{
			samples:  a.Probe.Samples,
			desc:     probeDescription(a.Probe),
			interval: int64(a.Probe.Interval / time.Second),
		}
	}

	omitSmoke := q.Get("smoke") == "0"
	omitUptime := q.Get("uptime") == "0"
	compact := q.Get("compact") == "1"
	fields := q.Get("fields")
	if fields != "" && fields != "overlay" {
		writeAPIError(w, http.StatusBadRequest, "fields must be overlay")
		return
	}
	overlay := fields == "overlay"
	pointOpts := storage.PointQueryOptions{OmitSmoke: omitSmoke, OmitUptime: omitUptime}
	type queryResult struct {
		points        []model.Point
		totalSent     int64
		totalReceived int64
		err           error
	}
	results := make([]queryResult, len(keys))
	workers := runtime.GOMAXPROCS(0)
	if workers > 4 {
		workers = 4
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(keys) {
		workers = len(keys)
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res, err := s.deps.Store.QueryPointsForSeries(
				r.Context(), metas[keys[i]], from, to, step, pointOpts)
			results[i] = queryResult{
				points:        res.Points,
				totalSent:     res.TotalSent,
				totalReceived: res.TotalReceived,
				err:           err,
			}
		}(i)
	}
	wg.Wait()

	out := make([]graphSeries, 0, len(keys))
	smokeValues := 0
	for i, key := range keys {
		if err := results[i].err; err != nil {
			switch {
			case errors.Is(err, storage.ErrBadRange),
				errors.Is(err, storage.ErrTooManyPoints),
				errors.Is(err, storage.ErrStepTooSmall),
				errors.Is(err, storage.ErrStepUnaligned),
				errors.Is(err, storage.ErrOutsideRetention):
				writeAPIError(w, http.StatusBadRequest, err.Error())
			default:
				s.deps.Logger.Error("query points", "err", err)
				writeAPIError(w, http.StatusInternalServerError, "failed to query series")
			}
			return
		}
		info := probes[key]
		points := results[i].points
		if !omitSmoke {
			normalizeSmoke(points, info.samples)
			smokeValues += countSmoke(points)
		}
		st := computeGraphStats(points)
		st.TotalSent = results[i].totalSent
		st.TotalReceived = results[i].totalReceived
		st.TotalLossPct = windowLossPct(results[i].totalSent, results[i].totalReceived)
		out = append(out, graphSeries{
			SeriesKey:       key,
			Meta:            metas[key],
			Points:          points,
			Samples:         info.samples,
			ProbeDesc:       info.desc,
			IntervalSeconds: info.interval,
			Stats:           st,
			compact:         compact,
			overlay:         overlay,
		})
	}
	if smokeValues > maxSmokeValues {
		for i := range out {
			clearSmoke(out[i].Points)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from":         from,
		"to":           to,
		"step_seconds": int64(step / time.Second),
		"unit":         "ms",
		"series":       out,
	})
}

func parseGraphRange(q url.Values, now time.Time) (time.Time, time.Time, error) {
	if fromRaw, toRaw := q.Get("from"), q.Get("to"); fromRaw != "" || toRaw != "" {
		if fromRaw == "" || toRaw == "" {
			return time.Time{}, time.Time{}, errors.New("from and to are required together")
		}
		from, err := time.Parse(time.RFC3339, fromRaw)
		if err != nil {
			return time.Time{}, time.Time{}, errors.New("invalid from timestamp")
		}
		to, err := time.Parse(time.RFC3339, toRaw)
		if err != nil {
			return time.Time{}, time.Time{}, errors.New("invalid to timestamp")
		}
		from, to = from.UTC(), to.UTC()
		if to.After(now) {
			to = now
		}
		if !from.Before(to) {
			return time.Time{}, time.Time{}, errors.New("from must be before to")
		}
		return from, to, nil
	}
	name := q.Get("range")
	if name == "" {
		name = "24h"
	}
	dur, ok := graphRanges[name]
	if !ok {
		return time.Time{}, time.Time{}, errors.New("range must be one of 1h, 3h, 6h, 24h, 7d, 1w, 30d, 1y")
	}
	to := now.Truncate(time.Second)
	return to.Add(-dur), to, nil
}

func computeGraphStats(points []model.Point) graphStats {
	var mdSum, lsSum, sdSum float64
	var mdN, lsN, sdN, samples int
	medians := make([]float64, 0, len(points))
	for _, p := range points {
		if !p.HasData {
			continue
		}
		samples++
		if p.RTTMedian != nil {
			mdSum += *p.RTTMedian
			mdN++
			medians = append(medians, *p.RTTMedian)
		}
		if p.LossPct != nil {
			lsSum += *p.LossPct
			lsN++
		}
		if p.RTTStddev != nil {
			sdSum += *p.RTTStddev
			sdN++
		}
	}
	var st graphStats
	st.Samples = samples
	if mdN > 0 {
		v := mdSum / float64(mdN)
		st.AvMdMS = &v
		var sq float64
		for _, m := range medians {
			d := m - v
			sq += d * d
		}
		sd := math.Sqrt(sq / float64(mdN))
		st.MedianSdMS = &sd
	}
	if lsN > 0 {
		v := lsSum / float64(lsN)
		st.AvLsPct = &v
	}
	if sdN > 0 {
		v := sdSum / float64(sdN)
		st.AvSdMS = &v
	}
	if st.AvMdMS != nil && st.AvSdMS != nil && *st.AvSdMS > 0 {
		v := *st.AvMdMS / *st.AvSdMS
		st.AmAs = &v
	}
	return st
}

// windowLossPct returns the loss percentage implied by all received/sent
// samples in the queried window. A window without sent samples has no loss
// value instead of reporting zero.
func windowLossPct(sent, received int64) *float64 {
	if sent <= 0 {
		return nil
	}
	v := (1 - float64(received)/float64(sent)) * 100
	if v < 0 {
		v = 0
	}
	if v > 100 {
		v = 100
	}
	return &v
}
