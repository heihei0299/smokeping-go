package web

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

// SeriesView is a single active target/probe measurement with its latest
// round. It is used by both the HTML pages and the JSON API.
type SeriesView struct {
	Key             string     `json:"series_key"`
	ProbeName       string     `json:"probe_name"`
	ProbeType       string     `json:"probe_type"`
	AgentID         string     `json:"agent_id,omitempty"`
	Host            string     `json:"host"`
	Port            int        `json:"port,omitempty"`
	Mode            string     `json:"mode,omitempty"`
	HasData         bool       `json:"has_data"`
	Stale           bool       `json:"stale"`
	Firing          bool       `json:"firing"`
	StatusClass     string     `json:"status_class"`
	StatusLabel     string     `json:"status"`
	ErrorText       string     `json:"error_text,omitempty"`
	LastScheduledAt *time.Time `json:"last_scheduled_at,omitempty"`
	LastSeenAgo     string     `json:"-"`
	RTTMedianMS     *float64   `json:"rtt_median_ms,omitempty"`
	RTTAvgMS        *float64   `json:"rtt_avg_ms,omitempty"`
	RTTDisplay      string     `json:"-"`
	LossPct         *float64   `json:"loss_pct,omitempty"`
	LossDisplay     string     `json:"-"`
	Sent            int        `json:"sent,omitempty"`
	Received        int        `json:"received,omitempty"`
	Error           string     `json:"error,omitempty"`
}

// TargetView groups all configured probes for one target.
type TargetView struct {
	ID          string       `json:"id"`
	Title       string       `json:"title"`
	Group       string       `json:"group"`
	Host        string       `json:"host"`
	AgentID     string       `json:"agent_id,omitempty"`
	StatusClass string       `json:"status_class"`
	StatusLabel string       `json:"status"`
	Firing      bool         `json:"firing"`
	Stale       bool         `json:"stale"`
	Series      []SeriesView `json:"series"`
	// SeriesKeys is the comma-separated list of active series for the
	// overview mini graph.
	SeriesKeys string `json:"-"`
}

// GroupView is a display group of targets.
type GroupView struct {
	Name    string       `json:"name"`
	Targets []TargetView `json:"targets"`
}

// AlertRecord is an alert state joined with series metadata for display.
type AlertRecord struct {
	Rule         string             `json:"rule"`
	SeriesKey    string             `json:"series_key"`
	State        string             `json:"state"`
	FailCount    int                `json:"fail_count"`
	OKCount      int                `json:"ok_count"`
	Since        time.Time          `json:"since"`
	LastNotified *time.Time         `json:"last_notified,omitempty"`
	UpdatedAt    time.Time          `json:"updated_at"`
	Values       map[string]float64 `json:"values"`
	TargetID     string             `json:"target_id,omitempty"`
	TargetTitle  string             `json:"target_title,omitempty"`
	Group        string             `json:"group,omitempty"`
	ProbeName    string             `json:"probe_name,omitempty"`
	Host         string             `json:"host,omitempty"`
	AgentID      string             `json:"agent_id,omitempty"`
}

// NotificationRecord is the delivery state of one queued alert notification.
type NotificationRecord struct {
	ID            int64      `json:"id"`
	Notifier      string     `json:"notifier"`
	Event         string     `json:"event"`
	Status        string     `json:"status"`
	StatusClass   string     `json:"status_class"`
	StatusLabel   string     `json:"status_label"`
	Attempts      int        `json:"attempts"`
	LastError     string     `json:"last_error,omitempty"`
	CreatedAt     time.Time  `json:"created_at"`
	NextAttemptAt time.Time  `json:"next_attempt_at,omitempty"`
	DeliveredAt   *time.Time `json:"delivered_at,omitempty"`
}

type viewsCall struct {
	rt      *config.Runtime
	done    chan struct{}
	targets []TargetView
	groups  []GroupView
	err     error
}

