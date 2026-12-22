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
