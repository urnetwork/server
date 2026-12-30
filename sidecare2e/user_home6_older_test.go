//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// HOME-6's second step for a device that went on after the export: what the disk holds is older than what it has read.

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam's NAS holds the network's store, and he exports it to a disk on his laptop. He goes on: one more commit goes to the
// NAS. Then the NAS keeps its storage for itself, and the laptop has storage of its own, without his notes. He reads the
// disk in on the laptop. The keys it has of the old store open the export with his 12 words, he chooses all of it, and
// the notes move in as old as the disk has them. The laptop, which had read a later version, reads them all the same and
// says what is missing: `ur storage status` names the export, and `ur storage left` lists the commit and writes it out
// as a bundle. His folder still has it, and he pushes it again.
func TestE2eUserHome6OlderThanTheLaptopRead(t *testing.T) {
	run := newUserVariantRun(t, "HOME-6", userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-6", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		nas, laptop, phone := world.Nas, world.Laptop, world.Phone
		defer func() {
			if t.Failed() {
				t.Logf("the nas:\n%s\nthe laptop:\n%s", nas.recentLog(), laptop.recentLog())
			}
		}()
		words := readUserStart5PrivateBindingInput(ctx, t, phone.app)
		defer clear(words)
		world.World.T3().Net().Capture().Forbid("recovery words", words)

		// 1. The notes, their export, and one commit more.
		notes := openHome4Notes(ctx, t, world, run, privacy, git)
		notes.write(ctx, t, "Start the notes")
		exported := notes.clone.head(ctx, t)
		disk := t.TempDir()
		if printed, err := laptop.run(ctx, "storage", "export", disk); err != nil {
			t.Fatalf("the export: %v\n%s", err, printed)
		}
		notes.write(ctx, t, "Go on after the export")
		after := notes.clone.head(ctx, t)
		awaitFeatFollowed(ctx, t, notes.journey, laptop, after)

		// 2. The NAS keeps its storage for itself while his phone is off, and the laptop has its own. The laptop is on and
		// learns of it on the streams it has open, or with faults is off as well and learns of it when it starts.
		phoneIdentity := phone.app.Core().Identity()
		expectHome4Away(t, closing, "phone", phoneIdentity.ClientId)
		if err := phone.app.CloseAndWait(ctx); err != nil {
			t.Fatalf("close the phone's app: %v", err)
		}
		askHome4StopHolding(ctx, t, nas)
		if run.Chaos {
			expectHome4Away(t, closing, "laptop", laptop.Binding.ClientId)
			laptop.Stop()
		}
		if words := moveFeatNative(ctx, t, nas); !strings.Contains(words, "done: ") {
			t.Fatalf("the NAS keeping its storage ended with %q", words)
		}
		awaitHome4Own(ctx, t, nas)
		if run.Chaos {
			laptop.Start(ctx, t)
		}
		awaitHome4Own(ctx, t, laptop)

		// 3. The laptop holds the network's storage from here, and reads the disk in.
		named := takesHome4Store(ctx, t, laptop)
		defer func() {
			if t.Failed() {
				t.Logf("ur indexer add --store on the laptop said %q", named)
				readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				for _, command := range [][]string{{"status"}, {"storage", "status"}, {"indexer", "ls"}} {
					printed, err := laptop.run(readCtx, command...)
					t.Logf("ur %s on the laptop, %v:\n%s", strings.Join(command, " "), err, printed)
				}
			}
		}()
		usesHome4Store(ctx, t, laptop, laptop)
		importing := laptop.Terminal(ctx, t, "storage", "import", disk)
		importing.Await("[y/N] ")
		importing.Answer("yes")
		// the export's log knows the laptop, so its words open it at once
		if asked := importing.Await("recovery code (12 words): "); !strings.Contains(asked, "Enter the 12 recovery words you had when it was made.") {
			t.Fatalf("the import does not say which words it asks for: %q", asked)
		}
		importing.Answer(string(words))
		listed := importing.Await("or all, or Enter to stop: ")
		if strings.Contains(listed, string(words)) {
			t.Fatal("a recovery phrase was echoed")
		}
		if !strings.Contains(listed, "Made on ") || !strings.Contains(listed, notes.name+"  not in your storage") {
			t.Fatalf("the import does not list the notes, which the laptop's storage lacks: %q", listed)
		}
		importing.Answer("all")
		if printed := importing.Finish(); !strings.Contains(printed, "the files are back") {
			t.Fatalf("bringing the export's files back ended with %q", printed)
		}
		if run.Chaos {
			laptop.Stop()
			laptop.Start(ctx, t)
			laptop.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
			run.AddFaults(1)
		}

		// 4. The laptop reads the notes as the disk has them, and says what they lack.
		notes.journey.holder = laptop
		awaitFeatFollowed(ctx, t, notes.journey, laptop, exported)
		status := ""
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop to say what the export lacks", func(ctx context.Context) (bool, error) {
			status, err = laptop.run(ctx, "storage", "status")
			return err == nil && strings.Contains(status, "older:") && strings.Contains(status, "ur storage left shows them"), err
		})
		closing.Screens().Showed("laptop", "ur storage status", status)
		closing.Screens().Says("laptop", "ur storage status", "came back from the export of", "what was made after it is not in it")
		listed, err = laptop.run(ctx, "storage", "left")
		if err != nil || !strings.Contains(listed, "main") {
			t.Fatalf("ur storage left lists %q, %v", listed, err)
		}
		closing.Screens().Showed("laptop", "ur storage left", listed)
		closing.Screens().Says("laptop", "ur storage left", "git push of main in "+notes.name)
		kept := t.TempDir()
		writing := laptop.Terminal(ctx, t, "storage", "left", kept)
		writing.Await("[y/N] ")
		writing.Answer("yes")
		writing.Finish()
		bundles := []string{}
		for _, pattern := range []string{"git/*.bundle", "*/git/*.bundle"} {
			found, err := filepath.Glob(filepath.Join(kept, pattern))
			if err != nil {
				t.Fatal(err)
			}
			bundles = append(bundles, found...)
		}
		if len(bundles) != 1 {
			t.Fatalf("%d bundles in what was kept: %v", len(bundles), userHome6Names(t, kept))
		}
		if heads := notes.clone.run(ctx, t, "bundle", "list-heads", bundles[0]); !strings.Contains(heads, after) {
			t.Errorf("the bundle holds %q, not the commit made after the export", heads)
		}

		// 5. His folder still has the commit, and he pushes it again.
		notes.clone.run(ctx, t, "fetch", "origin")
		if have := strings.TrimSpace(notes.clone.run(ctx, t, "rev-parse", "refs/remotes/origin/main")); have != exported {
			t.Errorf("his folder sees %s, not the export's %s", have, exported)
		}
		if have := notes.clone.head(ctx, t); have != after {
			t.Errorf("his folder is at %s, not at his own %s", have, after)
		}
		notes.clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		awaitFeatFollowed(ctx, t, notes.journey, laptop, after)
		again := notes.journey.clone(ctx, t, laptop)
		closing.Screens().Showed("laptop", "git log", again.run(ctx, t, "log", "--format=%s"))
		closing.Screens().Says("laptop", "git log", "Go on after the export", "Start the notes")
		closing.Screens().Showed("laptop", "the notes", again.run(ctx, t, "show", "HEAD:notes.txt"))
		closing.Screens().Says("laptop", "the notes", strings.TrimSpace(notes.text))

		(&home3Store{world: world, run: run, laptop: laptop, repoId: notes.journey.repoId}).serversHoldNothing(ctx, t)
		privacy.Capture.AddDirectory(sidecartest.PrivacyClassExport, disk)
		privacy.Check(ctx, t)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{nas.Binding.SidecarId, laptop.Binding.SidecarId, phoneIdentity.SidecarId})
		closing.leaveOut("each device's log is on its own disk alone, and the case reads it through that device's `ur`",
			sidecartest.CaseCheckOnce, sidecartest.CaseCheckRecord)
		closing.leaveOut("a store at home files nothing with a service that counts", sidecartest.CaseCheckMoney)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The files under dir, by name.
func userHome6Names(t testing.TB, dir string) []string {
	t.Helper()
	names := []string{}
	for name := range userDecFiles(t, dir) {
		names = append(names, name)
	}
	return names
}
