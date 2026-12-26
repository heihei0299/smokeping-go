// Package config parses the strict YAML configuration used by both the
// central server and remote agents. It produces an immutable Runtime snapshot.
package config

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/model"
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

// Runtime is an immutable, validated configuration snapshot.
type Runtime struct {
	Source       string
	Version      string
	Server       ServerConfig
	Storage      StorageConfig
	Presentation PresentationConfig
	Probes       map[string]model.ProbeSpec
	Targets      []model.TargetSpec
	Assignments  []model.Assignment
	Alerts       []AlertRule
	Notifiers    map[string]Notifier
	Agents       map[string]AgentRegistration
	AgentClient  *AgentClientConfig
	AgentAuth    AgentAuthConfig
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

// LoadFile reads and validates a configuration file.
func LoadFile(filename string, mode Mode) (*Runtime, error) {
	info, err := os.Stat(filename)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if info.Size() > maxConfigSize {
		return nil, fmt.Errorf("config: %s is larger than %d bytes", filename, maxConfigSize)
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", filename, err)
	}
	return Parse(data, filename, mode)
}

// Parse strictly decodes and validates one configuration document.
func Parse(data []byte, source string, mode Mode) (*Runtime, error) {
	if len(data) > maxConfigSize {
		return nil, errors.New("config: document is too large")
	}
	raw := &rawConfig{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(raw); err != nil {
		return nil, fmt.Errorf("config: %s: %w", source, err)
	}
	// Reject trailing YAML documents instead of silently ignoring them.
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("config: %s: multiple YAML documents are not supported", source)
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: %s: %w", source, err)
	}
	if err := checkYAMLDepth(data); err != nil {
		return nil, fmt.Errorf("config: %s: %w", source, err)
	}

	rt := &Runtime{
		Source:    source,
		Version:   hashHex(data),
		Probes:    make(map[string]model.ProbeSpec),
		Targets:   []model.TargetSpec{},
		Notifiers: make(map[string]Notifier),
		Agents:    make(map[string]AgentRegistration),
		AgentAuth: AgentAuthConfig{
			ClockSkew:        5 * time.Minute,
			MaxNoncePerAgent: 1024,
			RevokedHosts:     map[string]bool{},
			SessionTTL:       time.Hour,
			EnrollmentTTL:    10 * time.Minute,
		},
	}
	var errs []string

	if err := compileServer(raw.Server, rt); err != nil {
		errs = append(errs, err.Error())
	}
	if err := compileStorage(raw.Storage, rt); err != nil {
		errs = append(errs, err.Error())
	}
	if err := compilePresentation(raw.Presentation, rt); err != nil {
		errs = append(errs, err.Error())
	}
	compileProbes(raw.Probes, rt, &errs)
	compileNotifiers(raw.Notifiers, rt, &errs)
	compileAgentAuth(raw.AgentAuth, rt, &errs)
	compileAgents(raw.Agents, rt, &errs)
	if raw.Agent != nil {
		compileAgentClient(raw.Agent, rt, &errs)
	}

	if len(raw.Targets) == 0 {
		if mode == ModeServer {
			errs = append(errs, "targets: at least one target is required")
		}
	} else {
		compileTargets(raw.Targets, rt, &errs)
	}
	if len(raw.Alerts) > 0 {
		compileAlerts(raw.Alerts, rt, &errs)
	}
	if mode == ModeServer {
		if len(rt.Targets) == 0 {
			errs = append(errs, "targets: at least one target is required")
		}
	}
	if mode == ModeAgent && raw.Agent == nil {
		errs = append(errs, "agent: agent client configuration is required")
	}
	if mode == ModeAny && len(rt.Targets) == 0 && rt.AgentClient == nil {
		errs = append(errs, "config defines neither targets nor an agent client")
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("config: %s: %s", source, strings.Join(errs, "; "))
	}
	return rt, nil
}

func hashHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func checkYAMLDepth(data []byte) error {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}
	var walk func(*yaml.Node, int) error
	walk = func(n *yaml.Node, depth int) error {
		if depth > 64 {
			return errors.New("YAML nesting is too deep")
		}
		if n == nil {
			return nil
		}
		if n.Kind == yaml.AliasNode {
			return errors.New("YAML aliases are not accepted")
		}
		for _, c := range n.Content {
			if err := walk(c, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(&root, 0)
}

func compileServer(y serverYAML, rt *Runtime) error {
	s := ServerConfig{
		Listen:              y.Listen,
		DataDir:             y.DataDir,
		Workers:             64,
		TLSCert:             y.TLSCert,
		TLSKey:              y.TLSKey,
		TLSClientCA:         y.TLSClientCA,
		BaseURL:             strings.TrimRight(y.BaseURL, "/"),
		Freshness:           10 * time.Minute,
		AllowInsecureAgents: y.AllowInsecureAgents,
	}
	if s.Listen == "" {
		s.Listen = "127.0.0.1:8080"
	}
	if s.DataDir == "" {
		s.DataDir = "./data"
	}
	if y.Workers != nil {
		s.Workers = *y.Workers
	}
	if s.Workers < 1 || s.Workers > 4096 {
		return fmt.Errorf("server.workers: must be between 1 and 4096")
	}
	if y.Fresh != nil {
		s.Freshness = time.Duration(*y.Fresh)
	}
	if s.Freshness < 30*time.Second || s.Freshness > 24*time.Hour {
		return fmt.Errorf("server.freshness: must be between 30s and 24h")
	}
	if (s.TLSCert == "") != (s.TLSKey == "") {
		return fmt.Errorf("server: tls_cert and tls_key must be set together")
	}
	rt.Server = s
	return nil
}

func compileStorage(y storageYAML, rt *Runtime) error {
	s := StorageConfig{
		Raw:      48 * time.Hour,
		Rollup5m: 720 * time.Hour,
		Rollup1h: 17520 * time.Hour,
	}
	if y.Raw != nil {
		s.Raw = time.Duration(*y.Raw)
	}
	if y.Rollup5m != nil {
		s.Rollup5m = time.Duration(*y.Rollup5m)
	}
	if y.Rollup1h != nil {
		s.Rollup1h = time.Duration(*y.Rollup1h)
	}
	if s.Raw < time.Hour {
		return fmt.Errorf("storage.raw: must be at least 1h")
	}
	if s.Rollup5m < s.Raw {
		return fmt.Errorf("storage.rollup_5m: must be at least storage.raw")
	}
	if s.Rollup1h < s.Rollup5m {
		return fmt.Errorf("storage.rollup_1h: must be at least storage.rollup_5m")
	}
	if s.Rollup1h > 20*365*24*time.Hour {
		return fmt.Errorf("storage.rollup_1h: retention is unreasonably large")
	}
	rt.Storage = s
	return nil
}

func expandPlain(s string) (string, error) {
	var firstErr error
	out := hiddenPattern.ReplaceAllStringFunc(s, func(match string) string {
		if firstErr != nil {
			return match
		}
		name := hiddenPattern.FindStringSubmatch(match)[1]
		v, ok := os.LookupEnv(name)
		if !ok {
			firstErr = fmt.Errorf("environment variable %s is not set", name)
			return ""
		}
		return v
	})
	if firstErr != nil {
		return "", firstErr
	}
	if strings.Contains(out, "${") {
		return "", errors.New("malformed environment reference")
	}
	return out, nil
}

func resolveSecret(field, s string) (string, error) {
	if s == "" {
		return "", nil
	}
	if strings.HasPrefix(s, "@file:") {
		name := strings.TrimPrefix(s, "@file:")
		if name == "" || strings.ContainsRune(name, '\x00') {
			return "", fmt.Errorf("%s: invalid secret file path", field)
		}
		info, err := os.Stat(name)
		if err != nil {
			return "", fmt.Errorf("%s: %w", field, err)
		}
		if !info.Mode().IsRegular() || info.Size() > 64<<10 {
			return "", fmt.Errorf("%s: secret file must be a regular file under 64 KiB", field)
		}
		b, err := os.ReadFile(name)
		if err != nil {
			return "", fmt.Errorf("%s: %w", field, err)
		}
		v := strings.TrimSpace(string(b))
		if v == "" {
			return "", fmt.Errorf("%s: secret file is empty", field)
		}
		return v, nil
	}
	return expandPlain(s)
}

func compileProbes(raw map[string]probeYAML, rt *Runtime, errs *[]string) {
	for name, p := range raw {
		var problems []string
		add := func(format string, args ...any) {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
		if !idPattern.MatchString(name) {
			add("invalid probe name")
		}
		if p.Type == "" {
			add("type is required")
		}
		family := p.Family
		if family == "" {
			family = model.FamilyAuto
		}
		switch family {
		case model.FamilyAuto, model.FamilyIPv4, model.FamilyIPv6:
		default:
			add("family must be auto, ipv4, or ipv6")
		}
		switch p.Type {
		case model.ProbePing, model.ProbeTCP, model.ProbeUDP:
		case "":
		default:
			add("unsupported type %q", p.Type)
		}
		samples := 5
		if p.Samples != nil {
			samples = *p.Samples
		}
		if samples < 1 || samples > 100 {
			add("samples must be between 1 and 100")
		}
		spacing := time.Second
		if p.Spacing != nil {
			spacing = time.Duration(*p.Spacing)
		}
		if spacing <= 0 || spacing > time.Hour {
			add("spacing must be greater than 0 and at most 1h")
		}
		timeout := 2 * time.Second
		if p.Timeout != nil {
			timeout = time.Duration(*p.Timeout)
		}
		if timeout <= 0 || timeout > 10*time.Minute {
			add("timeout must be greater than 0 and at most 10m")
		}
		interval := time.Minute
		if p.Interval != nil {
			interval = time.Duration(*p.Interval)
		}
		if interval < time.Second || interval > 24*time.Hour {
			add("interval must be between 1s and 24h")
		}
		if interval >= time.Second && interval%time.Second != 0 {
			add("interval must be a whole number of seconds")
		}
		payload := 56
		if p.PayloadSize != nil {
			payload = *p.PayloadSize
		}
		if payload < 16 || payload > 65000 {
			add("payload_size must be between 16 and 65000")
		}
		if samples > 0 && spacing > 0 && timeout > 0 && interval > 0 {
			// Each round may spend up to timeout on DNS resolution, up to
			// (samples-1)*spacing+timeout on measurements, and may be delayed
			// by scheduler jitter of min(interval/10, 2s).
			maxJitter := interval / 10
			if maxJitter > 2*time.Second {
				maxJitter = 2 * time.Second
			}
			need := time.Duration(samples-1)*spacing + timeout + timeout + maxJitter
			if need > interval {
				add("sampling budget %s (including DNS timeout and scheduler jitter) exceeds interval %s", need, interval)
			}
		}
		port := 0
		if p.Port != nil {
			port = *p.Port
		}
		mode := p.Mode
		switch p.Type {
		case model.ProbePing:
			if p.Port != nil {
				add("port is not valid for ping")
			}
			if mode != "" {
				add("mode is only valid for udping")
			}
		case model.ProbeTCP:
			if port < 1 || port > 65535 {
				add("port is required and must be between 1 and 65535")
			}
			if mode != "" {
				add("mode is only valid for udping")
			}
		case model.ProbeUDP:
			if port < 1 || port > 65535 {
				add("port is required and must be between 1 and 65535")
			}
			if mode == "" {
				mode = model.UDPReply
			}
			if mode != model.UDPReply && mode != model.UDPClosed {
				add("mode must be echo or closed")
			}
			if payload > 65507 {
				add("payload_size is too large for UDP")
			}
		}
		if len(problems) > 0 {
			*errs = append(*errs, fmt.Sprintf("probes.%s: %s", name, strings.Join(problems, ", ")))
			continue
		}
		rt.Probes[name] = model.ProbeSpec{
			Name: name, Type: p.Type, Family: family, Samples: samples,
			Spacing: spacing, Timeout: timeout, Interval: interval,
			PayloadSize: payload, Port: port, Mode: mode,
		}
	}
}

func compileTargets(raw []targetYAML, rt *Runtime, errs *[]string) {
	seen := make(map[string]bool)
	for i, t := range raw {
		where := fmt.Sprintf("targets[%d]", i)
		var problems []string
		add := func(format string, args ...any) {
			problems = append(problems, fmt.Sprintf(format, args...))
		}
		if !idPattern.MatchString(t.ID) {
			add("id must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
		} else if seen[t.ID] {
			add("duplicate id %q", t.ID)
		}
		seen[t.ID] = true
		if t.Host == "" {
			add("host is required")
		} else if err := validHost(t.Host); err != nil {
			add("host: %v", err)
		}
		group := normalizeGroup(t.Group)
		if group == "" {
			group = "Root"
		}
		if err := validGroup(group); err != nil {
			add("group: %v", err)
		}
		title := t.Title
		if title == "" {
			title = t.ID
		}
		if len(title) > 256 || !utf8.ValidString(title) || hasControl(title) {
			add("title is invalid or too long")
		}
		if len(t.Probes) == 0 {
			add("at least one probe is required")
		}
		pseen := make(map[string]bool)
		for _, pn := range t.Probes {
			if pseen[pn] {
				add("duplicate probe %q", pn)
			}
			pseen[pn] = true
			if _, ok := rt.Probes[pn]; !ok {
				add("unknown probe %q", pn)
			}
		}
		if t.Agent != "" {
			if !idPattern.MatchString(t.Agent) {
				add("invalid agent id")
			} else if _, ok := rt.Agents[t.Agent]; !ok {
				add("unknown agent %q", t.Agent)
			}
		}
		if len(problems) > 0 {
			*errs = append(*errs, fmt.Sprintf("%s (id=%q): %s", where, t.ID, strings.Join(problems, ", ")))
			continue
		}
		spec := model.TargetSpec{ID: t.ID, Group: group, Title: title, Host: t.Host, Probes: append([]string(nil), t.Probes...), Agent: t.Agent}
		rt.Targets = append(rt.Targets, spec)
		for _, pn := range spec.Probes {
			rt.Assignments = append(rt.Assignments, model.AssignmentFor(spec, rt.Probes[pn]))
		}
	}
}

func validHost(h string) error {
	if len(h) > 253 || hasControl(h) || strings.ContainsAny(h, " \t\r\n/\\") {
		return errors.New("contains invalid characters")
	}
	if strings.Contains(h, ":") {
		if strings.HasPrefix(h, "[") || strings.TrimSpace(h) != h {
			return errors.New("IPv6 literals must be written without brackets")
		}
		addr, err := netip.ParseAddr(h)
		if err != nil || !addr.Is6() {
			return errors.New("invalid IP address")
		}
		if addr.Is4In6() && addr.Zone() != "" {
			return errors.New("IPv4-mapped IPv6 addresses must not include a zone")
		}
		if zone := addr.Zone(); zone != "" && !validZone(zone) {
			return errors.New("invalid IPv6 zone")
		}
		return nil
	}
	if isIP(h) {
		return nil
	}
	if strings.HasSuffix(h, ".") {
		h = strings.TrimSuffix(h, ".")
	}
	if h == "" || len(h) > 253 {
		return errors.New("invalid hostname")
	}
	for _, label := range strings.Split(h, ".") {
		if len(label) == 0 || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return errors.New("invalid hostname label")
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') && r != '-' && r != '_' {
				return errors.New("hostname contains unsupported characters; use an IP address for internationalized names")
			}
		}
	}
	return nil
}

func validZone(zone string) bool {
	if zone == "" || len(zone) > 64 {
		return false
	}
	for _, r := range zone {
		if !(r >= 'a' && r <= 'z') && !(r >= 'A' && r <= 'Z') && !(r >= '0' && r <= '9') &&
			r != '_' && r != '-' && r != '.' && r != ':' {
			return false
		}
	}
	return true
}

func isIP(h string) bool {
	// Avoid importing net here twice in other files; net.ParseIP is cheap for
	// configuration values. It accepts both IPv4 and IPv6.
	return parseIP(h)
}

func normalizeGroup(g string) string {
	g = strings.TrimSpace(g)
	g = strings.Trim(g, "/")
	if g == "" {
		return ""
	}
	parts := strings.Split(g, "/")
	out := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "/")
}

func validGroup(g string) error {
	if len(g) > 256 || !utf8.ValidString(g) || hasControl(g) {
		return errors.New("invalid group path")
	}
	for _, segment := range strings.Split(g, "/") {
		if segment == "" || len(segment) > 64 {
			return errors.New("empty or overlong group segment")
		}
		for _, r := range segment {
			if !(unicode.IsLetter(r) || unicode.IsDigit(r)) && r != '_' && r != '-' && r != '.' && r != ' ' {
				return fmt.Errorf("unsupported character %q in group", r)
			}
		}
	}
	return nil
}

func hasControl(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func compileNotifiers(raw map[string]notifierYAML, rt *Runtime, errs *[]string) {
	for name, n := range raw {
		var problems []string
		add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
		if !idPattern.MatchString(name) {
			add("invalid notifier name")
		}
		out := Notifier{Name: name, Type: n.Type, AllowInsecure: n.AllowInsecure, TLS: n.TLS, From: n.From, Host: n.Host, To: append([]string(nil), n.To...), Timeout: 10 * time.Second}
		if n.Timeout != nil {
			out.Timeout = time.Duration(*n.Timeout)
		}
		if out.Timeout < time.Second || out.Timeout > 2*time.Minute {
			add("timeout must be between 1s and 2m")
		}
		expand := func(field, v string, secret bool) string {
			var got string
			var err error
			if secret {
				got, err = resolveSecret(field, v)
			} else {
				got, err = expandPlain(v)
			}
			if err != nil {
				add("%s: %v", field, err)
			}
			return got
		}
		switch n.Type {
		case "webhook":
			out.URL = expand("url", n.URL, false)
			if out.URL == "" {
				add("webhook url is required")
			} else {
				u, err := parseHTTPURL(out.URL)
				if err != nil {
					add("url: %v", err)
				} else if u.Scheme == "http" && !out.AllowInsecure && !isLoopbackURL(u.Hostname()) {
					add("url: plain HTTP is only allowed for loopback destinations unless allow_insecure is true")
				}
			}
			out.Secret = expand("secret", n.Secret, true)
			if len(n.Headers) > 32 {
				add("too many headers")
			}
			out.Headers = make(map[string]string, len(n.Headers))
			for k, v := range n.Headers {
				if k == "" || strings.ContainsAny(k, "\r\n:") || hasControl(k) || len(k) > 128 {
					add("invalid header name")
					continue
				}
				val := expand("headers."+k, v, false)
				if strings.ContainsAny(val, "\r\n") {
					add("header value contains a newline")
					continue
				}
				out.Headers[k] = val
			}
		case "smtp":
			out.Host = expand("host", n.Host, false)
			if out.Host == "" {
				add("smtp host is required")
			} else if hasControl(out.Host) || strings.ContainsAny(out.Host, " \t\r\n") {
				add("smtp host contains invalid characters")
			}
			out.From = expand("from", n.From, false)
			if out.From == "" {
				add("smtp from is required")
			} else if hasControl(out.From) || strings.ContainsAny(out.From, "\r\n") {
				add("smtp from contains a newline")
			}
			for _, to := range n.To {
				to = expand("to", to, false)
				if to == "" || strings.ContainsAny(to, "\r\n") {
					add("invalid smtp recipient")
				} else {
					out.To = append(out.To, to)
				}
			}
			if len(out.To) == 0 {
				add("smtp to requires at least one recipient")
			}
			out.Username = expand("username", n.Username, false)
			out.Password = expand("password", n.Password, true)
			if n.TLS == "" {
				out.TLS = "starttls"
			}
			switch out.TLS {
			case "starttls", "tls", "none":
			default:
				add("tls must be starttls, tls, or none")
			}
		case "":
			add("type is required")
		default:
			add("unsupported type %q", n.Type)
		}
		if len(problems) > 0 {
			*errs = append(*errs, fmt.Sprintf("notifiers.%s: %s", name, strings.Join(problems, ", ")))
			continue
		}
		rt.Notifiers[name] = out
	}
}

func compileAgents(raw map[string]agentRegistrationYAML, rt *Runtime, errs *[]string) {
	for id, a := range raw {
		var problems []string
		if !idPattern.MatchString(id) {
			problems = append(problems, "invalid agent id")
		}
		var (
			reg      AgentRegistration
			hasKey   bool
			hasToken bool
		)
		if strings.TrimSpace(a.PublicKey) != "" {
			pub, err := agentauth.ParsePublicKey(a.PublicKey)
			if err != nil {
				problems = append(problems, "public_key: "+err.Error())
			} else {
				reg.PublicKey = pub
				hasKey = true
			}
		}
		if strings.TrimSpace(a.Token) != "" {
			token, err := resolveSecret("agents."+id+".token", a.Token)
			if err != nil {
				problems = append(problems, err.Error())
			} else if err := validateToken(token); err != nil {
				problems = append(problems, err.Error())
			} else {
				reg.TokenHash = sha256.Sum256([]byte(token))
				hasToken = true
			}
		}
		if !hasKey && !hasToken && !a.Enrollment {
			problems = append(problems, "token, public_key, or enrollment is required")
		}
		if strings.TrimSpace(a.Token) != "" && (hasKey || a.Enrollment) {
			problems = append(problems, "token cannot be combined with public_key or enrollment")
		}
		reg.Enrollment = a.Enrollment
		if a.Host != "" {
			if !idPattern.MatchString(a.Host) {
				problems = append(problems, "host must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
			} else {
				reg.Host = a.Host
			}
		}
		if len(problems) > 0 {
			*errs = append(*errs, fmt.Sprintf("agents.%s: %s", id, strings.Join(problems, ", ")))
			continue
		}
		rt.Agents[id] = reg
	}
}

func compileAgentAuth(y agentAuthYAML, rt *Runtime, errs *[]string) {
	a := rt.AgentAuth
	if y.ClockSkew != nil {
		a.ClockSkew = time.Duration(*y.ClockSkew)
	}
	if a.ClockSkew < 10*time.Second || a.ClockSkew > 15*time.Minute {
		*errs = append(*errs, "agent_auth.clock_skew: must be between 10s and 15m")
	}
	if y.MaxNoncePerAgent != nil {
		a.MaxNoncePerAgent = *y.MaxNoncePerAgent
	}
	if a.MaxNoncePerAgent < 16 || a.MaxNoncePerAgent > 65536 {
		*errs = append(*errs, "agent_auth.max_nonce_per_agent: must be between 16 and 65536")
	}
	for _, host := range y.RevokedHosts {
		if !idPattern.MatchString(host) {
			*errs = append(*errs, fmt.Sprintf("agent_auth.revoked_hosts: invalid host %q", host))
			continue
		}
		a.RevokedHosts[host] = true
	}
	a.SigningKeyFile = y.SigningKeyFile
	if a.SigningKeyFile == "" {
		a.SigningKeyFile = filepath.Join(rt.Server.DataDir, "agent-auth.key")
	} else if !filepath.IsAbs(a.SigningKeyFile) {
		*errs = append(*errs, "agent_auth.signing_key_file must be an absolute path")
	}
	if y.SessionTTL != nil {
		a.SessionTTL = time.Duration(*y.SessionTTL)
	}
	if a.SessionTTL < time.Minute || a.SessionTTL > 7*24*time.Hour {
		*errs = append(*errs, "agent_auth.session_ttl: must be between 1m and 168h")
	}
	if y.EnrollmentTTL != nil {
		a.EnrollmentTTL = time.Duration(*y.EnrollmentTTL)
	}
	if a.EnrollmentTTL < time.Minute || a.EnrollmentTTL > 24*time.Hour {
		*errs = append(*errs, "agent_auth.enrollment_ttl: must be between 1m and 24h")
	}
	att := y.Attestation
	switch att.Mode {
	case "", "none":
		a.Attestation = AttestationConfig{}
	case "k8s":
		cfg := AttestationConfig{
			Mode: "k8s", K8sIssuer: att.K8sIssuer, K8sAudience: att.K8sAudience,
			K8sJWKSURL: att.K8sJWKSURL, K8sJWKSFile: att.K8sJWKSFile,
			K8sNamespace: att.K8sNamespace,
		}
		if cfg.K8sIssuer == "" {
			*errs = append(*errs, "agent_auth.attestation.k8s_issuer is required for mode k8s")
		}
		if cfg.K8sAudience == "" {
			*errs = append(*errs, "agent_auth.attestation.k8s_audience is required for mode k8s")
		}
		if !idPattern.MatchString(cfg.K8sNamespace) {
			*errs = append(*errs, "agent_auth.attestation.k8s_namespace: must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
		}
		if (cfg.K8sJWKSURL == "") == (cfg.K8sJWKSFile == "") {
			*errs = append(*errs, "agent_auth.attestation: set exactly one of k8s_jwks_url or k8s_jwks_file")
		}
		if cfg.K8sJWKSURL != "" {
			if _, err := parseHTTPURL(cfg.K8sJWKSURL); err != nil {
				*errs = append(*errs, "agent_auth.attestation.k8s_jwks_url: "+err.Error())
			}
		}
		if cfg.K8sJWKSFile != "" && !filepath.IsAbs(cfg.K8sJWKSFile) {
			*errs = append(*errs, "agent_auth.attestation.k8s_jwks_file must be an absolute path")
		}
		a.Attestation = cfg
	case "cloud":
		cfg := AttestationConfig{
			Mode: "cloud", CloudIssuer: att.CloudIssuer, CloudAudience: att.CloudAudience,
			CloudJWKSURL: att.CloudJWKSURL, CloudJWKSFile: att.CloudJWKSFile, CloudSubject: att.CloudSubject,
		}
		if cfg.CloudIssuer == "" {
			*errs = append(*errs, "agent_auth.attestation.cloud_issuer is required for mode cloud")
		}
		if cfg.CloudAudience == "" {
			*errs = append(*errs, "agent_auth.attestation.cloud_audience is required for mode cloud")
		}
		if !strings.Contains(cfg.CloudSubject, "{agent_id}") {
			*errs = append(*errs, "agent_auth.attestation.cloud_subject is required for mode cloud and must contain {agent_id}")
		}
		if (cfg.CloudJWKSURL == "") == (cfg.CloudJWKSFile == "") {
			*errs = append(*errs, "agent_auth.attestation: set exactly one of cloud_jwks_url or cloud_jwks_file")
		}
		if cfg.CloudJWKSURL != "" {
			if _, err := parseHTTPURL(cfg.CloudJWKSURL); err != nil {
				*errs = append(*errs, "agent_auth.attestation.cloud_jwks_url: "+err.Error())
			}
		}
		if cfg.CloudJWKSFile != "" && !filepath.IsAbs(cfg.CloudJWKSFile) {
			*errs = append(*errs, "agent_auth.attestation.cloud_jwks_file must be an absolute path")
		}
		a.Attestation = cfg
	case "tpm":
		cfg := AttestationConfig{
			Mode: "tpm", TPMAKPublicKeyFile: att.TPMAKPublicKeyFile,
			TPMExpectedPCRDigests: att.TPMExpectedPCRDigests,
		}
		if cfg.TPMAKPublicKeyFile == "" || !filepath.IsAbs(cfg.TPMAKPublicKeyFile) {
			*errs = append(*errs, "agent_auth.attestation.tpm_ak_public_key_file must be an absolute path")
		}
		if len(cfg.TPMExpectedPCRDigests) == 0 {
			*errs = append(*errs, "agent_auth.attestation.tpm_expected_pcr_digests: at least one digest is required for mode tpm")
		}
		for i, digest := range cfg.TPMExpectedPCRDigests {
			raw, err := hex.DecodeString(digest)
			if err != nil || len(raw) != 32 {
				*errs = append(*errs, fmt.Sprintf("agent_auth.attestation.tpm_expected_pcr_digests[%d]: must be 64 hex characters", i))
			}
		}
		a.Attestation = cfg
	default:
		*errs = append(*errs, fmt.Sprintf("agent_auth.attestation.mode: unsupported mode %q", att.Mode))
	}
	rt.AgentAuth = a
}

func compileAgentClient(y *agentClientYAML, rt *Runtime, errs *[]string) {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
	c := &AgentClientConfig{
		ID: y.ID, StateDir: y.StateDir, AllowInsecure: y.AllowInsecure,
		PollInterval: 30 * time.Second, MaxOffline: 24 * time.Hour,
	}
	if !idPattern.MatchString(c.ID) {
		add("id must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
	}
	url, err := expandPlain(y.ServerURL)
	if err != nil {
		add("server_url: %v", err)
	} else {
		c.ServerURL = strings.TrimRight(url, "/")
		u, err := parseHTTPURL(c.ServerURL)
		if err != nil {
			add("server_url: %v", err)
		} else if u.Scheme == "http" && !c.AllowInsecure && !isLoopbackURL(u.Hostname()) {
			add("server_url: plain HTTP is only allowed for loopback servers unless allow_insecure is true")
		}
	}
	if strings.TrimSpace(y.Token) != "" {
		c.Token, err = resolveSecret("agent.token", y.Token)
		if err != nil {
			add("token: %v", err)
		} else if err := validateToken(c.Token); err != nil {
			add("%v", err)
		}
	}
	if strings.TrimSpace(y.EnrollmentToken) != "" {
		c.EnrollmentToken, err = resolveSecret("agent.enrollment_token", y.EnrollmentToken)
		if err != nil {
			add("enrollment_token: %v", err)
		} else if err := validateToken(c.EnrollmentToken); err != nil {
			add("enrollment_token: %v", err)
		}
	}
	if y.AttestationFile != "" {
		if !filepath.IsAbs(y.AttestationFile) {
			add("attestation_file must be an absolute path")
		} else {
			c.AttestationFile = y.AttestationFile
		}
	}
	if strings.TrimSpace(y.ServerPublicKey) != "" {
		pub, err := agentauth.ParsePublicKey(y.ServerPublicKey)
		if err != nil {
			add("server_public_key: %v", err)
		} else {
			c.ServerPublicKey = pub
		}
	}
	if (y.ClientCert == "") != (y.ClientKey == "") {
		add("client_cert and client_key must be set together")
	}
	if y.ClientCert != "" {
		if !filepath.IsAbs(y.ClientCert) || !filepath.IsAbs(y.ClientKey) {
			add("client_cert and client_key must be absolute paths")
		} else {
			c.ClientCert, c.ClientKey = y.ClientCert, y.ClientKey
		}
	}
	if strings.TrimSpace(y.KeyFile) != "" {
		c.KeyFile = y.KeyFile
	}
	if c.Token != "" && (c.EnrollmentToken != "" || c.KeyFile != "") {
		add("token cannot be combined with enrollment_token or key_file")
	}
	if c.StateDir == "" {
		add("state_dir is required")
	}
	// Agents that only configure a token keep using the legacy bearer
	// protocol; key_file is generated by default only when no token is set.
	if c.KeyFile == "" && c.Token == "" && c.StateDir != "" {
		c.KeyFile = filepath.Join(c.StateDir, "agent.key")
	}
	if c.KeyFile != "" && !filepath.IsAbs(c.KeyFile) {
		add("key_file must be an absolute path")
	}
	if y.PollInterval != nil {
		c.PollInterval = time.Duration(*y.PollInterval)
	}
	if c.PollInterval < time.Second || c.PollInterval > 10*time.Minute {
		add("poll_interval must be between 1s and 10m")
	}
	if y.MaxOffline != nil {
		c.MaxOffline = time.Duration(*y.MaxOffline)
	}
	if c.MaxOffline < time.Minute || c.MaxOffline > 30*24*time.Hour {
		add("max_offline must be between 1m and 720h")
	}
	if len(problems) > 0 {
		*errs = append(*errs, "agent: "+strings.Join(problems, ", "))
		return
	}
	rt.AgentClient = c
}

func validateToken(token string) error {
	if len(token) < 24 {
		return errors.New("token must contain at least 24 characters")
	}
	if len(token) > 4096 {
		return errors.New("token must contain at most 4096 bytes")
	}
	for _, r := range token {
		if r == '\r' || r == '\n' || unicode.IsSpace(r) || unicode.IsControl(r) || r == 0x7f {
			return errors.New("token must not contain whitespace or control characters")
		}
	}
	return nil
}

func compileAlerts(raw []alertYAML, rt *Runtime, errs *[]string) {
	seen := make(map[string]bool)
	for i, a := range raw {
		var problems []string
		add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
		if !idPattern.MatchString(a.Name) {
			add("name must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
		} else if seen[a.Name] {
			add("duplicate alert name")
		}
		seen[a.Name] = true
		rule := AlertRule{
			Name: a.Name, On: AlertScope{
				Groups:  append([]string(nil), a.On.Groups...),
				Targets: append([]string(nil), a.On.Targets...),
				Probes:  append([]string(nil), a.On.Probes...),
			},
			For: 1, ClearFor: 1,
		}
		if a.For != nil {
			rule.For = *a.For
		}
		if a.ClearFor != nil {
			rule.ClearFor = *a.ClearFor
		}
		if rule.For < 1 || rule.For > 1000 {
			add("for must be between 1 and 1000")
		}
		if rule.ClearFor < 1 || rule.ClearFor > 1000 {
			add("clear_for must be between 1 and 1000")
		}
		if a.Repeat != nil {
			rule.Repeat = time.Duration(*a.Repeat)
		}
		if rule.Repeat < 0 || rule.Repeat > 30*24*time.Hour {
			add("repeat must be between 0 and 720h")
		}
		if len(a.Conditions) == 0 || len(a.Conditions) > 16 {
			add("conditions must contain between 1 and 16 entries")
		}
		for _, c := range a.Conditions {
			field := strings.TrimSpace(c.Field)
			if !validAlertField(field) {
				add("unsupported condition field %q", field)
			}
			switch c.Op {
			case "gt", "gte", "lt", "lte", "eq", "ne":
			default:
				add("unsupported condition operator %q", c.Op)
			}
			if math.IsNaN(c.Value) || math.IsInf(c.Value, 0) {
				add("condition value must be finite")
			}
			rule.Conditions = append(rule.Conditions, Condition{Field: field, Op: c.Op, Value: c.Value})
		}
		for _, group := range rule.On.Groups {
			if _, err := path.Match(group, "test"); err != nil {
				add("invalid group pattern %q", group)
			}
		}
		for _, pattern := range append(append([]string(nil), rule.On.Targets...), rule.On.Probes...) {
			if _, err := path.Match(pattern, "test"); err != nil {
				add("invalid selector pattern %q", pattern)
			}
		}
		if len(a.Notify) == 0 {
			add("notify requires at least one notifier")
		}
		nseen := make(map[string]bool)
		for _, n := range a.Notify {
			if nseen[n] {
				add("duplicate notifier %q", n)
			}
			nseen[n] = true
			if _, ok := rt.Notifiers[n]; !ok {
				add("unknown notifier %q", n)
			}
		}
		rule.Notify = append([]string(nil), a.Notify...)
		if len(problems) > 0 {
			*errs = append(*errs, fmt.Sprintf("alerts[%d] (name=%q): %s", i, a.Name, strings.Join(problems, ", ")))
			continue
		}
		rt.Alerts = append(rt.Alerts, rule)
	}
}

func validAlertField(f string) bool {
	switch f {
	case "loss_pct", "rtt_median_ms", "rtt_avg_ms", "rtt_max_ms", "rtt_stddev_ms":
		return true
	default:
		return false
	}
}

// ActiveAssignments returns the assignments executed by one agent. An empty
// agent ID selects central/local assignments.
func (r *Runtime) ActiveAssignments(agentID string) []model.Assignment {
	out := make([]model.Assignment, 0)
	for _, a := range r.Assignments {
		if a.AgentID == agentID {
			out = append(out, a)
		}
	}
	return out
}

// TargetByID looks up target metadata.
func (r *Runtime) TargetByID(id string) (model.TargetSpec, bool) {
	for _, t := range r.Targets {
		if t.ID == id {
			return t, true
		}
	}
	return model.TargetSpec{}, false
}

// ReloadSafe reports whether changing from old to new requires a restart.
func ReloadSafe(old, new *Runtime) bool {
	return old.Server.Listen == new.Server.Listen &&
		old.Server.DataDir == new.Server.DataDir &&
		old.Server.Workers == new.Server.Workers &&
		old.Server.TLSCert == new.Server.TLSCert &&
		old.Server.TLSKey == new.Server.TLSKey &&
		old.Server.TLSClientCA == new.Server.TLSClientCA &&
		old.AgentAuth.SigningKeyFile == new.AgentAuth.SigningKeyFile &&
		old.Storage == new.Storage
}
