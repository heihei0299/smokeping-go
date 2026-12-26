package admin

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/heihei0299/smokeping-go/internal/agentauth"
	"github.com/heihei0299/smokeping-go/internal/config"
)

// KeygenOptions holds the inputs of the `agent keygen` command.
type KeygenOptions struct {
	ConfigPath string
	KeyFile    string
}

// KeygenResult is the key identity printed by the CLI.
type KeygenResult struct {
	KeyFile     string
	Created     bool
	PublicKey   string
	Fingerprint string
}

// Keygen creates or reads an agent signing key and returns the public key to
// register on the central server.
func Keygen(opts KeygenOptions) (KeygenResult, error) {
	path := opts.KeyFile
	if path == "" && opts.ConfigPath != "" {
		rt, err := config.LoadFile(opts.ConfigPath, config.ModeAgent)
		if err != nil {
			return KeygenResult{}, err
		}
		if rt.AgentClient == nil {
			return KeygenResult{}, errors.New("agent keygen: configuration has no agent block")
		}
		path = rt.AgentClient.KeyFile
	}
	if path == "" {
		return KeygenResult{}, usagef("agent keygen requires --key-file PATH or --config PATH")
	}
	key, created, err := agentauth.LoadOrCreateKey(path)
	if err != nil {
		return KeygenResult{}, err
	}
	return KeygenResult{
		KeyFile:     path,
		Created:     created,
		PublicKey:   agentauth.EncodePublicKey(key.Public()),
		Fingerprint: agentauth.Fingerprint(key.Public()),
	}, nil
}

// keyIdentity is the agent id and signing key file used by the TPM helpers.
type keyIdentity struct {
	agentID string
	keyFile string
}

// resolveKeyIdentity resolves the agent id and key file from flags and an
// optional agent configuration. Every failure is a UsageError because the
// original CLI exited with status 2 for configuration load failures here too.
func resolveKeyIdentity(cfgPath, agentID, keyFile string) (keyIdentity, error) {
	var id, path string
	if cfgPath != "" {
		rt, err := config.LoadFile(cfgPath, config.ModeAgent)
		if err != nil {
			return keyIdentity{}, usageFrom(err)
		}
		if rt.AgentClient == nil {
			return keyIdentity{}, usagef("configuration has no agent block")
		}
		id, path = rt.AgentClient.ID, rt.AgentClient.KeyFile
	}
	if agentID != "" {
		id = agentID
	}
	if keyFile != "" {
		path = keyFile
	}
	if id == "" || path == "" {
		return keyIdentity{}, usagef("requires --config PATH or both --agent-id ID and --key-file PATH")
	}
	return keyIdentity{agentID: id, keyFile: path}, nil
}

// TPMChallengeOptions holds the inputs of the `agent tpm-challenge` command.
type TPMChallengeOptions struct {
	ConfigPath string
	AgentID    string
	KeyFile    string
}

// TPMChallengeResult is the qualifying data printed by the CLI.
type TPMChallengeResult struct {
	AgentID           string
	QualifyingDataHex string
}

// TPMChallenge derives the qualifying data hex that must be passed to
// `tpm2_quote --qual-data` so the quote is bound to this agent and key.
func TPMChallenge(opts TPMChallengeOptions) (TPMChallengeResult, error) {
	id, err := resolveKeyIdentity(opts.ConfigPath, opts.AgentID, opts.KeyFile)
	if err != nil {
		return TPMChallengeResult{}, err
	}
	key, err := agentauth.LoadKey(id.keyFile)
	if err != nil {
		return TPMChallengeResult{}, err
	}
	return TPMChallengeResult{
		AgentID:           id.agentID,
		QualifyingDataHex: agentauth.TPMQualifyingDataHex(id.agentID, key.Public()),
	}, nil
}

// TPMAttestationOptions holds the inputs of the `agent tpm-attestation`
// command.
type TPMAttestationOptions struct {
	ConfigPath    string
	AgentID       string
	KeyFile       string
	QuotePath     string
	SignaturePath string
}

// TPMAttestationResult carries the compact JSON envelope (with a trailing
// newline) written to stdout or the attestation file.
type TPMAttestationResult struct {
	Payload []byte
}

// TPMAttestation wraps tpm2_quote output into the JSON envelope that
// agent.attestation_file expects, after checking the quote is bound to this
// agent identity and signing key.
func TPMAttestation(opts TPMAttestationOptions) (TPMAttestationResult, error) {
	id, err := resolveKeyIdentity(opts.ConfigPath, opts.AgentID, opts.KeyFile)
	if err != nil {
		return TPMAttestationResult{}, err
	}
	key, err := agentauth.LoadKey(id.keyFile)
	if err != nil {
		return TPMAttestationResult{}, err
	}
	quote, err := readSmallRegularFile(opts.QuotePath)
	if err != nil {
		return TPMAttestationResult{}, fmt.Errorf("quote: %w", err)
	}
	sig, err := readSmallRegularFile(opts.SignaturePath)
	if err != nil {
		return TPMAttestationResult{}, fmt.Errorf("signature: %w", err)
	}
	if err := agentauth.CheckTPMQuoteBinding(id.agentID, key.Public(), quote); err != nil {
		return TPMAttestationResult{}, fmt.Errorf("%w\nrun tpm2_quote --qual-data with the hex printed by `smokeping agent tpm-challenge`", err)
	}
	env := struct {
		Quote     string `json:"quote"`
		Signature string `json:"signature"`
	}{
		Quote:     base64.StdEncoding.EncodeToString(quote),
		Signature: base64.StdEncoding.EncodeToString(sig),
	}
	// The attestation file is sent as an HTTP header value, so keep the JSON
	// compact: embedded newlines would make the header invalid.
	data, err := json.Marshal(env)
	if err != nil {
		return TPMAttestationResult{}, err
	}
	data = append(data, '\n')
	return TPMAttestationResult{Payload: data}, nil
}

func readSmallRegularFile(path string) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if info.Size() > 64<<10 {
		return nil, errors.New("file is larger than 64 KiB")
	}
	return os.ReadFile(path)
}
