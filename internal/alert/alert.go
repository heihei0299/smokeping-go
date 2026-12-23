// Package alert evaluates alert rules against persisted measurement rounds and
// records state transitions plus notification outbox entries atomically.
package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/storage"
)

const (
	StateOK      = "ok"
	StateFiring  = "firing"
	EventFiring  = "firing"
	EventResolve = "resolved"
)

// Payload is the JSON body delivered to webhooks and rendered into mail.
type Payload struct {
	Event       string             `json:"event"`
	Rule        string             `json:"rule"`
	SeriesKey   string             `json:"series_key"`
	TargetID    string             `json:"target_id"`
	TargetTitle string             `json:"target_title"`
	Group       string             `json:"group"`
	Probe       string             `json:"probe"`
	ProbeType   string             `json:"probe_type"`
	AgentID     string             `json:"agent_id,omitempty"`
	Host        string             `json:"host"`
	ScheduledAt time.Time          `json:"scheduled_at"`
	ObservedAt  time.Time          `json:"observed_at"`
	Sent        int                `json:"sent"`
	Received    int                `json:"received"`
	LossPct     float64            `json:"loss_pct"`
	Values      map[string]float64 `json:"values"`
	Link        string             `json:"link,omitempty"`
	Text        string             `json:"text"`
}

// Engine serializes state evaluation per rule/series.
type Engine struct {
	store  *storage.Store
	logger *slog.Logger
	mu     sync.Mutex
	now    func() time.Time
}

// New creates an alert engine over an already opened store.
func New(store *storage.Store, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		store:  store,
		logger: logger,
		now:    func() time.Time { return time.Now().UTC() },
	}
}

// SetClock replaces the clock for deterministic tests.
func (e *Engine) SetClock(now func() time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.now = now
}

// Evaluate advances all matching rules for one newly inserted round. It is
// safe to call late or duplicate rounds; freshness and state suppress both.
func (e *Engine) Evaluate(ctx context.Context, rt *config.Runtime, meta model.SeriesMeta, round model.Round) error {
	if rt == nil {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.now().UTC()
	freshSince := now.Add(-rt.Server.Freshness)
	if round.ScheduledAt.Before(freshSince) {
		return nil
	}
	values := metricValues(round)
	loss := round.LossPct()
	for i := range rt.Alerts {
		rule := rt.Alerts[i]
		if !ruleMatches(rule, meta) {
			continue
		}
		failing, complete := evalConditions(rule.Conditions, values)
		if !complete {
			// A rule whose referenced metric does not exist in this round
			// (for example RTT during 100% loss) holds its prior state rather
			// than treating missing data as recovery.
			continue
		}
		if err := e.apply(ctx, rt, rule, meta, round, failing, values, loss, now); err != nil {
			return err
		}
	}
	return nil
}

func metricValues(r model.Round) map[string]float64 {
	v := map[string]float64{"loss_pct": r.LossPct()}
	if r.Received > 0 {
		v["rtt_median_ms"] = r.RTTMedianUS / 1000
		v["rtt_avg_ms"] = r.RTTAvgUS / 1000
		v["rtt_max_ms"] = r.RTTMaxUS / 1000
		v["rtt_stddev_ms"] = r.RTTStddevUS / 1000
	}
	return v
}

func evalConditions(conditions []config.Condition, values map[string]float64) (failing, complete bool) {
	for _, c := range conditions {
		v, ok := values[c.Field]
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return false, false
		}
		if !compare(v, c.Op, c.Value) {
			return false, true
		}
	}
	return true, true
}

func compare(v float64, op string, target float64) bool {
	switch op {
	case "gt":
		return v > target
	case "gte":
		return v >= target
	case "lt":
		return v < target
	case "lte":
		return v <= target
	case "eq":
		return v == target
	case "ne":
		return v != target
	default:
		return false
	}
}

func ruleMatches(rule config.AlertRule, meta model.SeriesMeta) bool {
	if len(rule.On.Groups) > 0 && !matchesAny(rule.On.Groups, meta.Group) {
		return false
	}
	if len(rule.On.Targets) > 0 && !matchesAny(rule.On.Targets, meta.TargetID) {
		return false
	}
	if len(rule.On.Probes) > 0 && !matchesAny(rule.On.Probes, meta.ProbeName) {
		return false
	}
	return true
}

func matchesAny(patterns []string, value string) bool {
	for _, p := range patterns {
		if ok, err := path.Match(p, value); err == nil && ok {
			return true
		}
	}
	return false
}

