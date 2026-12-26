package admin

import (
	"context"
	"fmt"
	"time"

	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/probe"
	"github.com/heihei0299/smokeping-go/internal/resolve"
	"github.com/heihei0299/smokeping-go/internal/scheduler"
)

// OnceOptions holds the inputs of the `once` command.
type OnceOptions struct {
	ConfigPath string
	TargetID   string
	ProbeName  string
}

// OnceResult is the single measurement round summary. Its JSON tags are the
// `once --json` output contract.
type OnceResult struct {
	SeriesKey   string    `json:"series_key"`
	TargetID    string    `json:"target_id"`
	ProbeName   string    `json:"probe_name"`
	ProbeType   string    `json:"probe_type"`
	Host        string    `json:"host"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Sent        int       `json:"sent"`
	Received    int       `json:"received"`
	LossPct     float64   `json:"loss_pct"`
	RTTMinMS    float64   `json:"rtt_min_ms,omitempty"`
	RTTMedianMS float64   `json:"rtt_median_ms,omitempty"`
	RTTAvgMS    float64   `json:"rtt_avg_ms,omitempty"`
	RTTMaxMS    float64   `json:"rtt_max_ms,omitempty"`
	StddevMS    float64   `json:"rtt_stddev_ms,omitempty"`
	Error       string    `json:"error,omitempty"`
	Resolved    string    `json:"resolved_addr,omitempty"`
	DurationMS  int64     `json:"duration_ms"`
	Infra       bool      `json:"infrastructure_failure,omitempty"`
	Detail      string    `json:"detail,omitempty"`
}

// Once executes one measurement round for a target/probe pair and returns the
// result without storing data.
func Once(opts OnceOptions) (OnceResult, error) {
	rt, err := config.LoadFile(opts.ConfigPath, config.ModeServer)
	if err != nil {
		return OnceResult{}, err
	}
	target, ok := rt.TargetByID(opts.TargetID)
	if !ok {
		return OnceResult{}, fmt.Errorf("target %q not found", opts.TargetID)
	}
	found := false
	for _, name := range target.Probes {
		if name == opts.ProbeName {
			found = true
			break
		}
	}
	if !found {
		return OnceResult{}, fmt.Errorf("probe %q is not configured on target %q", opts.ProbeName, opts.TargetID)
	}
	ps, ok := rt.Probes[opts.ProbeName]
	if !ok {
		return OnceResult{}, fmt.Errorf("probe %q not found", opts.ProbeName)
	}
	if err := probe.ValidateSpec(ps); err != nil {
		return OnceResult{}, err
	}
	asg := model.AssignmentFor(target, ps)
	timeout := ps.Interval + time.Duration(ps.Samples)*ps.Spacing + 5*time.Second
	if timeout < 15*time.Second {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ex := scheduler.ExecuteRound(ctx, resolve.New(60*time.Second), asg, time.Now().UTC())
	r := ex.Round
	out := OnceResult{
		SeriesKey: asg.SeriesKey, TargetID: target.ID, ProbeName: opts.ProbeName,
		ProbeType: ps.Type, Host: target.Host, ScheduledAt: r.ScheduledAt,
		Sent: r.Sent, Received: r.Received, LossPct: r.LossPct(),
		Error: r.Error, Resolved: r.Resolved, DurationMS: r.DurationMS,
		Infra: ex.Infra, Detail: ex.Detail,
	}
	if r.Received > 0 {
		out.RTTMinMS = r.RTTMinUS / 1000
		out.RTTMedianMS = r.RTTMedianUS / 1000
		out.RTTAvgMS = r.RTTAvgUS / 1000
		out.RTTMaxMS = r.RTTMaxUS / 1000
		out.StddevMS = r.RTTStddevUS / 1000
	}
	return out, nil
}
