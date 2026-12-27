//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// STORE-3: an import with large files into a store that has no place for them yet.

package sidecare2e

import (
	"bytes"
	"context"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// STORE-3's import into a store that has no place for git-lfs files (DESIGN 11.11's import row): Dana's own laptop holds
// her network's store, which takes storage format 1 until she turns format 2 on. `ur evs import` of a repository with a
// large file is refused at her terminal before anything is sent, so she keeps the only copy, and a history without one
// goes in as ever. Once format 2 is on the same command brings the file too, and it comes back after she deleted the
// repository it came from. With chaos the laptop's daemon ends in between.
func TestE2eUserStore3FormatOff(t *testing.T) {
	const large, notes = "tape.raw", "notes.txt"
	run := newUserVariantRun(t, "STORE-3", userVariantIsland)
	closing := newCaseClose(t, run.Case, nil)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	if _, err := exec.LookPath("git-lfs"); err != nil {
		t.Skip("requires Git LFS")
	}
	laptopGit := userStoreLaptopGit(t, git)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(run.Variant)
		settings.Laptop = true
		settings.GitBinaries = map[string]string{userVariantLaptop: laptopGit}
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		laptop, text := world.Laptop, privacy.Canary("imported notes")
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Dana", fileName: notes}
		journey.repoId = journey.makeRepo(ctx, t, laptop, "archive")
		journey.awaitRepo(ctx, t, laptop)

		// a plain commit on one branch, and on main one more with a large file, which Git LFS keeps in .git/lfs
		source := journey.gitIn(laptop, filepath.Join(t.TempDir(), "tapes"))
		if err := os.Mkdir(source.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, arguments := range [][]string{
			{"init", "--quiet", "--object-format=sha1", "--initial-branch=main"}, {"lfs", "install", "--local"},
			{"config", "user.name", "Morgan Archive"}, {"config", "user.email", "morgan@authors.example"},
		} {
			source.run(ctx, t, arguments...)
		}
		source.commit(ctx, t, notes, text+"\n", "Start the notes")
		source.run(ctx, t, "branch", "plain")
		body := make([]byte, 300_000)
		// seeded, so a run repeats byte for byte, and no compression shrinks it
		if _, err := rand.NewChaCha8([32]byte{33, byte(run.Seed)}).Read(body); err != nil {
			t.Fatal(err)
		}
		source.run(ctx, t, "lfs", "track", "*.raw")
		if err := os.WriteFile(filepath.Join(source.dir, large), body, 0o600); err != nil {
			t.Fatal(err)
		}
		source.run(ctx, t, "add", "--", ".")
		source.run(ctx, t, "commit", "--quiet", "-m", "Add the tape")
		plain, tip := source.run(ctx, t, "rev-parse", "plain"), source.run(ctx, t, "rev-parse", "main")
		commits := strings.Fields(source.run(ctx, t, "rev-list", "main"))

		refused := func(when string) {
			t.Helper()
			words, err := laptop.Terminal(ctx, t, "evs", "import", journey.repoId.String(), source.dir, "refs/heads/main").End()
			if err == nil {
				t.Fatalf("%s: a store of format 1 took the import: %q", when, words)
			}
			for _, part := range []string{"needs 1 git-lfs object(s)", "storage format 2", "keep the source"} {
				if !strings.Contains(words, part) {
					t.Fatalf("%s: the refusal lacks %q: %q", when, part, words)
				}
			}
			if strings.Contains(words, large) {
				t.Errorf("%s: the refusal names a file, which a log may keep: %q", when, words)
			}
			closing.Screens().Showed("laptop", "ur evs import "+when, words)
			closing.Screens().SaysError("laptop", "ur evs import "+when, "storage format 2", "keep the source")
			if output, err := laptop.run(ctx, "evs", "status", journey.repoId.String()); err != nil || strings.Contains(output, "unfinished import") {
				t.Fatalf("%s: the refused import left something open: %v\n%s", when, err, output)
			}
			if listed, err := laptop.run(ctx, "evs", "ls", journey.repoId.String()); err != nil || strings.Contains(listed, notes) {
				t.Fatalf("%s: the refused import left files in the repo: %v\n%s", when, err, listed)
			}
		}
		refused("at first")
		imported := userStore3Finished.FindStringSubmatch(laptop.Terminal(ctx, t, "evs", "import", journey.repoId.String(), source.dir, "refs/heads/plain", "--target=plain").Finish())
		if imported == nil || imported[3] != plain {
			t.Fatalf("a history with no large file came to %q, want %s", imported, plain)
		}
		if run.Chaos {
			laptop.Stop()
			laptop.EndSpawned(ctx, t)
			laptop.Start(ctx, t)
			laptop.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
			run.AddFaults(1)
			refused("after the daemon ended")
		}

		laptop.TurnOnFormat2(ctx, t)
		imported = userStore3Finished.FindStringSubmatch(laptop.Terminal(ctx, t, "evs", "import", journey.repoId.String(), source.dir, "refs/heads/main").Finish())
		if imported == nil || imported[3] != tip {
			t.Fatalf("the import on format 2 came to %q, want %s", imported, tip)
		}
		// she has no other copy now
		if err := os.RemoveAll(source.dir); err != nil {
			t.Fatal(err)
		}
		clone := journey.clone(ctx, t, laptop)
		clone.run(ctx, t, "lfs", "install", "--local")
		clone.run(ctx, t, "lfs", "pull", "origin")
		showUserNet(closing, "laptop", "the clone's notes", clone.run(ctx, t, "show", "HEAD:"+notes), text)
		// each commit of her archive is in the repo once, after the refused import and the one of another branch
		const commit = "imported commit"
		for _, hash := range commits {
			closing.Effects().Did(commit, hash)
		}
		closing.Effects().Read(commit, func(ctx context.Context) ([]string, error) {
			listed, err := clone.try(ctx, "rev-list", "HEAD")
			return strings.Fields(listed), err
		})
		if head := clone.run(ctx, t, "rev-parse", "HEAD"); head != tip {
			t.Errorf("the clone stands at %s, want %s", head, tip)
		}
		for name, want := range map[string][]byte{large: body, notes: []byte(text + "\n")} {
			if got, err := os.ReadFile(filepath.Join(clone.dir, name)); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s came back with %d bytes of %d: %v", name, len(got), len(want), err)
			}
		}
		privacy.Check(ctx, t)
		closing.leaveOut("the island's log is on the laptop's `ur` alone, which verified it, and the store variant of the other STORE-3 tests reads one from a second device",
			sidecartest.CaseCheckRecord)
		closing.keepsItsOwnStore(world.Network, []sidecar.Id{laptop.Binding.SidecarId}, sidecar.Id(journey.repoId.Bytes()))
		ledger := closing.transferLedger(world.Network)
		ledger.MovesNothing(sidecar.QuotaMeterEvs+" "+world.Network.Name, world.Network.Name)
		closing.finish(ctx, t)
		run.Complete()
	})
}
