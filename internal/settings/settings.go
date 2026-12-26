// Package settings holds the read-only domain configuration types shared by
// the configuration loader and its consumers. It is a leaf package: it
// depends only on the standard library and holds no parsing, validation, or
// runtime state.
package settings

import (
	"crypto/ed25519"
	"time"
)

// ServerConfig is the defaulted central server configuration.
type ServerConfig struct {
	Listen              string
	DataDir             string
	Workers             int
	TLSCert             string
	TLSKey              string
	TLSClientCA         string
	BaseURL             string
	Freshness           time.Duration
	AllowInsecureAgents bool
}

// StorageConfig controls raw and downsampled retention.
type StorageConfig struct {
	Raw      time.Duration
	Rollup5m time.Duration
	Rollup1h time.Duration
}

// Condition is one compiled alert predicate.
type Condition struct {
	Field string
	Op    string
	Value float64
}

// AlertScope selects series by group, target, or probe glob patterns.
type AlertScope struct {
	Groups  []string
	Targets []string
	Probes  []string
}

// AlertRule is a validated alert configuration.
type AlertRule struct {
	Name       string
	On         AlertScope
	Conditions []Condition
	For        int
	ClearFor   int
	Repeat     time.Duration
	Notify     []string
}

// Notifier is a fully resolved notification destination.
type Notifier struct {
	Name          string
	Type          string
	URL           string
	Secret        string
	Headers       map[string]string
	AllowInsecure bool
	Timeout       time.Duration
	Host          string
	From          string
	To            []string
	Username      string
	Password      string
	TLS           string
}

// AgentRegistration holds the hash of one agent's bearer token.
type AgentRegistration struct {
	TokenHash [32]byte
	// PublicKey enables protocol v2 request-signature authentication. It
	// cannot be combined with a static token; the bearer path is disabled.
	PublicKey ed25519.PublicKey
	// Host groups agents that live on the same machine so one revocation can
	// disable all of them.
	Host string
	// Enrollment allows the agent to bind a public key through the one-time
	// join token flow instead of configuring public_key up front.
	Enrollment bool
}

// AgentAuthConfig tunes server-side agent request-signature verification.
type AgentAuthConfig struct {
	ClockSkew        time.Duration
	MaxNoncePerAgent int
	RevokedHosts     map[string]bool
	SigningKeyFile   string
	SessionTTL       time.Duration
	EnrollmentTTL    time.Duration
	Attestation      AttestationConfig
}

// AttestationConfig enables platform proof during enrollment. Mode "" or
// "none" disables it; "k8s" verifies a projected ServiceAccount JWT, "cloud"
// verifies an OIDC workload identity token, and "tpm" verifies a TPM2 quote.
type AttestationConfig struct {
	Mode         string
	K8sIssuer    string
	K8sAudience  string
	K8sJWKSURL   string
	K8sJWKSFile  string
	K8sNamespace string

	CloudIssuer   string
	CloudAudience string
	CloudJWKSURL  string
	CloudJWKSFile string
	CloudSubject  string

	TPMAKPublicKeyFile    string
	TPMExpectedPCRDigests []string
}

// AgentClientConfig configures an outbound agent.
type AgentClientConfig struct {
	ID              string
	ServerURL       string
	Token           string
	EnrollmentToken string
	KeyFile         string
	StateDir        string
	PollInterval    time.Duration
	MaxOffline      time.Duration
	AllowInsecure   bool
	AttestationFile string
	ServerPublicKey ed25519.PublicKey
	ClientCert      string
	ClientKey       string
}
