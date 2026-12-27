//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The shared close (README.md) of LIFE-1 to LIFE-4: what each case leaves out of the ten checks, where it reads that
// itself, and what its people wrote and saw.

package sidecare2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// LIFE-1's close, over a world whose only wrongs are reported to people.
func newLife1Close(t *testing.T) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "LIFE-1", nil)
	closing.leaveOut("the case counts every case, action, review, appeal, notice and page by its row", sidecartest.CaseCheckOnce)
	closing.leaveOut("nobody in the case buys anything, and a report has no price", sidecartest.CaseCheckMoney)
	closing.leaveOut("what a kill, its review and its lift leave is the abuse record, which the case reads as staff and as the owner", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads what the owner is told in her case list and her account mail, and what a visitor gets", sidecartest.CaseCheckScreen)
	return closing
}

// LIFE-2's close, over a mail world with a complaint feed.
func newLife2Close(t *testing.T) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "LIFE-2", nil)
	closing.leaveOut("the case counts every complaint, halt, case and accepted message by its id", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case is about who may send, and buys nothing", sidecartest.CaseCheckMoney)
	closing.leaveOut("the record of a complaint is the sealed report, which the case opens with its owner's key alone", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads each send's outcome where its owner does, and the halts in her status", sidecartest.CaseCheckScreen)
	return closing
}

// The close of LIFE-3's account under a hold, where the case has staff and an account, and no person's device.
func newLife3Close(t *testing.T) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "LIFE-3", nil)
	closing.leaveOut("the case counts the request, the hold, its copies and its sweep one by one", sidecartest.CaseCheckOnce)
	closing.leaveOut("the subject of an order buys nothing and is charged nothing for it", sidecartest.CaseCheckMoney)
	closing.leaveOut("what the case leaves is the legal record, whose two signatures and one production it reads as counsel", sidecartest.CaseCheckRecord)
	closing.leaveOut("counsel has a staff route and no app, and the case reads each answer of it", sidecartest.CaseCheckScreen)
	lifeCloseNoDevice(closing, "the account has no device to store by, and the hold's one object ends with the hold")
	return closing
}

// The close of a case that runs no person's device: none logs, and nothing is stored, for the reason given. What the
// services log is scanned apart from it.
func lifeCloseNoDevice(closing *caseClose, reason string) {
	closing.settings.Privacy.Classes = slices.DeleteFunc(slices.Clone(closing.settings.Privacy.Classes), func(class sidecartest.PrivacyClass) bool {
		return class == sidecartest.PrivacyClassLog
	})
	closing.settings.Close.NoObjectsReason = reason
}

// LIFE-4's close, over a world that ends with Sam's account deleted: its log, balance and files answer nobody by then.
func newLife4Close(t *testing.T) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "LIFE-4", nil)
	lifeLeaveOutLife4(closing)
	return closing
}

// What every world of LIFE-4 leaves out of its close.
func lifeLeaveOutLife4(closing *caseClose) {
	closing.leaveOut("the case counts the closed account's clients and the kept Team's seats after each step", sidecartest.CaseCheckOnce)
	closing.leaveOut("a deleted account's balance goes with it, and the case holds a Team that stays to the balance it had", sidecartest.CaseCheckMoney)
	closing.leaveOut("a deleted account's log goes with it, and the case verifies the signed statements it kept by an export or a Team's reader", sidecartest.CaseCheckRecord)
}

// Staff's bearers, which the staff file holds as digests and nothing else of ours may hold.
func lifePlantStaff(world *World, bearers ...string) {
	closing := world.settings.CaseClose
	if closing == nil {
		return
	}
	const kind = "staff bearer"
	closing.settings.Privacy.UnshownKindReasons[kind] = "staff send it to the staff route alone, which prints it to nobody"
	for _, bearer := range bearers {
		closing.Plant(closing.currentCapture(), kind, bearer)
	}
}

// Dana's page, which every visitor reads and no server may hold.
func life1PlantPage(world *World) {
	lifePlant(world, "a visitor", "published page", lifeReportPage)
}

// What somebody wrote on a device of their own, for a close that leaves the screens to its case. One that reads them
// shows what its devices showed itself.
func lifeShowed(world *World, device string, what string, parts ...string) {
	if closing := world.settings.CaseClose; closing != nil && closing.LeftOut(sidecartest.CaseCheckScreen) {
		closing.Screens().Showed(device, what, strings.Join(parts, "\n"))
	}
}

// A text of kind that device read whole, which no server may hold. The scan looks for its start, so that a part of a
// long one is found as well.
func lifePlant(world *World, device string, kind string, text string) {
	closing := world.settings.CaseClose
	if closing == nil {
		return
	}
	text = strings.TrimSpace(text)
	closing.Screens().Showed(device, kind, text)
	closing.Screens().Says(device, kind, text)
	closing.Plant(closing.currentCapture(), kind, text[:min(len(text), 64)])
}

// The words that open an export, which are on paper alone.
func lifePlantWords(world *World, words []string) {
	closing := world.settings.CaseClose
	if closing == nil {
		return
	}
	const kind = "recovery code"
	closing.settings.Privacy.UnshownKindReasons[kind] = "the person has it on paper, and no device shows it again"
	closing.Plant(closing.currentCapture(), kind, strings.Join(words, " "))
}
