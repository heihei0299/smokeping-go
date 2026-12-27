// Package api serves the /api/v1 JSON endpoints. It reads the configuration
// through the shared contract snapshot and builds view models with the views
// package.
package api

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/graph"
	"github.com/heihei0299/smokeping-go/internal/httplimit"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/storage"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
	"github.com/heihei0299/smokeping-go/internal/web/views"
)

// Deps are the runtime dependencies of the JSON API.
type Deps struct {
	Store   contract.QueryStore
	Config  func() *contract.Snapshot
	Stats   func() contract.Stats
	Version string
	Logger  *slog.Logger
}

// API implements the /api/v1 handlers.
type API struct {
	deps  Deps
	views *views.Builder
	// graphScratch keeps point/value backing arrays for graph responses.
	// One graph request can hold up to maxGraphSeries results until its JSON
	// is written, so the pool capacity matches that bound.
	graphScratch chan *model.PointScratch
}

// New builds the API handlers.
func New(deps Deps) *API {
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	return &API{
		deps:         deps,
		views:        views.New(deps.Store),
		graphScratch: make(chan *model.PointScratch, maxGraphSeries),
	}
}

func (a *API) runtime(w http.ResponseWriter) (*contract.Snapshot, bool) {
	if a.deps.Config == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "configuration unavailable")
		return nil, false
	}
	rt := a.deps.Config()
	if rt == nil {
		writeAPIError(w, http.StatusServiceUnavailable, "configuration unavailable")
		return nil, false
	}
	return rt, true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	httplimit.WriteJSON(w, status, v)
}

func writeAPIError(w http.ResponseWriter, status int, msg string) {
	httplimit.WriteAPIError(w, status, msg)
}

// Targets serves /api/v1/targets.
func (a *API) Targets(w http.ResponseWriter, r *http.Request) {
	rt, ok := a.runtime(w)
	if !ok {
		return
	}
	targets, _, err := a.views.SharedViews(r.Context(), rt)
	if err != nil {
		a.deps.Logger.Error("api targets", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read measurement data")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":      time.Now().UTC(),
		"freshness_seconds": int64(rt.Server.Freshness / time.Second),
		"targets":           targets,
	})
}

// TargetDetail returns one target's series/status plus its alert state and
// configured detail ranges. It shares the target page view builder with the
// detail page path so the API and page display stay on one definition.
func (a *API) TargetDetail(w http.ResponseWriter, r *http.Request) {
	rt, ok := a.runtime(w)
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
	tv, alerts, err := a.views.TargetPageView(r.Context(), rt, rt.Targets[targetIdx])
	if err != nil {
		a.deps.Logger.Error("api target detail", "target", id, "err", err)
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
		"detail_ranges":     views.DetailRanges(rt),
	})
}

