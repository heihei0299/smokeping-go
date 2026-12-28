// Package views builds the SSR view models shared by the HTML page shells and
// the JSON API from the read-only configuration snapshot and store.
package views

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
	"github.com/heihei0299/smokeping-go/internal/web/contract"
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

// DetailRangeView is one configured detail-graph time tier. The browser
// fetches each tier independently from /api/v1/graph.
type DetailRangeView struct {
	Description  string `json:"description"`
	RangeSeconds int64  `json:"range_seconds"`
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
	rt      *contract.Snapshot
	done    chan struct{}
	targets []TargetView
	groups  []GroupView
	err     error
}

// Builder loads view models from the store. It owns the request-coalescing
// flight so concurrent page and API loads for one configuration snapshot share
// a single store read, and a bounded read cache keyed by the store's data
// revision so repeated views of the same snapshot do not hit the store again.
// Derived views are still built per request, so freshness-based fields are
// evaluated against the request time.
type Builder struct {
	store  contract.QueryStore
	mu     sync.Mutex
	flight *viewsCall

	inputMu     sync.Mutex
	statuses    []cachedStatuses
	alerts      cachedAlerts
	hasAlerts   bool
	targetCache map[string]cachedTargetInputs
}

const (
	// maxStatusCacheEntries bounds the cached status reads one Builder keeps.
	// A page load needs one bulk read; the rest cover includeRetired and
	// recently requested target-scoped reads.
	maxStatusCacheEntries = 32
	// maxTargetCacheEntries bounds cached per-target status/alert input pairs.
	maxTargetCacheEntries = 64
)

// revisionedStore is implemented by stores that publish a read-visible data
// revision. The second result is false when the store is not open for reads;
// stores without the method (test doubles) bypass the cache as well.
type revisionedStore interface {
	ReadRevision() (uint64, bool)
}

func storeRevision(store contract.QueryStore) (uint64, bool) {
	r, ok := store.(revisionedStore)
	if !ok {
		return 0, false
	}
	return r.ReadRevision()
}

type statusCacheKey struct {
	revision       uint64
	includeRetired bool
	targetID       string
}

type cachedStatuses struct {
	key      statusCacheKey
	statuses []model.SeriesStatus
}

type cachedAlerts struct {
	revision uint64
	alerts   []model.AlertState
}

type cachedTargetInputs struct {
	revision uint64
	statuses []model.SeriesStatus
	alerts   []model.AlertState
}

// New returns a Builder reading from store.
func New(store contract.QueryStore) *Builder {
	return &Builder{store: store}
}

