//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

const (
	userHome7StoreToHosted = "store-to-hosted"
	// how long a device may take to show the plan it was just given
	userHome7ShownLimit = time.Minute
)

// HOME-7: Sam's photos are on the NAS his tablet uses, and his phone keeps notes of its own on its island. He buys Pro
// in the app, which stores on his own devices: nothing moves and nothing offers to. Then he starts a compute plan, and
// both stores stay where they are and in use, since nobody moved them. The App Store refunds his Pro, and they still do.
func TestE2eUserHome7(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	closing := newCaseClose(t, "HOME-7", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop, settings.Phone = false, false
		settings.Configure = append(settings.Configure, closing.join)
		settings.OpenApp = func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, func(settings *sidecar.SidecarSettings) {
				// an app asks for its plan every 15 minutes, and the case for it at each step
				settings.Storage.Device.LimitsRefreshInterval = time.Second
			})
			if err != nil {
				t.Fatalf("open the app: %v", err)
			}
			hearCaseApp(t, app)
			return app
		}
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)

		// 1. The phone keeps its own island, the NAS becomes the store, and the tablet joins that.
		phone := world.NewPhone(ctx, t)
		enrollUserSdkPhone(ctx, t, phone)
		if _, err := phone.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
			t.Fatalf("the phone's island did not open: %v", err)
		}
		notes := &userHome5Journey{world: world, run: run, closing: closing, landed: map[string][][]byte{}}
		notes.repoId = notes.makeRepo(ctx, t, privacy.Capture.CanaryText("notes repo name"))
		note := privacy.Canary("phone note")
		if result := notes.save(ctx, t, notes.repoId, "note.txt", []byte(note)); !result.Ok {
			t.Fatalf("save the phone's note: %+v", result)
		}
		world.OpenNas(ctx, t)
		atNas := *world
		atNas.Phone = world.AddPhone(ctx, t)
		tablet := atNas.Phone
		photos := &userHome5Journey{world: &atNas, run: run, closing: closing, landed: map[string][][]byte{}}
		photos.repoId = photos.makeRepo(ctx, t, privacy.Capture.CanaryText("photos repo name"))
		photos.saved(ctx, t, photos.repoId, "photo-1.bin")
		atNas.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas")
		sam := &userHome7Sam{world: world, phone: phone, tablet: tablet, notes: notes, photos: photos}
		sam.requireAtHome(ctx, t, "on Community", sidecar.StorageModeIsland, sidecar.StorageModeNetwork)

		// 2. Sam buys Pro in the app, without a compute plan.
		store := openUserHome8Store(t, world.World)
		buyer := &userHome8Network{WorldNetwork: &WorldNetwork{T3Network: world.Network}}
		store.subscribe(ctx, buyer)
		sam.awaitTier(ctx, t, string(model.NetworkTierPro))
		if run.Chaos {
			// the NAS goes and comes back with the new plan
			world.Nas.Stop()
			world.Nas.Start(ctx, t)
			world.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			if err := controlPlaneAwait(ctx, userHome5RedialLimit, time.Second, func() (bool, error) {
				return photos.status(ctx, t).HolderReachable, nil
			}); err != nil {
				t.Fatalf("the tablet did not reach the NAS again: %v", err)
			}
			run.AddFaults(1)
		}
		sam.requireAtHome(ctx, t, "on Pro", sidecar.StorageModeIsland, sidecar.StorageModeNetwork)
		sam.requireNoOffer(ctx, t, "on Pro")
		photos.saved(ctx, t, photos.repoId, "photo-2.bin")
		requireUserHome5Local(ctx, t, world)
		status := photos.status(ctx, t)
		closing.Screens().Showed("tablet", "storage", "Your files are on "+status.Holder)
		closing.Screens().Says("tablet", "storage", "Your files are on nas")

		// 3. He starts a compute plan. The hosted store is his now, and what he has at home stays there, in use, until
		// he moves it.
		if err := sidecart3.GrantComputePlan(ctx, world.Network.NetworkId, 30*24*time.Hour); err != nil {
			t.Fatal(err)
		}
		if plan := model.GetNetworkStoragePlan(ctx, world.Network.NetworkId); !plan.Hosted {
			t.Fatalf("the compute plan hosts nothing: %+v", plan)
		}
		sam.requireAtHome(ctx, t, "on the compute plan", sidecar.StorageModeHosted, sidecar.StorageModeHosted)
		photos.saved(ctx, t, photos.repoId, "photo-3.bin")
		for index, journey := range []*userHome5Journey{notes, photos} {
			journey.saved(ctx, t, journey.repoId, fmt.Sprintf("after-the-plan-%d.bin", index+1))
		}

		// 4. The App Store refunds his Pro. The compute plan goes on, and so do both stores.
		if err := store.apple.Refund(buyer.purchase.TransactionId); err != nil {
			t.Fatal(err)
		}
		store.notify(ctx, "REFUND")
		if plan := model.GetNetworkStoragePlan(ctx, world.Network.NetworkId); !plan.Hosted {
			t.Fatalf("the refund of Pro ended the compute plan: %+v", plan)
		}
		sam.requireAtHome(ctx, t, "after the refund", sidecar.StorageModeHosted, sidecar.StorageModeHosted)
		// nothing took the log or a file to the hosted store without him
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api adopted a log to %d that nobody moved", tip)
		}
		if objects := userHome7HostedByteCount(ctx, t, world); objects != 0 {
			t.Fatalf("the hosted store holds %d bytes that nobody moved", objects)
		}
		closing.Screens().Showed("phone", "note.txt", string(userFindRead(ctx, t, phone.app.GetEvs(), notes.repoId, "note.txt", 0).Data))
		closing.Screens().Says("phone", "note.txt", note)

		privacy.Check(ctx, t)
		closing.expect(
			&caseNetwork{
				network: world.Network, store: "on the phone", client: phone.app.Core().ConfigFollower().Client(), community: true,
				deviceNames: map[sidecar.Id]string{phone.app.Core().Identity().SidecarId: "phone"},
				files:       notes.caseFiles("phone", "note.txt", "after-the-plan-1.bin"),
				statements:  []string{"repo_create by phone", "repo_grant by phone"},
			},
			&caseNetwork{
				network: world.Network, store: "on the NAS", client: tablet.app.Core().ConfigFollower().Client(), community: true,
				deviceNames: map[sidecar.Id]string{world.Nas.Binding.SidecarId: "nas", tablet.app.Core().Identity().SidecarId: "tablet"},
				files:       photos.caseFiles("tablet", "photo-1.bin", "photo-2.bin", "photo-3.bin", "after-the-plan-2.bin"),
				statements:  []string{"indexer_set by nas", "sidecar_admit by nas", "repo_create by tablet", "repo_grant by tablet"},
			},
		)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The files a device named deviceName saved in the journey's repo, one version each, as the close reads them.
