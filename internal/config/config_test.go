package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/model"
)

const validServerConfig = `
server:
  listen: "127.0.0.1:8080"
  data_dir: "/tmp/smokeping-test"
probes:
  icmp:
    type: ping
    samples: 3
    spacing: 100ms
    timeout: 1s
    interval: 30s
  web:
    type: tcping
    port: 443
    samples: 2
    spacing: 200ms
    timeout: 1s
    interval: 30s
targets:
  - id: example
    title: Example
    group: Internet/Web
    host: 127.0.0.1
    probes: [icmp, web]
`

func TestParseServerValidAndDefaults(t *testing.T) {
	rt, err := Parse([]byte(validServerConfig), "test.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	s := rt.Probes["icmp"]
	if s.Family != model.FamilyAuto || s.PayloadSize != 56 || s.Interval != 30*time.Second {
		t.Fatalf("unexpected probe defaults: %+v", s)
	}
	if len(rt.Targets) != 1 || rt.Targets[0].Title != "Example" || rt.Targets[0].Group != "Internet/Web" {
		t.Fatalf("unexpected targets: %+v", rt.Targets)
	}
	if len(rt.Assignments) != 2 {
		t.Fatalf("expected two assignments, got %d", len(rt.Assignments))
	}
	if rt.Server.Workers != 64 || rt.Server.Freshness != 10*time.Minute {
		t.Fatalf("unexpected server defaults: %+v", rt.Server)
	}
	if rt.Storage.Raw != 48*time.Hour || rt.Storage.Rollup1h != 730*24*time.Hour {
		t.Fatalf("unexpected storage defaults: %+v", rt.Storage)
	}
}

func TestParseRejectsStrictAndSemanticErrors(t *testing.T) {
	cases := map[string]string{
		"unknown top-level field": validServerConfig + "\nextra: true\n",
		"unknown probe field":     strings.Replace(validServerConfig, "samples: 3", "samples: 3\n    bogus: 1", 1),
		"missing probe reference": strings.Replace(validServerConfig, "probes: [icmp, web]", "probes: [icmp, missing]", 1),
		"tcp missing port":        strings.Replace(validServerConfig, "port: 443", "samples: 1", 1),
		"sampling budget":         strings.Replace(validServerConfig, "interval: 30s\n  web", "interval: 1s\n  web", 1),
		"fractional interval":     strings.Replace(validServerConfig, "interval: 30s\n  web", "interval: 1500ms\n  web", 1),
		"invalid host":            strings.Replace(validServerConfig, "host: 127.0.0.1", "host: bad host!", 1),
		"duplicate target": validServerConfig + `
  - id: example
    host: 127.0.0.2
    probes: [icmp]
`,
		"unknown agent": strings.Replace(validServerConfig, "    probes: [icmp, web]", "    probes: [icmp, web]\n    agent: edge1", 1),
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(doc), "test.yaml", ModeServer); err == nil {
				t.Fatal("expected configuration error")
			}
		})
	}
}

