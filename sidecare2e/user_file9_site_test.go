//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// FILE-9's second step in a browser (INTEGRATION.md): a page with room for the names of only some repos, which says
// what it didn't search.

package sidecare2e

import (
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"
)

// FILE-9's step 2: a browser at ur.io is a member device of Dana's with room for the names of two of her three repos. A
// find for a file of the third says it was not searched, and Search more fetches its names and finds the file. With chaos
// evs serves one of the page's calls and its answer is lost.
func TestE2eUserFile9InTheBrowser(t *testing.T) {
	run := newUserVariantRun(t, "FILE-9", "default")
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "FILE-9", nil)
	closing.leaveOut("the page only finds, and no step of it spends", sidecartest.CaseCheckMoney)
	closing.leaveOut("the page only finds, and the files it finds are its fixture's", sidecartest.CaseCheckOnce)
	closing.leaveOut("the page starts no run: a repo's names are in no record", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openSitePageFiles(t, closing.join)
		line, _, _ := strings.Cut(self.texts[sitePageFilesNote], "\r\n")
		closing.Plant(closing.currentCapture(), "a file's name", userFile9Path(userFile9Invoice, 0))
		closing.Plant(closing.currentCapture(), "a note's first line", line)
		disturbed := run.DisturbFront(t, self.Ingress, 0, 1, userVariantFault{Device: self.page.settings.Name, Service: "evs", Count: 1})
		self.finds(ctx, t)
		// the repo she searched is held from then on
		invoice := self.notes.url + "/" + userFile9Path(userFile9Invoice, 0)
		shown := self.page.Files(ctx, t, "chat", "show", "invoice-heron-000")
		if shown.Cards == nil || len(shown.Cards.Cards) != 1 || shown.Cards.Cards[0].Path != invoice {
			t.Errorf("after Search more the page shows %s", shown)
		}
		closing.Screens().Showed("ur.io", "the found file", shown.String())
		closing.Screens().Says("ur.io", "the found file", invoice)
		// and its files open as any others
		opened := self.page.OpenFile(ctx, t, "chat", self.notes.url+"/"+sitePageFilesNote, "")
		closing.Screens().Showed("ur.io", "the opened note", opened.Text)
		closing.Screens().Says("ur.io", "the opened note", line)
		disturbed()
		closing.finish(ctx, t)
		run.Complete()
	})
}
