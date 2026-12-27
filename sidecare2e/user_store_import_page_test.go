//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-3 in the browser: a file saved in ur.io's editor.

package sidecare2e

import (
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

// STORE-3's file in the browser: Dana saves a file of four megabytes in ur.io's own editor. The tab's Worker seals and
// uploads it within its heap's budget (DESIGN 18.4, owner decision 815), and her phone opens what she saved.
func TestE2eUserStore3Page(t *testing.T) {
	run := newUserVariantRun(t, "STORE-3", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "STORE-3", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		self, ctx := openSitePageFiles(t, closing.join)
		self.run, self.closing = run, closing
		written := len(self.texts[sitePageFilesBig])
		disturbed := run.DisturbDevice(t, self.userVariantWorld, 0, 1, userVariantFault{Device: self.page.settings.Name, Service: "evs", Method: http.MethodPost})
		self.savesLarge(ctx, t)
		disturbed()

		saved := self.texts[sitePageFilesBig]
		line, _, _ := strings.Cut(saved, "\n")
		core, capture, screens := self.Phone.app.Core(), closing.currentCapture(), closing.Screens()
		closing.Plant(capture, "ledger's first line", line)
		content, _ := self.read(ctx, t, self.notes, sitePageFilesBig)
		shown, _, _ := strings.Cut(content, "\n")
		screens.Showed(userVariantPhone, "ledger", shown)
		screens.Says(userVariantPhone, "ledger", line)
		statements := []string{"sidecar_admit by " + userStore1Owner, "sidecar_admit by " + userStore1Owner, "sidecar_admit by " + userVariantLaptop,
			"owner_confirm by " + userVariantLaptop, "key_register by browser"}
		for range []*sitePageRepo{self.app, self.docs, self.notes} {
			statements = append(statements, "repo_create by "+userVariantPhone, "repo_grant by "+userVariantPhone)
		}
		closing.expect(&caseNetwork{
			network: self.Network, client: core.ConfigFollower().Client(),
			deviceNames: map[sidecar.Id]string{
				self.Owner.Sidecar().Identity().SidecarId: userStore1Owner, self.Laptop.Binding.SidecarId: userVariantLaptop,
				core.Identity().SidecarId: userVariantPhone, self.pageId: "browser",
			},
			files: []*caseRepoFile{{repo: core.EvsClient().Repo(self.notes.id), path: sitePageFilesBig,
				versions: []*caseFileWrite{{deviceName: userVariantPhone, byteCount: written}, {deviceName: "browser", byteCount: len(saved)}}}},
			statements: statements,
		})
		closing.finish(ctx, t)
	})
	run.Complete()
}
