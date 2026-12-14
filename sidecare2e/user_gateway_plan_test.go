//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Gateway use of a plan requires the person's public authorization control.
package sidecare2e

import (
	"reflect"
	"testing"

	"github.com/urnetwork/sdk"
)

// The gateway journey begins with the person's per-harness plan switch.
func TestE2eUserGate4(t *testing.T) {
	plans, available := reflect.TypeFor[*sdk.Sidecar]().MethodByName("Plans")
	if !available || plans.Type.NumOut() == 0 {
		t.Skip("gateway plan authorization requires the public Plans method on the Sidecar SDK")
	}
	if _, available := plans.Type.Out(0).MethodByName("SetGateway"); !available {
		t.Skip("gateway plan authorization requires the public Plans.SetGateway method")
	}
	t.Fatal("GATE-4 needs a private plan fixture for the exposed gateway authorization interface")
}
