//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"testing"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// Opens the Agents client on an enrolled fixture device after its EVS client is ready.
func userBotAgentsClient(t testing.TB, device *sidecart3.T3Device) *sidecar.AgentsClient {
	t.Helper()
	if _, err := device.EvsClient(); err != nil {
		t.Fatalf("open %s's EVS client: %v", device.Name, err)
	}
	client, err := device.Sidecar().AgentsClient()
	if err != nil {
		t.Fatalf("open %s's agents client: %v", device.Name, err)
	}
	return client
}
