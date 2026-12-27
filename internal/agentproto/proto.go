// Package agentproto defines the versioned JSON protocol between the central
// server and outbound polling agents.
package agentproto

import (
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

const (
	// WireProtocolVersion is the version of the JSON wire protocol carried in
	// SyncRequest.Protocol, SyncResponse.Protocol, EnrollRequest.Protocol and
	// CredentialResponse.Protocol. It is independent of agentauth's
	// request-signature protocol version (agentauth.AuthProtocolVersion).
	WireProtocolVersion = 1
	// ProtocolVersion is the historical name of WireProtocolVersion, kept as
	// an alias so existing callers keep compiling. New code should use
	// WireProtocolVersion.
	ProtocolVersion  = WireProtocolVersion
	MaxRoundsPerSync = 500
	MaxBodyBytes     = 2 << 20
)

// Round is the wire representation of a completed measurement round.
type Round struct {
	SeriesKey   string    `json:"series_key"`
	ScheduledAt time.Time `json:"scheduled_at"`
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
	// ResolvedSet is the sorted, deduplicated set of all addresses resolved
	// for the round. Older agents omit it.
	ResolvedSet []string `json:"resolved_set,omitempty"`
	// PingsUS is optional per-sample RTT data (microseconds, ascending). Older
	// agents omit it; the protocol version stays 1. Servers built before these
	// fields existed decode requests with json.Decoder.DisallowUnknownFields,
	// so they reject payloads carrying pings_us or resolved_set. Deploy the
	// server before upgrading agents whenever these fields are enabled.
	PingsUS []uint32 `json:"pings_us,omitempty"`
}

// FromModel converts a local result into its wire form.
func FromModel(r model.Round) Round {
	return Round{
		SeriesKey: r.SeriesKey, ScheduledAt: r.ScheduledAt.UTC(), Sent: r.Sent,
		Received: r.Received, RTTMinUS: r.RTTMinUS, RTTMedianUS: r.RTTMedianUS,
		RTTAvgUS: r.RTTAvgUS, RTTMaxUS: r.RTTMaxUS, RTTStddevUS: r.RTTStddevUS,
		Error: r.Error, DurationMS: r.DurationMS, Resolved: r.Resolved,
		ResolvedSet: r.ResolvedSet,
		PingsUS:     r.PingsUS,
	}
}

// ToModel converts a wire result for ingestion. ReceivedAt is always set by
// the server, never trusted from the agent.
func (r Round) ToModel() model.Round {
	return model.Round{
		SeriesKey: r.SeriesKey, ScheduledAt: r.ScheduledAt.UTC(), Sent: r.Sent,
		Received: r.Received, RTTMinUS: r.RTTMinUS, RTTMedianUS: r.RTTMedianUS,
		RTTAvgUS: r.RTTAvgUS, RTTMaxUS: r.RTTMaxUS, RTTStddevUS: r.RTTStddevUS,
		Error: r.Error, DurationMS: r.DurationMS, Resolved: r.Resolved,
		ResolvedSet: r.ResolvedSet,
		PingsUS:     r.PingsUS,
	}
}

// SyncRequest is both the agent poll and its batched result upload.
type SyncRequest struct {
	Protocol int     `json:"protocol"`
	AgentID  string  `json:"agent_id"`
	Version  string  `json:"version,omitempty"`
	Results  []Round `json:"results,omitempty"`
}

// Rejection identifies a round that was not stored.
type Rejection struct {
	SeriesKey   string    `json:"series_key"`
	ScheduledAt time.Time `json:"scheduled_at"`
	Reason      string    `json:"reason"`
}

// SyncResponse returns the agent's current immutable assignments and the
// per-upload accounting. Assignments only include measurements owned by the
// authenticated agent.
type SyncResponse struct {
	Protocol int `json:"protocol"`
	// ServerTime is the legacy completion timestamp retained for older agents;
	// the server sets it equal to ServerSentAt. New agents use
	// ServerReceivedAt and ServerSentAt for NTP-style offset estimation so
	// server processing time cancels out.
	ServerTime       time.Time          `json:"server_time"`
	ServerReceivedAt time.Time          `json:"server_received_at,omitempty"`
	ServerSentAt     time.Time          `json:"server_sent_at,omitempty"`
	ConfigVersion    string             `json:"config_version"`
	Config           []model.Assignment `json:"assignments"`
	Accepted         int                `json:"accepted"`
	Duplicates       int                `json:"duplicates"`
	Rejected         []Rejection        `json:"rejected,omitempty"`
	// AssignmentsSignature is the server's Ed25519 signature over the
	// assignments and config version (see agentauth.SignAssignments). Older
	// servers omit it; agents with a pinned server key reject unsigned
	// assignment lists.
	AssignmentsSignature string `json:"assignments_signature,omitempty"`
}

// EnrollRequest binds an agent's public key to its identity using a one-time
// join token. It is sent before the agent has any server-side credential.
type EnrollRequest struct {
	Protocol    int    `json:"protocol"`
	AgentID     string `json:"agent_id"`
	PublicKey   string `json:"public_key"`
	Host        string `json:"host,omitempty"`
	Attestation string `json:"attestation,omitempty"`
}

// CredentialResponse returns a short-lived session credential. The same shape
// is used for enrollment and renewal.
type CredentialResponse struct {
	Protocol          int       `json:"protocol"`
	AgentID           string    `json:"agent_id"`
	Session           string    `json:"session"`
	ExpiresAt         time.Time `json:"expires_at"`
	SessionTTLSeconds int64     `json:"session_ttl_seconds"`
	ServerPublicKey   string    `json:"server_public_key,omitempty"`
}
