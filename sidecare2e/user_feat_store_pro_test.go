//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-8's step 3, to its end by "Move everything": a hosted copy from before Pro stored on its owner's devices moves
// home while Pro stays paid (DESIGN §7.9's and §11.13.1's downgrade rows; QD-1933).

package sidecare2e

import (
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Kim keeps Pro, which now stores on her devices, and has a repo and the network's log in the hosted store. Its window
// starts at the worker's first look. She moves everything from her phone once the first warning is out: the phone takes
// the repo and the log, which goes on there from the position api stopped at, though the plan is paid throughout. The
// window ends with the move, no further warning goes out, and the day the copy would have gone passes with Pro paid and
// everything at home. Her Pro ends later, which starts a window of its own, and what api kept, its stopped log, goes
// with that one.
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
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()
		// where api says the log is, and that Pro stands with no hosting
		requireLog := func(step string, home bool) {
			t.Helper()
			if plan := model.GetNetworkStoragePlan(ctx, kim.NetworkId); plan.Tier != model.NetworkTierPro || plan.Hosted || plan.OnCredits {
				t.Fatalf("%s Kim's plan is %+v", step, plan)
			}
			if local, copied, err := model.NetworkLogLocal(ctx, kim.NetworkId); err != nil || local != home || copied != home {
				t.Fatalf("%s api has Kim's log at home %t, its own copy stopped %t, %v", step, local, copied, err)
			}
		}

		// Kim pays for Pro in the App Store, and the window of the change to its own storage starts
		store := openUserHome8Store(t, world)
		store.subscribe(ctx, kim)
		journey.count(ctx, kim)
		journey.pass(ctx)
		journey.requireGrace(ctx, kim, model.NetworkDowngradeGraceKindChange, journey.looked.AddDate(0, 0, 90))
		end := kim.end
		requireLog("before the move", false)

		// the first warning goes out, and the move is made the day after
		journey.walk(ctx, end.AddDate(0, 0, 1-30))
		if len(kim.warnings) != 1 {
			t.Fatalf("Kim moves after %d warnings, not one", len(kim.warnings))
		}
		status := journey.awaitPhone(ctx, phone.app, kim)
		closing.Screens().Showed("phone", "storage", fmt.Sprintf("%s until %s", status.GraceKind, time.UnixMilli(status.GraceEndMillis).UTC().Format("January 2, 2006")))
		closing.Screens().Says("phone", "storage", sidecar.StorageGraceKindChange, end.UTC().Format("January 2, 2006"))
		if run.Chaos {
			// evs goes and comes back under the move that waits
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		files := journey.moveHome(ctx, kim, phone, sidecar.SidecarMigrationDowngrade)
		closing.Screens().Showed("phone", userHome8FilePath, kim.text)
		requireLog("after the move", true)

		// nothing hosted is left, so the window is over, and the day it had ended on does not bring it back
		journey.requireFreed(ctx, kim)
		journey.pass(ctx)
		journey.requireNoGrace(ctx, kim)
		journey.walk(ctx, end.AddDate(0, 0, 2))
		journey.requireNoGrace(ctx, kim)
		if len(kim.warnings) != 1 {
			t.Fatalf("Kim was warned %d times", len(kim.warnings))
		}
		requireLog("past the window's old end", true)
		journey.requireAtHome(ctx, kim, phone.app)

		// the worker finds the fall late, too late to ask the store why, so the first warning gives its whole 30 days
		store.cancel(ctx, kim, server.NowUtc().Add(-time.Hour))
		journey.pass(ctx)
		journey.requireGrace(ctx, kim, model.NetworkDowngradeGraceKindLapse, journey.looked.AddDate(0, 0, 30))
		journey.requireWarnings(ctx)
		journey.walk(ctx, kim.end.AddDate(0, 0, 2))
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
			statements: []string{"repo_create by laptop", "repo_grant by laptop", "sidecar_admit by laptop", "repo_create by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
