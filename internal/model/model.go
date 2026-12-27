// Package model contains the immutable runtime data types shared by the
// scheduler, probes, storage, web UI, and alert engine.
package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

const (
	ProbePing    = "ping"
	ProbeTCP     = "tcping"
	ProbeUDP     = "udping"
	FamilyAuto   = "auto"
	FamilyIPv4   = "ipv4"
	FamilyIPv6   = "ipv6"
	UDPReply     = "echo"
	UDPClosed    = "closed"
	ErrorDNS     = "dns"
	ErrorTimeout = "timeout"
	ErrorRefused = "refused"
	ErrorICMP    = "unreachable"
)

// AlertStateFiring and AlertStateOK are the persisted alert_state values for
// a series. alert.StateFiring and alert.StateOK are aliases of these
// constants, so web views and API handlers match against them instead of
// string literals.
const (
	AlertStateFiring = "firing"
	AlertStateOK     = "ok"
)

// Probe terminology: "probe" names three distinct things in this codebase.
//   - ProbeSpec is the validated probe definition attached to an Assignment.
//   - ProbeName and the probe type constants above (ProbePing, ProbeTCP,
//     ProbeUDP) are identifier strings used in configuration and series keys.
//   - Prober is the executable implementation that runs one measurement round.
//
// ProbeSpec is the fully validated and defaulted description of one probe.
type ProbeSpec struct {
	Name        string        `json:"name"`
	Type        string        `json:"type"`
	Family      string        `json:"family"`
	Samples     int           `json:"samples"`
	Spacing     time.Duration `json:"spacing"`
	Timeout     time.Duration `json:"timeout"`
	Interval    time.Duration `json:"interval"`
	PayloadSize int           `json:"payload_size"`
	Port        int           `json:"port,omitempty"`
	Mode        string        `json:"mode,omitempty"`
}

// TargetSpec is one monitored host. A target can use several probes.
type TargetSpec struct {
	ID     string   `json:"id"`
	Group  string   `json:"group"`
	Title  string   `json:"title"`
	Host   string   `json:"host"`
	Probes []string `json:"probes"`
	Agent  string   `json:"agent,omitempty"`
}

// Assignment is one concrete measurement series: target x probe x agent,
// where agent is the polling agent that executes the probe.
type Assignment struct {
	SeriesKey   string    `json:"series_key"`
	TargetID    string    `json:"target_id"`
	TargetTitle string    `json:"target_title,omitempty"`
	Group       string    `json:"group,omitempty"`
	ProbeName   string    `json:"probe_name"`
	AgentID     string    `json:"agent_id,omitempty"`
	Probe       ProbeSpec `json:"probe"`
	Host        string    `json:"host"`
}