// Series serves /api/v1/series.
func (a *API) Series(w http.ResponseWriter, r *http.Request) {
	rt, ok := a.runtime(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	key := q.Get("series_key")
	if key == "" || len(key) > 128 {
		writeAPIError(w, http.StatusBadRequest, "series_key is required")
		return
	}
	from, to, now, ok := parseSeriesRange(w, q)
	if !ok {
		return
	}
	step, ok := a.resolveStep(w, q, rt, []string{key}, from, to, now)
	if !ok {
		return
	}
	meta, ok := a.lookupSeries(w, r, key)
	if !ok {
		return
	}
	pointOpts := model.PointQueryOptions{
		OmitSmoke:  q.Get("smoke") == "0",
		OmitUptime: q.Get("uptime") == "0",
	}
	res, ok := a.querySeriesPoints(w, r, meta, from, to, step, pointOpts)
	if !ok {
		return
	}
	info := findProbeInfo(rt, key)
	if !pointOpts.OmitSmoke {
		normalizeSmoke(res.Points, info.samples)
		if countSmoke(res.Points) > maxSmokeValues {
			clearSmoke(res.Points)
		}
	}
	writeSeriesResponse(w, meta, res, info)
}

func parseSeriesRange(w http.ResponseWriter, q url.Values) (time.Time, time.Time, time.Time, bool) {
	fromRaw, toRaw := q.Get("from"), q.Get("to")
	if fromRaw == "" || toRaw == "" {
		writeAPIError(w, http.StatusBadRequest, "from and to are required in RFC3339 format")
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	from, err := time.Parse(time.RFC3339, fromRaw)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid from timestamp")
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	to, err := time.Parse(time.RFC3339, toRaw)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid to timestamp")
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	now := time.Now().UTC()
	from = from.UTC()
	to = to.UTC()
	if to.After(now) {
		to = now
	}
	if !from.Before(to) {
		writeAPIError(w, http.StatusBadRequest, "from must be before to")
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	return from, to, now, true
}

func (a *API) resolveStep(w http.ResponseWriter, q url.Values, rt *contract.Snapshot, keys []string,
	from, to, now time.Time) (time.Duration, bool) {
	if raw := q.Get("step"); raw != "" {
		step, err := time.ParseDuration(raw)
		if err != nil || step < time.Second {
			writeAPIError(w, http.StatusBadRequest, "step must be a duration of at least 1s")
			return 0, false
		}
		if step%time.Second != 0 {
			writeAPIError(w, http.StatusBadRequest, "step must be a whole number of seconds")
			return 0, false
		}
		return step, true
	}
	return autoStepWithCadence(rt.Storage, from, to, now, graphProbeCadence(rt, keys)), true
}

func (a *API) lookupSeries(w http.ResponseWriter, r *http.Request, key string) (model.SeriesMeta, bool) {
	meta, err := a.deps.Store.LookupSeries(r.Context(), key)
	if err != nil {
		if errors.Is(err, storage.ErrSeriesNotFound) {
			writeAPIError(w, http.StatusNotFound, "series not found")
		} else {
			a.deps.Logger.Error("lookup series", "err", err)
			writeAPIError(w, http.StatusInternalServerError, "failed to read series")
		}
		return model.SeriesMeta{}, false
	}
	return meta, true
}

func (a *API) querySeriesPoints(w http.ResponseWriter, r *http.Request, meta model.SeriesMeta,
	from, to time.Time, step time.Duration, opts model.PointQueryOptions) (model.PointResult, bool) {
	res, err := a.deps.Store.QueryPointsForSeries(r.Context(), meta, from, to, step, opts)
	if err != nil {
		a.writePointQueryError(w, err, true)
		return model.PointResult{}, false
	}
	return res, true
}

func writeSeriesResponse(w http.ResponseWriter, meta model.SeriesMeta, res model.PointResult, info probeInfo) {
	writeJSON(w, http.StatusOK, map[string]any{
		"series":           meta,
		"from":             res.From,
		"to":               res.To,
		"step_seconds":     int64(res.Step / time.Second),
		"interval_seconds": info.interval,
		"samples":          info.samples,
		"probe_desc":       info.desc,
		"unit":             "ms",
		"total_sent":       res.TotalSent,
		"total_received":   res.TotalReceived,
		"total_loss_pct":   windowLossPct(res.TotalSent, res.TotalReceived),
		"points":           res.Points,
	})
}

type probeInfo struct {
	samples  int
	desc     string
	interval int64
}

func probeInfoFromAssignment(assign *model.Assignment) probeInfo {
	return probeInfo{
		samples:  assign.Probe.Samples,
		desc:     views.ProbeDescription(assign.Probe),
		interval: int64(assign.Probe.Interval / time.Second),
	}
}

// findProbeInfo returns the first assignment's probe metadata for key, or the
// zero value when the series has no active assignment.
func findProbeInfo(rt *contract.Snapshot, key string) probeInfo {
	for i := range rt.Assignments {
		if rt.Assignments[i].SeriesKey == key {
			return probeInfoFromAssignment(&rt.Assignments[i])
		}
	}
	return probeInfo{}
}

// probeInfos builds the first-assignment probe metadata per series key.
func probeInfos(rt *contract.Snapshot, keys []string) map[string]probeInfo {
	wanted := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		wanted[key] = struct{}{}
	}
	probes := make(map[string]probeInfo, len(keys))
	for i := range rt.Assignments {
		assign := &rt.Assignments[i]
		if _, ok := wanted[assign.SeriesKey]; !ok {
			continue
		}
		if _, ok := probes[assign.SeriesKey]; ok {
			continue
		}
		probes[assign.SeriesKey] = probeInfoFromAssignment(assign)
	}
	return probes
}

func isBadQueryRange(err error) bool {
	return errors.Is(err, storage.ErrBadRange) ||
		errors.Is(err, storage.ErrTooManyPoints) ||
		errors.Is(err, storage.ErrStepTooSmall) ||
		errors.Is(err, storage.ErrStepUnaligned) ||
		errors.Is(err, storage.ErrOutsideRetention)
}

func (a *API) writePointQueryError(w http.ResponseWriter, err error, missingIsNotFound bool) {
	switch {
	case missingIsNotFound && errors.Is(err, storage.ErrSeriesNotFound):
		writeAPIError(w, http.StatusNotFound, "series not found")
	case isBadQueryRange(err):
		writeAPIError(w, http.StatusBadRequest, err.Error())
	default:
		a.deps.Logger.Error("query points", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to query series")
	}
}

// graphProbeCadence adapts the runtime assignments to graph.ProbeCadence.
func graphProbeCadence(rt *contract.Snapshot, keys []string) time.Duration {
	if rt == nil {
		return 0
	}
	return graph.ProbeCadence(rt.Assignments, keys)
}

func autoStepWithCadence(storageCfg settings.StorageConfig, from, to, now time.Time, cadence time.Duration) time.Duration {
	return graph.AutoStepWithCadence(storageCfg, from, to, now, cadence)
}

// Alerts serves /api/v1/alerts.
func (a *API) Alerts(w http.ResponseWriter, r *http.Request) {
	records, err := a.views.AlertRecords(r.Context())
	if err != nil {
		a.deps.Logger.Error("api alerts", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read alert state")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at": time.Now().UTC(),
		"alerts":       records,
	})
}

// Notifications serves /api/v1/notifications.
func (a *API) Notifications(w http.ResponseWriter, r *http.Request) {
	records, err := a.views.Notifications(r.Context())
	if err != nil {
		a.deps.Logger.Error("api notifications", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read notification state")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"generated_at":  time.Now().UTC(),
		"notifications": records,
	})
}

// Status serves /api/v1/status.
func (a *API) Status(w http.ResponseWriter, r *http.Request) {
	rt, ok := a.runtime(w)
	if !ok {
		return
	}
	states, err := a.deps.Store.ListAlertStates(r.Context())
	if err != nil {
		a.deps.Logger.Error("api status alerts", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read state")
		return
	}
	st := contract.Stats{}
	if a.deps.Stats != nil {
		st = a.deps.Stats()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"server_time":       time.Now().UTC(),
		"version":           a.deps.Version,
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

func alertFiringCount(states []model.AlertState) int {
	n := 0
	for _, st := range states {
		if st.State == model.AlertStateFiring {
			n++
		}
	}
	return n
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
	IntervalSeconds int64       `json:"interval_seconds"`
	Stats           graph.Stats `json:"stats"`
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
	Stats           graph.Stats      `json:"stats"`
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
	Stats           graph.Stats      `json:"stats"`
}

// MarshalJSONTo keeps graphSeries json-encodable for callers outside the graph
// handler. The handler itself uses writeGraphJSON to stream the same encoding
// without retaining a full response body.
func (s graphSeries) MarshalJSONTo(enc *jsontext.Encoder) error {
	buf, err := appendGraphSeriesJSON(make([]byte, 0, 256), s)
	if err != nil {
		return err
	}
	return enc.WriteValue(buf)
}

// maxGraphSeries bounds one /api/v1/graph request. Large overview requests
// use 48-series batches (URLs stay below common proxy limits while halving the
// round trips for large target sets); the compare picker keeps its 24 limit.
const maxGraphSeries = 48

// Graph serves one or more series over a shared range for the overview,
// detail and multihost charts. series_key may be repeated or given as a
// comma-separated list; range is one of 1h, 3h, 6h, 24h, 7d, 1w, 30d or 1y and
// steps are chosen the same way as /api/v1/series unless step is provided.
func (a *API) Graph(w http.ResponseWriter, r *http.Request) {
	rt, ok := a.runtime(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	keys, ok := parseGraphKeys(w, q)
	if !ok {
		return
	}
	now := time.Now().UTC()
	from, to, err := parseGraphRange(q, now)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	step, ok := a.resolveStep(w, q, rt, keys, from, to, now)
	if !ok {
		return
	}
	metas, ok := a.lookupSeriesMany(w, r, keys)
	if !ok {
		return
	}
	probes := probeInfos(rt, keys)
	omitSmoke := q.Get("smoke") == "0"
	omitUptime := q.Get("uptime") == "0"
	compact := q.Get("compact") == "1"
	fields := q.Get("fields")
	if fields != "" && fields != "overlay" {
		writeAPIError(w, http.StatusBadRequest, "fields must be overlay")
		return
	}
	overlay := fields == "overlay"
	pointOpts := model.PointQueryOptions{
		OmitSmoke:   omitSmoke,
		OmitUptime:  omitUptime,
		OverlayOnly: overlay,
	}
	results := a.queryGraphPoints(r.Context(), metas, keys, from, to, step, pointOpts)
	defer a.releaseGraphResults(results)
	out, ok := a.buildGraphSeries(w, keys, metas, probes, results, omitSmoke || overlay, compact, overlay)
	if !ok {
		return
	}
	writeGraphJSON(w, from, to, step, out)
}

func parseGraphKeys(w http.ResponseWriter, q url.Values) ([]string, bool) {
	var keys []string
	seen := make(map[string]bool)
	for _, raw := range q["series_key"] {
		for _, key := range strings.Split(raw, ",") {
			key = strings.TrimSpace(key)
			if key == "" || len(key) > 128 {
				writeAPIError(w, http.StatusBadRequest, "invalid series_key")
				return nil, false
			}
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	if len(keys) == 0 {
		writeAPIError(w, http.StatusBadRequest, "series_key is required")
		return nil, false
	}
	if len(keys) > maxGraphSeries {
		writeAPIError(w, http.StatusBadRequest, "too many series_key values")
		return nil, false
	}
	return keys, true
}

func (a *API) lookupSeriesMany(w http.ResponseWriter, r *http.Request, keys []string) (map[string]model.SeriesMeta, bool) {
	metas, err := a.deps.Store.LookupSeriesMany(r.Context(), keys)
	if err != nil {
		a.deps.Logger.Error("lookup series batch", "err", err)
		writeAPIError(w, http.StatusInternalServerError, "failed to read series")
		return nil, false
	}
	for _, key := range keys {
		if _, ok := metas[key]; !ok {
			writeAPIError(w, http.StatusNotFound, "series not found")
			return nil, false
		}
	}
	return metas, true
}

type graphQueryResult struct {
	points        []model.Point
	totalSent     int64
	totalReceived int64
	scratch       *model.PointScratch
	err           error
}

// bufferedPointQueryStore is implemented by stores that can reuse caller
// buffers. Graph requests release those buffers after writing the response.
type bufferedPointQueryStore interface {
	QueryPointsForSeriesBuffered(ctx context.Context, meta model.SeriesMeta,
		from, to time.Time, step time.Duration, opts model.PointQueryOptions,
		scratch *model.PointScratch) (model.PointResult, error)
}

func (a *API) acquireGraphScratch() *model.PointScratch {
	select {
	case scratch := <-a.graphScratch:
		return scratch
	default:
		return &model.PointScratch{}
	}
}

func (a *API) releaseGraphScratch(scratch *model.PointScratch) {
	if scratch == nil {
		return
	}
	// Drop pointers from the previous response before pooling; otherwise a
	// low-frequency pool can retain smoke slices and other per-result memory
	// until the buffer is reused.
	clear(scratch.Points)
	scratch.Points = scratch.Points[:0]
	scratch.Values = scratch.Values[:0]
	select {
	case a.graphScratch <- scratch:
	default:
	}
}

func (a *API) releaseGraphResults(results []graphQueryResult) {
	for i := range results {
		if results[i].scratch != nil {
			a.releaseGraphScratch(results[i].scratch)
			results[i].scratch = nil
		}
	}
}

func (a *API) queryGraphPoints(ctx context.Context, metas map[string]model.SeriesMeta, keys []string,
	from, to time.Time, step time.Duration, pointOpts model.PointQueryOptions) []graphQueryResult {
	results := make([]graphQueryResult, len(keys))
	buffered, _ := a.deps.Store.(bufferedPointQueryStore)
	workers := runtime.GOMAXPROCS(0)
	// The store opens at most eight connections; more workers would only
	// queue for a connection instead of making progress.
	if workers > 8 {
		workers = 8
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
			var res model.PointResult
			var err error
			var scratch *model.PointScratch
			if buffered != nil {
				scratch = a.acquireGraphScratch()
				res, err = buffered.QueryPointsForSeriesBuffered(
					ctx, metas[keys[i]], from, to, step, pointOpts, scratch)
			} else {
				res, err = a.deps.Store.QueryPointsForSeries(
					ctx, metas[keys[i]], from, to, step, pointOpts)
			}
			results[i] = graphQueryResult{
				points:        res.Points,
				totalSent:     res.TotalSent,
				totalReceived: res.TotalReceived,
				scratch:       scratch,
				err:           err,
			}
		}(i)
	}
	wg.Wait()
	return results
}

func (a *API) buildGraphSeries(w http.ResponseWriter, keys []string, metas map[string]model.SeriesMeta,
	probes map[string]probeInfo, results []graphQueryResult,
	omitSmoke, compact, overlay bool) ([]graphSeries, bool) {
	out := make([]graphSeries, 0, len(keys))
	smokeValues := 0
	for i, key := range keys {
		if err := results[i].err; err != nil {
			a.writePointQueryError(w, err, false)
			return nil, false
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
	return out, true
}

func parseGraphRange(q url.Values, now time.Time) (time.Time, time.Time, error) {
	return graph.ParseRange(q.Get("from"), q.Get("to"), q.Get("range"), now)
}

func computeGraphStats(points []model.Point) graph.Stats {
	return graph.ComputeStats(points)
}

func windowLossPct(sent, received int64) *float64 {
	return graph.WindowLossPct(sent, received)
}