func (self *userHome5Journey) caseFiles(deviceName string, names ...string) []*caseRepoFile {
	repo := self.world.Phone.app.Core().EvsClient().Repo(sidecar.Id(self.repoId.Bytes()))
	files := []*caseRepoFile{}
	for _, name := range names {
		files = append(files, &caseRepoFile{repo: repo, path: name, versions: []*caseFileWrite{
			{deviceName: deviceName, byteCount: len(self.landed[self.repoId.String()+"/"+name][0])},
		}})
	}
	return files
}

// Sam's two stores at home and the devices that use them.
type userHome7Sam struct {
	world  *userVariantWorld
	phone  *userSdkPhone
	tablet *userSdkPhone
	notes  *userHome5Journey
	photos *userHome5Journey
}

// Both stores hold everything saved to them, on the devices that held them, and each app still uses its own. phoneMode
// and tabletMode are where the plan keeps what the network adds next, which each app must have heard.
func (self *userHome7Sam) requireAtHome(ctx context.Context, t testing.TB, step string, phoneMode sidecar.StorageMode, tabletMode sidecar.StorageMode) {
	t.Helper()
	for _, store := range []struct {
		name     string
		app      *sdk.Sidecar
		plan     sidecar.StorageMode
		inUse    sidecar.StorageMode
		holderId sidecar.Id
		journey  *userHome5Journey
	}{
		{name: "phone", app: self.phone.app, plan: phoneMode, inUse: sidecar.StorageModeIsland, holderId: self.phone.app.Core().Identity().SidecarId, journey: self.notes},
		{name: "tablet", app: self.tablet.app, plan: tabletMode, inUse: sidecar.StorageModeNetwork, holderId: self.world.Nas.Binding.SidecarId, journey: self.photos},
	} {
		var current, inUse sidecar.StorageStoreRef
		if err := controlPlaneAwait(ctx, userHome7ShownLimit, time.Second, func() (bool, error) {
			current, inUse = store.app.Core().StorageStoreRefs()
			return current.Mode == store.plan, nil
		}); err != nil {
			t.Fatalf("%s: the %s's plan keeps new content at %+v, not %s: %v", step, store.name, current, store.plan, err)
		}
		if inUse.Mode != store.inUse || inUse.HolderId == nil || *inUse.HolderId != store.holderId {
			t.Fatalf("%s: the %s uses %+v, not the %s store it had", step, store.name, inUse, store.inUse)
		}
		prefix := store.journey.repoId.String() + "/"
		for key := range store.journey.landed {
			store.journey.requireLanded(ctx, t, store.journey.repoId, strings.TrimPrefix(key, prefix))
		}
	}
}

