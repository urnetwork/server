//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Moving a store (§11.13.1, §7.9's merge row): what each of a person's devices kept on its own before the network had
// a store moves into that store by the person's own acts, in the app and in `ur` alike.
package sidecare2e

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The number of the wizard's answer that leaves a repo where it is.
var featMoveSkipChoice = regexp.MustCompile(`(?m)^\s+([0-9]+)\) skip: `)

// Walks an app's one migration as a person does in the wizard: Move, "leave it" at each clash, and its end.
func moveFeatApp(ctx context.Context, t testing.TB, app *sdk.Sidecar, device string) *sdk.SidecarMigration {
	t.Helper()
	migrations := home4Migrations(ctx, t, app)
	if migrations.Len() != 1 {
		t.Fatalf("the %s lists %d migrations", device, migrations.Len())
	}
	migration := migrations.Get(0)
	acts := app.Storage().Migrations()
	if state := userVariantResult(ctx, t, "start the "+device+"'s move", func(callback sdk.SidecarResultCallback) {
		acts.Start(migration.MigrationId, migration.DestinationId, callback)
	}); state == "pending" || state == "failed" {
		t.Fatalf("the %s's move is %s once started", device, state)
	}
	defer func() {
		if t.Failed() {
			t.Logf("the %s's move reads %+v", device, migration)
			for i := range migration.Repos.Len() {
				t.Logf("  %+v", migration.Repos.Get(i))
			}
			for i := range migration.Clashes.Len() {
				t.Logf("  %+v", migration.Clashes.Get(i))
			}
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, 3*time.Minute, "the "+device+"'s move to end", func(ctx context.Context) (bool, error) {
		migration = home4Migrations(ctx, t, app).Get(0)
		if migration.State == "failed" {
			t.Fatalf("the %s's move failed: %s", device, migration.Message)
		}
		if migration.State != "clash" || migration.Running {
			return migration.State == "done", nil
		}
		for i := range migration.Clashes.Len() {
			clash := migration.Clashes.Get(i)
			if !clash.Open {
				continue
			}
			if !clash.Detected || clash.Reason != sidecar.SidecarMigrationClashSingleton {
				t.Fatalf("the %s's move met %+v", device, clash)
			}
			userVariantResult(ctx, t, "leave one repo on the "+device, func(callback sdk.SidecarResultCallback) {
				acts.Resolve(clash.ClashId, string(sidecar.SidecarMigrationSkip), callback)
			})
			break
		}
		return false, nil
	})
	return migration
}

// Walks `ur storage migrate` on a device to its end, with yes at each question and "leave it" at each clash.
func moveFeatNative(ctx context.Context, t testing.TB, native *userVariantNative) string {
	t.Helper()
	terminal := native.Terminal(ctx, t, "storage", "migrate")
	for {
		shown := terminal.screen()[terminal.seen:]
		switch {
		case strings.HasSuffix(shown, "[y/N] "):
			terminal.seen += len(shown)
			terminal.Answer("yes")
			continue
		case strings.HasSuffix(shown, "or Enter to stop] "):
			terminal.seen += len(shown)
			choice := featMoveSkipChoice.FindStringSubmatch(shown)
			if choice == nil {
				t.Fatalf("ur storage migrate on the %s offers no way to leave a repo where it is: %q", native.Name, shown)
			}
			terminal.Answer(choice[1])
			continue
		}
		select {
		case <-terminal.changed:
		case <-terminal.done:
			terminal.Finish()
			return terminal.screen()
		}
	}
}

// Whether a move freed repoId at its source with every byte of it moved.
func featMoved(migration *sdk.SidecarMigration, repoId *sdk.Id) bool {
	for i := range migration.Repos.Len() {
		if repo := migration.Repos.Get(i); repo.RepoId != nil && repo.RepoId.String() == repoId.String() {
			return repo.Finished && repo.Step == string(sidecar.SidecarMigrationStepFreed) && 0 < migration.MovedByteCount
		}
	}
	return false
}

// HOME-3's "each show the bar and move over". Sam's laptop and phone each kept a repo before her NAS held the network's
// store. She moves the phone's in the app and the laptop's with `ur storage migrate`. Each ends in the NAS's store
// under its own id with its history, the grant she had made comes with the phone's repo, both devices go on working in
// both repos there, and neither device's own storage serves its repo any more.
func TestE2eUserHome3IslandsMoveIn(t *testing.T) {
	run := newUserVariantRun(t, "HOME-3", userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		world := newUserVariantBase(t, home3Settings())
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		openHome3Islands(ctx, t, world)
		laptop, app := world.Laptop, world.Phone.app
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: laptop}
		journey.repoId = journey.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		clone := journey.clone(ctx, t, laptop)
		laptopText := privacy.Capture.CanaryText("the laptop's file") + "\n"
		clone.commit(ctx, t, "notes.txt", laptopText, "Start the notes")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		phoneRepoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo", func(callback sdk.SidecarResultCallback) {
			app.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the phone's repo name"), false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, phoneRepoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		store := &home3Store{world: world, run: run, laptop: laptop, repoId: phoneRepoId}
		first := privacy.Capture.CanaryText("the phone's first note") + "\n"
		store.save(ctx, t, "note.txt", first)
		second := privacy.Capture.CanaryText("the phone's second note") + "\n"
		store.save(ctx, t, "note.txt", second)

		designateHome3Nas(ctx, t, world)
		world.JoinNative(ctx, t, laptop)
		joinHome3Phone(ctx, t, world)
		laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, world.Nas.Binding.SidecarId, "nas"))
		awaitHome3Waiting(ctx, t, app, "phone")

		// the phone's, in the app
		if migration := moveFeatApp(ctx, t, app, "phone"); !featMoved(migration, phoneRepoId) {
			t.Errorf("the phone's move ended as %+v", migration)
		}
		store.awaitOpen(ctx, t, app, "note.txt", second)
		if file := store.awaitRead(ctx, t, laptop, "note.txt", second); file.Version != 2 {
			t.Errorf("the phone's note moved at version %d", file.Version)
		}

		// the laptop's, in a terminal, with its daemon started again in between where the seed says so
		if run.Chaos {
			laptop.Stop()
			laptop.Start(ctx, t)
			run.AddFaults(1)
		}
		if words := moveFeatNative(ctx, t, laptop); !strings.Contains(words, "done: 1 repos") {
			t.Errorf("ur storage migrate ended with %q", words)
		}
		clone.commit(ctx, t, "notes.txt", laptopText+"and more\n", "Go on in the NAS's store")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		fresh := journey.clone(ctx, t, laptop)
		if have, want := fresh.head(ctx, t), clone.head(ctx, t); have != want {
			t.Errorf("a new clone from the NAS's store is at %s, not %s", have, want)
		}

		// both go on where the NAS holds them
		third := privacy.Capture.CanaryText("the phone's third note") + "\n"
		store.save(ctx, t, "note.txt", third)
		store.awaitRead(ctx, t, laptop, "note.txt", third)
		state := app.Core().ConfigFollower().Client().VerifiedState()
		for device, repoId := range map[string]*sdk.Id{"phone": phoneRepoId, "laptop": journey.repoId} {
			if state.Repo(sidecar.Id(repoId.Bytes())) == nil {
				t.Errorf("the network's store does not name the %s's repo", device)
			}
		}
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		run.Complete()
	})
}