// MeasurementKey returns the stable identity of a measurement stream.
// Display-only fields such as the target title are deliberately excluded.
// Timeout, samples, spacing and interval can change without breaking a graph.
func MeasurementKey(targetID, probeName, agentID, host string, p ProbeSpec) string {
	parts := []string{
		"smokeping-go-series-v1", targetID, probeName, agentID, host,
		p.Type, p.Family, p.Mode, itoa(p.Port),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

// AssignmentFor builds the assignment for a target and probe.
func AssignmentFor(t TargetSpec, p ProbeSpec) Assignment {
	return Assignment{
		SeriesKey:   MeasurementKey(t.ID, p.Name, t.Agent, t.Host, p),
		TargetID:    t.ID,
		TargetTitle: t.Title,
		Group:       t.Group,
		ProbeName:   p.Name,
		AgentID:     t.Agent,
		Probe:       p,
		Host:        t.Host,
	}
}

// Outcome is returned by a probe for one round. Infra=true means the failure
// was local to the agent running the probe (permissions, cancellation,
// internal error) and must not be presented as packet loss of the target.
type Outcome struct {
	Sent         int
	Received     int
	RTTs         []time.Duration
	Error        string
	ErrorDetail  string
	Infra        bool
	ResolvedAddr string
}

// Round is the persisted summary of one measurement round.
type Round struct {
	SeriesKey   string    `json:"-"`
	ScheduledAt time.Time `json:"scheduled_at"`
	ReceivedAt  time.Time `json:"received_at"`
	Sent        int       `json:"sent"`
	Received    int       `json:"received"`
	RTTMinUS    float64   `json:"rtt_min_us,omitempty"`
	RTTMedianUS float64   `json:"rtt_median_us,omitempty"`
	RTTAvgUS    float64   `json:"rtt_avg_us,omitempty"`
	RTTMaxUS    float64   `json:"rtt_max_us,omitempty"`
	RTTStddevUS float64   `json:"rtt_stddev_us,omitempty"`
	Error       string    `json:"error,omitempty"`
	DurationMS  int64     `json:"duration_ms"`
	Resolved    string    `json:"resolved_addr,omitempty"`
	// ResolvedSet is the sorted, deduplicated canonical set of all usable
	// addresses resolved for the round. Address-change tracking compares this
	// set instead of the rotating Resolved address. Older agents omit it and
	// storage falls back to Resolved.
	ResolvedSet []string `json:"resolved_set,omitempty"`
	// PingsUS holds every successful sample RTT in microseconds, sorted
	// ascending. It is optional: older agents and older rows have no
	// per-sample data, and an empty slice means unknown rather than zero.
	PingsUS []uint32 `json:"pings_us,omitempty"`
}

// MaxPingUS bounds a single sample RTT accepted from an agent (one hour).
// Probe timeouts are capped far below this, so the limit only rejects
// malformed payloads.
const MaxPingUS uint32 = 3_600_000_000

// LossPct returns the packet loss percentage for the round.
func (r Round) LossPct() float64 {
	if r.Sent <= 0 {
		return 0
	}
	loss := 1 - float64(r.Received)/float64(r.Sent)
	if loss < 0 {
		loss = 0
	}
	if loss > 1 {
		loss = 1
	}
	return loss * 100
}

// SeriesMeta describes the searchable metadata of a series.
type SeriesMeta struct {
	ID          int64     `json:"-"`
	Key         string    `json:"series_key"`
	TargetID    string    `json:"target_id"`
	ProbeName   string    `json:"probe_name"`
	AgentID     string    `json:"agent_id"`
	Host        string    `json:"host"`
	ProbeType   string    `json:"probe_type"`
	Port        int       `json:"port,omitempty"`
	Mode        string    `json:"mode,omitempty"`
	Family      string    `json:"family"`
	TargetTitle string    `json:"target_title"`
	Group       string    `json:"group"`
	RetiredAt   time.Time `json:"retired_at,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
}

// ProbeRequest is the input to the native probe implementations.
type ProbeRequest struct {
	Host        string
	Family      string
	Port        int
	Mode        string
	Samples     int
	Spacing     time.Duration
	Timeout     time.Duration
	PayloadSize int

	// Resolved is set when the scheduler resolved Host before the round.
	// Probes must measure the supplied address directly instead of resolving
	// again inside the RTT timing window.
	Resolved     bool
	ResolvedIP   string
	ResolvedZone string
	ResolvedV6   bool
}

// Prober executes one measurement round. Implementations must honour ctx and
// never return negative RTTs or RTTs from unrelated requests.
type Prober interface {
	Measure(ctx context.Context, req ProbeRequest) Outcome
}

// Point is one graph bucket. Nil RTT/loss values represent absent data, which
// is deliberately different from zero latency or zero loss.
type Point struct {
	Time       int64    `json:"t"`
	HasData    bool     `json:"has_data"`
	RTTMedian  *float64 `json:"rtt_median_ms"`
	RTTAvg     *float64 `json:"rtt_avg_ms"`
	RTTMin     *float64 `json:"rtt_min_ms"`
	RTTMax     *float64 `json:"rtt_max_ms"`
	RTTStddev  *float64 `json:"rtt_stddev_ms,omitempty"`
	LossPct    *float64 `json:"loss_pct"`
	RoundCount int      `json:"round_count,omitempty"`
	// SmokeUS is the per-rank smoke layer: entry i is the mean RTT in
	// microseconds of the i-th sorted sample across the rounds of the bucket
	// that carry per-sample data. Nil entries are ranks with no samples.
	// The whole slice is omitted when the bucket has no usable smoke data.
	SmokeUS []*float64 `json:"smoke_us,omitempty"`
	// UptimeS is the number of seconds since the target's last resolved
	// address change at the point timestamp (the start of its bucket), or nil
	// when there is no address-change record at or before that time.
	UptimeS *int64 `json:"uptime_s"`
}
