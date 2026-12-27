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
	"sync/atomic"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

const (
	StateOK      = model.AlertStateOK
	StateFiring  = model.AlertStateFiring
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

// Store is the storage surface used by the alert engine: watermark and
// current state reads plus the atomic evaluation commit.
type Store interface {
	GetAlertWatermark(ctx context.Context, rule, seriesKey string) (int64, error)
	GetAlertState(ctx context.Context, rule, key string) (*model.AlertState, error)
	SaveAlertEvaluation(ctx context.Context, rule, seriesKey string, scheduledAt int64, st *model.AlertState, msgs []model.OutboxMessage) (bool, error)
}

// Config is the read-only alert configuration view: the compiled rules and
// the server settings that shape payload links and freshness checks.
type Config struct {
	Alerts []settings.AlertRule
	Server settings.ServerConfig
}

// Engine serializes state evaluation per rule/series.
type Engine struct {
	store             Store
	logger            *slog.Logger
	mu                sync.Mutex
	now               func() time.Time
	skippedOutOfOrder atomic.Uint64
}

// New creates an alert engine over an already opened store.
func New(store Store, logger *slog.Logger) *Engine {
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

// SkippedOutOfOrder reports how many rule evaluations were skipped because
// the round was at or before the rule/series watermark. Such rounds are
// neither evaluated nor able to emit a notification.
func (e *Engine) SkippedOutOfOrder() uint64 {
	return e.skippedOutOfOrder.Load()
}

type queuedEvaluationKey struct{}

// WithQueuedEvaluation marks ctx as evaluating a round that was already
// admitted to the durable alert queue. Freshness is an admission policy:
// once queued, retries and startup compensation must evaluate the round even
// when the wall clock has moved beyond the configured freshness window.
func WithQueuedEvaluation(ctx context.Context) context.Context {
	return context.WithValue(ctx, queuedEvaluationKey{}, true)
}

func isQueuedEvaluation(ctx context.Context) bool {
	v, _ := ctx.Value(queuedEvaluationKey{}).(bool)
	return v
}

// EvaluateQueued evaluates a round already admitted to the durable queue,
// bypassing the wall-clock freshness check that Evaluate applies to newly
// submitted rounds.
func (e *Engine) EvaluateQueued(ctx context.Context, cfg Config, meta model.SeriesMeta, round model.Round) error {
	return e.Evaluate(WithQueuedEvaluation(ctx), cfg, meta, round)
}

// Evaluate advances all matching rules for one newly inserted round. It is
// safe to call late or duplicate rounds; freshness and state suppress both.
// Rounds delivered through the durable queue must use WithQueuedEvaluation or
// EvaluateQueued so freshness is not re-applied to retries.
func (e *Engine) Evaluate(ctx context.Context, cfg Config, meta model.SeriesMeta, round model.Round) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	now := e.now().UTC()
	if !isQueuedEvaluation(ctx) {
		freshSince := now.Add(-cfg.Server.Freshness)
		if round.ScheduledAt.Before(freshSince) {
			return nil
		}
	}
	loss := round.LossPct()
	scheduledAt := round.ScheduledAt.Unix()
	var values map[string]float64
	for i := range cfg.Alerts {
		rule := cfg.Alerts[i]
		if !ruleMatches(rule, meta) {
			continue
		}
		if values == nil {
			values = metricValues(round)
		}
		watermark, err := e.store.GetAlertWatermark(ctx, rule.Name, meta.Key)
		if err != nil {
			return err
		}
		if watermark > 0 && scheduledAt <= watermark {
			// Never let a late or out-of-order round move state backwards.
			// The round is skipped entirely: not evaluated, no notification.
			e.skippedOutOfOrder.Add(1)
			continue
		}
		failing, complete := evalConditions(rule.Conditions, values)
		if !complete {
			// A rule whose referenced metric does not exist in this round
			// (for example RTT during 100% loss) holds its prior state rather
			// than treating missing data as recovery. The watermark still
			// advances so the round is not evaluated twice.
			if _, err := e.store.SaveAlertEvaluation(ctx, rule.Name, meta.Key, scheduledAt, nil, nil); err != nil {
				return err
			}
			continue
		}
		if err := e.apply(ctx, cfg, rule, meta, round, failing, values, loss, now); err != nil {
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

func evalConditions(conditions []settings.Condition, values map[string]float64) (failing, complete bool) {
	failing = true
	for _, c := range conditions {
		v, ok := values[c.Field]
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
			return false, false
		}
		if !compare(v, c.Op, c.Value) {
			failing = false
		}
	}
	return failing, true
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

func ruleMatches(rule settings.AlertRule, meta model.SeriesMeta) bool {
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

func (e *Engine) apply(ctx context.Context, cfg Config, rule settings.AlertRule, meta model.SeriesMeta, round model.Round, failing bool, values map[string]float64, loss float64, now time.Time) error {
	prev, err := e.store.GetAlertState(ctx, rule.Name, meta.Key)
	if err != nil {
		return err
	}
	st := model.AlertState{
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
	event, notify := advanceAlertState(&st, prev, rule, failing, now)

	valJSON, err := json.Marshal(values)
	if err != nil {
		return fmt.Errorf("alert: encode values: %w", err)
	}
	st.ValueJSON = string(valJSON)
	st.UpdatedAt = now.Unix()

	changed := prev == nil || oldState != st.State || oldFail != st.FailCount ||
		oldOK != st.OKCount || notify || prev.ValueJSON != st.ValueJSON
	persist := changed
	if !notify && prev == nil && !failing {
		// First healthy observation with no prior state has no hysteresis
		// information worth persisting, but the round was evaluated.
		persist = false
	}
	if !persist {
		if _, err := e.store.SaveAlertEvaluation(ctx, rule.Name, meta.Key, round.ScheduledAt.Unix(), nil, nil); err != nil {
			return err
		}
		return nil
	}

	var msgs []model.OutboxMessage
	if notify && event != "" {
		payload := buildPayload(cfg, rule, meta, round, event, values, loss, now)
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
			msgs = append(msgs, model.OutboxMessage{
				DedupeKey: strings.Join(dedupeParts, "|"),
				Notifier:  notifier,
				Event:     event,
				Payload:   string(body),
				CreatedAt: now.Unix(),
			})
		}
		st.LastNotified = now.Unix()
	}
	applied, err := e.store.SaveAlertEvaluation(ctx, rule.Name, meta.Key, round.ScheduledAt.Unix(), &st, msgs)
	if err != nil {
		return err
	}
	if !applied {
		e.logger.Info("alert evaluation skipped by watermark", "rule", rule.Name,
			"series", meta.Key, "scheduled_at", round.ScheduledAt)
		return nil
	}
	// Count and value updates happen on every round while a rule stays in the
	// same state; only log when the state actually changes or an event is
	// emitted, otherwise a sustained alert would emit one INFO line per round.
	if oldState != st.State || event != "" {
		e.logger.Info("alert state transition", "rule", rule.Name, "target", meta.TargetID,
			"probe", meta.ProbeName, "series", meta.Key, "from", oldState, "to", st.State, "event", event)
	}
	return nil
}

func advanceAlertState(st, prev *model.AlertState, rule settings.AlertRule, failing bool, now time.Time) (event string, notify bool) {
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
	return event, notify
}

func buildPayload(cfg Config, rule settings.AlertRule, meta model.SeriesMeta, round model.Round, event string, values map[string]float64, loss float64, now time.Time) Payload {
	link := ""
	if cfg.Server.BaseURL != "" {
		link = strings.TrimRight(cfg.Server.BaseURL, "/") + "/target/" + url.PathEscape(meta.TargetID) +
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