// buildViewsShared coalesces concurrent home/targets/compare view loads for
// the same immutable runtime snapshot. It is a request-coalescing flight, not
// a TTL cache, so it never serves data older than a completed build.
func (s *Server) buildViewsShared(ctx context.Context, rt *config.Runtime) ([]TargetView, []GroupView, error) {
	s.viewsMu.Lock()
	if call := s.viewsFlight; call != nil && call.rt == rt {
		s.viewsMu.Unlock()
		select {
		case <-call.done:
			return call.targets, call.groups, call.err
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	call := &viewsCall{rt: rt, done: make(chan struct{})}
	s.viewsFlight = call
	s.viewsMu.Unlock()

	targets, groups, err := s.buildViews(ctx, rt)
	call.targets, call.groups, call.err = targets, groups, err
	s.viewsMu.Lock()
	if s.viewsFlight == call {
		s.viewsFlight = nil
	}
	close(call.done)
	s.viewsMu.Unlock()
	return targets, groups, err
}

func (s *Server) buildViews(ctx context.Context, rt *config.Runtime) ([]TargetView, []GroupView, error) {
	statuses, err := s.deps.Store.ListSeriesStatuses(ctx, false)
	if err != nil {
		return nil, nil, err
	}
	alerts, err := s.deps.Store.ListAlertStates(ctx)
	if err != nil {
		return nil, nil, err
	}
	latest, firing := indexSeriesState(statuses, alerts)
	now := time.Now().UTC()
	freshness := rt.Server.Freshness
	if freshness <= 0 {
		freshness = 10 * time.Minute
	}
	targets := make([]TargetView, 0, len(rt.Targets))
	groups := make(map[string][]TargetView)
	for _, target := range rt.Targets {
		tv := s.buildTargetView(rt, target, latest, firing, now, freshness)
		targets = append(targets, tv)
		groups[tv.Group] = append(groups[tv.Group], tv)
	}
	names := make([]string, 0, len(groups))
	for name := range groups {
		names = append(names, name)
	}
	sort.Strings(names)
	groupViews := make([]GroupView, 0, len(names))
	for _, name := range names {
		groupViews = append(groupViews, GroupView{Name: name, Targets: groups[name]})
	}
	return targets, groupViews, nil
}

func indexSeriesState(statuses []storage.SeriesStatus, alerts []storage.AlertState) (map[string]*model.Round, map[string]bool) {
	firing := make(map[string]bool, len(alerts))
	for _, st := range alerts {
		if st.State == "firing" {
			firing[st.SeriesKey] = true
		}
	}
	latest := make(map[string]*model.Round, len(statuses))
	for i := range statuses {
		latest[statuses[i].Meta.Key] = statuses[i].Latest
	}
	return latest, firing
}

func (s *Server) buildTargetView(rt *config.Runtime, target model.TargetSpec, latest map[string]*model.Round, firing map[string]bool, now time.Time, freshness time.Duration) TargetView {
	tv := TargetView{
		ID: target.ID, Title: target.Title, Group: target.Group,
		Host: target.Host, AgentID: target.Agent,
	}
	for _, pn := range target.Probes {
		probe, ok := rt.Probes[pn]
		if !ok {
			continue
		}
		a := model.AssignmentFor(target, probe)
		sv := SeriesView{
			Key: a.SeriesKey, ProbeName: pn, ProbeType: probe.Type,
			AgentID: target.Agent, Host: target.Host, Port: probe.Port,
			Mode: probe.Mode, Firing: firing[a.SeriesKey],
		}
		r := latest[a.SeriesKey]
		if r != nil {
			sv.HasData = true
			t := r.ScheduledAt.UTC()
			sv.LastScheduledAt = &t
			sv.Stale = now.Sub(t) > freshness
			sv.Sent = r.Sent
			sv.Received = r.Received
			sv.Error = r.Error
			sv.ErrorText = errorText(r.Error)
			loss := r.LossPct()
			sv.LossPct = &loss
			sv.LossDisplay = fmt.Sprintf("%.1f%%", loss)
			sv.LastSeenAgo = formatAge(now.Sub(t))
			if r.Received > 0 {
				med := r.RTTMedianUS / 1000
				avg := r.RTTAvgUS / 1000
				sv.RTTMedianMS = &med
				sv.RTTAvgMS = &avg
				sv.RTTDisplay = fmt.Sprintf("%.2f ms", med)
			} else {
				sv.RTTDisplay = "—"
			}
		} else {
			sv.Stale = true
			sv.RTTDisplay = "—"
			sv.LossDisplay = "—"
			sv.LastSeenAgo = "从未采集"
		}
		sv.StatusClass, sv.StatusLabel = seriesStatus(sv)
		tv.Series = append(tv.Series, sv)
		if tv.SeriesKeys != "" {
			tv.SeriesKeys += ","
		}
		tv.SeriesKeys += sv.Key
	}
	aggregateTargetStatus(&tv)
	return tv
}

func seriesStatus(sv SeriesView) (string, string) {
	switch {
	case sv.Firing:
		return "firing", "告警"
	case !sv.HasData:
		return "nodata", "无数据"
	case sv.Stale:
		return "stale", "数据过期"
	case sv.LossPct != nil && *sv.LossPct >= 100:
		return "down", "不可达"
	case sv.LossPct != nil && *sv.LossPct > 0:
		return "degraded", "部分丢包"
	default:
		return "ok", "正常"
	}
}

func aggregateTargetStatus(tv *TargetView) {
	tv.Firing = false
	anyFreshData := false
	anyData := false
	anyStale := false
	for _, sv := range tv.Series {
		if sv.Firing {
			tv.Firing = true
		}
		if sv.HasData {
			anyData = true
			if sv.Stale {
				anyStale = true
			} else {
				anyFreshData = true
			}
		}
	}
	tv.Stale = anyData && !anyFreshData
	switch {
	case tv.Firing:
		tv.StatusClass, tv.StatusLabel = "firing", "告警"
	case !anyData:
		tv.StatusClass, tv.StatusLabel = "nodata", "无数据"
	case !anyFreshData:
		tv.StatusClass, tv.StatusLabel = "stale", "数据过期"
	case anyStale:
		tv.StatusClass, tv.StatusLabel = "stale", "部分过期"
	default:
		tv.StatusClass, tv.StatusLabel = "ok", "正常"
	}
}

func errorText(code string) string {
	switch code {
	case model.ErrorDNS:
		return "DNS 解析失败"
	case model.ErrorTimeout:
		return "探测超时"
	case model.ErrorRefused:
		return "连接被拒绝"
	case model.ErrorICMP:
		return "网络不可达"
	default:
		return code
	}
}

func formatAge(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d 秒前", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟前", int(d/time.Minute))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时前", int(d/time.Hour))
	default:
		return fmt.Sprintf("%d 天前", int(d/(24*time.Hour)))
	}
}

