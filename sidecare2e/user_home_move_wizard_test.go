//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-4 on Community: what Sam's phone and laptop kept before her NAS held the network's store waits to move there, and
// meets what the NAS already has (FS-132, FS-133, FS-134, FS-141).
package sidecare2e

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	home4Moving = "moving a store's repos is not built: a merge of one island into another store has no access to both " +
		"(sidecar/storage_migrate.go, StorageMigrations sets no MergeAccess, Groups or Rename), a whole store's move is refused before anything moves " +
		"(sidecar/storage_migrate_whole.go, errStorageMigrateWholeIncomplete), an app's own acts answer UNAVAILABLE " +
		"(sdk/sidecar_storage_migrations.go, sidecarStorageMigrationActsNotBuilt), the settings' review has no daemon method, and the " +
		"store indexer's removal is refused (sdk/sidecar_storage.go, sidecarStorageRefusedIndexerRemove)"
	home4Upgrade = "nothing proposes the move of a phone's own files to hosted storage: no code records a migration for an upgrade, " +
		"a downgrade or a lapse (sidecar/storage_migrate_designate.go proposes a designation's and a join's alone)"
)

// The migrations app lists.
func home4Migrations(ctx context.Context, t testing.TB, app *sdk.Sidecar) *sdk.SidecarMigrationList {
	t.Helper()
	return homeAnswer(ctx, t, "the app's migrations", func(callback connect.ApiCallback[*sdk.SidecarMigrationList]) {
		app.Storage().Migrations().List(callback)
	})
}

// HOME-4, "Move everything between stores with clashes". Sam's phone, laptop and NAS each made a repo of one name while
// each kept its own storage. She makes the NAS the store indexer and joins the others: on each, the bar and the wizard's
// list count the one repo that waits and name where it is going, in the app and in `ur` alike, and nothing has moved.
// Choosing at each clash, moving, resuming and freeing the source have no part in the product yet.
func TestE2eUserHome4(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore, userVariantHosted)
	if run.Variant == userVariantHosted {
		t.Skip(home4Upgrade)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := newUserVariantBase(t, home3Settings())
		ctx, cancel := world.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		world.OpenNasIsland(ctx, t)
		phone, laptop, nas := world.Phone.app, world.Laptop, world.Nas

		// one name on all three, with another file in each
		name := privacy.Capture.CanaryText("the repo's name")
		note := privacy.Capture.CanaryText("the phone's note") + "\n"
		phoneRepoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			phone.GetEvs().CreateRepo("general", name, false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		userVariantResult(ctx, t, "write a note", func(callback sdk.SidecarResultCallback) {
			phone.GetEvs().Write(phoneRepoId, "note.txt", []byte(note), "", callback)
		})
		repoIds := map[string]*sdk.Id{"phone": phoneRepoId}
		for _, native := range []*userVariantNative{laptop, nas} {
			journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: native}
			journey.repoId = journey.makeRepo(ctx, t, native, name)
			clone := journey.clone(ctx, t, native)
			clone.commit(ctx, t, "notes.txt", privacy.Capture.CanaryText("the "+native.Name+"'s file")+"\n", "Start the notes")
			clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
			repoIds[native.Name] = journey.repoId
		}

		world.DesignateNas(ctx, t)
		world.JoinNative(ctx, t, laptop)
		joinHome3Phone(ctx, t, world)
		if run.Chaos {
			// what waits is on each device's disk, so it outlives a restart
			laptop.Stop()
			laptop.Start(ctx, t)
			laptop.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			run.AddFaults(1)
		}

		for device, app := range map[string]*sdk.Sidecar{"phone": phone, "laptop": openHomeDesktop(ctx, t, laptop)} {
			awaitPassiveVaultT3(t, ctx, "the "+device+"'s migration bar", func(ctx context.Context) (bool, error) {
				return home3Bar(ctx, t, app).Kind == "waiting", nil
			})
			bar, status, migrations := home3Bar(ctx, t, app), homeStorageStatus(ctx, t, app), home4Migrations(ctx, t, app)
			if migrations.Len() != 1 {
				t.Errorf("the %s lists %d migrations", device, migrations.Len())
				continue
			}
			migration := migrations.Get(0)
			if migration.Reason != "designated" || migration.Source != "island" || migration.Destination != "network" || migration.HeldElsewhere ||
				migration.DestinationId == nil || migration.DestinationId.String() != nas.Binding.SidecarId.String() || migration.MovedByteCount != 0 {
				t.Errorf("the %s's wizard reads %+v", device, migration)
			}
			if migration.Repos.Len() != 1 || migration.Repos.Get(0).RepoId == nil || migration.Repos.Get(0).RepoId.String() != repoIds[device].String() ||
				migration.Repos.Get(0).Finished {
				t.Errorf("the %s's wizard lists %d repos, not its one", device, migration.Repos.Len())
			}
			if bar.RepoCount != int64(migration.Repos.Len()) || bar.ByteCount != migration.ByteCount || bar.DestinationName != migration.DestinationName {
				t.Errorf("the %s's bar reads %+v and its wizard %+v", device, bar, migration)
			}
			if !status.MigrationPending || status.MigrationCount != 1 || status.QueuedCount != 0 {
				t.Errorf("the %s's storage screen reads %+v", device, status)
			}
		}
		if words, err := laptop.run(ctx, "storage", "status"); err != nil || !strings.Contains(words, "migrations: 1, the newest ") || strings.Contains(words, "queued:") {
			t.Errorf("ur storage status on the laptop says %q, %v", words, err)
		}

		// nothing moved: the store holds the NAS's own repo and neither of the others
		state := phone.Core().ConfigFollower().Client().VerifiedState()
		for device, repoId := range repoIds {
			if held := state.Repo(sidecar.Id(repoId.Bytes())) != nil; held != (device == nas.Name) {
				t.Errorf("before a move the network's store holds the %s's repo: %t", device, held)
			}
		}
		(&home3Store{world: world, run: run, laptop: laptop, repoId: repoIds[nas.Name]}).serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		t.Skip("the bar and the wizard's list were checked, and then: " + home4Moving)
	})
}