// HOME-7's "the NAS's store moves up". Sam's NAS holds the network's store and a repo with its history, and her laptop
// uses that store. She starts a compute plan: nothing moves until she runs `ur storage migrate` on the NAS, which hands
// the store's own log to the hosted service whole. The repo is there with its history, the NAS and a new clone go on in
// it, and the laptop follows without a word from her and makes a repo of its own in the same network.
func TestE2eUserHome7HeldStoreMovesUp(t *testing.T) {
	run := newUserVariantRun(t, "HOME-7", userHome7StoreToHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Phone = false
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, nas, privacy.Capture.CanaryText("the NAS's repo name"))
		clone := journey.clone(ctx, t, nas)
		text := privacy.Capture.CanaryText("the NAS's file") + "\n"
		clone.commit(ctx, t, "notes.txt", text, "Start the notes")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")

		// the plan starts, each device hears of it as it starts, and the store stays where it is
		if err := sidecart3.GrantComputePlan(ctx, world.Network.NetworkId, settings.PlanDuration); err != nil {
			t.Fatal(err)
		}
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		clone.commit(ctx, t, "notes.txt", text+"and more\n", "Go on at home")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		if tip := world.HostedTip(ctx, t); tip != 0 {
			t.Fatalf("api adopted a log to %d that nobody moved", tip)
		}

		// she moves it
		awaitPassiveVaultT3(t, ctx, "the NAS to offer its store's move", func(ctx context.Context) (bool, error) {
			words, err := nas.run(ctx, "storage", "status")
			return strings.Contains(words, "migrations: 1, the newest pending"), err
		})
		if words := moveFeatNative(ctx, t, nas); !strings.Contains(words, "done: ") {
			t.Fatalf("ur storage migrate ended with %q\n%s", words, nas.recentLog())
		}
		nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		moved := world.HostedTip(ctx, t)
		if moved == 0 {
			t.Fatal("api holds no log after the store's move")
		}
		if held := userHome7HostedByteCount(ctx, t, world); held == 0 {
			t.Error("the hosted store holds nothing of the moved store")
		}
		if run.Chaos {
			nas.Stop()
			nas.Start(ctx, t)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			run.AddFaults(1)
		}
		clone.commit(ctx, t, "notes.txt", text+"and more\nand more\n", "Go on in the hosted store")
		clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		fresh := journey.clone(ctx, t, nas)
		if have, want := fresh.head(ctx, t), clone.head(ctx, t); have != want {
			t.Errorf("a new clone from the hosted store is at %s, not %s", have, want)
		}
		if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), clone.run(ctx, t, "rev-list", "--count", "HEAD"); have != want {
			t.Errorf("a new clone from the hosted store holds %s commits, not %s", have, want)
		}

		// the laptop follows by itself
		laptop.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
		own := &userStore1Journey{world: world, run: run, git: git, tools: journey.tools, author: "Sam", holder: nas}
		own.repoId = own.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the laptop's repo name"))
		first := own.clone(ctx, t, laptop)
		first.commit(ctx, t, "list.txt", privacy.Capture.CanaryText("the laptop's file")+"\n", "Start a list")
		first.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		if tip := world.HostedTip(ctx, t); tip <= moved {
			t.Errorf("the laptop's repo left api's log at %d", tip)
		}
		privacy.Check(ctx, t)
		run.Complete()
	})
}
