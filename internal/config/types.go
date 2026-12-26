// Package config parses the strict YAML configuration used by both the
// central server and remote agents. It produces an immutable Runtime snapshot.
package config

import (
	"fmt"
	"regexp"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

const maxConfigSize = 4 << 20

// Duration is a YAML duration string such as "60s" or "1h".
type Duration time.Duration

func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return fmt.Errorf("expected duration string, got %s", node.ShortTag())
	}
	v, err := time.ParseDuration(node.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", node.Value, err)
	}
	*d = Duration(v)
	return nil
}

type serverYAML struct {
	Listen              string    `yaml:"listen"`
	DataDir             string    `yaml:"data_dir"`
	Workers             *int      `yaml:"workers"`
	TLSCert             string    `yaml:"tls_cert"`
	TLSKey              string    `yaml:"tls_key"`
	TLSClientCA         string    `yaml:"tls_client_ca"`
	BaseURL             string    `yaml:"base_url"`
	Fresh               *Duration `yaml:"freshness"`
	AllowInsecureAgents bool      `yaml:"allow_insecure_agents"`
}

type storageYAML struct {
	Raw      *Duration `yaml:"raw"`
	Rollup5m *Duration `yaml:"rollup_5m"`
	Rollup1h *Duration `yaml:"rollup_1h"`
}

type probeYAML struct {
	Type        string    `yaml:"type"`
	Family      string    `yaml:"family"`
	Samples     *int      `yaml:"samples"`
	Spacing     *Duration `yaml:"spacing"`
	Timeout     *Duration `yaml:"timeout"`
	Interval    *Duration `yaml:"interval"`
	PayloadSize *int      `yaml:"payload_size"`
	Port        *int      `yaml:"port"`
	Mode        string    `yaml:"mode"`
}

type targetYAML struct {
	ID     string   `yaml:"id"`
	Group  string   `yaml:"group"`
	Title  string   `yaml:"title"`
	Host   string   `yaml:"host"`
	Probes []string `yaml:"probes"`
	Agent  string   `yaml:"agent"`
}

type conditionYAML struct {
	Field string  `yaml:"field"`
	Op    string  `yaml:"op"`
	Value float64 `yaml:"value"`
}

type scopeYAML struct {
	Groups  []string `yaml:"groups"`
	Targets []string `yaml:"targets"`
	Probes  []string `yaml:"probes"`
}

type alertYAML struct {
	Name       string          `yaml:"name"`
	On         scopeYAML       `yaml:"on"`
	Conditions []conditionYAML `yaml:"conditions"`
	For        *int            `yaml:"for"`
	ClearFor   *int            `yaml:"clear_for"`
	Repeat     *Duration       `yaml:"repeat"`
	Notify     []string        `yaml:"notify"`
}

type notifierYAML struct {
	Type          string            `yaml:"type"`
	URL           string            `yaml:"url"`
	Secret        string            `yaml:"secret"`
	Headers       map[string]string `yaml:"headers"`
	AllowInsecure bool              `yaml:"allow_insecure"`
	Timeout       *Duration         `yaml:"timeout"`
	Host          string            `yaml:"host"`
	From          string            `yaml:"from"`
	To            []string          `yaml:"to"`
	Username      string            `yaml:"username"`
	Password      string            `yaml:"password"`
	TLS           string            `yaml:"tls"`
}

type agentRegistrationYAML struct {
	Token      string `yaml:"token"`
	PublicKey  string `yaml:"public_key"`
	Host       string `yaml:"host"`
	Enrollment bool   `yaml:"enrollment"`
}

type agentClientYAML struct {
	ID              string    `yaml:"id"`
	ServerURL       string    `yaml:"server_url"`
	Token           string    `yaml:"token"`
	EnrollmentToken string    `yaml:"enrollment_token"`
	KeyFile         string    `yaml:"key_file"`
	StateDir        string    `yaml:"state_dir"`
	PollInterval    *Duration `yaml:"poll_interval"`
	MaxOffline      *Duration `yaml:"max_offline"`
	AllowInsecure   bool      `yaml:"allow_insecure"`
	AttestationFile string    `yaml:"attestation_file"`
	ServerPublicKey string    `yaml:"server_public_key"`
	ClientCert      string    `yaml:"client_cert"`
	ClientKey       string    `yaml:"client_key"`
}

type agentAuthAttestationYAML struct {
	Mode         string `yaml:"mode"`
	K8sIssuer    string `yaml:"k8s_issuer"`
	K8sAudience  string `yaml:"k8s_audience"`
	K8sJWKSURL   string `yaml:"k8s_jwks_url"`
	K8sJWKSFile  string `yaml:"k8s_jwks_file"`
	K8sNamespace string `yaml:"k8s_namespace"`

	CloudIssuer   string `yaml:"cloud_issuer"`
	CloudAudience string `yaml:"cloud_audience"`
	CloudJWKSURL  string `yaml:"cloud_jwks_url"`
	CloudJWKSFile string `yaml:"cloud_jwks_file"`
	CloudSubject  string `yaml:"cloud_subject"`

	TPMAKPublicKeyFile    string   `yaml:"tpm_ak_public_key_file"`
	TPMExpectedPCRDigests []string `yaml:"tpm_expected_pcr_digests"`
}

type agentAuthYAML struct {
	ClockSkew        *Duration                `yaml:"clock_skew"`
	MaxNoncePerAgent *int                     `yaml:"max_nonce_per_agent"`
	RevokedHosts     []string                 `yaml:"revoked_hosts"`
	SigningKeyFile   string                   `yaml:"signing_key_file"`
	SessionTTL       *Duration                `yaml:"session_ttl"`
	EnrollmentTTL    *Duration                `yaml:"enrollment_ttl"`
	Attestation      agentAuthAttestationYAML `yaml:"attestation"`
}

type rawConfig struct {
	Server       serverYAML                       `yaml:"server"`
	Storage      storageYAML                      `yaml:"storage"`
	Probes       map[string]probeYAML             `yaml:"probes"`
	Targets      []targetYAML                     `yaml:"targets"`
	Alerts       []alertYAML                      `yaml:"alerts"`
	Notifiers    map[string]notifierYAML          `yaml:"notifiers"`
	Agents       map[string]agentRegistrationYAML `yaml:"agents"`
	Agent        *agentClientYAML                 `yaml:"agent"`
	AgentAuth    agentAuthYAML                    `yaml:"agent_auth"`
	Presentation presentationYAML                 `yaml:"presentation"`
}

// Runtime is an immutable, validated configuration snapshot.
type Runtime struct {
	Source       string
	Version      string
	Server       settings.ServerConfig
	Storage      settings.StorageConfig
	Presentation settings.PresentationConfig
	Probes       map[string]model.ProbeSpec
	Targets      []model.TargetSpec
	Assignments  []model.Assignment
	Alerts       []settings.AlertRule
	Notifiers    map[string]settings.Notifier
	Agents       map[string]settings.AgentRegistration
	AgentClient  *settings.AgentClientConfig
	AgentAuth    settings.AgentAuthConfig
}

// Mode selects which top-level runtime is required.
type Mode int

const (
	ModeAny Mode = iota
	ModeServer
	ModeAgent
)

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	hiddenPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
)
