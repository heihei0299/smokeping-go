package agent_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agent"
	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/config"
)

func TestAgentSignsSyncRequestsWithConfiguredKey(t *testing.T) {
	key, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "keys", "edge.key")
	if err := agentauth.SaveKey(keyPath, key); err != nil {
		t.Fatal(err)
	}
	pub := key.Public()

	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		agentID := r.Header.Get(agentauth.IDHeader)
		ts, err := strconv.ParseInt(r.Header.Get(agentauth.TimestampHeader), 10, 64)
		if err != nil || agentID != "edge1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		canonical := agentauth.Canonical(http.MethodPost, agentroutes.SyncPath, agentID, ts, r.Header.Get(agentauth.NonceHeader), body)
		if !agentauth.Verify(pub, canonical, r.Header.Get(agentauth.SignatureHeader)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Header.Get("Authorization") != "" {
			t.Error("signed agent request must not send a bearer token")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"protocol":1,"config_version":"v","assignments":[],"accepted":0}`)
		select {
		case got <- agentID:
		default:
		}
	}))
	defer srv.Close()

	doc := `
agent:
  id: edge1
  server_url: "` + srv.URL + `"
  key_file: "` + keyPath + `"
  state_dir: "` + filepath.Join(tmp, "state") + `"
  poll_interval: 1s
  max_offline: 1m
`
	rt, err := config.Parse([]byte(doc), "agent.yaml", config.ModeAgent)
	if err != nil {
		t.Fatalf("agent config: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	client, err := agent.New(agent.Config{AgentClient: rt.AgentClient, Workers: rt.Server.Workers}, "test", logger)
	if err != nil {
		t.Fatalf("new agent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	select {
	case id := <-got:
		if id != "edge1" {
			t.Fatalf("signed agent id = %q", id)
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("agent did not send a signed sync request")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not stop")
	}
}
