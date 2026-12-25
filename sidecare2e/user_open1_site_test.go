//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// OPEN-1's step at ur.io: a note's card, the editor in the page, and a save.

package sidecare2e

import (
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// OPEN-1's step 4: the same at ur.io. Dana's browser shows the note's card for its path and for a run's link, a tap opens
// ur's editor in the page, and Save writes a version of hers with the note's line endings as they were.
func TestE2eUserOpen1Site(t *testing.T) {
	qualification := readUserToolQualification(t, "OPEN-1")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "OPEN-1", nil)
	closing.leaveOut("the page's model is the case's own and no step of it spends", sidecartest.CaseCheckMoney)
	closing.leaveOut("each save makes one version, which the case reads by its number and bytes, and the vault holds her first save once", sidecartest.CaseCheckOnce)
	closing.leaveOut("her phone opens the signed vault and reads the open and the save, each with the browser as its writer", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openSitePageFiles(t, closing.join)
		address := self.notes.url + "/" + sitePageFilesNote
		line, _, _ := strings.Cut(self.texts[sitePageFilesNote], "\r\n")
		self.edits(ctx, t)

		// The note opens again as she left it, and nothing but ur's editor opened.
		opened := self.page.OpenFile(ctx, t, "chat", address, "")
		if want := strings.ReplaceAll(self.texts[sitePageFilesNote], "\r\n", "\n"); opened.Text != want || !opened.Editable || opened.Dirty || opened.Handoff || len(opened.Kept) != 0 {
			t.Errorf("the saved note opened as %s, handed on %t with %d files", opened, opened.Handoff, len(opened.Kept))
		}
		changed, _, _ := strings.Cut(opened.Text, "\n")
		closing.Plant(closing.currentCapture(), "the note's first line", changed)
		closing.Screens().Showed("ur.io", open6EditorShown, opened.Text)
		closing.Screens().Says("ur.io", open6EditorShown, changed, "Call the printer on Thursday.", "Water the ferns", "Oil both hinges")
		if changed == line {
			t.Errorf("the phone's change of the first line is not in the note the page shows: %q", changed)
		}

		links, _ := readUserOpenFiles(ctx, t, self.reader, self.vaultId)
		at := slices.IndexFunc(links, func(link *userOpenLink) bool { return len(link.run) != 0 })
		if at < 0 {
			t.Fatalf("the vault holds no open of hers in the page's session among %d", len(links))
		}
		runId, err := sidecar.IdFromBytes(links[at].run)
		if err != nil {
			t.Fatalf("the open names no run: %v", err)
		}
		qualification.interruptRead(ctx, t, self.World, self.reader.SessionReader(), self.vaultId, runId)
		closing.finish(ctx, t)
		qualification.hold()
	})
}