func (s *Server) buildAlertRecords(ctx context.Context) ([]AlertRecord, error) {
	states, err := s.deps.Store.ListAlertStates(ctx)
	if err != nil {
		return nil, err
	}
	statuses, err := s.deps.Store.ListSeriesStatuses(ctx, true)
	if err != nil {
		return nil, err
	}
	meta := make(map[string]model.SeriesMeta, len(statuses))
	for _, st := range statuses {
		meta[st.Meta.Key] = st.Meta
	}
	return alertRecordsFromStates(states, meta), nil
}

func alertRecordsFromStates(states []storage.AlertState, meta map[string]model.SeriesMeta) []AlertRecord {
	out := make([]AlertRecord, 0, len(states))
	for _, st := range states {
		rec := AlertRecord{
			Rule: st.RuleName, SeriesKey: st.SeriesKey, State: st.State,
			FailCount: st.FailCount, OKCount: st.OKCount,
			Since: time.Unix(st.Since, 0).UTC(), UpdatedAt: time.Unix(st.UpdatedAt, 0).UTC(),
		}
		if st.LastNotified > 0 {
			t := time.Unix(st.LastNotified, 0).UTC()
			rec.LastNotified = &t
		}
		_ = json.Unmarshal([]byte(st.ValueJSON), &rec.Values)
		if rec.Values == nil {
			rec.Values = map[string]float64{}
		}
		if m, ok := meta[st.SeriesKey]; ok {
			rec.TargetID = m.TargetID
			rec.TargetTitle = m.TargetTitle
			rec.Group = m.Group
			rec.ProbeName = m.ProbeName
			rec.Host = m.Host
			rec.AgentID = m.AgentID
		}
		out = append(out, rec)
	}
	return out
}

// buildTargetPageView loads only the selected target's series and alert
// state. The home and compare pages still need deployment-wide views, but a
// detail page must not scan every series just to pick one target.
func (s *Server) buildTargetPageView(ctx context.Context, rt *config.Runtime, target model.TargetSpec) (TargetView, []AlertRecord, error) {
	statuses, err := s.deps.Store.ListSeriesStatusesForTarget(ctx, target.ID, false)
	if err != nil {
		return TargetView{}, nil, err
	}
	keys := make([]string, 0, len(statuses))
	meta := make(map[string]model.SeriesMeta, len(statuses))
	for i := range statuses {
		keys = append(keys, statuses[i].Meta.Key)
		meta[statuses[i].Meta.Key] = statuses[i].Meta
	}
	states, err := s.deps.Store.ListAlertStatesForSeries(ctx, keys)
	if err != nil {
		return TargetView{}, nil, err
	}
	latest := make(map[string]*model.Round, len(statuses))
	for i := range statuses {
		latest[statuses[i].Meta.Key] = statuses[i].Latest
	}
	firing := make(map[string]bool, len(states))
	for _, st := range states {
		if st.State == "firing" {
			firing[st.SeriesKey] = true
		}
	}
	now := time.Now().UTC()
	freshness := rt.Server.Freshness
	if freshness <= 0 {
		freshness = 10 * time.Minute
	}
	tv := s.buildTargetView(rt, target, latest, firing, now, freshness)
	return tv, alertRecordsFromStates(states, meta), nil
}

func alertFiringCount(states []storage.AlertState) int {
	n := 0
	for _, st := range states {
		if st.State == "firing" {
			n++
		}
	}
	return n
}

func (s *Server) buildNotifications(ctx context.Context) ([]NotificationRecord, error) {
	rows, err := s.deps.Store.ListOutbox(ctx, 50)
	if err != nil {
		return nil, err
	}
	out := make([]NotificationRecord, 0, len(rows))
	for _, row := range rows {
		rec := NotificationRecord{
			ID: row.ID, Notifier: row.Notifier, Event: row.Event,
			Status: row.Status, Attempts: row.Attempts, LastError: row.LastError,
			CreatedAt: row.CreatedAt, NextAttemptAt: row.NextAttemptAt,
		}
		switch row.Status {
		case "delivered":
			rec.StatusClass, rec.StatusLabel = "ok", "已发送"
			t := row.DeliveredAt
			rec.DeliveredAt = &t
		case "failed":
			rec.StatusClass, rec.StatusLabel = "down", "永久失败"
		default:
			rec.StatusClass, rec.StatusLabel = "degraded", "待发送/重试"
		}
		out = append(out, rec)
	}
	return out, nil
}