// SharedViews coalesces concurrent home/targets/compare view loads for the
// same immutable configuration snapshot. The flight itself is not a TTL cache:
// sequential calls rebuild from the revision-keyed read cache, so they never
// serve data from before a committed store change.
func (b *Builder) SharedViews(ctx context.Context, rt *contract.Snapshot) ([]TargetView, []GroupView, error) {
	b.mu.Lock()
	if call := b.flight; call != nil && call.rt == rt {
		b.mu.Unlock()
		select {
		case <-call.done:
			return call.targets, call.groups, call.err
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	call := &viewsCall{rt: rt, done: make(chan struct{})}
	b.flight = call
	b.mu.Unlock()

	targets, groups, err := b.buildViews(ctx, rt)
	call.targets, call.groups, call.err = targets, groups, err
	b.mu.Lock()
	if b.flight == call {
		b.flight = nil
	}
	close(call.done)
	b.mu.Unlock()
	return targets, groups, err
}

// seriesStatuses reads statuses through the revision-keyed cache. The cached
// slices are shared between requests and must be treated as read-only.
func (b *Builder) seriesStatuses(ctx context.Context, includeRetired bool, targetID string) ([]model.SeriesStatus, error) {
	rev, cached := storeRevision(b.store)
	key := statusCacheKey{revision: rev, includeRetired: includeRetired, targetID: targetID}
	if cached {
		b.inputMu.Lock()
		for i := range b.statuses {
			if b.statuses[i].key == key {
				statuses := b.statuses[i].statuses
				b.inputMu.Unlock()
				return statuses, nil
			}
		}
		b.inputMu.Unlock()
	}
	var (
		statuses []model.SeriesStatus
		err      error
	)
	if targetID == "" {
		statuses, err = b.store.ListSeriesStatuses(ctx, includeRetired)
	} else {
		statuses, err = b.store.ListSeriesStatusesForTarget(ctx, targetID, includeRetired)
	}
	if err != nil {
		return nil, err
	}
	if cached {
		b.inputMu.Lock()
		// Keep only entries of the current revision so the cache follows the
		// live snapshot instead of accumulating stale revisions.
		kept := b.statuses[:0]
		for _, entry := range b.statuses {
			if entry.key.revision == rev {
				kept = append(kept, entry)
			}
		}
		b.statuses = kept
		if len(b.statuses) >= maxStatusCacheEntries {
			b.statuses = b.statuses[1:]
		}
		b.statuses = append(b.statuses, cachedStatuses{key: key, statuses: statuses})
		b.inputMu.Unlock()
	}
	return statuses, nil
}

// alertStates reads every alert state through the revision-keyed cache.
func (b *Builder) alertStates(ctx context.Context) ([]model.AlertState, error) {
	rev, cached := storeRevision(b.store)
	if cached {
		b.inputMu.Lock()
		if b.hasAlerts && b.alerts.revision == rev {
			alerts := b.alerts.alerts
			b.inputMu.Unlock()
			return alerts, nil
		}
		b.inputMu.Unlock()
	}
	alerts, err := b.store.ListAlertStates(ctx)
	if err != nil {
		return nil, err
	}
	if cached {
		b.inputMu.Lock()
		b.alerts = cachedAlerts{revision: rev, alerts: alerts}
		b.hasAlerts = true
		b.inputMu.Unlock()
	}
	return alerts, nil
}

// targetInputs reads one target's series statuses and alert states through
// the bounded revision-keyed target cache.
func (b *Builder) targetInputs(ctx context.Context, targetID string) ([]model.SeriesStatus, []model.AlertState, error) {
	rev, cached := storeRevision(b.store)
	if cached {
		b.inputMu.Lock()
		entry, found := b.targetCache[targetID]
		b.inputMu.Unlock()
		if found && entry.revision == rev {
			return entry.statuses, entry.alerts, nil
		}
	}
	statuses, err := b.store.ListSeriesStatusesForTarget(ctx, targetID, false)
	if err != nil {
		return nil, nil, err
	}
	keys := make([]string, 0, len(statuses))
	for i := range statuses {
		keys = append(keys, statuses[i].Meta.Key)
	}
	alerts, err := b.store.ListAlertStatesForSeries(ctx, keys)
	if err != nil {
		return nil, nil, err
	}
	if cached {
		b.inputMu.Lock()
		if b.targetCache == nil {
			b.targetCache = make(map[string]cachedTargetInputs)
		}
		if _, exists := b.targetCache[targetID]; !exists && len(b.targetCache) >= maxTargetCacheEntries {
			for id, entry := range b.targetCache {
				if entry.revision != rev {
					delete(b.targetCache, id)
				}
			}
			if len(b.targetCache) >= maxTargetCacheEntries {
				clear(b.targetCache)
			}
		}
		b.targetCache[targetID] = cachedTargetInputs{revision: rev, statuses: statuses, alerts: alerts}
		b.inputMu.Unlock()
	}
	return statuses, alerts, nil
}

func (b *Builder) buildViews(ctx context.Context, rt *contract.Snapshot) ([]TargetView, []GroupView, error) {
	statuses, err := b.seriesStatuses(ctx, false, "")
	if err != nil {
		return nil, nil, err
	}
	alerts, err := b.alertStates(ctx)
	if err != nil {
		return nil, nil, err
	}
	latest, firing := indexSeriesState(statuses, alerts)
	now := time.Now().UTC()
	// config.compile always keeps Freshness within 30s-24h, so it needs no
	// default here.
	freshness := rt.Server.Freshness
	targets := make([]TargetView, 0, len(rt.Targets))
	groups := make(map[string][]TargetView)
	for _, target := range rt.Targets {
		tv := b.buildTargetView(rt, target, latest, firing, now, freshness)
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

// latestObservation is the latest stored observation of a series together with
// whether it is a rollup bucket aggregate rather than a raw round.
type latestObservation struct {
	round     *model.Round
	aggregate bool
}

func indexSeriesState(statuses []model.SeriesStatus, alerts []model.AlertState) (map[string]latestObservation, map[string]bool) {
	firing := make(map[string]bool, len(alerts))
	for _, st := range alerts {
		if st.State == model.AlertStateFiring {
			firing[st.SeriesKey] = true
		}
	}
	latest := make(map[string]latestObservation, len(statuses))
	for i := range statuses {
		latest[statuses[i].Meta.Key] = latestObservation{
			round:     statuses[i].Latest,
			aggregate: statuses[i].LatestAggregate,
		}
	}
	return latest, firing
}

func (b *Builder) buildTargetView(rt *contract.Snapshot, target model.TargetSpec, latest map[string]latestObservation, firing map[string]bool, now time.Time, freshness time.Duration) TargetView {
	tv := TargetView{
		ID: target.ID, Title: target.Title, Group: target.Group,
		Host: target.Host, AgentID: target.Agent,
		Series: make([]SeriesView, 0, len(target.Probes)),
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
		obs := latest[a.SeriesKey]
		r := obs.round
		if r != nil {
			sv.HasData = true
			t := r.ScheduledAt.UTC()
			sv.LastScheduledAt = &t
			if obs.aggregate {
				// Latest is a rollup bucket aggregate: it has no single-round
				// sent/received, loss, RTT or error semantics. The bucket
				// boundary stays in LastScheduledAt because the API field set
				// is frozen and an absent timestamp renders as "never
				// collected"; the stale status and summary label mark it as
				// an aggregate.
				sv.Stale = true
				sv.RTTDisplay = "—"
				sv.LossDisplay = "—"
				sv.LastSeenAgo = "仅汇总数据"
			} else {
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
			}
		} else {
			sv.Stale = true
			sv.RTTDisplay = "—"
			sv.LossDisplay = "—"
			sv.LastSeenAgo = "从未采集"
		}
		sv.StatusClass, sv.StatusLabel = seriesStatus(sv, obs.aggregate)
		tv.Series = append(tv.Series, sv)
		if tv.SeriesKeys != "" {
			tv.SeriesKeys += ","
		}
		tv.SeriesKeys += sv.Key
	}
	aggregateTargetStatus(&tv)
	return tv
}

func seriesStatus(sv SeriesView, aggregate bool) (string, string) {
	switch {
	case sv.Firing:
		return "firing", "告警"
	case !sv.HasData:
		return "nodata", "无数据"
	case aggregate:
		return "stale", "汇总数据"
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

// AlertRecords loads alert states joined with series metadata.
func (b *Builder) AlertRecords(ctx context.Context) ([]AlertRecord, error) {
	states, err := b.alertStates(ctx)
	if err != nil {
		return nil, err
	}
	statuses, err := b.seriesStatuses(ctx, true, "")
	if err != nil {
		return nil, err
	}
	meta := make(map[string]model.SeriesMeta, len(statuses))
	for _, st := range statuses {
		meta[st.Meta.Key] = st.Meta
	}
	return alertRecordsFromStates(states, meta), nil
}

func alertRecordsFromStates(states []model.AlertState, meta map[string]model.SeriesMeta) []AlertRecord {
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

// TargetPageView loads only the selected target's series and alert state.
// The home and compare pages still need deployment-wide views, but a detail
// page must not scan every series just to pick one target.
func (b *Builder) TargetPageView(ctx context.Context, rt *contract.Snapshot, target model.TargetSpec) (TargetView, []AlertRecord, error) {
	statuses, states, err := b.targetInputs(ctx, target.ID)
	if err != nil {
		return TargetView{}, nil, err
	}
	meta := make(map[string]model.SeriesMeta, len(statuses))
	for i := range statuses {
		meta[statuses[i].Meta.Key] = statuses[i].Meta
	}
	latest := make(map[string]latestObservation, len(statuses))
	for i := range statuses {
		latest[statuses[i].Meta.Key] = latestObservation{
			round:     statuses[i].Latest,
			aggregate: statuses[i].LatestAggregate,
		}
	}
	firing := make(map[string]bool, len(states))
	for _, st := range states {
		if st.State == model.AlertStateFiring {
			firing[st.SeriesKey] = true
		}
	}
	now := time.Now().UTC()
	// config.compile always keeps Freshness within 30s-24h, so it needs no
	// default here.
	freshness := rt.Server.Freshness
	tv := b.buildTargetView(rt, target, latest, firing, now, freshness)
	return tv, alertRecordsFromStates(states, meta), nil
}

// Notifications loads the queued alert notifications for display.
func (b *Builder) Notifications(ctx context.Context) ([]NotificationRecord, error) {
	rows, err := b.store.ListOutbox(ctx, 50)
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
		case model.OutboxStatusDelivered:
			rec.StatusClass, rec.StatusLabel = "ok", "已发送"
			t := row.DeliveredAt
			rec.DeliveredAt = &t
		case model.OutboxStatusFailed:
			rec.StatusClass, rec.StatusLabel = "down", "永久失败"
		default:
			rec.StatusClass, rec.StatusLabel = "degraded", "待发送/重试"
		}
		out = append(out, rec)
	}
	return out, nil
}

// DetailRanges returns the configured detail-graph time tiers, falling back to
// the default presentation when none are configured.
func DetailRanges(rt *contract.Snapshot) []DetailRangeView {
	ranges := rt.Presentation.Detail.Ranges
	if len(ranges) == 0 {
		ranges = settings.DefaultPresentation().Detail.Ranges
	}
	out := make([]DetailRangeView, 0, len(ranges))
	for _, row := range ranges {
		out = append(out, DetailRangeView{
			Description:  row.Description,
			RangeSeconds: int64(row.Range / time.Second),
		})
	}
	return out
}
