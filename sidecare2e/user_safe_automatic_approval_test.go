//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SAFE-1 needs the public automatic-approval controls and device-signed decisions through the stock gate.
package sidecare2e

import (
	"reflect"
	"testing"

	"github.com/urnetwork/sdk"
)

// Checks the SDK prerequisite without starting a Sidecar or submitting an action for approval.
func TestE2eUserSafe1(t *testing.T) {
	autoApprovalsType := reflect.TypeOf((*sdk.Sidecar).AutoApprovals).Out(0)
	for _, method := range []string{"Settings", "SetSettings", "Digest"} {
		if _, available := autoApprovalsType.MethodByName(method); !available {
			t.Skipf("SAFE-1 requires the public AutoApprovals.%s method and device-signed classifier decisions in the stock approval gate", method)
		}
	}
	t.Fatal("SAFE-1 detected the public automatic-approval settings and digest. Add the full classifier-to-signed-decision journey through the stock approval gate before qualifying this selector")
}
