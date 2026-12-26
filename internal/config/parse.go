package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/heihei0299/smokeping-go/internal/model"
	"github.com/heihei0299/smokeping-go/internal/settings"
)

// LoadFile reads and validates a configuration file.
func LoadFile(filename string, mode Mode) (*Runtime, error) {
	info, err := os.Stat(filename)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	if info.Size() > maxConfigSize {
		return nil, fmt.Errorf("config: %s is larger than %d bytes", filename, maxConfigSize)
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("config: read %s: %w", filename, err)
	}
	return Parse(data, filename, mode)
}

// Parse strictly decodes and validates one configuration document.
func Parse(data []byte, source string, mode Mode) (*Runtime, error) {
	if len(data) > maxConfigSize {
		return nil, errors.New("config: document is too large")
	}
	raw := &rawConfig{}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(raw); err != nil {
		return nil, fmt.Errorf("config: %s: %w", source, err)
	}
	// Reject trailing YAML documents instead of silently ignoring them.
	var extra any
	if err := dec.Decode(&extra); err == nil {
		return nil, fmt.Errorf("config: %s: multiple YAML documents are not supported", source)
	} else if !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config: %s: %w", source, err)
	}
	if err := checkYAMLDepth(data); err != nil {
		return nil, fmt.Errorf("config: %s: %w", source, err)
	}

	rt := &Runtime{
		Source:    source,
		Version:   hashHex(data),
		Probes:    make(map[string]model.ProbeSpec),
		Targets:   []model.TargetSpec{},
		Notifiers: make(map[string]settings.Notifier),
		Agents:    make(map[string]settings.AgentRegistration),
		AgentAuth: settings.AgentAuthConfig{
			ClockSkew:        5 * time.Minute,
			MaxNoncePerAgent: 1024,
			RevokedHosts:     map[string]bool{},
			SessionTTL:       time.Hour,
			EnrollmentTTL:    10 * time.Minute,
		},
	}
	var errs []string

	if err := compileServer(raw.Server, rt); err != nil {
		errs = append(errs, err.Error())
	}
	if err := compileStorage(raw.Storage, rt); err != nil {
		errs = append(errs, err.Error())
	}
	if err := compilePresentation(raw.Presentation, rt); err != nil {
		errs = append(errs, err.Error())
	}
	compileProbes(raw.Probes, rt, &errs)
	compileNotifiers(raw.Notifiers, rt, &errs)
	compileAgentAuth(raw.AgentAuth, rt, &errs)
	compileAgents(raw.Agents, rt, &errs)
	if raw.Agent != nil {
		compileAgentClient(raw.Agent, rt, &errs)
	}

	if len(raw.Targets) == 0 {
		if mode == ModeServer {
			errs = append(errs, "targets: at least one target is required")
		}
	} else {
		compileTargets(raw.Targets, rt, &errs)
	}
	if len(raw.Alerts) > 0 {
		compileAlerts(raw.Alerts, rt, &errs)
	}
	if mode == ModeServer {
		if len(rt.Targets) == 0 {
			errs = append(errs, "targets: at least one target is required")
		}
	}
	if mode == ModeAgent && raw.Agent == nil {
		errs = append(errs, "agent: agent client configuration is required")
	}
	if mode == ModeAny && len(rt.Targets) == 0 && rt.AgentClient == nil {
		errs = append(errs, "config defines neither targets nor an agent client")
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("config: %s: %s", source, strings.Join(errs, "; "))
	}
	return rt, nil
}

func hashHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func checkYAMLDepth(data []byte) error {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return err
	}
	var walk func(*yaml.Node, int) error
	walk = func(n *yaml.Node, depth int) error {
		if depth > 64 {
			return errors.New("YAML nesting is too deep")
		}
		if n == nil {
			return nil
		}
		if n.Kind == yaml.AliasNode {
			return errors.New("YAML aliases are not accepted")
		}
		for _, c := range n.Content {
			if err := walk(c, depth+1); err != nil {
				return err
			}
		}
		return nil
	}
	return walk(&root, 0)
}
