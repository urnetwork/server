//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (README.md) of the DUE cases on Dana's stack and of DUE-26
// to DUE-30: what her devices showed of each run, what landed once, and every
// text of hers that no server may hold.
package sidecare2e

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	due26Laptop = "laptop"
	due26Phone  = "phone"
	dueBuild1   = "build1"

	// what the devices show
	due26RunView      = "the app's view of a run"
	due26TerminalView = "ur in a terminal"
	due26CardView     = "an approval's card"
	dueCardView       = "the run's card"
	dueQuestionView   = "the run's open questions"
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

// Has a case at the desk of DUE-6 to DUE-10 end in the shared close, made after its qualification and before its world.
func closeDue6Case(t *testing.T, caseId string, settings *due6Settings) *caseClose {
	t.Helper()
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("the case holds each request to its scripted answer, one for one, and no answer is left over (due6Run.play)", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case reads each run's bounds, reminders and deliveries in its signed record as the run ends (due6Run.recorded)", sidecartest.CaseCheckRecord)
	settings.Close = closing
	return closing
}

// What a case at that desk tells its close last: that evs billed the network for what crossed it, and what the devices
// must have shown by now, by device and view.
func (self *due6Desk) endDue(deviceViewParts map[[2]string][]string) {
	closing := self.settings.Close
	closing.transferLedger(self.network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+self.network.Name, self.network.Name, 1)
	for deviceView, parts := range deviceViewParts {
		closing.Screens().Says(deviceView[0], deviceView[1], parts...)
	}
}

// Has a case on Dana's stack (withDueOptions) end in the shared close. It is
// called before the case makes anything, and the case then says what her
// devices had to show (says).
func closeDueCase(t *testing.T, caseId string, options *dueOptions) *dueOptions {
	t.Helper()
	// the first cleanup to be registered is the last to run, so what the close finds withholds the receipt
	options.qualification = readDueQualification(t)
	t.Cleanup(func() { options.qualification.report(t) })
	closing := newCaseClose(t, caseId, nil)
	closing.leaveOut("the case holds each request to its scripted answer, one for one, and no answer is left over (withDueOptions)", sidecartest.CaseCheckOnce)
	closing.leaveOut("another device of hers opens each signed run, and the case reads its deadlines and its results there (dueStack.recorded)", sidecartest.CaseCheckRecord)
	options.Close, options.closesOnStack = closing, true
	return options
}

// What one of Dana's devices showed her in one view, kept until the case says
// what it had to tell her.
type dueShown struct {
	device string
	view   string
	read   func() string
}

func (self *dueStack) keeps(device, view string, read func() string) {
	self.shown = append(self.shown, &dueShown{device: device, view: view, read: read})
}

// The same for text that stands as it is.
func (self *dueStack) keepsText(device, view, text string) {
	self.keeps(device, view, func() string { return text })
}

// The name of Dana's device whose sidecar this is.
func (self *dueStack) deviceName(core *sidecar.Sidecar) string {
	switch {
	case self.build != nil && core == self.build.Sidecar():
		return dueBuild1
	case core == self.laptop.Sidecar():
		return due26Laptop
	}
	return due26Phone
}

// Hands the close all that a device showed Dana in this view, which had to say
// each of words. The first has the ledger of what she drew on evs read as well.
func (self *dueStack) says(t testing.TB, device, view string, words ...string) {
	t.Helper()
	if self.closing == nil {
		t.Fatal("the case has no close to hand what its devices showed")
	}
	texts := []string{}
	for _, shown := range self.shown {
		if shown.device == device && shown.view == view {
			texts = append(texts, shown.read())
		}
	}
	if len(texts) == 0 {
		t.Fatalf("the %s never showed %s", device, view)
	}
	due26Showed(self.closing, device, view, strings.Join(texts, "\n"), words...)
	if !self.settles {
		self.settles = true
		self.closing.transferLedger(self.network.T3Network).DrawsAtLeast(sidecar.QuotaMeterEvs+" "+self.network.Name, self.network.Name, 1)
	}
}

// What an app showed of its runs, a line for each event. A host's reports and
// the words of an answer still being written are left out.
func dueShownLines(events []*sidecar.HarnessEvent) string {
	text := &strings.Builder{}
	encoder := json.NewEncoder(text)
	encoder.SetEscapeHTML(false)
	for _, event := range events {
		if event.Type == sidecar.HarnessEventHosts || event.Type == sidecar.HarnessEventMessageUpdate {
			continue
		}
		if err := encoder.Encode(event); err != nil {
			fmt.Fprintf(text, "%s: %v\n", event.Type, err)
		}
	}
	return text.String()
}