func (e *Engine) apply(ctx context.Context, rt *config.Runtime, rule config.AlertRule, meta model.SeriesMeta, round model.Round, failing bool, values map[string]float64, loss float64, now time.Time) error {
	prev, err := e.store.GetAlertState(ctx, rule.Name, meta.Key)
	if err != nil {
		return err
	}
	st := storage.AlertState{
		RuleName:  rule.Name,
		SeriesKey: meta.Key,
		State:     StateOK,
		Since:     now.Unix(),
		UpdatedAt: now.Unix(),
	}
	if prev != nil {
		st = *prev
	}

	oldState, oldFail, oldOK := st.State, st.FailCount, st.OKCount
	event := ""
	notify := false

	if failing {
		st.FailCount++
		if st.FailCount > 1_000_000 {
			st.FailCount = 1_000_000
		}
		st.OKCount = 0
		switch {
		case st.State != StateFiring:
			if st.FailCount >= rule.For {
				st.State = StateFiring
				st.Since = now.Unix()
				event = EventFiring
				notify = true
			} else {
				st.State = StateOK
			}
		default:
			if rule.Repeat > 0 && (st.LastNotified == 0 || now.Sub(time.Unix(st.LastNotified, 0).UTC()) >= rule.Repeat) {
				event = EventFiring
				notify = true
			}
		}
	} else {
		st.FailCount = 0
		if st.State == StateFiring {
			st.OKCount++
			if st.OKCount >= rule.ClearFor {
				st.State = StateOK
				st.OKCount = 0
				st.Since = now.Unix()
				event = EventResolve
				notify = true
			}
		} else {
			st.State = StateOK
			st.OKCount = 0
			if prev == nil || prev.Since == 0 {
				st.Since = now.Unix()
			}
		}
	}

	valJSON, err := json.Marshal(values)
	if err != nil {
		return fmt.Errorf("alert: encode values: %w", err)
	}
	st.ValueJSON = string(valJSON)
	st.UpdatedAt = now.Unix()

	changed := prev == nil || oldState != st.State || oldFail != st.FailCount ||
		oldOK != st.OKCount || notify || prev.ValueJSON != st.ValueJSON
	if !changed {
		return nil
	}
	if !notify && prev == nil && !failing {
		// First healthy observation with no prior state has no hysteresis
		// information worth persisting.
		return nil
	}

	var msgs []storage.OutboxMessage
	if notify && event != "" {
		payload := buildPayload(rt, rule, meta, round, event, values, loss, now)
		body, err := json.Marshal(payload)
		if err != nil {
			return fmt.Errorf("alert: encode payload: %w", err)
		}
		for _, notifier := range rule.Notify {
			dedupeParts := []string{rule.Name, meta.Key, event, fmt.Sprintf("%d", round.ScheduledAt.Unix())}
			if event == EventFiring && prev != nil && prev.State == StateFiring {
				dedupeParts = []string{rule.Name, meta.Key, event, fmt.Sprintf("repeat-%d", now.Unix())}
			}
			dedupeParts = append(dedupeParts, notifier)
			msgs = append(msgs, storage.OutboxMessage{
				DedupeKey: strings.Join(dedupeParts, "|"),
				Notifier:  notifier,
				Event:     event,
				Payload:   string(body),
				CreatedAt: now.Unix(),
			})
		}
		st.LastNotified = now.Unix()
	}
	if err := e.store.SaveAlertStateAndOutbox(ctx, st, msgs); err != nil {
		return err
	}
	e.logger.Info("alert state transition", "rule", rule.Name, "target", meta.TargetID,
		"probe", meta.ProbeName, "series", meta.Key, "from", oldState, "to", st.State, "event", event)
	return nil
}

func buildPayload(rt *config.Runtime, rule config.AlertRule, meta model.SeriesMeta, round model.Round, event string, values map[string]float64, loss float64, now time.Time) Payload {
	link := ""
	if rt.Server.BaseURL != "" {
		link = strings.TrimRight(rt.Server.BaseURL, "/") + "/target/" + url.PathEscape(meta.TargetID) +
			"?probe=" + url.QueryEscape(meta.ProbeName)
	}
	title := meta.TargetTitle
	if title == "" {
		title = meta.TargetID
	}
	p := Payload{
		Event: event, Rule: rule.Name, SeriesKey: meta.Key, TargetID: meta.TargetID,
		TargetTitle: title, Group: meta.Group, Probe: meta.ProbeName,
		ProbeType: meta.ProbeType, AgentID: meta.AgentID, Host: meta.Host,
		ScheduledAt: round.ScheduledAt.UTC(), ObservedAt: now.UTC(),
		Sent: round.Sent, Received: round.Received, LossPct: loss,
		Values: values, Link: link,
	}
	if round.Received > 0 {
		p.Text = fmt.Sprintf("[%s] alert %s for %s (%s) probe %s: loss %.1f%%, rtt median %.2f ms, avg %.2f ms, max %.2f ms at %s",
			strings.ToUpper(event), rule.Name, title, meta.Host, meta.ProbeName, loss,
			round.RTTMedianUS/1000, round.RTTAvgUS/1000, round.RTTMaxUS/1000,
			round.ScheduledAt.UTC().Format(time.RFC3339))
	} else {
		p.Text = fmt.Sprintf("[%s] alert %s for %s (%s) probe %s: loss %.1f%% at %s",
			strings.ToUpper(event), rule.Name, title, meta.Host, meta.ProbeName, loss,
			round.ScheduledAt.UTC().Format(time.RFC3339))
	}
	if link != "" {
		p.Text += " " + link
	}
	return p
}

// SortedValues is a helper for deterministic display in logs and tests.
func SortedValues(values map[string]float64) []string {
	keys := make([]string, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
