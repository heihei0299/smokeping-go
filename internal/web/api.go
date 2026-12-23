package web

import (
	"errors"
	"net/http"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

func (s *Server) handleAPITargets(w http.ResponseWriter, r *http.Request) {
	rt, ok := s.withRuntime(w)
	if !ok {
		return
	}
	targets, _, err := s.buildViews(r.Context(), rt)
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
		step = autoStep(rt.Storage, from, to, now)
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
	res, err := s.deps.Store.QueryPoints(r.Context(), key, from, to, step)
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
	for i := range rt.Assignments {
		if rt.Assignments[i].SeriesKey == key {
			intervalSeconds = int64(rt.Assignments[i].Probe.Interval / time.Second)
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"series":           meta,
		"from":             res.From,
		"to":               res.To,
		"step_seconds":     int64(res.Step / time.Second),
		"interval_seconds": intervalSeconds,
		"unit":             "ms",
		"points":           res.Points,
	})
}

func autoStep(storageCfg config.StorageConfig, from, to, now time.Time) time.Duration {
	raw, r5 := storageCfg.Raw, storageCfg.Rollup5m
	minRes := time.Second
	if from.Before(now.Add(-raw).Add(5 * time.Minute)) {
		minRes = 5 * time.Minute
	}
	if from.Before(now.Add(-r5).Add(5 * time.Minute)) {
		minRes = time.Hour
	}
	rangeSec := int64(to.Sub(from) / time.Second)
	if rangeSec < 1 {
		rangeSec = 1
	}
	const targetPoints = int64(600)
	stepSec := (rangeSec + targetPoints - 1) / targetPoints
	if stepSec < 1 {
		stepSec = 1
	}
	minSec := int64(minRes / time.Second)
	if stepSec < minSec {
		stepSec = minSec
	}
	if rem := stepSec % minSec; rem != 0 {
		stepSec += minSec - rem
	}
	return time.Duration(stepSec) * time.Second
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
