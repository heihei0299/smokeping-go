//go:build unix

// Package e2e contains black-box end-to-end tests that build and run the real
// smokeping binary. Run them with:
//
//	go test -count=1 ./e2e
//	go test -race -count=1 ./e2e
//
// In -short mode the test is skipped before the binary is built. TestMain
// builds the CLI into a temporary directory (removed after the test process
// exits); every config, SQLite database, spool, and log lives under the
// test's t.TempDir(). Subprocesses are stopped during cleanup, listeners and
// goroutines are closed and joined, and no external network or Python is used.
//
// If ICMP sockets are unavailable to the test user, only the ICMP-dependent
// assertions (the `once` icmp check and the loopback-icmp series checks) are
// skipped, with the reason logged; the remaining scenarios still run.
package e2e

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
)

const (
	agentToken          = "e2e-agent-token-0123456789abcdef"
	webhookSecret       = "e2e-secret-value"
	webhookCustomHeader = "X-E2E-Test"
	webhookCustomValue  = "smokeping"
	alertRuleName       = "closed-port-high-loss"
	edgeAgentID         = "edge-1"

	targetICMP   = "loopback-icmp"
	targetTCP    = "loopback-tcp"
	targetUDP    = "loopback-udp"
	targetAgent  = "agent-target"
	targetClosed = "closed-tcp"
)

var allTargetIDs = []string{targetICMP, targetTCP, targetUDP, targetAgent, targetClosed}

var (
	testBinary string
	buildErr   error
)

func moduleRoot() (string, error) {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("runtime.Caller could not locate the test source file")
	}
	// file is <module root>/e2e/e2e_test.go
	return filepath.Dir(filepath.Dir(file)), nil
}

