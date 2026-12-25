//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The shared close (README.md, "The shared close") at the end of the plan sheet's cases, whose world runs in a Stripe
// child: the child makes the close and prints its receipt, and the parent checks that it did.

package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How long the child may run. Its parent prints what it wrote only once it has ended, and the runner ends the parent at
// ten minutes, so a child that hangs ends itself before that and shows where.
const userTierChildLimit = 8 * time.Minute

// The child's test as the close sees it. A passing child's log is not printed, so the receipt also goes to its output.
type userTierCloseReporter struct {
	*testing.T
}

// Prints the case's receipt for the parent process to read as well.
func (self userTierCloseReporter) Logf(format string, args ...any) {
	self.T.Helper()
	line := fmt.Sprintf(format, args...)
	self.T.Log(line)
	if strings.HasPrefix(line, sidecartest.CaseReceiptMarker) {
		fmt.Println(line)
	}
}

// The case's close, made before its world, or nil in the parent, whose child runs the case.
func newUserTierClose(t *testing.T, caseName string) *caseClose {
	t.Helper()
	if os.Getenv(computeLedgerStripeChildEnv) != strconv.Itoa(os.Getppid()) {
		return nil
	}
	limit := time.AfterFunc(userTierChildLimit, func() {
		debug.SetTraceback("all")
		panic(fmt.Sprintf("%s's child still runs after %s", caseName, userTierChildLimit))
	})
	t.Cleanup(func() { limit.Stop() })
	return newCaseCloseFor(t, userTierCloseReporter{T: t}, caseName, nil)
}

// What the person writes to Bot, which nothing of URnetwork's may hold in the clear.
func (self *userTierSheets) writes(text string) {
	self.closing.Plant(self.closing.currentCapture(), "a message to Bot", text)
}

// A finished message as the app's view of Bot shows it, the person's own among them.
func (self *userTierSheets) shows(device *userTierDevice, event *sidecar.HarnessEvent) {
	if message := event.Message(); event.Type == sidecar.HarnessEventMessageEnd && message != nil && message.Text() != "" {
		self.closing.Screens().Showed(device.name, "Bot", message.Text())
	}
}

// What the person's network must have signed by the end: the first device admits each other one and makes the vault. A
// plan, a purchase or an answer to a budget raise signs nothing in this log.
func (self *userTierSheets) holdRecord(name string, person *userTierPerson) {
	self.t.Helper()
	names := map[sidecar.Id]string{}
	for _, device := range person.devices {
		names[device.core.Identity().SidecarId] = device.name
	}
	first := "by " + person.devices[0].name
	record := self.closing.authorityRecord(name, person.network.Owner().Follower().Client(), names)
	for range person.devices[1:] {
		record.Holds("sidecar_admit", first)
	}
	record.Holds("repo_create(vault)", first)
	person.record = record
}

// Declares what opening an agent on device writes to the network's record: the agent's own repo, and with the member's
// first agent the one repo that lists them (DESIGN-COMPUTE §20.4).
func (self *userTierPerson) holdAgent(device *userTierDevice) {
	by := "by " + device.name
	if !self.agents {
		self.agents = true
		self.record.Holds("repo_create(agents)", by)
	}
	self.record.Holds("repo_create(agent)", by)
}

// The case's last step, while its devices are open.
func (self *userTierSheets) finish(ctx context.Context) {
	self.t.Helper()
	self.closing.leaveOut("each step reads the balance, the statement, the plans and Stripe's own objects, and holds them to the cent",
		sidecartest.CaseCheckMoney, sidecartest.CaseCheckOnce)
	self.closing.leaveOut("each step holds what the app and ur show to its words and figures", sidecartest.CaseCheckScreen)
	self.closing.finish(ctx, self.t)
}

// The child made its close once. The Stripe fixture keeps the receipt in the parent's log.
func reportUserTierClose(t *testing.T, childOutput []byte) {
	t.Helper()
	receiptCount := 0
	for line := range strings.Lines(string(childOutput)) {
		if strings.HasPrefix(line, sidecartest.CaseReceiptMarker) {
			receiptCount += 1
		}
	}
	if receiptCount != 1 {
		t.Fatalf("the child printed %d receipts of its close", receiptCount)
	}
}
