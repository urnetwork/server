//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"fmt"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Hears what app raises from here on, as listen hears the world's own sidecars, for the close of the case that is
// running; a case that makes none hears nothing. An app raises each change of its state, so one that gave the close
// nothing was not heard, and that is a finding, unless it never had an identity and its state never changed.
func hearCaseApp(t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	closing := caseCloseRunning.Load()
	if closing == nil {
		return
	}
	name := fmt.Sprintf("app %d", closing.appCount.Add(1))
	surprises := closing.Surprises()
	surprises.Listen(name, false)
	startState := app.GetState() + " " + app.GetStateReason()
	t.Cleanup(func() {
		surprises.Listen(name, app.GetSidecarId() == nil && app.GetState()+" "+app.GetStateReason() == startState)
	})
	subscription := app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		surprises.Listen(name, true)
		if closing.alarms(sidecar.SidecarEventKind(event.Kind)) {
			surprises.Alarm(name, event.Kind, event.Reason)
		}
	}))
	t.Cleanup(subscription.Close)
}
