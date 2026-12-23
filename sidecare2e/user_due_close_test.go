//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (README.md) of DUE-26 to DUE-30: what Dana's devices showed
// of each run, what landed once, and every text of hers that no server may
// hold.
package sidecare2e

import (
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	due26Laptop = "laptop"
	due26Phone  = "phone"

	// what the devices show
	due26RunView      = "the app's view of a run"
	due26TerminalView = "ur in a terminal"
	due26CardView     = "an approval's card"
	due27GitView      = "ur git"
	due29ModelView    = "the app's list of models"

	// what lands once
	due26Version  = "file version"
	due26Question = "question to Dana"
	due27Branch   = "branch of a run"
	due27Vm       = "machine at Google"
	due29Agent    = "agent on the laptop"
	due30Answer   = "call to an engine"
)

// The close of a case, made after its schedule's report and before its folders
// and its world. record says where the case reads what the network's record owes it.
func newDue26Close(t *testing.T, name, record string) *caseClose {
	t.Helper()
	closing := newCaseClose(t, name, nil)
	closing.leaveOut("every model runs on a device of Dana's own, and the case holds each call her app shows to a charge of $0.00 (show)", sidecartest.CaseCheckMoney)
	closing.leaveOut(record, sidecartest.CaseCheckRecord)
	return closing
}

// Opens the case's world, which ends after every device opened later has.
func openDue26World(t testing.TB, closing *caseClose) (*World, *sdk.NetworkSpace) {
	t.Helper()
	world, space := newUserSdkWorld(t, closing.join)
	userVariantCleanup(t, world.Close)
	userVariantCleanup(t, space.Close)
	return world, space
}

// A text no server may ever hold, which one of Dana's devices has to show.
func due26Secret(closing *caseClose, label string) string {
	return closing.currentCapture().CanaryText(label)
}

// Keeps what one of Dana's devices showed, which has to say each of parts.
func due26Showed(closing *caseClose, device, view, text string, parts ...string) {
	closing.Screens().Showed(device, view, text)
	closing.Screens().Says(device, view, parts...)
}

// Keeps what the app on the device showed of the run, which charged nothing.
func (self *due26Run) show(t testing.TB, closing *caseClose, device string, parts ...string) {
	t.Helper()
	lines := []string{}
	calls := 0
	for _, event := range self.seen {
		line, err := event.Json()
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(line))
		if event.Type == sidecar.HarnessEventUsage {
			var charge, total uint64
			if !event.Decode("chargeNanoUsd", &charge) || !event.Decode("runNanoUsd", &total) || charge != 0 || total != 0 {
				t.Errorf("a call of %s on the %s is charged: %s", self.agent.Name(), device, line)
			}
			calls++
		}
	}
	if calls == 0 {
		t.Errorf("the app on the %s shows no call's charge for %s", device, self.agent.Name())
	}
	due26Showed(closing, device, due26RunView, strings.Join(lines, "\n"), parts...)
}
