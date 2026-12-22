//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The shared close (README.md) of LIFE-1 to LIFE-4: what each case leaves out of the ten checks, where it reads that
// itself, and what its people wrote and saw.

package sidecare2e

import (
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
	return closing
}

// LIFE-4's close, over a world that ends with Sam's account deleted: its log, balance and files answer nobody by then.
func newLife4Close(t *testing.T) *caseClose {
	t.Helper()
	closing := newCaseClose(t, "LIFE-4", nil)
	closing.leaveOut("the case counts the closed account's clients and the kept Team's seats after each step", sidecartest.CaseCheckOnce)
	closing.leaveOut("a deleted account's balance goes with it, and the case holds a Team that stays to the balance it had", sidecartest.CaseCheckMoney)
	closing.leaveOut("a deleted account's log goes with it, and the case verifies the signed statements it kept by an export or a Team's reader", sidecartest.CaseCheckRecord)
	return closing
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

// What the person must still have in front of them at the end: text, whole, on device.
func lifeSays(world *World, device string, kind string, text string) {
	lifePlant(world, device, kind, strings.TrimSpace(text))
	if closing := world.settings.CaseClose; closing != nil {
		closing.Screens().Says(device, kind, strings.TrimSpace(text))
	}
}

// Dana's page, which every visitor reads and no server may hold.
func life1PlantPage(world *World) {
	closing := world.settings.CaseClose
	if closing == nil {
		return
	}
	page := strings.TrimSpace(lifeReportPage)
	closing.Screens().Showed("a visitor", "the page", page)
	closing.Plant(closing.currentCapture(), "published page", page)
}

// What somebody wrote or read on a device of their own, in a world that has a close.
func lifeShowed(world *World, device string, what string, parts ...string) {
	if closing := world.settings.CaseClose; closing != nil {
		closing.Screens().Showed(device, what, strings.Join(parts, "\n"))
	}
}

// A text of kind that device showed and no server may hold. The scan looks for its start, so that a part of a long one
// is found as well.
func lifePlant(world *World, device string, kind string, text string) {
	closing := world.settings.CaseClose
	if closing == nil {
		return
	}
	closing.Screens().Showed(device, kind, text)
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
