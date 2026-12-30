//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// NOTICE-1's attached sessions at ur.io (see user_notice1_attached_test.go): the page of a browser the person admitted has
// the runs' screen, reads her sessions itself, and says of a model that no session of hers has open that there is none.
package sidecare2e

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What the runs' screen shows of a list and of a task on its way.
type noticeAttachedScreen struct {
	Read *sdk.SidecarReadState `json:"read"`
	Send *struct {
		Step         string `json:"step"`
		Task         string `json:"task"`
		SessionCount int    `json:"session_count"`
	} `json:"send"`
	RunCount int `json:"run_count"`
}

// See the file's comment.
func TestE2eUserNotice1AttachedSessionsPage(t *testing.T) {
	run := newUserVariantRun(t, "NOTICE-1", "default")
	closing := newCaseClose(t, "NOTICE-1", nil)
	closing.leaveOut("no session is open, so no task is sent, and nothing here is bought", sidecartest.CaseCheckMoney, sidecartest.CaseCheckOnce)
	closing.leaveOut("the browser's admission is all that is signed, which SITE-1 reads in the record", sidecartest.CaseCheckRecord)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.Phone = false
		settings.Configure = append(settings.Configure, closing.join, admitSitePageOrigin)
		pageSettings := DefaultSitePageSettings()
		keep := pageSettings.keepCredentials(settings)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		page := newSitePage(ctx, t, world, pageSettings)
		const tab = "runs"
		page.SignIn(ctx, t, world.mailbox.address, world.mailbox.password)
		page.Open(ctx, t, tab)
		page.Enroll(ctx, t, tab)
		page.ApproveOn(ctx, t, tab, world.Laptop)

		// the page's next call to evs is refused, or its answer lost
		disturbed := run.DisturbDevice(t, world, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs"})
		view := page.OpenView(ctx, t, tab, "attachedRuns", map[string]any{})
		screen := func(what string, done func(shown *noticeAttachedScreen) bool) string {
			t.Helper()
			return view.awaitShown(ctx, t, what, func(raw string) bool {
				shown := &noticeAttachedScreen{}
				if err := json.Unmarshal([]byte(raw), shown); err != nil || shown.Read == nil || shown.Send == nil {
					t.Fatalf("the runs' screen reads %.400s: %v", raw, err)
				}
				return done(shown)
			})
		}
		screen("no run", func(shown *noticeAttachedScreen) bool {
			return shown.Read.State == sdk.SidecarReadEmpty && shown.RunCount == 0 && shown.Send.Step == sdk.SidecarAttachedSendNone
		})
		capture := closing.currentCapture()
		task := userFlFixText + " " + capture.CanaryText("a task no session took")
		closing.Plant(capture, "a task no session took", task)
		view.act(ctx, t, "send", map[string]any{"offer_id": "", "model": "opus 5.5", "effort": "", "when_busy": sdk.SidecarAttachedAuto, "task": task})
		none := screen("that no session has the model", func(shown *noticeAttachedScreen) bool {
			return shown.Send.Step == sdk.SidecarAttachedSendNoSession && shown.Send.Task == task && shown.Send.SessionCount == 0
		})
		disturbed()
		closing.Screens().Showed("browser", "the task to send", none)
		closing.Screens().Says("browser", "the task to send", task)
		keep(page)
		page.RequireNoKey(ctx, t)
		closing.finish(ctx, t)
	})
	run.Complete()
}
