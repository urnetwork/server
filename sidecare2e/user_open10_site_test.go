//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// OPEN-10's step at ur.io: Share and Export from the page.

package sidecare2e

import (
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// Where a chaos run of OPEN-10's step on ur.io loses EVS.
const open10BeforeSite = "before she shares from ur.io"

// OPEN-10's step 3, and its Also there: at ur.io Share opens the browser's own sheet, and without the Web Share API the
// file downloads, as Export always does. A sheet she closes sends nothing, a log too large to edit downloads whole, and
// her record says of each file what the browser did with it.
func TestE2eUserOpen10Site(t *testing.T) {
	qualification := userParQualificationFor(t, "OPEN-10", []string{"default"}, open10BeforeSite)
	t.Cleanup(func() { qualification.report(t) })
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "OPEN-10", nil)
	closing.leaveOut("the page's model is the case's own and no step of it spends", sidecartest.CaseCheckMoney)
	closing.leaveOut("nothing is written: each file that left is one entry of her record, which the case counts by what the browser did", sidecartest.CaseCheckOnce)
	closing.leaveOut("her phone opens the signed vault and reads each file that left, with the browser as its writer", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openSitePageFiles(t, closing.join)
		note, log := self.texts[sitePageFilesNote], strings.TrimSpace(open10LogLine)
		qualification.at(t, self.World, open10BeforeSite)
		self.shares(ctx, t)

		// Sharing changed nothing: the note opens again as it was, with nothing on its way out.
		opened := self.page.OpenFile(ctx, t, "chat", self.notes.url+"/"+sitePageFilesNote, "")
		if opened.Text != strings.ReplaceAll(note, "\r\n", "\n") || !opened.Editable || opened.Dirty || opened.Handoff || !opened.CanExport || len(opened.Kept) != 0 {
			t.Errorf("the shared note opened as %s, handed on %t with %d files", opened, opened.Handoff, len(opened.Kept))
		}
		if held, _ := self.read(ctx, t, self.notes, sitePageFilesNote); held != note {
			t.Errorf("the store holds the shared note as %q", held)
		}
		const line = "Call the printer on Friday."
		closing.Plant(closing.currentCapture(), "a line of the note", line)
		closing.Screens().Showed("ur.io", open6EditorShown, opened.Text)
		closing.Screens().Says("ur.io", open6EditorShown, line)
		self.page.Files(ctx, t, "chat", "back")
		opened = self.page.OpenFile(ctx, t, "chat", self.notes.url+"/"+sitePageFilesLog, "")
		closing.Plant(closing.currentCapture(), "a line of the log", log)
		closing.Screens().Showed("ur.io", "the log", opened.File.ReadOnly+"\n"+opened.Text[:min(len(opened.Text), 4*len(open10LogLine))])
		closing.Screens().Says("ur.io", "the log", userOpenPastLimit, log)
		self.page.Files(ctx, t, "chat", "back")
		closing.finish(ctx, t)
	})
}
