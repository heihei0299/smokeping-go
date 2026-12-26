package admin

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
)

func TestKeygenCreatesThenLoadsKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.key")
	first, err := Keygen(KeygenOptions{KeyFile: path})
	if err != nil {
		t.Fatalf("keygen: %v", err)
	}
	if !first.Created {
		t.Fatal("first keygen did not report created=true")
	}
	if first.KeyFile != path || first.PublicKey == "" || first.Fingerprint == "" {
		t.Fatalf("unexpected keygen result: %+v", first)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("key file not written: %v", err)
	}
	second, err := Keygen(KeygenOptions{KeyFile: path})
	if err != nil {
		t.Fatalf("second keygen: %v", err)
	}
	if second.Created {
		t.Fatal("second keygen reported created=true for an existing key")
	}
	if second.PublicKey != first.PublicKey || second.Fingerprint != first.Fingerprint {
		t.Fatalf("reloaded key differs: %+v != %+v", second, first)
	}
}

func TestKeygenRequiresPath(t *testing.T) {
	_, err := Keygen(KeygenOptions{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !IsUsage(err) {
		t.Fatalf("want UsageError, got %T: %v", err, err)
	}
	if got, want := err.Error(), "agent keygen requires --key-file PATH or --config PATH"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
}

func TestTPMChallengeDerivesQualifyingData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agent.key")
	if _, err := Keygen(KeygenOptions{KeyFile: path}); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	res, err := TPMChallenge(TPMChallengeOptions{AgentID: "agent-a", KeyFile: path})
	if err != nil {
		t.Fatalf("tpm challenge: %v", err)
	}
	key, err := agentauth.LoadKey(path)
	if err != nil {
		t.Fatalf("load key: %v", err)
	}
	if res.AgentID != "agent-a" {
		t.Fatalf("agent id = %q", res.AgentID)
	}
	if want := agentauth.TPMQualifyingDataHex("agent-a", key.Public()); res.QualifyingDataHex != want {
		t.Fatalf("qualifying data = %q, want %q", res.QualifyingDataHex, want)
	}
}

func TestTPMChallengeMissingIdentityIsUsage(t *testing.T) {
	_, err := TPMChallenge(TPMChallengeOptions{})
	if err == nil {
		t.Fatal("expected an error")
	}
	if !IsUsage(err) {
		t.Fatalf("want UsageError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "requires --config PATH or both --agent-id ID and --key-file PATH") {
		t.Fatalf("unexpected message: %v", err)
	}
}
