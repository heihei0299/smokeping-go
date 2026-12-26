package config

import (
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
)

func TestParseAgentPublicKeyAndHost(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	doc := validServerConfig + `
agents:
  edge-1:
    public_key: "` + agentauth.EncodePublicKey(key.Public()) + `"
    host: host-a
`
	rt, err := Parse([]byte(doc), "test.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	reg, ok := rt.Agents["edge-1"]
	if !ok {
		t.Fatal("agent edge-1 missing")
	}
	if len(reg.PublicKey) == 0 || string(reg.PublicKey) != string(key.Public()) {
		t.Fatal("public key not parsed")
	}
	if reg.Host != "host-a" {
		t.Fatalf("host = %q, want host-a", reg.Host)
	}
	if reg.TokenHash != ([32]byte{}) {
		t.Fatal("token hash must stay empty when only public_key is set")
	}
}

func TestParseAgentRequiresTokenOrPublicKey(t *testing.T) {
	doc := validServerConfig + `
agents:
  edge-1:
    host: host-a
`
	if _, err := Parse([]byte(doc), "test.yaml", ModeServer); err == nil {
		t.Fatal("agent without token or public_key must be rejected")
	}
}

func TestParseAgentRejectsBadPublicKeyAndHost(t *testing.T) {
	cases := map[string]string{
		"short public key": validServerConfig + `
agents:
  edge-1:
    public_key: "AAAA"
`,
		"invalid host": validServerConfig + `
agents:
  edge-1:
    token: ` + strings.Repeat("t", 24) + `
    host: "bad host!"
`,
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), "test.yaml", ModeServer); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestParseAgentAuthDefaultsAndOverrides(t *testing.T) {
	rt, err := Parse([]byte(validServerConfig), "test.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if rt.AgentAuth.ClockSkew != 5*time.Minute || rt.AgentAuth.MaxNoncePerAgent != 1024 {
		t.Fatalf("unexpected agent_auth defaults: %+v", rt.AgentAuth)
	}
	if len(rt.AgentAuth.RevokedHosts) != 0 {
		t.Fatalf("revoked hosts must start empty: %+v", rt.AgentAuth.RevokedHosts)
	}

	doc := validServerConfig + `
agent_auth:
  clock_skew: 30s
  max_nonce_per_agent: 128
  revoked_hosts: [host-a, host-b]
`
	rt, err = Parse([]byte(doc), "test.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if rt.AgentAuth.ClockSkew != 30*time.Second || rt.AgentAuth.MaxNoncePerAgent != 128 {
		t.Fatalf("agent_auth overrides not applied: %+v", rt.AgentAuth)
	}
	if !rt.AgentAuth.RevokedHosts["host-a"] || !rt.AgentAuth.RevokedHosts["host-b"] {
		t.Fatalf("revoked hosts not applied: %+v", rt.AgentAuth.RevokedHosts)
	}
}

func TestParseAgentAuthRejectsOutOfRange(t *testing.T) {
	cases := map[string]string{
		"clock skew too small":  validServerConfig + "\nagent_auth:\n  clock_skew: 5s\n",
		"clock skew too large":  validServerConfig + "\nagent_auth:\n  clock_skew: 30m\n",
		"nonce limit too small": validServerConfig + "\nagent_auth:\n  max_nonce_per_agent: 4\n",
		"invalid revoked host":  validServerConfig + "\nagent_auth:\n  revoked_hosts: [\"bad host!\"]\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), "test.yaml", ModeServer); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestParseAgentClientKeyDefaults(t *testing.T) {
	base := `agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  state_dir: "/tmp/agent-state"
`
	rt, err := Parse([]byte(base), "agent.yaml", ModeAgent)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if rt.AgentClient.KeyFile != "/tmp/agent-state/agent.key" {
		t.Fatalf("key_file default = %q", rt.AgentClient.KeyFile)
	}

	tokenDoc := base + "  token: " + strings.Repeat("t", 24) + "\n"
	rt, err = Parse([]byte(tokenDoc), "agent.yaml", ModeAgent)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if rt.AgentClient.KeyFile != "" {
		t.Fatalf("token-only agent must keep legacy auth, key_file = %q", rt.AgentClient.KeyFile)
	}

	explicit := base + "  key_file: \"/etc/smokeping/edge.key\"\n"
	rt, err = Parse([]byte(explicit), "agent.yaml", ModeAgent)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if rt.AgentClient.KeyFile != "/etc/smokeping/edge.key" {
		t.Fatalf("explicit key_file = %q", rt.AgentClient.KeyFile)
	}

	relative := base + "  key_file: \"edge.key\"\n"
	if _, err := Parse([]byte(relative), "agent.yaml", ModeAgent); err == nil {
		t.Fatal("relative key_file must be rejected")
	}
}

func TestParseAgentAuthPhase2DefaultsAndOverrides(t *testing.T) {
	rt, err := Parse([]byte(validServerConfig), "test.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if rt.AgentAuth.SigningKeyFile != "/tmp/smokeping-test/agent-auth.key" {
		t.Fatalf("signing_key_file default = %q", rt.AgentAuth.SigningKeyFile)
	}
	if rt.AgentAuth.SessionTTL != time.Hour || rt.AgentAuth.EnrollmentTTL != 10*time.Minute {
		t.Fatalf("unexpected session/enrollment defaults: %+v", rt.AgentAuth)
	}
	if rt.AgentAuth.Attestation.Mode != "" {
		t.Fatalf("attestation must default to disabled: %+v", rt.AgentAuth.Attestation)
	}

	doc := validServerConfig + `
agent_auth:
  signing_key_file: "/var/lib/smokeping/auth.key"
  session_ttl: 30m
  enrollment_ttl: 5m
  attestation:
    mode: k8s
    k8s_issuer: "https://kubernetes.default.svc"
    k8s_audience: "smokeping-agent"
    k8s_jwks_file: "/var/run/jwks.json"
    k8s_namespace: monitoring
`
	rt, err = Parse([]byte(doc), "test.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if rt.AgentAuth.SigningKeyFile != "/var/lib/smokeping/auth.key" ||
		rt.AgentAuth.SessionTTL != 30*time.Minute || rt.AgentAuth.EnrollmentTTL != 5*time.Minute {
		t.Fatalf("agent_auth overrides not applied: %+v", rt.AgentAuth)
	}
	att := rt.AgentAuth.Attestation
	if att.Mode != "k8s" || att.K8sNamespace != "monitoring" || att.K8sJWKSFile != "/var/run/jwks.json" {
		t.Fatalf("attestation not applied: %+v", att)
	}
}

func TestParseAgentAuthPhase2RejectsBadValues(t *testing.T) {
	cases := map[string]string{
		"relative signing key":     validServerConfig + "\nagent_auth:\n  signing_key_file: auth.key\n",
		"session ttl too small":    validServerConfig + "\nagent_auth:\n  session_ttl: 10s\n",
		"enrollment ttl too large": validServerConfig + "\nagent_auth:\n  enrollment_ttl: 48h\n",
		"unknown attestation mode": validServerConfig + "\nagent_auth:\n  attestation:\n    mode: bogus\n",
		"attestation missing issuer": validServerConfig + `
agent_auth:
  attestation:
    mode: k8s
    k8s_audience: smokeping-agent
    k8s_jwks_file: /var/run/jwks.json
    k8s_namespace: monitoring
`,
		"attestation both jwks sources": validServerConfig + `
agent_auth:
  attestation:
    mode: k8s
    k8s_issuer: "https://kubernetes.default.svc"
    k8s_audience: smokeping-agent
    k8s_jwks_file: /var/run/jwks.json
    k8s_jwks_url: "https://kubernetes.default.svc/openid/v1/jwks"
    k8s_namespace: monitoring
`,
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), "test.yaml", ModeServer); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestParseAgentEnrollmentRegistration(t *testing.T) {
	doc := validServerConfig + `
agents:
  edge-1:
    enrollment: true
    host: host-a
`
	rt, err := Parse([]byte(doc), "test.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	reg, ok := rt.Agents["edge-1"]
	if !ok || !reg.Enrollment || reg.Host != "host-a" {
		t.Fatalf("enrollment registration = %+v", reg)
	}
}

func TestParseAgentClientEnrollmentOptions(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	doc := `agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  state_dir: "/tmp/agent-state"
  enrollment_token: "` + strings.Repeat("e", 32) + `"
  server_public_key: "` + agentauth.EncodePublicKey(key.Public()) + `"
  client_cert: "/etc/smokeping/agent.crt"
  client_key: "/etc/smokeping/agent.key"
  attestation_file: "/var/run/secrets/token"
`
	rt, err := Parse([]byte(doc), "agent.yaml", ModeAgent)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	c := rt.AgentClient
	if c.EnrollmentToken != strings.Repeat("e", 32) || len(c.ServerPublicKey) == 0 ||
		c.ClientCert != "/etc/smokeping/agent.crt" || c.ClientKey != "/etc/smokeping/agent.key" ||
		c.AttestationFile != "/var/run/secrets/token" {
		t.Fatalf("agent client options = %+v", c)
	}
	if c.KeyFile != "/tmp/agent-state/agent.key" {
		t.Fatalf("key_file default = %q", c.KeyFile)
	}

	for name, bad := range map[string]string{
		"cert without key": strings.Replace(doc, "  client_key: \"/etc/smokeping/agent.key\"\n", "", 1),
		"relative cert":    strings.Replace(doc, "/etc/smokeping/agent.crt", "agent.crt", 1),
		"bad server key":   strings.Replace(doc, agentauth.EncodePublicKey(key.Public()), "AAAA", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(bad), "agent.yaml", ModeAgent); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestParseAgentAuthCloudAndTPMAttestation(t *testing.T) {
	cloudDoc := validServerConfig + `
agent_auth:
  attestation:
    mode: cloud
    cloud_issuer: "https://oidc.example.com"
    cloud_audience: smokeping-agent
    cloud_jwks_file: /var/run/cloud-jwks.json
    cloud_subject: "instance:{agent_id}"
`
	rt, err := Parse([]byte(cloudDoc), "test.yaml", ModeServer)
	if err != nil {
		t.Fatalf("cloud config: %v", err)
	}
	att := rt.AgentAuth.Attestation
	if att.Mode != "cloud" || att.CloudIssuer != "https://oidc.example.com" ||
		att.CloudSubject != "instance:{agent_id}" || att.CloudJWKSFile != "/var/run/cloud-jwks.json" {
		t.Fatalf("cloud attestation not applied: %+v", att)
	}

	digest := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tpmDoc := validServerConfig + `
agent_auth:
  attestation:
    mode: tpm
    tpm_ak_public_key_file: /var/lib/smokeping/ak.pem
    tpm_expected_pcr_digests:
      - "` + digest + `"
`
	rt, err = Parse([]byte(tpmDoc), "test.yaml", ModeServer)
	if err != nil {
		t.Fatalf("tpm config: %v", err)
	}
	att = rt.AgentAuth.Attestation
	if att.Mode != "tpm" || att.TPMAKPublicKeyFile != "/var/lib/smokeping/ak.pem" ||
		len(att.TPMExpectedPCRDigests) != 1 || att.TPMExpectedPCRDigests[0] != digest {
		t.Fatalf("tpm attestation not applied: %+v", att)
	}

	bad := map[string]string{
		"cloud missing subject": validServerConfig + `
agent_auth:
  attestation:
    mode: cloud
    cloud_issuer: "https://oidc.example.com"
    cloud_audience: smokeping-agent
    cloud_jwks_file: /var/run/cloud-jwks.json
`,
		"cloud subject without placeholder": validServerConfig + `
agent_auth:
  attestation:
    mode: cloud
    cloud_issuer: "https://oidc.example.com"
    cloud_audience: smokeping-agent
    cloud_jwks_file: /var/run/cloud-jwks.json
    cloud_subject: "instance:fixed"
`,
		"tpm relative ak file": validServerConfig + `
agent_auth:
  attestation:
    mode: tpm
    tpm_ak_public_key_file: ak.pem
    tpm_expected_pcr_digests: ["` + digest + `"]
`,
		"tpm missing digests": validServerConfig + `
agent_auth:
  attestation:
    mode: tpm
    tpm_ak_public_key_file: /var/lib/smokeping/ak.pem
`,
		"tpm bad digest": validServerConfig + `
agent_auth:
  attestation:
    mode: tpm
    tpm_ak_public_key_file: /var/lib/smokeping/ak.pem
    tpm_expected_pcr_digests: ["nothex"]
`,
	}
	for name, doc := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), "test.yaml", ModeServer); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestParseAgentRejectsCombinedAuthMethods(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("t", 24)
	for name, doc := range map[string]string{
		"token with public_key": validServerConfig + `
agents:
  edge-1:
    token: ` + token + `
    public_key: "` + agentauth.EncodePublicKey(key.Public()) + `"
`,
		"token with enrollment": validServerConfig + `
agents:
  edge-1:
    token: ` + token + `
    enrollment: true
`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), "test.yaml", ModeServer); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}

	for name, doc := range map[string]string{
		"token with enrollment_token": `agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  token: ` + token + `
  enrollment_token: ` + token + `
  state_dir: "/tmp/agent-state"
`,
		"token with key_file": `agent:
  id: edge-1
  server_url: "https://monitor.example.com"
  token: ` + token + `
  key_file: "/tmp/agent.key"
  state_dir: "/tmp/agent-state"
`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), "agent.yaml", ModeAgent); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}