// Waits until both apps have heard that the network's plan is tier.
func (self *userHome7Sam) awaitTier(ctx context.Context, t testing.TB, tier string) {
	t.Helper()
	for name, app := range map[string]*sdk.Sidecar{"phone": self.phone.app, "tablet": self.tablet.app} {
		if err := controlPlaneAwait(ctx, userHome7ShownLimit, time.Second, func() (bool, error) {
			limits, known := app.Core().StorageLimits()
			return known && limits.Tier == tier, nil
		}); err != nil {
			t.Fatalf("the %s has not heard of the %s plan: %v", name, tier, err)
		}
	}
}

// Neither app nor the NAS offers to move anything: no migration waits, and the line above the app's tabs is empty.
func (self *userHome7Sam) requireNoOffer(ctx context.Context, t testing.TB, step string) {
	t.Helper()
	for name, app := range map[string]*sdk.Sidecar{"phone": self.phone.app, "tablet": self.tablet.app} {
		answers := make(chan error, 1)
		app.Storage().Migrations().List(userHome7MigrationsCallback(func(migrations *sdk.SidecarMigrationList, err error) {
			if err == nil && migrations.Len() != 0 {
				err = fmt.Errorf("%d migrations wait, the first %+v", migrations.Len(), migrations.Get(0))
			}
			answers <- err
		}))
		select {
		case err := <-answers:
			if err != nil {
				t.Fatalf("%s: the %s's migrations: %v", step, name, err)
			}
		case <-ctx.Done():
			t.Fatalf("%s: the %s's migrations: %v", step, name, ctx.Err())
		}
		var bar struct {
			Kind string `json:"kind"`
		}
		if err := controlPlaneAwait(ctx, userHome7ShownLimit, time.Second, func() (bool, error) {
			answer := app.Storage().Bar()
			if answer == "" {
				return false, nil
			}
			return true, json.Unmarshal([]byte(answer), &bar)
		}); err != nil || bar.Kind != "none" {
			t.Fatalf("%s: the %s's bar shows %q: %v", step, name, bar.Kind, err)
		}
	}
	words, err := self.world.Nas.run(ctx, "storage", "migrate")
	if err != nil || !slices.Contains(strings.Split(strings.TrimSpace(words), "\n"), "no migration waits") {
		t.Fatalf("%s: ur storage migrate on the NAS: %v\n%s", step, err, words)
	}
}

// Answers one List call of a storage's migrations.
type userHome7MigrationsCallback func(*sdk.SidecarMigrationList, error)

// See sdk.SidecarMigrationListCallback.
func (self userHome7MigrationsCallback) Result(migrations *sdk.SidecarMigrationList, err error) {
	self(migrations, err)
}

// What the hosted store holds of the network, as the worker's nightly count finds it.
func userHome7HostedByteCount(ctx context.Context, t testing.TB, world *userVariantWorld) int64 {
	t.Helper()
	nightly, err := newWorldNightlyCount(world.World)
	if err != nil {
		t.Fatal(err)
	}
	defer nightly.close()
	stored, err := nightly.storedByteCount(ctx, server.Id(world.NetworkId()))
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

// HOME-7's move: the NAS's store first, whose signed log the hosted service verifies and goes on with, then the phone's
// island, whose settings are a clash.
func TestE2eUserHome7Move(t *testing.T) {
	t.Skip("HOME-7's move to the hosted store is not built: sidecar/storage_migrate_whole.go refuses a whole move " +
		"(errStorageMigrateWholeIncomplete: its log handover, config and repo copy are not wired), nothing proposes an upgrade's migration, so ST13 " +
		"has no \"Your hosted storage is ready\" to show (sidecar/storage_migrate_designate.go proposes a designation's and a join's alone), and the sdk " +
		"answers Migrate as not built (sdk/sidecar_storage_migrations.go). With it wait the cost and the reserve check, the interrupted move, the refund " +
		"during a move, and the hosted plan restored after a move down")
}
