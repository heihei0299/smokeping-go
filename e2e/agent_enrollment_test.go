//go:build unix

package e2e

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
)

const enrollAgentID = "edge-2"

func buildEnrollServerConfig(httpPort, tcpPort int, dataDir string) string {
	return fmt.Sprintf(`server:
  listen: "127.0.0.1:%d"
  data_dir: %q
  workers: 4
  freshness: 10m
probes:
  tcp:
    type: tcping
    port: %d
    samples: 2
    spacing: 100ms
    timeout: 300ms
    interval: 1s
targets:
  - id: enroll-target
    title: Enroll Agent TCP
    group: Agents
    host: 127.0.0.1
    probes: [tcp]
    agent: %s
agents:
  %s:
    enrollment: true
    host: host-b
`, httpPort, dataDir, tcpPort, enrollAgentID, enrollAgentID)
}

func buildEnrollAgentConfig(httpPort int, stateDir, keyFile, token string) string {
	return fmt.Sprintf(`agent:
  id: %s
  server_url: "http://127.0.0.1:%d"
  key_file: %q
  state_dir: %q
  enrollment_token: %q
  poll_interval: 1s
  max_offline: 1h
`, enrollAgentID, httpPort, keyFile, stateDir, token)
}

// TestE2EAgentEnrollment exercises the phase-2 credential lifecycle through
// the real binaries: one-time join token enrollment, session-authenticated
// sync, host-level revocation, and rejection after revocation.
func TestE2EAgentEnrollment(t *testing.T) {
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
	stateDir := filepath.Join(workDir, "agent-state")
	for _, dir := range []string{dataDir, stateDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("create %s: %v", dir, err)
		}
	}

	tcpPort := startTCPListener(t)
	httpPort := reserveFreeTCPPorts(t, 1)[0]
	base := fmt.Sprintf("http://127.0.0.1:%d", httpPort)

	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatalf("generate agent key: %v", err)
	}
	keyFile := filepath.Join(workDir, "edge-2.key")
	if err := agentauth.SaveKey(keyFile, key); err != nil {
		t.Fatalf("save agent key: %v", err)
	}

	serverYAML := filepath.Join(workDir, "server.yaml")
	agentYAML := filepath.Join(workDir, "agent.yaml")
	writeFile(t, serverYAML, buildEnrollServerConfig(httpPort, tcpPort, dataDir))

	serverLog := filepath.Join(workDir, "server.log")
	serverProc := startProcess(t, "enroll-server", testBinary,
		[]string{"serve", "--config", serverYAML, "--log-level", "debug"}, workDir, serverLog)

	client := newHTTPClient()
	t.Cleanup(client.CloseIdleConnections)

	waitFor(t, 20*time.Second, 150*time.Millisecond, "enrollment server ready", func() (struct{}, bool, error) {
		resp, err := getHTTP(client, base+"/readyz")
		if err != nil {
			return struct{}{}, false, err
		}
		if resp.Status != http.StatusOK {
			return struct{}{}, false, fmt.Errorf("HTTP %d: %s", resp.Status, snippet(resp.Body))
		}
		return struct{}{}, true, nil
	})

	stdout, stderr, code := runCLI(t, 20*time.Second, testBinary,
		"agent", "join-token", "--config", serverYAML, "--agent", enrollAgentID)
	if code != 0 {
		t.Fatalf("agent join-token exited %d: stdout=%q stderr=%q", code, stdout, stderr)
	}
	joinToken := ""
	for _, line := range strings.Split(stdout, "\n") {
		if strings.HasPrefix(line, "token: ") {
			joinToken = strings.TrimSpace(strings.TrimPrefix(line, "token: "))
		}
	}
	if joinToken == "" {
		t.Fatalf("join-token output has no token line: %q", stdout)
	}
	t.Logf("issued one-time join token for %s", enrollAgentID)

	writeFile(t, agentYAML, buildEnrollAgentConfig(httpPort, stateDir, keyFile, joinToken))
	if stdout, stderr, code := runCLI(t, 20*time.Second, testBinary, "check", "--config", agentYAML, "--agent"); code != 0 {
		t.Fatalf("agent check exited %d: stdout=%q stderr=%q", code, stdout, stderr)
	}

	agentLog := filepath.Join(workDir, "agent.log")
	agentProc := startProcess(t, "enroll-agent", testBinary,
		[]string{"agent", "--config", agentYAML, "--log-level", "debug"}, workDir, agentLog)

	// Enrollment succeeds, the agent gets assignments and delivers data.
	waitFor(t, 30*time.Second, 250*time.Millisecond, "enrolled agent to deliver data", func() (seriesView, bool, error) {
		tg, _, err := getJSON[targetsResponse](client, base+"/api/v1/targets")
		if err != nil {
			return seriesView{}, false, err
		}
		for _, tv := range tg.Targets {
			if tv.ID != "enroll-target" {
				continue
			}
			for _, sv := range tv.Series {
				if !sv.HasData {
					return sv, false, errors.New("series has no data yet")
				}
				if sv.AgentID != enrollAgentID || sv.Sent != 2 || sv.Received != 2 {
					return sv, false, fmt.Errorf("series agent=%q sent=%d received=%d, want %s 2/2",
						sv.AgentID, sv.Sent, sv.Received, enrollAgentID)
				}
				return sv, true, nil
			}
		}
		return seriesView{}, false, errors.New("enroll-target series missing")
	})

	sessionPath := filepath.Join(stateDir, "agent.session")
	sessionRaw, err := os.ReadFile(sessionPath)
	if err != nil {
		t.Fatalf("read %s: %v", sessionPath, err)
	}
	var stored struct {
		Session   string    `json:"session"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(sessionRaw, &stored); err != nil {
		t.Fatalf("decode session file: %v", err)
	}
	if stored.Session == "" || stored.ExpiresAt.IsZero() {
		t.Fatalf("session file is incomplete: %s", snippet(sessionRaw))
	}
	t.Logf("enrolled session stored, expires %s", stored.ExpiresAt.UTC().Format(time.RFC3339))

	metricsResp, err := getHTTP(client, base+"/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	if enrolls, ok := metricValue(metricsResp.Body, "smokeping_agent_enrollments_total"); !ok || enrolls < 1 {
		t.Errorf("smokeping_agent_enrollments_total = %v (present=%v), want >= 1", enrolls, ok)
	}

	// Stop the agent so the manual credential checks below are deterministic:
	// a running agent would re-enroll or renew on its own after we replace the
	// session.
	if code, err := agentProc.terminate(15 * time.Second); err != nil {
		t.Errorf("agent graceful shutdown: %v", err)
	} else if code != 0 {
		t.Errorf("agent exit code = %d, want 0", code)
	}

	signedPOST := func(path, session string, body []byte) (httpResponse, error) {
		ts := time.Now().Unix()
		nonce, err := agentauth.NewNonce()
		if err != nil {
			return httpResponse{}, err
		}
		canonical := agentauth.Canonical(http.MethodPost, path, enrollAgentID, ts, nonce, body)
		return doHTTP(client, http.MethodPost, base+path, body, map[string]string{
			"Content-Type":            "application/json",
			agentauth.ProtocolHeader:  agentauth.ProtocolVersion,
			agentauth.IDHeader:        enrollAgentID,
			agentauth.TimestampHeader: strconv.FormatInt(ts, 10),
			agentauth.NonceHeader:     nonce,
			agentauth.SignatureHeader: agentauth.Sign(key, canonical),
			agentauth.SessionHeader:   session,
		})
	}
	syncBody := []byte(fmt.Sprintf(`{"protocol":1,"agent_id":%q,"results":[]}`, enrollAgentID))

	if resp, err := signedPOST(agentroutes.SyncPath, stored.Session, syncBody); err != nil || resp.Status != http.StatusOK {
		t.Fatalf("signed sync with enrolled session: status=%v err=%v, want 200", resp.Status, err)
	}
	t.Logf("signed sync with enrolled session -> 200")

	renewResp, err := signedPOST(agentroutes.RenewPath, "", []byte(`{}`))
	if err != nil {
		t.Fatalf("signed renew: %v", err)
	}
	if renewResp.Status != http.StatusOK {
		t.Fatalf("signed renew: HTTP %d, want 200; body=%s", renewResp.Status, snippet(renewResp.Body))
	}
	var cred agentproto.CredentialResponse
	if err := json.Unmarshal(renewResp.Body, &cred); err != nil {
		t.Fatalf("decode renew response: %v", err)
	}
	if cred.Session == "" || cred.Session == stored.Session {
		t.Fatal("renew did not issue a distinct session")
	}
	if resp, err := signedPOST(agentroutes.SyncPath, stored.Session, syncBody); err != nil {
		t.Fatalf("sync with replaced session: %v", err)
	} else if resp.Status != http.StatusUnauthorized {
		t.Fatalf("sync with replaced session: HTTP %d, want 401", resp.Status)
	}
	if resp, err := signedPOST(agentroutes.SyncPath, cred.Session, syncBody); err != nil {
		t.Fatalf("sync with renewed session: %v", err)
	} else if resp.Status != http.StatusOK {
		t.Fatalf("sync with renewed session: HTTP %d, want 200", resp.Status)
	}
	t.Logf("renew issued a new session; replaced session -> 401, renewed session -> 200")

	stdout, stderr, code = runCLI(t, 20*time.Second, testBinary,
		"agent", "revoke", "--config", serverYAML, "--host", "host-b")
	if code != 0 {
		t.Fatalf("agent revoke exited %d: stdout=%q stderr=%q", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "host-b") {
		t.Errorf("revoke output does not mention host-b: %q", stdout)
	}
	t.Logf("host revocation: %s", strings.TrimSpace(stdout))

	if resp, err := signedPOST(agentroutes.SyncPath, cred.Session, syncBody); err != nil {
		t.Fatalf("signed sync after revocation: %v", err)
	} else if resp.Status != http.StatusUnauthorized {
		t.Fatalf("signed sync after revocation: HTTP %d, want 401", resp.Status)
	}
	t.Logf("signed sync after host revocation -> 401")

	if code, err := serverProc.terminate(20 * time.Second); err != nil {
		t.Errorf("server graceful shutdown: %v", err)
	} else if code != 0 {
		t.Errorf("server exit code = %d, want 0", code)
	}
}
