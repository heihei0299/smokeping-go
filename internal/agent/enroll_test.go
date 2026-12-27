package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/heihei0299/smokeping-go/internal/agent"
	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/agentproto"
	"github.com/heihei0299/smokeping-go/internal/agentroutes"
	"github.com/heihei0299/smokeping-go/internal/config"
)

// TestAgentEnrollsAndUsesSession drives the full credential flow: the agent
// enrolls with its one-time token, pins the server key, stores the session,
// and then signs sync requests carrying that session.
func TestAgentEnrollsAndUsesSession(t *testing.T) {
	signer, err := agentauth.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	enrollToken := strings.Repeat("e", 32)
	var (
		mu         sync.Mutex
		agentPub   []byte
		enrolled   bool
		gotSession string
		syncSigned bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case agentroutes.EnrollPath:
			if r.Header.Get("Authorization") != "Bearer "+enrollToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			var req agentproto.EnrollRequest
			if err := json.Unmarshal(body, &req); err != nil || req.AgentID != "edge1" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			pub, err := agentauth.ParsePublicKey(req.PublicKey)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			agentPub = pub
			enrolled = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(agentproto.CredentialResponse{
				Protocol: agentproto.WireProtocolVersion, AgentID: "edge1", Session: "sess-1",
				ExpiresAt: time.Now().Add(time.Hour), SessionTTLSeconds: 3600,
				ServerPublicKey: agentauth.EncodePublicKey(signer.Public()),
			})
		case agentroutes.SyncPath:
			mu.Lock()
			pub := agentPub
			mu.Unlock()
			ts, err := strconv.ParseInt(r.Header.Get(agentauth.TimestampHeader), 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			canonical := agentauth.Canonical(http.MethodPost, agentroutes.SyncPath,
				r.Header.Get(agentauth.IDHeader), ts, r.Header.Get(agentauth.NonceHeader), body)
			if !agentauth.Verify(pub, canonical, r.Header.Get(agentauth.SignatureHeader)) {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Header.Get(agentauth.SessionHeader) != "sess-1" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			mu.Lock()
			gotSession = r.Header.Get(agentauth.SessionHeader)
			syncSigned = true
			mu.Unlock()
			sig, err := agentauth.SignAssignments(signer, "edge1", "cfg-1", nil)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(agentproto.SyncResponse{
				Protocol: agentproto.WireProtocolVersion, ConfigVersion: "cfg-1",
				AssignmentsSignature: sig,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	stateDir := filepath.Join(t.TempDir(), "state")
	doc := `agent:
  id: edge1
  server_url: "` + srv.URL + `"
  state_dir: "` + stateDir + `"
  enrollment_token: "` + enrollToken + `"
  poll_interval: 1s
  max_offline: 1m
`
	rt, err := config.Parse([]byte(doc), "agent.yaml", config.ModeAgent)
	if err != nil {
		t.Fatalf("agent config: %v", err)
	}
	client, err := agent.New(agent.Config{AgentClient: rt.AgentClient, Workers: rt.Server.Workers}, "test", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("new agent: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()

	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		doneFlow := enrolled && syncSigned && gotSession == "sess-1"
		mu.Unlock()
		if doneFlow {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("agent did not enroll and sync with a session")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("agent did not stop")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "agent.session")); err != nil {
		t.Fatalf("session file missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "server.key")); err != nil {
		t.Fatalf("pinned server key file missing: %v", err)
	}
}

// syncBuffer is a goroutine-safe log sink: the agent logs from its Run
// goroutine while the test polls the captured output.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// TestAgentRejectsUnsignedAssignments ensures a pinned server key makes the
// agent reject a sync response with a bad assignment signature.
func TestAgentRejectsUnsignedAssignments(t *testing.T) {
	signer, _ := agentauth.GenerateKey()
	key, _ := agentauth.GenerateKey()
	pub := key.Public()
	tmp := t.TempDir()
	keyPath := filepath.Join(tmp, "edge.key")
	if err := agentauth.SaveKey(keyPath, key); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		ts, _ := strconv.ParseInt(r.Header.Get(agentauth.TimestampHeader), 10, 64)
		canonical := agentauth.Canonical(http.MethodPost, agentroutes.SyncPath,
			r.Header.Get(agentauth.IDHeader), ts, r.Header.Get(agentauth.NonceHeader), body)
		if !agentauth.Verify(pub, canonical, r.Header.Get(agentauth.SignatureHeader)) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// Missing/incorrect signature on the assignment list.
		_ = json.NewEncoder(w).Encode(agentproto.SyncResponse{
			Protocol: agentproto.WireProtocolVersion, ConfigVersion: "cfg-1",
			AssignmentsSignature: "invalid",
		})
	}))
	defer srv.Close()

	var logs syncBuffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	doc := `agent:
  id: edge1
  server_url: "` + srv.URL + `"
  key_file: "` + keyPath + `"
  state_dir: "` + filepath.Join(tmp, "state") + `"
  server_public_key: "` + agentauth.EncodePublicKey(signer.Public()) + `"
  poll_interval: 1s
  max_offline: 1m
`
	rt, err := config.Parse([]byte(doc), "agent.yaml", config.ModeAgent)
	if err != nil {
		t.Fatalf("agent config: %v", err)
	}
	client, err := agent.New(agent.Config{AgentClient: rt.AgentClient, Workers: rt.Server.Workers}, "test", logger)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "assignment signature verification failed") {
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("agent did not report assignment signature failure; logs=%s", logs.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}
