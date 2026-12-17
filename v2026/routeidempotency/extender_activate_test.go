package routeidempotency

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026/controller"
)

// The extender activation's record fits the activation (extender_activate.go):
//   - a resend that meets the activation probing waits past the probe's whole
//     budget, and is answered inside the api's write timeout;
//   - no activation outlives its claim, which outlasts the activator's request
//     budget;
//   - the activator's post, one operation, ends before its answer's record:
//     every retry inside the post finds the answer, and no later post asks for
//     it (connect ExtenderActivatorSettings.IdempotentOperation).
//
// A probe or activator change that outgrows these fails here rather than
// letting a resend probe beside the activation it repeats.
func TestExtenderActivateRecordFitsTheActivation(t *testing.T) {
	settings := extenderActivateIdempotencySettings()
	activator := connect.DefaultExtenderActivatorSettings()
	probeBudget := controller.DefaultExtenderActivateSettings().TcpChallengeTimeout + controller.ExtenderActivateProbeTimeout
	// the api server's WriteTimeout (api run.go)
	writeTimeout := 30 * time.Second
	// the post's operation lasts its request budget unless the settings name
	// another deadline
	operationTimeout := activator.RequestTimeout
	if activator.IdempotentOperation != nil {
		operationTimeout = activator.IdempotentOperation.Timeout
	}

	if settings.PendingWaitTimeout <= probeBudget || writeTimeout <= settings.PendingWaitTimeout {
		t.Errorf("a resend waits %s: want past the probe's %s and inside the %s write timeout", settings.PendingWaitTimeout, probeBudget, writeTimeout)
	}
	if settings.ClaimTimeout <= activator.RequestTimeout || settings.ClaimTimeout <= probeBudget {
		t.Errorf("the claim lasts %s: want past the activator's %s request and the %s probe", settings.ClaimTimeout, activator.RequestTimeout, probeBudget)
	}
	if operationTimeout <= 0 || settings.RecordTimeout <= operationTimeout {
		t.Errorf("the answer is kept %s: want past the activator's %s post", settings.RecordTimeout, operationTimeout)
	}
}
