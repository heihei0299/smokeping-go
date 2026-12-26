package agentauth

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/heihei0299/smokeping-go/internal/model"
)

// AssignmentPrefix domain-separates center-to-agent instruction signatures
// from agent request signatures.
const AssignmentPrefix = "smokeping-center-assignments-v1"

type assignmentPayload struct {
	AgentID       string             `json:"agent_id"`
	ConfigVersion string             `json:"config_version"`
	Assignments   []model.Assignment `json:"assignments"`
}

// AssignmentCanonical returns the exact bytes the server signs when it hands
// assignments to an agent. Both sides marshal the same Go structure decoded
// from the same wire JSON, so field order and omitempty behavior match.
func AssignmentCanonical(agentID, configVersion string, assignments []model.Assignment) ([]byte, error) {
	if assignments == nil {
		assignments = []model.Assignment{}
	}
	body, err := json.Marshal(assignmentPayload{
		AgentID:       agentID,
		ConfigVersion: configVersion,
		Assignments:   assignments,
	})
	if err != nil {
		return nil, fmt.Errorf("agentauth: encode assignments: %w", err)
	}
	return append([]byte(AssignmentPrefix+"\n"), body...), nil
}

// SignAssignments produces the base64 signature for an assignment response.
func SignAssignments(key *Key, agentID, configVersion string, assignments []model.Assignment) (string, error) {
	if key == nil || len(key.Private) != ed25519.PrivateKeySize {
		return "", errors.New("agentauth: missing assignment signing key")
	}
	canonical, err := AssignmentCanonical(agentID, configVersion, assignments)
	if err != nil {
		return "", err
	}
	return Sign(key, canonical), nil
}

// VerifyAssignments checks a center-provided assignment signature. The agent
// passes its own configured ID so a response for another agent is rejected.
func VerifyAssignments(pub ed25519.PublicKey, agentID, configVersion string, assignments []model.Assignment, sig string) bool {
	if len(pub) != ed25519.PublicKeySize || sig == "" {
		return false
	}
	canonical, err := AssignmentCanonical(agentID, configVersion, assignments)
	if err != nil {
		return false
	}
	return Verify(pub, canonical, sig)
}