func buildCLI(root, out string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-o", out, "./cmd/smokeping")
	cmd.Dir = root
	combined, err := cmd.CombinedOutput()
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("go build timed out: %w", ctx.Err())
		}
		return fmt.Errorf("go build -o %s ./cmd/smokeping: %w: %s", out, err, strings.TrimSpace(string(combined)))
	}
	return nil
}

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		os.Exit(m.Run())
	}
	cleanup := func() {}
	if root, err := moduleRoot(); err != nil {
		buildErr = err
	} else if dir, err := os.MkdirTemp("", "smokeping-e2e-bin-"); err != nil {
		buildErr = fmt.Errorf("create temporary binary directory: %w", err)
	} else {
		testBinary = filepath.Join(dir, "smokeping")
		cleanup = func() { _ = os.RemoveAll(dir) }
		if err := buildCLI(root, testBinary); err != nil {
			buildErr = err
		}
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type onceOutput struct {
	Sent       int     `json:"sent"`
	Received   int     `json:"received"`
	LossPct    float64 `json:"loss_pct"`
	Infra      bool    `json:"infrastructure_failure"`
	Detail     string  `json:"detail"`
	Error      string  `json:"error"`
	TargetID   string  `json:"target_id"`
	ProbeName  string  `json:"probe_name"`
	ProbeType  string  `json:"probe_type"`
	Resolved   string  `json:"resolved_addr"`
	DurationMS int64   `json:"duration_ms"`
}

type seriesView struct {
	Key         string   `json:"series_key"`
	ProbeName   string   `json:"probe_name"`
	ProbeType   string   `json:"probe_type"`
	AgentID     string   `json:"agent_id"`
	Host        string   `json:"host"`
	HasData     bool     `json:"has_data"`
	Sent        int      `json:"sent"`
	Received    int      `json:"received"`
	LossPct     *float64 `json:"loss_pct"`
	Error       string   `json:"error"`
	RTTMedianMS *float64 `json:"rtt_median_ms"`
}

type targetView struct {
	ID      string       `json:"id"`
	Title   string       `json:"title"`
	Group   string       `json:"group"`
	Host    string       `json:"host"`
	AgentID string       `json:"agent_id"`
	Series  []seriesView `json:"series"`
}

// targetsResponse mirrors the flat targets list returned by /api/v1/targets.
type targetsResponse struct {
	Targets []targetView `json:"targets"`
}

type statusResponse struct {
	Version       string            `json:"version"`
	ConfigVersion string            `json:"config_version"`
	Targets       int               `json:"targets"`
	SeriesActive  int               `json:"series_active"`
	Counters      map[string]uint64 `json:"counters"`
}

type seriesPoint struct {
	T       int64 `json:"t"`
	HasData bool  `json:"has_data"`
}

type seriesQueryResponse struct {
	StepSeconds     int64         `json:"step_seconds"`
	IntervalSeconds int64         `json:"interval_seconds"`
	Points          []seriesPoint `json:"points"`
}

type alertRecord struct {
	Rule        string `json:"rule"`
	SeriesKey   string `json:"series_key"`
	State       string `json:"state"`
	FailCount   int    `json:"fail_count"`
	OKCount     int    `json:"ok_count"`
	TargetID    string `json:"target_id"`
	TargetTitle string `json:"target_title"`
}

type alertsResponse struct {
	Alerts []alertRecord `json:"alerts"`
}

type notificationRecord struct {
	ID        int64  `json:"id"`
	Notifier  string `json:"notifier"`
	Event     string `json:"event"`
	Status    string `json:"status"`
	Attempts  int    `json:"attempts"`
	LastError string `json:"last_error"`
}

type notificationsResponse struct {
	Notifications []notificationRecord `json:"notifications"`
}

type webhookPayload struct {
	Event     string  `json:"event"`
	Rule      string  `json:"rule"`
	SeriesKey string  `json:"series_key"`
	TargetID  string  `json:"target_id"`
	Sent      int     `json:"sent"`
	Received  int     `json:"received"`
	LossPct   float64 `json:"loss_pct"`
}

type serverConfigParams struct {
	httpPort       int
	dataDir        string
	tcpPort        int
	udpPort        int
	closedPort     int
	webhookURL     string
	agentPublicKey string
}

func buildServerConfig(p serverConfigParams) string {
	return fmt.Sprintf(`server:
  listen: "127.0.0.1:%d"
  data_dir: %q
  workers: 8
  freshness: 10m
storage:
  raw: 48h
  rollup_5m: 720h
  rollup_1h: 17520h
probes:
  icmp:
    type: ping
    family: ipv4
    samples: 2
    spacing: 100ms
    timeout: 300ms
    interval: 2s
  tcp:
    type: tcping
    port: %d
    samples: 2
    spacing: 100ms
    timeout: 500ms
    interval: 2s
  udp:
    type: udping
    mode: echo
    port: %d
    samples: 2
    spacing: 100ms
    timeout: 500ms
    interval: 2s
  closed:
    type: tcping
    port: %d
    samples: 2
    spacing: 100ms
    timeout: 500ms
    interval: 2s
targets:
  - id: loopback-icmp
    title: Loopback ICMP
    group: Lab
    host: 127.0.0.1
    probes: [icmp]
  - id: loopback-tcp
    title: Loopback TCP
    group: Lab
    host: 127.0.0.1
    probes: [tcp]
  - id: loopback-udp
    title: Loopback UDP
    group: Lab
    host: 127.0.0.1
    probes: [udp]
  - id: agent-target
    title: Agent TCP
    group: Agents
    host: 127.0.0.1
    probes: [tcp]
    agent: edge-1
  - id: closed-tcp
    title: Closed TCP
    group: Lab
    host: 127.0.0.1
    probes: [closed]
notifiers:
  local-webhook:
    type: webhook
    url: %q
    timeout: 2s
    secret: %q
    headers:
      X-E2E-Test: "smokeping"
alerts:
  - name: closed-port-high-loss
    on:
      targets: [closed-tcp]
    conditions:
      - field: loss_pct
        op: gte
        value: 50
    for: 1
    clear_for: 1
    notify: [local-webhook]
agents:
  edge-1:
    token: %q
    public_key: %q
    host: host-a
`, p.httpPort, p.dataDir, p.tcpPort, p.udpPort, p.closedPort, p.webhookURL, webhookSecret, agentToken, p.agentPublicKey)
}

func buildAgentConfig(httpPort int, stateDir, keyFile string) string {
	return fmt.Sprintf(`agent:
  id: edge-1
  server_url: "http://127.0.0.1:%d"
  key_file: %q
  state_dir: %q
  poll_interval: 1s
  max_offline: 1h
`, httpPort, keyFile, stateDir)
}

// validateLatestSeries checks the latest stored round for one target. It is
// called from the polling loop so transient rounds do not make the test flaky:
// the wait only completes once every expected target has a matching round.
func validateLatestSeries(id string, sv seriesView) error {
	if sv.Sent != 2 {
		return fmt.Errorf("%s: latest round sent=%d, want 2", id, sv.Sent)
	}
	loss, haveLoss := 0.0, false
	if sv.LossPct != nil {
		loss, haveLoss = *sv.LossPct, true
	}
	switch id {
	case targetICMP, targetTCP, targetUDP:
		if sv.Received != 2 || !haveLoss || loss != 0 {
			return fmt.Errorf("%s: latest round received=%d loss=%s error=%q, want received=2 loss=0", id, sv.Received, lossString(sv.LossPct), sv.Error)
		}
	case targetAgent:
		if sv.AgentID != edgeAgentID {
			return fmt.Errorf("%s: agent_id=%q, want %q", id, sv.AgentID, edgeAgentID)
		}
		if sv.Received != 2 || !haveLoss || loss != 0 {
			return fmt.Errorf("%s: latest round received=%d loss=%s error=%q, want received=2 loss=0", id, sv.Received, lossString(sv.LossPct), sv.Error)
		}
	case targetClosed:
		if sv.Received != 0 || !haveLoss || loss != 100 || sv.Error != "refused" {
			return fmt.Errorf("%s: latest round received=%d loss=%s error=%q, want received=0 loss=100 error=refused", id, sv.Received, lossString(sv.LossPct), sv.Error)
		}
	default:
		return fmt.Errorf("unknown target id %q", id)
	}
	return nil
}

func TestE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("end-to-end CLI test skipped in short mode")
	}
	if buildErr != nil {
		t.Fatalf("build CLI: %v", buildErr)
	}
	if testBinary == "" {
		t.Fatal("CLI binary was not built")
	}

	workDir := t.TempDir()
	dataDir := filepath.Join(workDir, "data")
	agentStateDir := filepath.Join(workDir, "agent-state")
	for _, dir := range []string{dataDir, agentStateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}

	// Local fixtures: a TCP listener for tcping, a UDP echo service for
	// udping, and a currently unused port for the closed-tcp target.
	tcpPort := startTCPListener(t)
	udpPort := startUDPEcho(t)
	// Reserve the closed and server ports while both temporary listeners are
	// open, so they are distinct from each other and from the bound TCP
	// listener above.
	reserved := reserveFreeTCPPorts(t, 2)
	closedPort, httpPort := reserved[0], reserved[1]
	base := fmt.Sprintf("http://127.0.0.1:%d", httpPort)

	hook := newWebhookSink(t)
	agentKey, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatalf("generate agent key: %v", err)
	}
	agentKeyFile := filepath.Join(workDir, "agent.key")
	if err := agentauth.SaveKey(agentKeyFile, agentKey); err != nil {
		t.Fatalf("save agent key: %v", err)
	}
	serverCfg := buildServerConfig(serverConfigParams{
		httpPort:       httpPort,
		dataDir:        dataDir,
		tcpPort:        tcpPort,
		udpPort:        udpPort,
		closedPort:     closedPort,
		webhookURL:     hook.URL(),
		agentPublicKey: agentauth.EncodePublicKey(agentKey.Public()),
	})
	agentCfg := buildAgentConfig(httpPort, agentStateDir, agentKeyFile)
	serverYAML := filepath.Join(workDir, "server.yaml")
	agentYAML := filepath.Join(workDir, "agent.yaml")
	writeFile(t, serverYAML, serverCfg)
	writeFile(t, agentYAML, agentCfg)

	t.Run("config_check", func(t *testing.T) {
		cases := []struct {
			name string
			args []string
			want string
		}{
			{"server", []string{"check", "--config", serverYAML}, "configuration OK (server)"},
			{"agent", []string{"check", "--config", agentYAML, "--agent"}, "configuration OK (agent)"},
		}
		for _, tc := range cases {
			stdout, stderr, code := runCLI(t, 20*time.Second, testBinary, tc.args...)
			if code != 0 {
				t.Fatalf("check %s exited %d; stdout=%q stderr=%q", tc.name, code, stdout, stderr)
			}
			if !strings.Contains(stdout, tc.want) {
				t.Errorf("check %s stdout does not contain %q: %q", tc.name, tc.want, stdout)
			}
			t.Logf("check %s: %s", tc.name, strings.TrimSpace(stdout))
		}
	})

	icmpAvailable := false
	icmpSkipReason := ""
	t.Run("once_icmp", func(t *testing.T) {
		stdout, stderr, code := runCLI(t, 20*time.Second, testBinary,
			"once", "--config", serverYAML, "--target", targetICMP, "--probe", "icmp", "--json")
		var out onceOutput
		parseErr := json.Unmarshal([]byte(stdout), &out)
		if code == 0 {
			if parseErr != nil {
				t.Fatalf("decode once JSON: %v; stdout=%q stderr=%q", parseErr, stdout, stderr)
			}
			if out.Sent != 2 || out.Received != 2 || out.LossPct != 0 {
				t.Fatalf("once icmp: sent=%d received=%d loss=%.1f, want sent=2 received=2 loss=0; stderr=%q",
					out.Sent, out.Received, out.LossPct, stderr)
			}
			icmpAvailable = true
			t.Logf("once icmp: sent=%d received=%d loss=%.1f resolved=%s duration_ms=%d",
				out.Sent, out.Received, out.LossPct, out.Resolved, out.DurationMS)
			return
		}
		// Only an environment-level ICMP socket permission failure is
		// skipped; any other non-zero exit remains a hard failure.
		lower := strings.ToLower(stdout + "\n" + stderr)
		permissionProblem := strings.Contains(lower, "icmp") &&
			(strings.Contains(lower, "permission") || strings.Contains(lower, "not permitted"))
		if parseErr == nil && out.Infra && permissionProblem {
			icmpSkipReason = strings.TrimSpace(out.Detail)
			if icmpSkipReason == "" {
				icmpSkipReason = strings.TrimSpace(stderr)
			}
			t.Skipf("ICMP probe unavailable in this environment (only ICMP-dependent assertions are skipped): %s", icmpSkipReason)
		}
		if parseErr != nil && permissionProblem {
			icmpSkipReason = strings.TrimSpace(stderr)
			t.Skipf("ICMP probe unavailable in this environment (only ICMP-dependent assertions are skipped): %s", icmpSkipReason)
		}
		t.Fatalf("once icmp exited %d: stdout=%q stderr=%q", code, stdout, stderr)
	})
	if !icmpAvailable && !t.Failed() {
		t.Logf("SKIP: ICMP-dependent assertions (once + loopback-icmp series) will not run: %s", icmpSkipReason)
	}

	serverLog := filepath.Join(workDir, "server.log")
	serverProc := startProcess(t, "server", testBinary,
		[]string{"serve", "--config", serverYAML, "--log-level", "debug"}, workDir, serverLog)

	client := newHTTPClient()
	t.Cleanup(client.CloseIdleConnections)

	health := waitFor(t, 20*time.Second, 150*time.Millisecond, "GET /healthz 200", func() (httpResponse, bool, error) {
		resp, err := getHTTP(client, base+"/healthz")
		if err != nil {
			return httpResponse{}, false, err
		}
		if resp.Status != http.StatusOK {
			return resp, false, fmt.Errorf("HTTP %d: %s", resp.Status, snippet(resp.Body))
		}
		return resp, true, nil
	})
	t.Logf("GET /healthz -> %d %q", health.Status, strings.TrimSpace(string(health.Body)))

	ready := waitFor(t, 20*time.Second, 150*time.Millisecond, "GET /readyz 200", func() (httpResponse, bool, error) {
		resp, err := getHTTP(client, base+"/readyz")
		if err != nil {
			return httpResponse{}, false, err
		}
		if resp.Status != http.StatusOK {
			return resp, false, fmt.Errorf("HTTP %d: %s", resp.Status, snippet(resp.Body))
		}
		return resp, true, nil
	})
	t.Logf("GET /readyz -> %d %q", ready.Status, strings.TrimSpace(string(ready.Body)))

	t.Run("http_endpoints", func(t *testing.T) {
		home := mustGet(t, client, base+"/")
		requireStatus(t, home, http.StatusOK, "GET /")
		if !strings.Contains(string(home.Body), "SmokePing") {
			t.Errorf("home page does not contain SmokePing (body %d bytes)", len(home.Body))
		}
		t.Logf("GET / -> 200, %d bytes", len(home.Body))

		js := mustGet(t, client, base+"/static/app.css?v=e2e")
		requireStatus(t, js, http.StatusOK, "GET /static/app.css")
		if len(js.Body) < 100 {
			t.Errorf("static app.css is only %d bytes", len(js.Body))
		}
		t.Logf("GET /static/app.css -> 200, %d bytes", len(js.Body))

		// A transport error would fail mustGet; a 404 is the expected response
		// (no directory listing) and must not abort the test.
		dir := mustGet(t, client, base+"/static/")
		requireStatus(t, dir, http.StatusNotFound, "GET /static/")
		t.Logf("GET /static/ -> 404")

		metrics := mustGet(t, client, base+"/metrics")
		requireStatus(t, metrics, http.StatusOK, "GET /metrics")
		metricsText := string(metrics.Body)
		for _, name := range []string{"smokeping_rounds_inserted_total", "smokeping_agent_sync_requests_total"} {
			if !strings.Contains(metricsText, name) {
				t.Errorf("metrics output is missing %s", name)
			}
		}
		t.Logf("GET /metrics -> 200, %d bytes", len(metrics.Body))

		st, _, err := getJSON[statusResponse](client, base+"/api/v1/status")
		if err != nil {
			t.Fatalf("GET /api/v1/status: %v", err)
		}
		if st.Targets != 5 {
			t.Errorf("status targets = %d, want 5", st.Targets)
		}
		if st.SeriesActive != 5 {
			t.Errorf("status series_active = %d, want 5", st.SeriesActive)
		}
		if st.Version == "" {
			t.Error("status version is empty")
		}
		if st.ConfigVersion == "" {
			t.Error("status config_version is empty")
		}
		t.Logf("/api/v1/status: version=%q config_version=%s targets=%d series_active=%d",
			st.Version, shortHash(st.ConfigVersion), st.Targets, st.SeriesActive)

		// /api/v1/targets is a flat list of targets, each carrying its series.
		tg, _, err := getJSON[targetsResponse](client, base+"/api/v1/targets")
		if err != nil {
			t.Fatalf("GET /api/v1/targets: %v", err)
		}
		if len(tg.Targets) != 5 {
			t.Errorf("/api/v1/targets returned %d flat targets, want 5", len(tg.Targets))
		}
		byID := make(map[string]targetView, len(tg.Targets))
		for _, tv := range tg.Targets {
			byID[tv.ID] = tv
			if len(tv.Series) != 1 {
				t.Errorf("target %s has %d series, want 1", tv.ID, len(tv.Series))
			}
		}
		for _, id := range allTargetIDs {
			tv, ok := byID[id]
			if !ok {
				t.Errorf("/api/v1/targets is missing target %s", id)
				continue
			}
			if id == targetAgent && tv.AgentID != edgeAgentID {
				t.Errorf("agent-target agent_id = %q, want %q", tv.AgentID, edgeAgentID)
			}
		}
		t.Logf("/api/v1/targets: %d flat targets", len(tg.Targets))
	})

	agentLog := filepath.Join(workDir, "agent.log")
	agentProc := startProcess(t, "agent", testBinary,
		[]string{"agent", "--config", agentYAML, "--log-level", "debug"}, workDir, agentLog)

	requiredIDs := make([]string, 0, len(allTargetIDs))
	for _, id := range allTargetIDs {
		if id == targetICMP && !icmpAvailable {
			continue
		}
		requiredIDs = append(requiredIDs, id)
	}

	found := waitFor(t, 30*time.Second, 250*time.Millisecond, "all expected target series to have matching data", func() (map[string]seriesView, bool, error) {
		tg, _, err := getJSON[targetsResponse](client, base+"/api/v1/targets")
		if err != nil {
			return nil, false, err
		}
		latest := make(map[string]seriesView)
		for _, tv := range tg.Targets {
			for _, sv := range tv.Series {
				if sv.HasData {
					latest[tv.ID] = sv
				}
			}
		}
		for _, id := range requiredIDs {
			sv, ok := latest[id]
			if !ok {
				return nil, false, fmt.Errorf("%s has no data yet", id)
			}
			if err := validateLatestSeries(id, sv); err != nil {
				return nil, false, err
			}
		}
		return latest, true, nil
	})

	seriesKeys := make(map[string]string, len(requiredIDs))
	for _, id := range requiredIDs {
		if sv, ok := found[id]; ok {
			seriesKeys[id] = sv.Key
		}
	}

	t.Run("probe_data", func(t *testing.T) {
		seenKeys := make(map[string]string, len(requiredIDs))
		for _, id := range requiredIDs {
			sv, ok := found[id]
			if !ok {
				t.Errorf("missing expected series for %s", id)
				continue
			}
			if err := validateLatestSeries(id, sv); err != nil {
				t.Errorf("%v", err)
			}
			if prev, dup := seenKeys[sv.Key]; dup {
				t.Errorf("series_key %s is shared by %s and %s", shortHash(sv.Key), prev, id)
			}
			seenKeys[sv.Key] = id
			t.Logf("%s: series_key=%s probe=%s agent=%q sent=%d received=%d loss=%s error=%q",
				id, shortHash(sv.Key), sv.ProbeName, sv.AgentID, sv.Sent, sv.Received, lossString(sv.LossPct), sv.Error)
		}
		if !icmpAvailable {
			t.Logf("SKIP loopback-icmp data assertion: %s", icmpSkipReason)
		}
	})

	t.Run("series_api", func(t *testing.T) {
		// The raw storage query uses a half-open [from,to) window over
		// scheduled_at. Wait past the current second, then use
		// from=now-5m and to=now+5s (the API clamps to now, preserving its
		// sub-second part, so the just-inserted round is included). Poll
		// anyway so a boundary race cannot make this flaky.
		time.Sleep(1200 * time.Millisecond)
		for _, id := range requiredIDs {
			t.Run(id, func(t *testing.T) {
				key := seriesKeys[id]
				if key == "" {
					t.Fatalf("no series key captured for %s", id)
				}
				resp := waitFor(t, 20*time.Second, 200*time.Millisecond, "series points for "+id, func() (seriesQueryResponse, bool, error) {
					now := time.Now().UTC()
					q := url.Values{}
					q.Set("series_key", key)
					q.Set("from", now.Add(-5*time.Minute).Format(time.RFC3339))
					q.Set("to", now.Add(5*time.Second).Format(time.RFC3339))
					q.Set("step", "1s")
					r, _, err := getJSON[seriesQueryResponse](client, base+"/api/v1/series?"+q.Encode())
					if err != nil {
						return seriesQueryResponse{}, false, err
					}
					withData := 0
					for _, p := range r.Points {
						if p.HasData {
							withData++
						}
					}
					if withData == 0 {
						return r, false, fmt.Errorf("no points with has_data yet (points=%d)", len(r.Points))
					}
					return r, true, nil
				})
				withData := 0
				for _, p := range resp.Points {
					if p.HasData {
						withData++
					}
				}
				if withData == 0 {
					t.Errorf("series %s returned no populated points", id)
				}
				if resp.StepSeconds != 1 {
					t.Errorf("series %s step_seconds = %d, want 1", id, resp.StepSeconds)
				}
				if resp.IntervalSeconds != 2 {
					t.Errorf("series %s interval_seconds = %d, want 2", id, resp.IntervalSeconds)
				}
				t.Logf("series %s: points=%d populated=%d step_seconds=%d interval_seconds=%d",
					id, len(resp.Points), withData, resp.StepSeconds, resp.IntervalSeconds)
			})
		}
	})

	closedKey := seriesKeys[targetClosed]
	alert := waitFor(t, 20*time.Second, 200*time.Millisecond, "alert closed-port-high-loss to be firing", func() (alertRecord, bool, error) {
		resp, _, err := getJSON[alertsResponse](client, base+"/api/v1/alerts")
		if err != nil {
			return alertRecord{}, false, err
		}
		for _, a := range resp.Alerts {
			if a.Rule == alertRuleName && a.State == "firing" && a.SeriesKey == closedKey && closedKey != "" {
				return a, true, nil
			}
		}
		return alertRecord{}, false, errors.New("alert rule is not firing yet")
	})

	t.Run("alert_and_webhook", func(t *testing.T) {
		if alert.State != "firing" {
			t.Errorf("alert state = %q, want firing", alert.State)
		}
		if alert.TargetID != targetClosed {
			t.Errorf("alert target_id = %q, want %q", alert.TargetID, targetClosed)
		}
		if alert.FailCount < 1 {
			t.Errorf("alert fail_count = %d, want >=1", alert.FailCount)
		}
		t.Logf("alert firing: rule=%s series_key=%s target=%s fail_count=%d",
			alert.Rule, shortHash(alert.SeriesKey), alert.TargetID, alert.FailCount)

		type hookMatch struct {
			rec     webhookRecord
			payload webhookPayload
		}
		match := waitFor(t, 20*time.Second, 200*time.Millisecond, "webhook firing delivery", func() (hookMatch, bool, error) {
			var lastDecode error
			for _, rec := range hook.snapshot() {
				if rec.Method != http.MethodPost || rec.Path != "/hook" {
					continue
				}
				var p webhookPayload
				if err := json.Unmarshal(rec.Body, &p); err != nil {
					lastDecode = fmt.Errorf("decode webhook body: %w", err)
					continue
				}
				if p.Event == "firing" && p.Rule == alertRuleName && p.SeriesKey == closedKey {
					return hookMatch{rec: rec, payload: p}, true, nil
				}
			}
			if lastDecode != nil {
				return hookMatch{}, false, lastDecode
			}
			return hookMatch{}, false, errors.New("no matching firing webhook received yet")
		})
		if match.payload.TargetID != targetClosed {
			t.Errorf("webhook payload target_id = %q, want %q", match.payload.TargetID, targetClosed)
		}
		if match.payload.LossPct != 100 {
			t.Errorf("webhook payload loss_pct = %v, want 100", match.payload.LossPct)
		}
		if match.payload.Sent != 2 || match.payload.Received != 0 {
			t.Errorf("webhook payload sent/received = %d/%d, want 2/0", match.payload.Sent, match.payload.Received)
		}

		sig := match.rec.Header.Get("X-SmokePing-Signature")
		if !strings.HasPrefix(sig, "sha256=") {
			t.Errorf("webhook X-SmokePing-Signature = %q, want sha256=<hex>", sig)
		} else if got, err := hex.DecodeString(strings.TrimPrefix(sig, "sha256=")); err != nil {
			t.Errorf("webhook signature is not valid hex: %v (%q)", err, sig)
		} else {
			mac := hmac.New(sha256.New, []byte(webhookSecret))
			_, _ = mac.Write(match.rec.Body)
			want := mac.Sum(nil)
			if !hmac.Equal(got, want) {
				t.Errorf("webhook HMAC-SHA256 mismatch: got %x want %x", got, want)
			}
		}
		idem := match.rec.Header.Get("Idempotency-Key")
		if idem == "" {
			t.Error("webhook is missing Idempotency-Key")
		}
		if got := match.rec.Header.Get(webhookCustomHeader); got != webhookCustomValue {
			t.Errorf("webhook custom header %s = %q, want %q", webhookCustomHeader, got, webhookCustomValue)
		}
		t.Logf("webhook firing: path=%s signature_present=%t idempotency_key=%s %s=%s",
			match.rec.Path, sig != "", idem, webhookCustomHeader, match.rec.Header.Get(webhookCustomHeader))

		notif := waitFor(t, 20*time.Second, 200*time.Millisecond, "delivered firing notification record", func() (notificationRecord, bool, error) {
			resp, _, err := getJSON[notificationsResponse](client, base+"/api/v1/notifications")
			if err != nil {
				return notificationRecord{}, false, err
			}
			for _, n := range resp.Notifications {
				if n.Notifier == "local-webhook" && n.Event == "firing" && n.Status == "delivered" {
					return n, true, nil
				}
			}
			return notificationRecord{}, false, errors.New("no delivered firing notification yet")
		})
		if notif.Attempts != 1 {
			t.Errorf("delivered notification attempts = %d, want 1", notif.Attempts)
		}
		if notif.LastError != "" {
			t.Errorf("delivered notification last_error = %q, want empty", notif.LastError)
		}
		t.Logf("notification delivered: id=%d notifier=%s event=%s status=%s attempts=%d",
			notif.ID, notif.Notifier, notif.Event, notif.Status, notif.Attempts)

		// Wait for one more failing round to be evaluated after the firing
		// transition. Because the rule has repeat=0, no second firing
		// notification may be enqueued or delivered.
		alertLater := waitFor(t, 20*time.Second, 200*time.Millisecond, "alert fail_count >= 2", func() (alertRecord, bool, error) {
			resp, _, err := getJSON[alertsResponse](client, base+"/api/v1/alerts")
			if err != nil {
				return alertRecord{}, false, err
			}
			for _, a := range resp.Alerts {
				if a.Rule == alertRuleName && a.SeriesKey == closedKey && closedKey != "" {
					if a.FailCount < 2 {
						return a, false, fmt.Errorf("alert fail_count=%d, want >=2", a.FailCount)
					}
					return a, true, nil
				}
			}
			return alertRecord{}, false, errors.New("alert state is missing")
		})

		webhookFiring := 0
		for _, rec := range hook.snapshot() {
			var p webhookPayload
			if err := json.Unmarshal(rec.Body, &p); err != nil {
				t.Errorf("webhook body is not JSON: %v; body=%s", err, snippet(rec.Body))
				continue
			}
			if p.Event == "firing" && p.Rule == alertRuleName && p.SeriesKey == closedKey {
				webhookFiring++
			}
		}
		if webhookFiring != 1 {
			t.Errorf("firing webhook deliveries = %d, want exactly 1", webhookFiring)
		}

		nd, _, err := getJSON[notificationsResponse](client, base+"/api/v1/notifications")
		if err != nil {
			t.Fatalf("GET /api/v1/notifications: %v", err)
		}
		notificationFiring := 0
		for _, n := range nd.Notifications {
			if n.Notifier != "local-webhook" || n.Event != "firing" {
				continue
			}
			notificationFiring++
			if n.Status != "delivered" {
				t.Errorf("firing notification %d status = %q, want delivered", n.ID, n.Status)
			}
			if n.Attempts != 1 {
				t.Errorf("firing notification %d attempts = %d, want 1", n.ID, n.Attempts)
			}
		}
		if notificationFiring != 1 {
			t.Errorf("firing notification rows = %d, want exactly 1", notificationFiring)
		}
		t.Logf("only-once verified after fail_count=%d: webhook_firing=%d notification_firing=%d",
			alertLater.FailCount, webhookFiring, notificationFiring)
	})

	t.Run("agent_invalid_token", func(t *testing.T) {
		resp, err := doHTTP(client, http.MethodPost, base+"/api/v1/agent/sync", []byte(`{}`), map[string]string{
			"Authorization": "Bearer bad",
			"Content-Type":  "application/json",
		})
		if err != nil {
			t.Fatalf("POST /api/v1/agent/sync: %v", err)
		}
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("invalid agent token: HTTP %d, want 401; body=%s", resp.Status, snippet(resp.Body))
		}
		t.Logf("invalid agent token -> 401, body=%s", snippet(resp.Body))
	})

	t.Run("agent_signed_replay", func(t *testing.T) {
		body := []byte(`{"protocol":1,"agent_id":"edge-1","results":[]}`)
		ts := time.Now().Unix()
		nonce := "e2e-fixed-nonce"
		canonical := agentauth.Canonical(http.MethodPost, agentauth.SyncPath, edgeAgentID, ts, nonce, body)
		headers := map[string]string{
			"Content-Type":            "application/json",
			agentauth.ProtocolHeader:  agentauth.ProtocolVersion,
			agentauth.IDHeader:        edgeAgentID,
			agentauth.TimestampHeader: strconv.FormatInt(ts, 10),
			agentauth.NonceHeader:     nonce,
			agentauth.SignatureHeader: agentauth.Sign(agentKey, canonical),
		}
		resp, err := doHTTP(client, http.MethodPost, base+"/api/v1/agent/sync", body, headers)
		if err != nil {
			t.Fatalf("signed sync: %v", err)
		}
		if resp.Status != http.StatusOK {
			t.Fatalf("signed sync: HTTP %d, want 200; body=%s", resp.Status, snippet(resp.Body))
		}
		resp, err = doHTTP(client, http.MethodPost, base+"/api/v1/agent/sync", body, headers)
		if err != nil {
			t.Fatalf("replayed signed sync: %v", err)
		}
		if resp.Status != http.StatusUnauthorized {
			t.Fatalf("replayed signed sync: HTTP %d, want 401; body=%s", resp.Status, snippet(resp.Body))
		}
		t.Logf("signed sync accepted once, replayed nonce -> 401")
	})

	t.Run("counters", func(t *testing.T) {
		st := waitFor(t, 20*time.Second, 200*time.Millisecond, "status agent_sync_requests and rounds_inserted counters > 0", func() (statusResponse, bool, error) {
			s, _, err := getJSON[statusResponse](client, base+"/api/v1/status")
			if err != nil {
				return statusResponse{}, false, err
			}
			if s.Counters["agent_sync_requests"] == 0 {
				return s, false, errors.New("counters.agent_sync_requests is still 0")
			}
			if s.Counters["rounds_inserted"] == 0 {
				return s, false, errors.New("counters.rounds_inserted is still 0")
			}
			return s, true, nil
		})
		if st.Targets != 5 || st.SeriesActive != 5 {
			t.Errorf("status targets=%d series_active=%d, want 5/5", st.Targets, st.SeriesActive)
		}
		t.Logf("status counters: agent_sync_requests=%d rounds_inserted=%d probe_infrastructure=%d notifications_delivered=%d",
			st.Counters["agent_sync_requests"], st.Counters["rounds_inserted"],
			st.Counters["probe_infrastructure"], st.Counters["notifications_delivered"])

		metricsBody := waitFor(t, 20*time.Second, 200*time.Millisecond, "metrics agent_sync_requests_total and rounds_inserted_total > 0", func() ([]byte, bool, error) {
			resp, err := getHTTP(client, base+"/metrics")
			if err != nil {
				return nil, false, err
			}
			if resp.Status != http.StatusOK {
				return nil, false, fmt.Errorf("HTTP %d: %s", resp.Status, snippet(resp.Body))
			}
			syncReqs, okSync := metricValue(resp.Body, "smokeping_agent_sync_requests_total")
			rounds, okRounds := metricValue(resp.Body, "smokeping_rounds_inserted_total")
			if !okSync || !okRounds {
				return nil, false, errors.New("expected metrics are missing")
			}
			if syncReqs == 0 || rounds == 0 {
				return resp.Body, false, fmt.Errorf("agent_sync_requests_total=%v rounds_inserted_total=%v, want >0", syncReqs, rounds)
			}
			return resp.Body, true, nil
		})
		syncReqs, _ := metricValue(metricsBody, "smokeping_agent_sync_requests_total")
		rounds, _ := metricValue(metricsBody, "smokeping_rounds_inserted_total")
		t.Logf("/metrics counters: agent_sync_requests_total=%v rounds_inserted_total=%v", syncReqs, rounds)
	})

	t.Run("sighup_reload", func(t *testing.T) {
		before, _, err := getJSON[statusResponse](client, base+"/api/v1/status")
		if err != nil {
			t.Fatalf("GET /api/v1/status before reload: %v", err)
		}
		if before.ConfigVersion == "" {
			t.Fatal("config_version is empty before reload")
		}
		newCfg := strings.Replace(serverCfg, "title: Loopback ICMP", "title: Loopback ICMP Reloaded", 1)
		if newCfg == serverCfg {
			t.Fatal("failed to modify loopback-icmp title in server config")
		}
		sum := sha256.Sum256([]byte(newCfg))
		wantVersion := hex.EncodeToString(sum[:])
		tmpPath := serverYAML + ".new"
		if err := os.WriteFile(tmpPath, []byte(newCfg), 0o600); err != nil {
			t.Fatalf("write %s: %v", tmpPath, err)
		}
		// Atomic temp+rename avoids the server reading a half-written file.
		if err := os.Rename(tmpPath, serverYAML); err != nil {
			t.Fatalf("rename %s over %s: %v", tmpPath, serverYAML, err)
		}
		serverProc.signal(t, syscall.SIGHUP)

		after := waitFor(t, 20*time.Second, 200*time.Millisecond, "SIGHUP config reload to change config_version and target title", func() (statusResponse, bool, error) {
			st, _, err := getJSON[statusResponse](client, base+"/api/v1/status")
			if err != nil {
				return statusResponse{}, false, err
			}
			if st.ConfigVersion != wantVersion {
				return st, false, fmt.Errorf("config_version=%s, want %s", shortHash(st.ConfigVersion), shortHash(wantVersion))
			}
			tg, _, err := getJSON[targetsResponse](client, base+"/api/v1/targets")
			if err != nil {
				return st, false, err
			}
			for _, tv := range tg.Targets {
				if tv.ID != targetICMP {
					continue
				}
				if tv.Title != "Loopback ICMP Reloaded" {
					return st, false, fmt.Errorf("target %s title=%q, want %q", targetICMP, tv.Title, "Loopback ICMP Reloaded")
				}
				return st, true, nil
			}
			return st, false, fmt.Errorf("target %s missing after reload", targetICMP)
		})
		if before.ConfigVersion == after.ConfigVersion {
			t.Errorf("config_version did not change after SIGHUP (%s)", shortHash(after.ConfigVersion))
		}
		t.Logf("SIGHUP reload: config_version %s -> %s, loopback-icmp title=%q",
			shortHash(before.ConfigVersion), shortHash(after.ConfigVersion), "Loopback ICMP Reloaded")
	})

	// Graceful shutdown: stop the agent first while the server is still up,
	// then stop the server. Both must exit with code 0.
	agentCode, err := agentProc.terminate(15 * time.Second)
	if err != nil {
		t.Errorf("agent graceful shutdown: %v", err)
	} else if agentCode != 0 {
		t.Errorf("agent exit code = %d, want 0", agentCode)
	} else {
		t.Logf("agent stopped gracefully with exit code 0")
	}
	serverCode, err := serverProc.terminate(20 * time.Second)
	if err != nil {
		t.Errorf("server graceful shutdown: %v", err)
	} else if serverCode != 0 {
		t.Errorf("server exit code = %d, want 0", serverCode)
	} else {
		t.Logf("server stopped gracefully with exit code 0")
	}

	t.Run("files_and_logs", func(t *testing.T) {
		dbPath := filepath.Join(dataDir, "smokeping.db")
		if fi, err := os.Stat(dbPath); err != nil {
			t.Errorf("server SQLite database missing: %v", err)
		} else if fi.IsDir() {
			t.Errorf("%s is a directory, want a file", dbPath)
		} else {
			t.Logf("server SQLite database: %s (%d bytes)", dbPath, fi.Size())
		}

		spoolPath := filepath.Join(agentStateDir, "agent-spool.db")
		if fi, err := os.Stat(spoolPath); err != nil {
			t.Errorf("agent spool database missing: %v", err)
		} else if fi.IsDir() {
			t.Errorf("%s is a directory, want a file", spoolPath)
		} else {
			t.Logf("agent spool database: %s (%d bytes)", spoolPath, fi.Size())
		}

		// Expected WARN lines (for example the loopback proxy warning) and
		// INFO alert transition lines are intentionally not fatal; only
		// panics and level=ERROR indicate an unexpected end-to-end failure.
		for _, lc := range []struct {
			name string
			path string
		}{
			{"server", serverLog},
			{"agent", agentLog},
		} {
			data, err := os.ReadFile(lc.path)
			if err != nil {
				t.Errorf("read %s log: %v", lc.name, err)
				continue
			}
			text := string(data)
			if strings.Contains(strings.ToLower(text), "panic") {
				t.Errorf("%s log contains panic", lc.name)
				logMatchingLines(t, lc.name, text, func(line string) bool {
					return strings.Contains(strings.ToLower(line), "panic")
				})
			}
			if strings.Contains(strings.ToUpper(text), "LEVEL=ERROR") {
				t.Errorf("%s log contains level=ERROR", lc.name)
				logMatchingLines(t, lc.name, text, func(line string) bool {
					return strings.Contains(strings.ToUpper(line), "LEVEL=ERROR")
				})
			}
			t.Logf("%s log: %s (%d bytes)", lc.name, lc.path, len(data))
		}
	})
}
