package agent_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agent"
	"github.com/heihei0299/smokeping-go/internal/config"
	"github.com/heihei0299/smokeping-go/internal/server"
)

func TestAgentPollsMeasuresSpoolsUploadsAndStops(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	token := "edge-agent-token-1234567890-abcdef"
	tmp := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	serverYAML := fmt.Sprintf(`
server:
  data_dir: %q
  freshness: 10m
probes:
  tcp:
    type: tcping
    port: %d
    samples: 1
    spacing: 100ms
    timeout: 800ms
    interval: 2s
agents:
  edge1:
    token: %q
targets:
  - id: remote-service
    title: Remote Service
    host: 127.0.0.1
    probes: [tcp]
    agent: edge1
`, filepath.Join(tmp, "central"), port, token)
	serverCfg, err := config.Parse([]byte(serverYAML), "server.yaml", config.ModeServer)
	if err != nil {
		t.Fatalf("server config: %v", err)
	}
	app, err := server.New("server.yaml", serverCfg, "test", logger)
	if err != nil {
		t.Fatalf("new central app: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	central := httptest.NewServer(app.Handler())
	defer central.Close()

	agentYAML := fmt.Sprintf(`
agent:
  id: edge1
  server_url: %q
  token: %q
  state_dir: %q
  poll_interval: 1s
  max_offline: 1m
`, central.URL, token, filepath.Join(tmp, "agent"))
	agentCfg, err := config.Parse([]byte(agentYAML), "agent.yaml", config.ModeAgent)
	if err != nil {
		t.Fatalf("agent config: %v", err)
	}
	client, err := agent.New(agent.Config{AgentClient: agentCfg.AgentClient, Workers: agentCfg.Server.Workers}, "test", logger)
	if err != nil {
		t.Fatalf("new agent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	deadline := time.Now().Add(8 * time.Second)
	var observed bool
	for time.Now().Before(deadline) {
		resp, err := http.Get(central.URL + "/api/v1/targets")
		if err == nil {
			var payload struct {
				Targets []struct {
					ID     string `json:"id"`
					Series []struct {
						AgentID  string   `json:"agent_id"`
						HasData  bool     `json:"has_data"`
						Received int      `json:"received"`
						Sent     int      `json:"sent"`
						LossPct  *float64 `json:"loss_pct"`
						RTTMed   *float64 `json:"rtt_median_ms"`
					} `json:"series"`
				} `json:"targets"`
			}
			_ = json.NewDecoder(resp.Body).Decode(&payload)
			resp.Body.Close()
			for _, target := range payload.Targets {
				for _, s := range target.Series {
					if target.ID == "remote-service" && s.AgentID == "edge1" && s.HasData && s.Received == 1 && s.Sent == 1 && s.RTTMed != nil {
						if s.LossPct == nil || *s.LossPct != 0 {
							t.Fatalf("expected zero loss, got %v", s.LossPct)
						}
						observed = true
					}
				}
			}
		}
		if observed {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !observed {
		cancel()
		<-done
		t.Fatal("agent measurement did not reach the central store and API")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("agent shutdown returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("agent did not shut down promptly")
	}

	// The durable spool database must exist under the configured state dir.
	if _, err := os.Stat(filepath.Join(tmp, "agent", "agent-spool.db")); err != nil {
		t.Fatalf("agent spool database missing: %v", err)
	}
}
