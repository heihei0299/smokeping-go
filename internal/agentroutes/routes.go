// Package agentroutes holds the HTTP paths of the agent endpoints. The paths
// are part of the signed request canonical form, so they live in their own
// package independent of the crypto and auth helpers.
package agentroutes

const (
	// Prefix is the common prefix of all agent endpoint paths; the web layer
	// uses it to exclude agent traffic from response compression.
	Prefix = "/api/v1/agent/"
	// SyncPath is the API route bound into signatures.
	SyncPath = "/api/v1/agent/sync"
	// EnrollPath and RenewPath are bound into signatures for credential
	// issuance and renewal requests.
	EnrollPath = "/api/v1/agent/enroll"
	RenewPath  = "/api/v1/agent/renew"
)
