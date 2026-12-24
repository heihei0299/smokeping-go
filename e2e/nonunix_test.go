//go:build !unix

package e2e

import "testing"

// TestE2E requires Unix process signals (SIGHUP/SIGTERM) and is not available
// on this platform.
func TestE2E(t *testing.T) {
	t.Skip("end-to-end CLI test requires a Unix-like environment")
}
