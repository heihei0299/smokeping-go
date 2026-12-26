package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

func compileServer(y serverYAML, rt *Runtime) error {
	s := settings.ServerConfig{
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
	s := settings.StorageConfig{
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
		samples, spacing, timeout, interval, payload := compileProbeTiming(p, add)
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

// compileProbeTiming resolves the probe timing and payload defaults, records
// validation problems in configuration order, and returns the values used to
// build the ProbeSpec.
func compileProbeTiming(p probeYAML, add func(string, ...any)) (samples int, spacing, timeout, interval time.Duration, payload int) {
	samples = 5
	if p.Samples != nil {
		samples = *p.Samples
	}
	if samples < 1 || samples > 100 {
		add("samples must be between 1 and 100")
	}
	spacing = time.Second
	if p.Spacing != nil {
		spacing = time.Duration(*p.Spacing)
	}
	if spacing <= 0 || spacing > time.Hour {
		add("spacing must be greater than 0 and at most 1h")
	}
	timeout = 2 * time.Second
	if p.Timeout != nil {
		timeout = time.Duration(*p.Timeout)
	}
	if timeout <= 0 || timeout > 10*time.Minute {
		add("timeout must be greater than 0 and at most 10m")
	}
	interval = time.Minute
	if p.Interval != nil {
		interval = time.Duration(*p.Interval)
	}
	if interval < time.Second || interval > 24*time.Hour {
		add("interval must be between 1s and 24h")
	}
	if interval >= time.Second && interval%time.Second != 0 {
		add("interval must be a whole number of seconds")
	}
	payload = 56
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
	return samples, spacing, timeout, interval, payload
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
func compileNotifiers(raw map[string]notifierYAML, rt *Runtime, errs *[]string) {
	for name, n := range raw {
		var problems []string
		add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }
		if !idPattern.MatchString(name) {
			add("invalid notifier name")
		}
		out := settings.Notifier{Name: name, Type: n.Type, AllowInsecure: n.AllowInsecure, TLS: n.TLS, From: n.From, Host: n.Host, To: append([]string(nil), n.To...), Timeout: 10 * time.Second}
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
			reg      settings.AgentRegistration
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
		a.Attestation = settings.AttestationConfig{}
	case "k8s":
		cfg := settings.AttestationConfig{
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
		cfg := settings.AttestationConfig{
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
		cfg := settings.AttestationConfig{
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
	c := &settings.AgentClientConfig{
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
		rule := settings.AlertRule{
			Name: a.Name, On: settings.AlertScope{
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
			rule.Conditions = append(rule.Conditions, settings.Condition{Field: field, Op: c.Op, Value: c.Value})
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
