//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-7's steps 1 and 2 (INTEGRATION.md) with the way to our servers open: no plan without storage offers it, a plan
// that has some does on each device, and nothing moves before the person takes the offer.

package sidecare2e

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
)

// An app asks api for its plan as it starts and every 15 minutes, and the case's every second.
func asksHome7Plan(settings *userVariantSettings) {
	settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
			settings.Storage.Device.LimitsRefreshInterval = time.Second
		})
		if err != nil {
			t.Fatalf("open the app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}
}

// Waits until each app's bar offers the move of what the NAS holds, by the NAS's name and with how much that is (DESIGN-UI
// ST13), and holds that the storage's page offers it too, that no app lists a move, and that our servers have nothing of
// it: a plan records no move by itself (owner decision 1593).
func awaitHome7Offer(ctx context.Context, t testing.TB, world *userVariantWorld, apps map[string]*sdk.Sidecar) {
	t.Helper()
	userRecoveryWait(ctx, t, "every device to offer the move of the NAS's storage", func() (bool, error) {
		for device, app := range apps {
			if device == "phone" {
				// he takes the phone out to look: an app asks the store's holder again as it comes to the front
				app.SetForeground(false)
				app.SetForeground(true)
			}
			if bar := home3Bar(ctx, t, app); bar.Kind != "offer" || bar.HolderName != "nas" || bar.ByteCount <= 0 {
				return false, fmt.Errorf("the %s's bar reads %+v", device, bar)
			}
		}
		return true, nil
	})
	for device, app := range apps {
		if status := homeStorageStatus(ctx, t, app); !status.CanMoveToHosted || status.Mode != string(sidecar.StorageModeNetwork) || status.Holder != "nas" {
			t.Errorf("the %s's bar offers the move and its storage's page reads %+v", device, status)
		}
	}
	requireHome7Unmoved(ctx, t, world, apps)
}

// No app lists a move, and our servers hold neither the network's log nor a byte of its files.
func requireHome7Unmoved(ctx context.Context, t testing.TB, world *userVariantWorld, apps map[string]*sdk.Sidecar) {
	t.Helper()
	for device, app := range apps {
		if migrations := home4Migrations(ctx, t, app); migrations.Len() != 0 {
			t.Fatalf("nobody moved the storage and the %s lists %d moves, the first %+v", device, migrations.Len(), migrations.Get(0))
		}
	}
	if tip := world.HostedTip(ctx, t); tip != 0 {
		t.Fatalf("api adopted a log to %d that nobody moved", tip)
	}
	if held := userHome7HostedByteCount(ctx, t, world); held != 0 {
		t.Fatalf("the hosted store holds %d bytes that nobody moved", held)
	}
}

// Pairs app, the desktop app beside native's daemon, as each app does with the ur that it finds: an app that didn't names
// no network, and its pages stay empty. The daemon goes on under a client of the app's, and its first one ends (DESIGN 5.8).
func pairsHome7App(ctx context.Context, t testing.TB, closing *caseClose, world *userVariantWorld, native *userVariantNative, app *sdk.Sidecar) {
	t.Helper()
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(context.WithoutCancel(ctx), world.Space.GetApiUrl(), world.Space.GetPlatformUrl(), strategy)
	userVariantCleanup(t, space.Close)
	device := newUserStartSelectionDesktop(ctx, t, space, world.Credential)
	userVariantCleanup(t, func() { closeUserStartSelectionDesktop(t, device) })
	expectUserStart7Ended(ctx, t, closing, "the "+native.Name+" before its app paired", native.Binding, world.Network.NetworkId)
	native.Binding = pairUserStartSelectionRemote(ctx, t, app, device, native.Binding, world.Network.MemberId())
}

// Takes the plan's offer on the page that the bar opens in app, as its person does: they read what moves and what it
// costs, start it, and go on where the page shows what it found. unmoved holds that nothing went before the start. It
// answers the offer they took, once the page says that the move is done.
func takesHome7Offer(ctx context.Context, t testing.TB, world *userVariantWorld, app *sdk.Sidecar, unmoved func()) (offer *sdk.SidecarStorageMove) {
	t.Helper()
	page := app.OpenStorageMoveViewController(userSdkAccountApi(ctx, t, world.Space, world.Credential))
	defer page.Close()
	page.LookForPro()
	page.Start()
	var snapshot *sdk.SidecarStorageMoveSnapshot
	defer func() {
		if t.Failed() && snapshot != nil {
			t.Logf("the move's page shows %+v, read as %+v, with the notice %q %q", snapshot.Move, snapshot.Read, snapshot.NoticeId, snapshot.NoticeText)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home4MoveTimeout, "the plan's offer to be taken and its move done", func(ctx context.Context) (bool, error) {
		snapshot = page.GetSnapshot()
		move := snapshot.Move
		if move == nil || snapshot.ActId != sdk.SidecarStorageMoveActNone {
			return false, nil
		}
		switch move.StepId {
		case sdk.SidecarStorageMoveStepOffer:
			if !move.CanStart {
				return false, nil
			}
			if offer == nil {
				unmoved()
				offer = move
			}
			page.Press(move.PlanVersion, move.Key, sdk.SidecarStorageActionStart)
		case sdk.SidecarStorageMoveStepReview:
			if move.CanStart {
				page.Press(move.PlanVersion, move.Key, sdk.SidecarStorageActionStart)
			}
		case sdk.SidecarStorageMoveStepClash, sdk.SidecarStorageMoveStepLost, sdk.SidecarStorageMoveStepFailed, sdk.SidecarStorageMoveStepUnpaid:
			t.Fatalf("the move is at %s: %s %q", move.StepId, move.ErrorId, move.ErrorText)
		case sdk.SidecarStorageMoveStepDone:
			return true, nil
		}
		return false, nil
	})
	if offer == nil {
		t.Fatal("the page says that the storage moved, and offered nothing")
	}
	return offer
}

// HOME-7: Sam's photos are on the NAS that his laptop and his phone use. He buys Pro without a compute plan, and though our
// servers take moves then, no device offers one: Pro's storage stays on his own devices. Then he starts a compute plan. The
// bar of each of his devices says that his hosted storage is ready and how much would move from the NAS, and nothing moves:
// no device lists a move, and our servers hold neither his log nor a byte, also once the NAS has started again. He opens
// the offer in the NAS's app, reads what moves and that the plan includes it, and starts it there. The NAS's store goes up
// with its log, no device offers anything any more, and his devices go on with the photos while the NAS is off.
func TestE2eUserHome7Offer(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.TerminalTimeout = featMoveWholeTimeout
		settings.Configure = append(settings.Configure, closing.join, opensFeatMoveUp, configureFeatPlans)
		asksHome7Plan(settings)
		world := newUserVariantBase(t, settings)
		attachFeatPlans(t, world)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop, phone := world.Nas, world.Laptop, world.Phone
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, "nas"))
		photos, files := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the photos' name"), "photos on the phone", 3, home4FileByteCount)

		// a computer hears of a new plan as its daemon starts, and its app is opened over it
		apps := map[string]*sdk.Sidecar{}
		hears := func() {
			t.Helper()
			for _, native := range []*userVariantNative{nas, laptop} {
				if app := apps[native.Name]; app != nil {
					if err := app.CloseAndWait(ctx); err != nil {
						t.Fatalf("close the %s's app: %v", native.Name, err)
					}
				}
				native.Stop()
				native.Start(ctx, t)
				native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
				apps[native.Name] = openHomeDesktop(ctx, t, native)
			}
			apps["phone"] = phone.app
		}

		// 1. Pro without a compute plan: moves are open, and no device offers one
		openUserHome8Store(t, world.World).subscribe(ctx, &userHome8Network{WorldNetwork: &WorldNetwork{T3Network: world.Network}})
		hears()
		awaitPassiveVaultT3(t, ctx, "the phone to hear of Pro", func(context.Context) (bool, error) {
			limits, known := phone.app.Core().StorageLimits()
			return known && limits.Tier == string(model.NetworkTierPro) && limits.StorageMoveOpen, nil
		})
		for device, app := range apps {
			if bar := home3Bar(ctx, t, app); bar.Kind != "none" {
				t.Errorf("on Pro without a compute plan the %s's bar reads %+v", device, bar)
			}
			if status := homeStorageStatus(ctx, t, app); status.CanMoveToHosted || status.StoreByteCount <= 0 {
				t.Errorf("on Pro without a compute plan the %s's storage's page reads %+v", device, status)
			}
		}
		requireHome7Unmoved(ctx, t, world, apps)

		// 2. A compute plan: each device offers the move of what the NAS holds, and nothing moves, not as the NAS starts again
		// either
		if err := sidecart3.GrantComputePlan(ctx, world.Network.NetworkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		hears()
		awaitHome7Offer(ctx, t, world, apps)
		if run.Chaos {
			hears()
			awaitHome7Offer(ctx, t, world, apps)
			run.AddFaults(1)
		}

		// he takes it in the NAS's app, which says what it costs: the plan includes it
		pairsHome7App(ctx, t, closing, world, nas, apps[nas.Name])
		nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		offer := takesHome7Offer(ctx, t, world, apps[nas.Name], func() { requireHome7Unmoved(ctx, t, world, apps) })
		held := int64(3 * home4FileByteCount)
		if offer.DirectionId != sdk.SidecarStorageMoveDirectionUp || offer.PlanId != sdk.SidecarStorageMovePlanPro ||
			offer.From == nil || offer.From.StoreId != sdk.SidecarStorageStoreNetwork || offer.To != nil && offer.To.StoreId != sdk.SidecarStorageStoreHosted {
			t.Errorf("the NAS's app offers %+v from %+v to %+v, not its store's move to our servers", offer, offer.From, offer.To)
		}
		if offer.ByteCount < held || offer.RepoCount <= 0 || offer.IncludedByteCount < offer.ByteCount || offer.MonthNanoUsd != 0 {
			t.Errorf("the offer names %d repos and %d bytes, of which the plan includes %d, for %d nano-USD a month: they hold %d bytes",
				offer.RepoCount, offer.ByteCount, offer.IncludedByteCount, offer.MonthNanoUsd, held)
		}
		// ST13: before the yes the page says how much moves and what the plan holds of it, and it is the NAS that brings it
		says, brings := false, false
		for i := 0; i < offer.Lines.Len(); i += 1 {
			line := offer.Lines.Get(i)
			says = says || line.WordId == "storage_move_offer_here_pro" && line.ByteCount == offer.ByteCount && line.TotalByteCount == offer.IncludedByteCount
		}
		for i := 0; i < offer.Devices.Len(); i += 1 {
			device := offer.Devices.Get(i)
			brings = brings || device.ThisDevice && device.ByteCount == offer.ByteCount
		}
		if !says || !brings {
			t.Errorf("the page doesn't say before the yes that the NAS brings %d bytes (a line %t, its device %t)", offer.ByteCount, says, brings)
		}

		// it is with our servers, and nothing is left to offer
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		awaitHome7Hosted(ctx, t, phone.app)
		if world.HostedTip(ctx, t) == 0 {
			t.Fatal("api holds no log after the NAS's move")
		}
		if held := userHome7HostedByteCount(ctx, t, world); held < 3*home4FileByteCount {
			t.Errorf("the hosted store holds %d bytes of the moved store", held)
		}
		userRecoveryWait(ctx, t, "no line on any device", func() (bool, error) {
			for device, app := range apps {
				if bar := home3Bar(ctx, t, app); bar.Kind != "none" {
					return false, fmt.Errorf("the move is done and the %s's bar reads %+v", device, bar)
				}
			}
			return true, nil
		})
		if status := homeStorageStatus(ctx, t, phone.app); status.CanMoveToHosted {
			t.Errorf("the storage is with our servers and the phone's page offers to move it there: %+v", status)
		}
		nas.Stop()
		for path, text := range files {
			photos.shows(ctx, t, closing, "phone", phone.app, path, text)
		}
		photos.awaitExport(ctx, t, laptop, files)

		privacy.Check(ctx, t)
		expected := photos.caseNetwork(photos.caseFiles("phone", files), "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas",
			"repo_create by phone", "repo_grant by phone",
			// his yes to the move made the NAS an admin of what his phone made (owner decision 1619)
			"repo_admin by nas",
			// the log says that the storage comes from the NAS. That nothing does any more it says once the copy there is deleted
			"indexer_set by nas")
		expected.community, expected.reached = false, true
		requireVaultAdmins(t, expected.client, nas)
		closing.expect(expected)
		closing.finish(ctx, t)
		run.Complete()
	})
}
