//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8's step 3, to its end by "Bring your storage home": what a network has with our servers from before Pro stored on
// its owner's devices moves home while Pro stays paid (DESIGN §7.9's and §11.13.1's downgrade rows; QD-1933).

package sidecare2e

import (
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Kim keeps Pro, and has a repo and the network's log with our servers. Pro pays for them: over three months no day is set,
// and Kim is told none. Then Kim brings everything home on the app's page: the phone takes the repo and the log, which goes
// on there from the position api stopped at, though the plan is paid throughout. From then on alone a window counts, for
// what api kept, its stopped log, with a warning of its own. Kim's Pro ends within it, which starts the days anew, and the
// stopped log goes with those, and nothing at home does.
func TestE2eUserHome8ProMovesHome(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "HOME-8", userHome8HostedToStore)
	closing := newCaseClose(t, "HOME-8", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		world, space := newUserHome8World(t, closing.join)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		journey := newUserHome8Journey(ctx, t, world, closing)
		defer journey.jobs.close()
		kim := journey.open(ctx, "kim", privacy.Canary("hosted note"))
		phone := journey.openPhone(ctx, space, kim)
		defer func() {
			phone.close(t)
			closing.readHeldStores("kim's phone", phone.settings.StateDir)
		}()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{MoveHome: true})()
		// where api says the log is, and that Pro stands with no hosting and pays for what is with our servers
		requireLog := func(step string, home bool) {
			t.Helper()
			if plan := model.GetNetworkStoragePlan(ctx, kim.NetworkId); plan.Tier != model.NetworkTierPro || plan.Hosted || plan.OnCredits == home {
				t.Fatalf("%s Kim's plan is %+v", step, plan)
			}
			if local, copied, err := model.NetworkLogLocal(ctx, kim.NetworkId); err != nil || local != home || copied != home {
				t.Fatalf("%s api has Kim's log at home %t, its own copy stopped %t, %v", step, local, copied, err)
			}
		}

		// Kim pays for Pro in the App Store, month after month, and nothing of what is with our servers has a day
		store := openUserHome8Store(t, world)
		store.subscribe(ctx, kim)
		for range 6 {
			store.renew(ctx, kim)
		}
		journey.count(ctx, kim)
		started := server.NowUtc()
		for _, days := range []int{0, 31, 91, 100} {
			journey.walk(ctx, started.AddDate(0, 0, days))
			journey.requireNoGrace(ctx, kim)
			journey.requireNoPlanEnd(ctx, kim)
			journey.requireKept(ctx, kim)
		}
		if len(kim.told) != 0 {
			t.Fatalf("Kim, whose Pro pays, was told of a day %d times", len(kim.told))
		}
		requireLog("before the move", false)
		status := journey.awaitPhone(ctx, phone.app, kim)
		closing.Screens().Showed("phone", "storage", status.Mode)
		closing.Screens().Says("phone", "storage", string(sidecar.StorageModeHosted))
		if run.Chaos {
			// evs goes and comes back under the move that waits
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		files := journey.moveHome(ctx, kim, phone)
		closing.Screens().Showed("phone", userHome8FilePath, kim.text)
		requireLog("after the move", true)

		// what is left with our servers has the 90 days of a change, and the first warning goes out 30 days before they end
		journey.requireMovedWindow(ctx, kim, model.NetworkDowngradeGraceKindChange, 90)
		journey.requireShown(ctx, kim)
		journey.requireFreed(ctx, kim)
		journey.walk(ctx, kim.end.AddDate(0, 0, 3-30))
		journey.requireGrace(ctx, kim, model.NetworkDowngradeGraceKindChange, kim.end)
		if len(kim.told) != 1 {
			t.Fatalf("Kim was warned %d times of what is left, not once", len(kim.told))
		}
		requireLog("in the window", true)
		journey.requireAtHome(ctx, kim, phone.app)

		// the worker finds the fall late, too late to ask the store why, so the first warning gives its whole 30 days
		store.cancel(ctx, kim, server.NowUtc().Add(-time.Hour))
		journey.pass(ctx)
		journey.requireGrace(ctx, kim, model.NetworkDowngradeGraceKindLapse, journey.looked.AddDate(0, 0, 30))
		journey.requireNoPlanEnd(ctx, kim)
		journey.requireMails(ctx)
		journey.walk(ctx, kim.end.AddDate(0, 0, 2))
		if last := kim.told[len(kim.told)-1]; last.warning == nil || last.warning.kind != model.NetworkDowngradeGraceKindLapse || last.warning.leadDays != 1 {
			t.Fatalf("the last mail before the rest went was %+v", last)
		}
		journey.requireEmptied(ctx, kim)
		journey.requireAtHome(ctx, kim, phone.app)

		privacy.Check(ctx, t)
		closing.expect(&caseNetwork{
			network: kim.T3Network, client: phone.app.Core().ConfigFollower().Client(), community: true,
			draws: map[string]int64{sidecar.QuotaMeterEvs: int64(len(kim.text))},
			deviceNames: map[sidecar.Id]string{
				kim.Owner().Sidecar().Identity().SidecarId: "laptop", phone.app.Core().Identity().SidecarId: "phone",
			},
			files:      files,
			statements: userHome8MovedStatements,
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
