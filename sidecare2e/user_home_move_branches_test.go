//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-4 with a repo whose branches took from each other: no version of one stands at the new store before what it names
// of another, whichever order the store is read in (DESIGN 11.13.1's order row).

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

const (
	homeBranchCount = 4
	homePhotoCount  = 6
	// past what a push carries inline, so a branch that has the photo too names the version that brought it
	homePhotoByteCount = 64 * 1024
)

// Sam keeps an album in git at the NAS. In each round her NAS begins a draft from main that gives every photo another
// folder, her laptop meanwhile replaces a photo on main, the draft takes main's change and main then takes the draft. She
// names the laptop for the store and pushes one more draft while the album moves. A new clone from the laptop's store has
// each branch and the tag where she left them, with every object, and both computers go on in it. With chaos both
// restart after the move.
func TestE2eUserHome4BranchesMove(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, "HOME-4", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Configure = append(settings.Configure, closing.join)
		// a repo's keys leave its source 15 s after its cut, one repo after the other
		settings.TerminalTimeout = 4 * time.Minute
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		journey := &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: nas}
		journey.repoId = journey.makeRepo(ctx, t, nas, privacy.Capture.CanaryText("the album's repo name"))
		journey.awaitRepo(ctx, t, laptop)
		album := &homeAlbum{journey: journey, onNas: journey.clone(ctx, t, nas), refCommits: map[string]string{}}

		album.notes = privacy.Capture.CanaryText("Start the album") + "\n"
		for index := range homePhotoCount {
			album.photo(t, album.onNas, homePhotoPath("album", index))
		}
		album.write(t, album.onNas, "notes.txt", album.notes)
		album.push(ctx, t, album.onNas, "Start the album", "refs/heads/main")
		album.onNas.run(ctx, t, "tag", "first")
		album.push(ctx, t, album.onNas, "", "refs/tags/first")
		album.onLaptop = journey.clone(ctx, t, laptop)
		for round := range homeBranchCount - 1 {
			album.takeFromEachOther(ctx, t, round)
		}
		album.draft(ctx, t, album.onLaptop, homeBranchCount-1)

		naming := laptop.Terminal(ctx, t, "indexer", "add", "--store")
		naming.Await("[y/N] ")
		naming.Answer("yes")
		if words := naming.Finish(); !strings.Contains(words, featStoreComes) {
			t.Errorf("naming the laptop does not say how the store gets there: %q", words)
		}
		// the laptop, which waits for the store, holds what it is pushed until the store is there
		album.push(ctx, t, album.onLaptop, "", homeBranchRef(homeBranchCount-1))
		awaitFeatStoreTaken(ctx, t, laptop, "the store's move to the laptop")
		awaitHolder := func(native *userVariantNative) {
			t.Helper()
			awaitPassiveVaultT3(t, ctx, "the "+native.Name+" to use the laptop's store", func(ctx context.Context) (bool, error) {
				words, err := native.run(ctx, "storage", "status")
				named := featStoreHolderLine.FindStringSubmatch(words)
				return named != nil && strings.Contains(named[1], laptop.Binding.SidecarId.String()) && (native == laptop || strings.HasSuffix(named[1], ", online")), err
			})
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		awaitHolder(laptop)
		awaitHolder(nas)
		if run.Chaos {
			for _, native := range []*userVariantNative{laptop, nas} {
				native.Stop()
				native.Start(ctx, t)
				awaitHolder(native)
			}
			run.AddFaults(2)
		}
		album.requireWhole(ctx, t, "after the move")

		// both go on: main takes the last draft at the NAS, and a draft is done with at the laptop
		album.merge(ctx, t, album.onNas, homeBranchCount-1)
		album.onLaptop.run(ctx, t, "push", "origin", ":"+homeBranchRef(0))
		delete(album.refCommits, homeBranchRef(0))
		fresh := album.requireWhole(ctx, t, "once both went on")

		store := &home3Store{world: world, run: run, laptop: laptop, repoId: journey.repoId}
		store.shows(ctx, t, closing, "phone", world.Phone.app, "notes.txt", album.notes)
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		effects := closing.Effects()
		for ref, commit := range album.refCommits {
			effects.Did("ref", ref+" at "+commit)
		}
		effects.Read("ref", func(ctx context.Context) ([]string, error) {
			return caseGitRefs(fresh.command(ctx, "ls-remote", "--refs", "origin"))
		})
		requireVaultAdmins(t, store.core().ConfigFollower().Client(), laptop)
		closing.expect(store.caseNetwork(nil, "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas", "repo_create by nas",
			// the laptop is named for the store and holds it
			"indexer_set by laptop", "indexer_set by laptop"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// The album's two clones, and where each of its refs was left.
type homeAlbum struct {
	journey    *userStore1Journey
	onNas      *userStore1Clone
	onLaptop   *userStore1Clone
	refCommits map[string]string
	notes      string
	seed       uint64
}

func homePhotoPath(folder string, index int) string {
	return fmt.Sprintf("%s/photo-%d.bin", folder, index)
}

func homeBranchRef(round int) string {
	return fmt.Sprintf("refs/heads/draft-%d", round)
}

func (self *homeAlbum) write(t testing.TB, clone *userStore1Clone, path string, content string) {
	t.Helper()
	name := filepath.Join(clone.dir, path)
	if err := os.MkdirAll(filepath.Dir(name), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A photo no other is like, so git finds no rename where Sam made none.
func (self *homeAlbum) photo(t testing.TB, clone *userStore1Clone, path string) {
	t.Helper()
	self.seed += 1
	content := &bytes.Buffer{}
	// the same photos in each run
	generator := rand.New(rand.NewPCG(self.seed, 4))
	for content.Len() < homePhotoByteCount {
		fmt.Fprintf(content, "%016x", generator.Uint64())
	}
	self.write(t, clone, path, content.String())
}

// Commits what the clone's folder has, if message says so, and pushes it to ref.
func (self *homeAlbum) push(ctx context.Context, t testing.TB, clone *userStore1Clone, message string, ref string) {
	t.Helper()
	if message != "" {
		clone.run(ctx, t, "add", "--all")
		clone.run(ctx, t, "commit", "--quiet", "-m", message)
	}
	clone.run(ctx, t, "push", "origin", "HEAD:"+ref)
	self.refCommits[ref] = clone.head(ctx, t)
}

// Commits a draft from main as the store has it, which gives every photo the draft's folder.
func (self *homeAlbum) draft(ctx context.Context, t testing.TB, clone *userStore1Clone, round int) {
	t.Helper()
	clone.run(ctx, t, "fetch", "origin")
	clone.run(ctx, t, "switch", "--quiet", "-c", fmt.Sprintf("draft-%d", round), "origin/main")
	folder := strings.TrimSpace(clone.run(ctx, t, "ls-tree", "-d", "--name-only", "HEAD"))
	clone.run(ctx, t, "mv", folder, fmt.Sprintf("album-%d", round))
	self.write(t, clone, fmt.Sprintf("draft-%d.txt", round), fmt.Sprintf("Draft %d\n", round))
	clone.run(ctx, t, "add", "--all")
	clone.run(ctx, t, "commit", "--quiet", "-m", fmt.Sprintf("Begin draft %d", round))
}

// Main takes the draft, on clone.
func (self *homeAlbum) merge(ctx context.Context, t testing.TB, clone *userStore1Clone, round int) {
	t.Helper()
	clone.run(ctx, t, "fetch", "origin")
	clone.run(ctx, t, "switch", "--quiet", "-C", "main", "origin/main")
	clone.run(ctx, t, "merge", "--quiet", "--no-ff", "--no-edit", fmt.Sprintf("origin/draft-%d", round))
	self.push(ctx, t, clone, "", "refs/heads/main")
}

// One round: the draft stands on main, takes main's newer photo, and main takes the draft.
func (self *homeAlbum) takeFromEachOther(ctx context.Context, t testing.TB, round int) {
	t.Helper()
	self.draft(ctx, t, self.onNas, round)
	self.push(ctx, t, self.onNas, "", homeBranchRef(round))
	// main writes over a photo that the draft has under another name
	self.onLaptop.run(ctx, t, "fetch", "origin")
	self.onLaptop.run(ctx, t, "switch", "--quiet", "-C", "main", "origin/main")
	folder := strings.TrimSpace(self.onLaptop.run(ctx, t, "ls-tree", "-d", "--name-only", "HEAD"))
	self.photo(t, self.onLaptop, homePhotoPath(folder, round))
	self.push(ctx, t, self.onLaptop, fmt.Sprintf("Replace photo %d", round), "refs/heads/main")
	self.onNas.run(ctx, t, "fetch", "origin")
	self.onNas.run(ctx, t, "merge", "--quiet", "--no-ff", "--no-edit", "origin/main")
	self.push(ctx, t, self.onNas, "", homeBranchRef(round))
	self.merge(ctx, t, self.onLaptop, round)
}

// Requires a new clone on each computer to have every ref where it was left, and no other, and every object they reach.
// It gives the laptop's.
func (self *homeAlbum) requireWhole(ctx context.Context, t testing.TB, when string) *userStore1Clone {
	t.Helper()
	want := []string{}
	for ref, commit := range self.refCommits {
		want = append(want, ref+" at "+commit)
	}
	slices.Sort(want)
	var fresh *userStore1Clone
	for _, native := range []*userVariantNative{self.onNas.native, self.onLaptop.native} {
		fresh = self.journey.clone(ctx, t, native)
		userRecoveryWait(ctx, t, when+" the album's refs on the "+native.Name, func() (bool, error) {
			refs, err := caseGitRefs(fresh.command(ctx, "ls-remote", "--refs", "origin"))
			slices.Sort(refs)
			return slices.Equal(refs, want), fmt.Errorf("it shows %q, not %q: %w", refs, want, err)
		})
		fresh.run(ctx, t, "fetch", "--quiet", "--tags", "origin")
		fresh.run(ctx, t, "fsck", "--strict", "--full")
		for ref, commit := range self.refCommits {
			fresh.run(ctx, t, "rev-list", "--objects", "--quiet", commit)
			if branch, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
				if have := fresh.run(ctx, t, "rev-parse", "origin/"+branch); have != commit {
					t.Errorf("%s a new clone on the %s has %s at %s, not %s", when, native.Name, branch, have, commit)
				}
			}
		}
	}
	return fresh
}

// A git command for a reader that takes its output alone.
func (self *userStore1Clone) command(ctx context.Context, args ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, self.binary, args...)
	command.Dir = self.dir
	command.Env = append(append([]string(nil), self.env...), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	return command
}
