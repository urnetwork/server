//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// How long an app may take from standing on its network's policy to hosting its approvals.
const appGateTimeout = 30 * time.Second

// The approval gate the app on core hosts by itself, from when its network's policy stands until it closes (DESIGN 5.4;
// owner decision 1423). No test installs one there: what a person is asked on the device is what its app asks.
func awaitAppGate(ctx context.Context, t testing.TB, name string, core *sidecar.Sidecar) *sidecar.ApprovalGate {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, appGateTimeout)
	defer cancel()
	look := time.NewTicker(20 * time.Millisecond)
	defer look.Stop()
	for {
		gate, err := core.ApprovalGate()
		if err == nil {
			return gate
		}
		select {
		case <-look.C:
		case <-wait.Done():
			t.Fatalf("%s hosts no approval gate: %v", name, err)
		}
	}
}