func TestProbeTimeoutChangesDoNotChangeSeriesIdentity(t *testing.T) {
	base, err := Parse([]byte(validServerConfig), "base.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	changedDoc := strings.Replace(validServerConfig, "timeout: 1s\n    interval: 30s\n  web", "timeout: 2s\n    interval: 30s\n  web", 1)
	changed, err := Parse([]byte(changedDoc), "changed.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if base.Assignments[0].SeriesKey != changed.Assignments[0].SeriesKey {
		t.Fatal("timeout/sample-shaping change must not reset series identity")
	}
	hostChanged := strings.Replace(validServerConfig, "host: 127.0.0.1", "host: 127.0.0.2", 1)
	moved, err := Parse([]byte(hostChanged), "moved.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if base.Assignments[0].SeriesKey == moved.Assignments[0].SeriesKey {
		t.Fatal("host change must create a new series")
	}
	portChanged := strings.Replace(validServerConfig, "port: 443", "port: 8443", 1)
	otherPort, err := Parse([]byte(portChanged), "port.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if base.Assignments[1].SeriesKey == otherPort.Assignments[1].SeriesKey {
		t.Fatal("target probe port change must create a new series")
	}
}

func TestSecretEnvAndFileResolution(t *testing.T) {
	secret := "super-secret-webhook-value"
	fileSecret := "agent-token-from-a-file-123456789"
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(fileSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_WEBHOOK_SECRET", secret)
	doc := validServerConfig + `
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:9000/hook
    secret: "${TEST_WEBHOOK_SECRET}"
agents:
  edge1:
    token: "@file:` + path + `"
alerts:
  - name: loss
    conditions:
      - {field: loss_pct, op: gte, value: 20}
    for: 2
    clear_for: 2
    repeat: 1h
    notify: [hook]
`
	rt, err := Parse([]byte(doc), "secrets.yaml", ModeServer)
	if err != nil {
		t.Fatalf("parse with secrets: %v", err)
	}
	if got := rt.Notifiers["hook"].Secret; got != secret {
		t.Fatalf("env secret not resolved")
	}
	if rt.Agents["edge1"].TokenHash == ([32]byte{}) {
		t.Fatal("agent token hash missing")
	}
	if got := rt.Alerts[0].For; got != 2 {
		t.Fatalf("alert for = %d", got)
	}
	// Error messages must not echo secret values.
	bad := strings.Replace(doc, "http://127.0.0.1:9000/hook", "ftp://bad", 1)
	_, err = Parse([]byte(bad), "bad.yaml", ModeServer)
	if err == nil {
		t.Fatal("expected invalid URL error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), fileSecret) {
		t.Fatalf("configuration error leaked a secret: %v", err)
	}
}

func TestMissingSecretEnvironmentFails(t *testing.T) {
	doc := validServerConfig + `
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:9000/hook
    secret: "${SMOKEPING_TEST_SURELY_UNSET}"
`
	old, had := os.LookupEnv("SMOKEPING_TEST_SURELY_UNSET")
	_ = os.Unsetenv("SMOKEPING_TEST_SURELY_UNSET")
	t.Cleanup(func() {
		if had {
			_ = os.Setenv("SMOKEPING_TEST_SURELY_UNSET", old)
		}
	})
	if _, err := Parse([]byte(doc), "bad.yaml", ModeServer); err == nil {
		t.Fatal("missing environment variable should fail validation")
	}
}

func TestReloadSafetyRequiresRestartOnlyForProcessSettings(t *testing.T) {
	old, err := Parse([]byte(validServerConfig), "a.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	changedTitle := strings.Replace(validServerConfig, "title: Example", "title: Renamed", 1)
	hot, err := Parse([]byte(changedTitle), "b.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if !ReloadSafe(old, hot) {
		t.Fatal("title change should be hot reloadable")
	}
	changedWorkers := strings.Replace(validServerConfig, "  data_dir: \"/tmp/smokeping-test\"", "  data_dir: \"/tmp/smokeping-test\"\n  workers: 8", 1)
	ws, err := Parse([]byte(changedWorkers), "c.yaml", ModeServer)
	if err != nil {
		t.Fatal(err)
	}
	if ReloadSafe(old, ws) {
		t.Fatal("worker change must require restart")
	}
}

func TestAgentMode(t *testing.T) {
	doc := `
agent:
  id: edge1
  server_url: https://monitor.example.test
  token: "${TEST_AGENT_TOKEN_1234567890}"
  state_dir: /tmp/agent-state
`
	t.Setenv("TEST_AGENT_TOKEN_1234567890", "token-value-1234567890-abcdef")
	rt, err := Parse([]byte(doc), "agent.yaml", ModeAgent)
	if err != nil {
		t.Fatalf("parse agent: %v", err)
	}
	if rt.AgentClient == nil || rt.AgentClient.ID != "edge1" || rt.AgentClient.PollInterval != 30*time.Second {
		t.Fatalf("unexpected agent config: %+v", rt.AgentClient)
	}
	plain := strings.Replace(doc, "https://monitor.example.test", "http://monitor.example.test", 1)
	if _, err := Parse([]byte(plain), "plain.yaml", ModeAgent); err == nil {
		t.Fatal("non-loopback plain HTTP should require explicit opt-in")
	}
}

func TestAlertValidation(t *testing.T) {
	base := validServerConfig + `
notifiers:
  hook:
    type: webhook
    url: http://127.0.0.1:9000/hook
`
	badDocs := []string{
		base + `
alerts:
  - name: bad
    conditions: [{field: nope, op: gte, value: 1}]
    notify: [hook]
`,
		base + `
alerts:
  - name: bad
    conditions: [{field: loss_pct, op: gte, value: 1}]
    notify: [missing]
`,
		base + `
alerts:
  - name: bad
    conditions: [{field: loss_pct, op: gte, value: 1}]
    for: 0
    notify: [hook]
`,
	}
	for i, doc := range badDocs {
		if _, err := Parse([]byte(doc), "bad-alert.yaml", ModeServer); err == nil {
			t.Errorf("case %d: expected alert validation error", i)
		}
	}
}

func TestSMTPHeaderInjectionIsRejected(t *testing.T) {
	doc := validServerConfig + `
notifiers:
  mail:
    type: smtp
    host: "mail.example.test"
    from: "monitor@example.test\r\nBcc: attacker@example.test"
    to: ["ops@example.test"]
`
	if _, err := Parse([]byte(doc), "smtp-bad-from.yaml", ModeServer); err == nil {
		t.Fatal("SMTP from containing CRLF must be rejected")
	}
	doc = validServerConfig + `
notifiers:
  mail:
    type: smtp
    host: "mail example.test"
    from: "monitor@example.test"
    to: ["ops@example.test"]
`
	if _, err := Parse([]byte(doc), "smtp-bad-host.yaml", ModeServer); err == nil {
		t.Fatal("SMTP host containing whitespace must be rejected")
	}
}

func TestParseRejectsTrailingMalformedYAML(t *testing.T) {
	if _, err := Parse([]byte(validServerConfig+"\n---\nserver: [\n"), "malformed.yaml", ModeServer); err == nil {
		t.Fatal("malformed trailing YAML document must be rejected")
	}
	_, err := Parse([]byte(validServerConfig+"\n---\nserver: {}\n"), "second.yaml", ModeServer)
	if err == nil || !strings.Contains(err.Error(), "multiple YAML documents") {
		t.Fatalf("valid second document should report unsupported multiple documents, got %v", err)
	}
}

func TestParseHostIPv6ZoneLiterals(t *testing.T) {
	doc := strings.Replace(validServerConfig, "host: 127.0.0.1", "host: fe80::1%eth0", 1)
	rt, err := Parse([]byte(doc), "zone.yaml", ModeServer)
	if err != nil {
		t.Fatalf("scoped link-local IPv6 host should be accepted: %v", err)
	}
	if rt.Targets[0].Host != "fe80::1%eth0" {
		t.Fatalf("host = %q", rt.Targets[0].Host)
	}
	for _, host := range []string{
		"[fe80::1]",
		"fe80::1%",
		"fe80::1%eth0%1",
		"fe80::1%eth 0",
		"::ffff:127.0.0.1%lo",
		"127.0.0.1%eth0",
		"example.com:80",
	} {
		doc := strings.Replace(validServerConfig, "host: 127.0.0.1", "host: "+host, 1)
		if _, err := Parse([]byte(doc), "bad-zone.yaml", ModeServer); err == nil {
			t.Errorf("host %q should be rejected", host)
		}
	}
}

func TestAgentTokenValidation(t *testing.T) {
	valid := []string{strings.Repeat("a", 24), strings.Repeat("b", 4096)}
	invalid := map[string]string{
		"too short":       strings.Repeat("a", 23),
		"too long":        strings.Repeat("a", 4097),
		"space":           strings.Repeat("a", 23) + " ",
		"tab":             strings.Repeat("a", 23) + "\t",
		"carriage return": strings.Repeat("a", 23) + "\r",
		"line feed":       strings.Repeat("a", 23) + "\n",
		"control":         strings.Repeat("a", 23) + "\x01",
	}
	for i, token := range valid {
		for _, mode := range []Mode{ModeServer, ModeAgent} {
			if err := parseTokenConfig(t, mode, token); err != nil {
				t.Fatalf("valid token %d mode=%v: %v", i, mode, err)
			}
		}
	}
	for name, token := range invalid {
		for _, mode := range []Mode{ModeServer, ModeAgent} {
			t.Run(fmt.Sprintf("%s/mode%d", name, mode), func(t *testing.T) {
				if err := parseTokenConfig(t, mode, token); err == nil {
					t.Fatalf("token %q should be rejected in mode %v", name, mode)
				}
			})
		}
	}
}

func parseTokenConfig(t *testing.T, mode Mode, token string) error {
	t.Helper()
	t.Setenv("SMOKEPING_TEST_AGENT_TOKEN", token)
	var doc string
	if mode == ModeAgent {
		doc = `
agent:
  id: edge1
  server_url: https://monitor.example.test
  token: "${SMOKEPING_TEST_AGENT_TOKEN}"
  state_dir: /tmp/agent-state
`
	} else {
		doc = validServerConfig + `
agents:
  edge1:
    token: "${SMOKEPING_TEST_AGENT_TOKEN}"
`
	}
	_, err := Parse([]byte(doc), "token.yaml", mode)
	return err
}

func TestProbeSamplingBudgetIncludesDNSAndJitter(t *testing.T) {
	cases := []struct {
		name     string
		samples  int
		spacing  string
		timeout  string
		interval string
		ok       bool
	}{
		{"exact boundary", 1, "1s", "4500ms", "10s", true},
		{"dns timeout exceeds budget", 1, "1s", "4600ms", "10s", false},
		{"jitter exceeds budget", 1, "1s", "5s", "10s", false},
		{"jitter cap exact boundary", 1, "1s", "14s", "30s", true},
		{"jitter cap exceeded", 1, "1s", "14100ms", "30s", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc := fmt.Sprintf(`probes:
  p:
    type: ping
    samples: %d
    spacing: %s
    timeout: %s
    interval: %s
targets:
  - id: t
    host: 127.0.0.1
    probes: [p]
`, tc.samples, tc.spacing, tc.timeout, tc.interval)
			_, err := Parse([]byte(doc), "budget.yaml", ModeServer)
			if (err == nil) != tc.ok {
				t.Fatalf("parse error = %v, want ok=%v", err, tc.ok)
			}
		})
	}
}
