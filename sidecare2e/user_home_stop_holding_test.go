//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-4's end (INTEGRATION.md): a device stops holding the network's storage, or its person thinks better of it
// halfway.

package sidecare2e

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Where a device's `ur storage status` says its storage is: the mode, and the holder's id and its words.
func readHome4Storage(ctx context.Context, native *userVariantNative) (*sidecar.DaemonStorageState, error) {
	client, err := native.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	reply := &sidecar.DaemonStorageReply{}
	if err := client.Call(ctx, sidecar.DaemonMethodStorageStatus, &sidecar.DaemonStorageStatusParams{}, false, reply); err != nil {
		return nil, err
	}
	return reply.Storage, nil
}

// The moves of its storage a device has not ended, as `ur storage migrate` lists them there: why each and how far it is.
func readHome4Moves(ctx context.Context, native *userVariantNative) ([][2]string, error) {
	migrations, err := readHome4Migrations(ctx, native)
	if err != nil {
		return nil, err
	}
	open := [][2]string{}
	for _, migration := range migrations {
		if migration.State != string(sidecar.SidecarMigrationDone) {
			open = append(open, [2]string{migration.Reason, migration.State})
		}
	}
	return open, nil
}

// Every move native lists, the ones that ended among them.
func readHome4Migrations(ctx context.Context, native *userVariantNative) ([]*sidecar.DaemonStorageMigration, error) {
	client, err := native.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	reply := &sidecar.DaemonStorageMigrationsReply{}
	if err := client.Call(ctx, sidecar.DaemonMethodStorageMigrations, &sidecar.DaemonStorageMigrationsParams{}, false, reply); err != nil {
		return nil, err
	}
	return reply.Migrations, nil
}

// How long a device takes to go on with storage of its own once the network's went back to another: the redial of a
// holder that was away, then two looks at what became of it, 30 and 60 seconds apart (HolderRetryInterval, doubling),
// and the new storage's start.
const home4Leaves = home3Redial + 120*time.Second

// Waits until native stands on an island of its own, which no other device holds.
func awaitHome4Own(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	awaitPassiveVaultWithinT3(t, ctx, home4Leaves, "the "+native.Name+" to go on with storage of its own", func(ctx context.Context) (bool, error) {
		state, err := readHome4Storage(ctx, native)
		return err == nil && state != nil && state.Mode == string(sidecar.StorageModeIsland) && state.HolderId != nil &&
			*state.HolderId == native.Binding.SidecarId, err
	})
	native.AwaitStorage(ctx, t, sidecar.StorageModeIsland)
}

// Asks on native, as its person does, that it keep the network's storage for itself, and waits until its move is there
// to start.
func askHome4StopHolding(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	asking := native.Terminal(ctx, t, "indexer", "rm", "--store")
	asking.Await("[y/N] ")
	asking.Answer("yes")
	if words := asking.Finish(); !strings.Contains(words, "ur storage migrate") {
		t.Errorf("ur indexer rm --store on the %s does not say how it goes on: %q", native.Name, words)
	}
	awaitFeatOffer(ctx, t, native, "to keep the network's storage", "the newest pending")
}

// Names native the network's store indexer, as its person does there.
func takesHome4Store(ctx context.Context, t testing.TB, native *userVariantNative) string {
	t.Helper()
	naming := native.Terminal(ctx, t, "indexer", "add", "--store")
	naming.Await("[y/N] ")
	naming.Answer("yes")
	return naming.Finish()
}

// Says yes on review, which shows the one question of a move giver gives its store in, and cuts giver off with some of the
// store sent.
func halfMovesHome4Store(ctx context.Context, t testing.TB, world *userVariantWorld, review *userVariantTerminal, giver *userVariantNative) {
	t.Helper()
	cut := world.Ingress.CutAfter(giver.Name, home4FileByteCount/2)
	review.Answer("yes")
	select {
	case <-cut:
	case <-ctx.Done():
		t.Fatalf("the %s never sent its store: %v\n%s", giver.Name, ctx.Err(), giver.recentLogs())
	}
}

// The repo of notes Sam's laptop works in, wherever the network's store is.
type home4Notes struct {
	privacy *userVariantPrivacy
	journey *userStore1Journey
	name    string
	clone   *userStore1Clone
	text    string
	file    *caseRepoFile
}

// Makes the repo on the laptop, named by its person, and clones it there.
func openHome4Notes(ctx context.Context, t testing.TB, world *userVariantWorld, run *userVariantRun, privacy *userVariantPrivacy, git string) *home4Notes {
	t.Helper()
	self := &home4Notes{privacy: privacy, name: privacy.Capture.CanaryText("the laptop's repo name"), file: &caseRepoFile{path: "notes.txt"}}
	self.journey = &userStore1Journey{world: world, run: run, git: git, tools: userStore1Tools(t, world.binary), author: "Sam", holder: world.Nas}
	self.journey.repoId = self.journey.makeRepo(ctx, t, world.Laptop, self.name)
	naming := world.Laptop.Terminal(ctx, t, "evs", "name", self.journey.repoId.String(), self.name)
	naming.Await("[y/N] ")
	naming.Answer("yes")
	naming.Finish()
	self.clone = self.journey.clone(ctx, t, world.Laptop)
	return self
}

// Adds a line in a commit of that name, and pushes it.
func (self *home4Notes) write(ctx context.Context, t testing.TB, line string) {
	t.Helper()
	self.text += self.privacy.Canary(line) + "\n"
	self.file.versions = append(self.file.versions, featVersions(self.clone.native.Name, self.text)...)
	self.clone.commit(ctx, t, "notes.txt", self.text, line)
	self.clone.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
}

// Waits until native uses the network's storage, which holder holds.
func usesHome4Store(ctx context.Context, t testing.TB, native *userVariantNative, holder *userVariantNative) {
	t.Helper()
	what := "the " + native.Name + " to use the " + holder.Name + "'s store"
	limit := time.Now().Add(home3Redial)
	awaitPassiveVaultWithinT3(t, ctx, home3Redial+30*time.Second, what, func(ctx context.Context) (bool, error) {
		state, err := readHome4Storage(ctx, native)
		if err != nil {
			return false, err
		}
		if state != nil && state.Mode == string(sidecar.StorageModeNetwork) && state.HolderId != nil && *state.HolderId == holder.Binding.SidecarId {
			return true, nil
		}
		if limit.Before(time.Now()) {
			// where its pass stands says what it waits for: its log alone names no step that has not ended
			said, _ := json.Marshal(state)
			t.Fatalf("waiting for %s, it is %s:\n%s\n%s", what, said, native.recentLog(), home4MoveStacks(t, native))
		}
		return false, nil
	})
	native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
}

// Expects what the others log of a device that is killed or out of reach, and of its return: sessions it never answers,
// the rest of what it was sending, and the end of a handshake that its last run began.
func expectHome4Away(t testing.TB, closing *caseClose, name string, clientId fmt.Stringer) {
	t.Helper()
	id := regexp.QuoteMeta(clientId.String())
	for _, each := range []struct {
		reason  string
		pattern string
		most    int
	}{
		{reason: "a device opens a session with the " + name + ", which is away",
			pattern: `\[tls\](` + id + ` server c=false ` + caseRedisId + `|` + caseRedisId + ` client c=false ` + id + `)` + caseHandshakeUnanswered, most: 4},
		{reason: "the " + name + " is away in the middle of what it sends or takes",
			pattern: `\] \[r\](` + id + `<-` + caseRedisId + `|` + caseRedisId + `<-` + id + `) s\([0-9a-f-]+\) exit gap timeout expected=\d+ `, most: 2},
		{reason: "the " + name + " comes back and refuses the end of a handshake its last run began",
			pattern: `\[tls\]` + id + ` (server|client) c=(true|false) ` + caseRedisId + ` completeHandshake failed: local error: tls: bad record MAC$`, most: 3},
	} {
		if err := closing.Surprises().Expect(each.reason, sidecartest.CaseSurpriseError, each.pattern, 0, each.most); err != nil {
			t.Fatal(err)
		}
	}
}

// Starts the removal asked for on the NAS and gives it up once it is under way: the laptop, which gives its store, is cut
// off with some of it sent and killed, and the move waits for it. She names the NAS the network's store indexer again.
// The laptop has the store's log, and no naming waits for it (DESIGN 7.10: a revocation alone does), so the NAS says that
// the laptop does not answer and to ask again. She has the question open once more as the laptop comes back: her word goes
// ahead of the move's last steps, and what was begun ends by itself as any move does, with no device let go.
func givesUpHome4StopHolding(ctx context.Context, t testing.TB, world *userVariantWorld) {
	t.Helper()
	nas, laptop := world.Nas, world.Laptop
	review := nas.Terminal(ctx, t, "storage", "migrate")
	review.Await("[y/N] ")
	halfMovesHome4Store(ctx, t, world, review, laptop)
	laptop.Stop()
	// she leaves the terminal, and the move goes on with no one watching
	if _, err := review.file.WriteString("\x03"); err != nil {
		t.Fatalf("press Ctrl-C: %v", err)
	}
	words, _ := review.End()
	if strings.Contains(words, "done: ") {
		t.Fatalf("the storage was back on the NAS before the laptop had sent it: %q", words)
	}
	if open, err := readHome4Moves(ctx, nas); err != nil || len(open) != 1 || open[0][0] != string(sidecar.SidecarMigrationStoreRemoved) ||
		open[0][1] == string(sidecar.SidecarMigrationPending) {
		t.Fatalf("the laptop is gone and the storage's way back to the NAS stands at %q, %v: %q\n%s", open, err, words, nas.recentLog())
	}
	said, steps, began := "nothing", []string{}, time.Now()
	stands := func(migration *sidecar.DaemonStorageMigration) {
		now := fmt.Sprintf("%s, %s %s, waiting for %q, %d repos done", migration.Reason, migration.State, migration.Phase, migration.WaitsFor, migration.FinishedRepoCount)
		if now != said {
			said, steps = now, append(steps, fmt.Sprintf("%6.1f s  %s", time.Since(began).Seconds(), now))
		}
	}
	var wayBackId sidecar.Id
	// where the case's time goes, since most of it is this way back
	defer func() {
		t.Logf("the storage's way back to the NAS:\n%s\nthe NAS's daemon:\n%s\nthe laptop's daemon:\n%s",
			strings.Join(steps, "\n"), nas.recentLog(), laptop.recentLog())
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the storage's way back to the NAS to wait for the laptop", func(ctx context.Context) (bool, error) {
		migrations, err := readHome4Migrations(ctx, nas)
		if err != nil {
			return false, err
		}
		for _, migration := range migrations {
			if migration.State == string(sidecar.SidecarMigrationDone) {
				continue
			}
			stands(migration)
			wayBackId = migration.MigrationId
			if migration.Reason != string(sidecar.SidecarMigrationStoreRemoved) || migration.State != string(sidecar.SidecarMigrationRunning) {
				t.Fatalf("the laptop is gone and the storage's way back stands as %s\n%s", said, nas.recentLog())
			}
			wait := sidecar.StorageMoveWait(migration.WaitsFor)
			return wait == sidecar.StorageMoveWaitDevice || wait == sidecar.StorageMoveWaitConnection, nil
		}
		return false, nil
	})
	reaches := func(reachable bool, what string) {
		t.Helper()
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, what, func(ctx context.Context) (bool, error) {
			state, err := readHome4Storage(ctx, nas)
			return err == nil && state != nil && state.HolderReachable == reachable, err
		})
	}
	reaches(false, "the NAS to learn that the laptop is gone")
	steps = append(steps, fmt.Sprintf("%6.1f s  the NAS knows that the laptop is gone", time.Since(began).Seconds()))
	early := nas.Terminal(ctx, t, "indexer", "add", "--store")
	early.Await("[y/N] ")
	early.Answer("yes")
	if words, err := early.End(); err == nil || !strings.Contains(words, "does not answer: turn it on, and ask again") {
		t.Fatalf("the laptop has the storage's log and is gone, and naming the NAS says %q, %v", words, err)
	}
	world.Ingress.SetOffline(laptop.Name, false)
	laptop.Start(ctx, t)
	naming := nas.Terminal(ctx, t, "indexer", "add", "--store")
	naming.Await("[y/N] ")
	reaches(true, "the NAS to reach the laptop again")
	naming.Answer("yes")
	naming.Finish()
	steps = append(steps, fmt.Sprintf("%6.1f s  the laptop is back and the NAS is named", time.Since(began).Seconds()))
	// the NAS keeps a move of its own from before, which ended: what it brought after the storage as the laptop took it. The
	// way back is the one that ends here, once it is a move by its name
	awaitPassiveVaultEveryT3(t, ctx, home3Redial+featMoveFreesTimeout, 250*time.Millisecond, "the way back to the NAS to go on as a move", func(ctx context.Context) (bool, error) {
		migrations, err := readHome4Migrations(ctx, nas)
		if err != nil {
			// its daemon builds its clients again as the store changes places
			return false, nil
		}
		at := slices.IndexFunc(migrations, func(migration *sidecar.DaemonStorageMigration) bool { return migration.MigrationId == wayBackId })
		if at < 0 {
			t.Fatalf("the NAS keeps nothing of the storage's way back\n%s", nas.recentLog())
		}
		stands(migrations[at])
		return migrations[at].Reason == string(sidecar.SidecarMigrationStoreMoved), nil
	})
	awaitFeatMoveOfEnds(ctx, t, nas, "the move of a removal given up", func(migration *sidecar.DaemonStorageMigration) bool {
		if migration.MigrationId != wayBackId {
			return false
		}
		stands(migration)
		return true
	})
}

// The hosted store keeps nothing of a network whose storage went home: each repo it has a place of stands as moved,
// her notes, the config repo and the vaults her devices made among them, so evs frees every one, and the night's count, which
// her credits would pay (§20.7), then finds no byte. A repo left behind by mistake is one that did not move, or its bytes.
func freesHome4Hosted(ctx context.Context, t testing.TB, world *userVariantWorld, notesId sdk.Id) {
	t.Helper()
	moved, others := featHostedRepoIds(ctx, t, world.World)
	if 0 < len(others) {
		t.Fatalf("the hosted store still holds %v of a network that went home", others)
	}
	notes, err := sidecar.IdFromBytes(notesId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	for _, repoId := range []sidecar.Id{featConfigRepoId(ctx, t, world.Network.NetworkId), notes} {
		if !slices.Contains(moved, repoId) {
			t.Fatalf("the hosted store does not hold repo %s as moved home", repoId)
		}
	}
	for _, repoId := range moved {
		freeFeatMovedRepo(ctx, t, world.World, repoId)
	}
	nightly, err := newWorldNightlyCount(world.World)
	if err != nil {
		t.Fatal(err)
	}
	defer nightly.close()
	if left, err := nightly.storedByteCount(ctx, world.Network.NetworkId); err != nil || left != 0 {
		t.Errorf("once evs freed what went home the hosted store still counts %d bytes: %v", left, err)
	}
}

// What native held waiting for the store that left it: the commit it pushed is the head of a repo of that name in its own
// storage, and what its record noted of a session stays, which its status counts, `ur storage left` lists and, after her
// yes, writes out with its text.
func keepsHome4Waiting(ctx context.Context, t testing.TB, journey *userStore1Journey, native *userVariantNative, name string, head string, prompt string) {
	t.Helper()
	ownId := ""
	defer func() {
		if ownId == "" {
			logFeatMoveStacks(t, native)
		}
	}()
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the "+native.Name+"'s own repo of what it held waiting", func(ctx context.Context) (bool, error) {
		words, err := native.run(ctx, "evs", "name")
		for _, line := range strings.Split(words, "\n") {
			if id, named, ok := strings.Cut(strings.TrimSpace(line), "  "); ok && named == name && id != journey.repoId.String() {
				ownId = id
			}
		}
		return err == nil && ownId != "", err
	})
	repoId, err := sdk.ParseId(ownId)
	if err != nil {
		t.Fatal(err)
	}
	own := &userStore1Journey{world: journey.world, run: journey.run, git: journey.git, tools: journey.tools, author: journey.author, holder: native, repoId: repoId}
	outside := &userStore1Clone{journey: own, native: native, userStartReturnGit: own.gitIn(native, t.TempDir())}
	awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the commit the "+native.Name+" could not send in its own repo", func(ctx context.Context) (bool, error) {
		words, err := outside.try(ctx, "ls-remote", "ur://"+own.world.NetworkId().String()+"/id:"+ownId, "refs/heads/main")
		return err == nil && strings.HasPrefix(words, head), err
	})
	if have := own.clone(ctx, t, native).head(ctx, t); have != head {
		t.Errorf("the %s's own repo of that name is at %s, not %s", native.Name, have, head)
	}

	words, err := native.run(ctx, "storage", "status")
	if err != nil || !strings.Contains(words, "made for storage this device used before, which the storage it uses now does not hold") {
		t.Errorf("ur storage status on the %s does not say what stays: %q, %v", native.Name, words, err)
	}
	words, err = native.run(ctx, "storage", "left")
	if err != nil || !strings.Contains(words, "record entr") || strings.Contains(words, "git push") || strings.Contains(words, prompt) {
		t.Errorf("ur storage left on the %s lists %q, %v", native.Name, words, err)
	}
	dir := t.TempDir()
	asking := native.Terminal(ctx, t, "storage", "left", dir)
	asking.Await("[y/N] ")
	asking.Answer("yes")
	if words := asking.Finish(); !strings.Contains(words, "written into "+dir) {
		t.Errorf("ur storage left %s ended with %q", dir, words)
	}
	records, err := filepath.Glob(filepath.Join(dir, "kept-*", "record", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	told := false
	for _, path := range records {
		for _, line := range readUserRecLines(t, path) {
			told = told || strings.Contains(line.raw, prompt)
		}
	}
	if !told {
		t.Errorf("what the %s wrote of its record in %q does not hold what she asked", native.Name, records)
	}
}

// HOME-4's "then stops holding storage there", thought better of. Sam's laptop holds the network's storage. On her NAS
// she asks to keep it there alone, and its way back begins. The laptop dies in the middle of sending it, so the move
// pauses. With the laptop back she names the NAS the network's store indexer instead: what was begun ends as any move
// does. Nobody is let go, and her NAS, her laptop and her phone go on in the one storage, across a restart as well.
func TestE2eUserHome4RemovalGivenUp(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	closing := newCaseClose(t, run.Case, nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Configure = append(settings.Configure, closing.join)
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop, phone := world.Nas, world.Laptop, world.Phone.app
		defer func() {
			if t.Failed() {
				t.Logf("the nas:\n%s\nthe laptop:\n%s", nas.recentLog(), laptop.recentLog())
			}
		}()
		notes := openHome4Notes(ctx, t, world, run, privacy, git)
		notes.write(ctx, t, "Start the notes")
		photos, photosFiles := makeHome4Repo(ctx, t, world, run, privacy, privacy.Capture.CanaryText("the photos' name"), "photos on the phone", 2, home4FileByteCount)
		allUse := func(holder *userVariantNative) {
			t.Helper()
			for _, native := range []*userVariantNative{nas, laptop} {
				usesHome4Store(ctx, t, native, holder)
				if open, err := readHome4Moves(ctx, native); err != nil || len(open) != 0 {
					t.Errorf("with the storage at the %s the %s still has a move %q, %v", holder.Name, native.Name, open, err)
				}
			}
		}
		takesHome4Store(ctx, t, laptop)
		awaitFeatStoreTaken(ctx, t, laptop, "the store's move to the laptop")
		allUse(laptop)
		notes.write(ctx, t, "Go on at the laptop")
		freesFeatStoreLeft(ctx, t, nas)
		usesHome4Store(ctx, t, nas, laptop)
		// the NAS has read all it wants of the laptop, so what the laptop sends from here on is the store it gives
		photos.awaitExport(ctx, t, nas, photosFiles)
		awaitFeatFollowed(ctx, t, notes.journey, nas, notes.clone.head(ctx, t))

		expectHome4Away(t, closing, "laptop", laptop.Binding.ClientId)
		askHome4StopHolding(ctx, t, nas)
		givesUpHome4StopHolding(ctx, t, world)
		if run.Chaos {
			run.AddFaults(1)
		}
		allUse(nas)
		notes.write(ctx, t, "Go on at the NAS")
		for _, native := range []*userVariantNative{nas, laptop} {
			native.Stop()
			native.Start(ctx, t)
		}
		allUse(nas)
		notes.write(ctx, t, "Go on after a restart")
		// a NAS that has just started listens for its devices once it has read the network's log again, and a push made before
		// that waits at the laptop, answered ok (DESIGN 11.11's queue row). Once nothing waits there, a new clone has it at once
		store := &home3Store{world: world, run: run, laptop: laptop, repoId: notes.journey.repoId}
		store.delivered(ctx, t)
		for _, native := range []*userVariantNative{nas, laptop} {
			photos.awaitExport(ctx, t, native, photosFiles)
			fresh := notes.journey.clone(ctx, t, native)
			if have, want := fresh.head(ctx, t), notes.clone.head(ctx, t); have != want {
				t.Errorf("a new clone on the %s is at %s, not %s", native.Name, have, want)
			}
		}

		// her phone, which nobody touched, went with the storage each time and holds nothing back
		store.shows(ctx, t, closing, "phone", phone, "notes.txt", notes.text)
		if status := homeStorageStatus(ctx, t, phone); status.Mode != string(sidecar.StorageModeNetwork) || status.HolderId == nil ||
			status.HolderId.String() != nas.Binding.SidecarId.String() || status.LeftCount != 0 {
			t.Errorf("the phone's storage reads as %+v", status)
		}
		store.serversHoldNothing(ctx, t)
		privacy.Check(ctx, t)
		notes.file.repo = store.repo(store.core())
		requireVaultAdmins(t, store.core().ConfigFollower().Client(), laptop, nas)
		closing.expect(store.caseNetwork(append(photos.caseFiles("phone", photosFiles), notes.file), "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas",
			"repo_create by laptop", "repo_create by phone", "repo_grant by phone",
			// the laptop is named for the store, and holds it
			"indexer_set by laptop", "indexer_set by laptop",
			// the way back names the NAS itself as it begins, and her own word follows once the log goes on. No device is
			// taken off
			"indexer_set by nas", "indexer_set by nas", "indexer_set by nas"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-4's "then stops holding storage there". Sam's store went to another computer, and now the network's storage goes
// back into one device's own: on store she takes it on the NAS from the laptop that holds it, on hosted on the NAS that
// she brought it home to after her plan ended. `ur indexer rm --store` signs and moves nothing. Naming the laptop again
// gives it up. `ur storage migrate` says what moves, what each other device keeps and loses and what stays readable, and
// does it, the NAS killed on the way. Everything stored so far then opens on the NAS alone, and each other device, one
// that was away included, stands on storage of its own that it writes, with the files of its folders where they were and
// the change or the commit it could not send, until the ordinary pairing brings two of them together again. The record
// of a session there, which only the store left can take, stays on the device: it says so and writes it out for her.
func TestE2eUserHome4StopsHoldingStorage(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore, userVariantHosted)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	hosted := run.Variant == userVariantHosted
	closing := newCaseClose(t, run.Case, nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Phone = !hosted
		settings.Configure = append(settings.Configure, closing.join)
		if hosted {
			settings.TerminalTimeout = featMoveWholeTimeout
			settings.Configure = append(settings.Configure, opensFeatMoveUp, configureFeatPlans)
		}
		world := newUserVariantBase(t, settings)
		if hosted {
			attachFeatPlans(t, world)
		}
		ctx, cancel := world.World.StepContext(t.Context(), 16*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		nas, laptop := world.Nas, world.Laptop
		began := time.Now()
		// tells where the time went, should the case come near its bound
		reached := func(what string) {
			t.Logf("%s: %s after its devices opened", what, time.Since(began).Round(100*time.Millisecond))
		}
		defer func() {
			if t.Failed() {
				t.Logf("the nas:\n%s\nthe laptop:\n%s", nas.recentLog(), laptop.recentLog())
			}
		}()
		// she named her devices on her phone, or never did
		keeperName, laptopName := "this device", "A device with no name"
		if !hosted {
			keeperName, laptopName = "nas", "laptop"
			world.NameDevice(ctx, t, laptop.Binding.SidecarId, laptopName)
			laptop.AwaitConfig(ctx, t, world.NameDevice(ctx, t, nas.Binding.SidecarId, keeperName))
		}
		notes := openHome4Notes(ctx, t, world, run, privacy, git)
		journey, clone := notes.journey, notes.clone
		// the laptop's last commit that the store has, where a later one could not reach it
		stored := ""
		write := func(line string) {
			t.Helper()
			notes.write(ctx, t, line)
		}
		write("Start the notes")
		const fromTheTrain = "from the train.txt"
		waiting, photosName := privacy.Capture.CanaryText("saved on the train"), privacy.Capture.CanaryText("the photos' name")
		var photos *home3Store
		var photosFiles map[string]string
		if !hosted {
			photos, photosFiles = makeHome4Repo(ctx, t, world, run, privacy, photosName, "photos on the phone", 2, home4FileByteCount)
		}
		// the store is at another computer: the laptop took it, or it went to our servers on a plan and the NAS brought it
		// home again
		holder, stopped := laptop, uint64(0)
		if hosted {
			holder = nas
			restart := func(mode sidecar.StorageMode) {
				t.Helper()
				for _, native := range []*userVariantNative{nas, laptop} {
					native.Stop()
					native.Start(ctx, t)
					awaitFeatStanding(ctx, t, native, mode)
				}
			}
			if err := sidecart3.GrantComputePlan(ctx, world.Network.NetworkId, settings.PlanDuration); err != nil {
				t.Fatal(err)
			}
			restart(sidecar.StorageModeNetwork)
			movesFeatStoreUp(ctx, t, nas)
			for _, native := range []*userVariantNative{nas, laptop} {
				native.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			}
			awaitFeatFollowed(ctx, t, journey, laptop, clone.head(ctx, t))
			write("Go on in the hosted store")
			endFeatPlan(ctx, t, world.Network.NetworkId)
			restart(sidecar.StorageModeHosted)
			requireFeatStays(ctx, t, nas)
			freesFeatStoreLeft(ctx, t, nas)
			nas.AwaitStorage(ctx, t, sidecar.StorageModeHosted)
			bringsFeatStoreHome(ctx, t, nas)
			stopped = world.HostedTip(ctx, t)
		} else {
			takesHome4Store(ctx, t, laptop)
			awaitFeatStoreTaken(ctx, t, laptop, "the store's move to the laptop")
			freesFeatStoreLeft(ctx, t, nas)
		}
		reached("the storage at the " + holder.Name)
		for _, native := range []*userVariantNative{nas, laptop} {
			usesHome4Store(ctx, t, native, holder)
		}
		reached("both devices using it there")
		write("Go on at the " + holder.Name)
		// the objects of the laptop's repo that the laptop's own disk holds
		laptopHolds := func() int {
			t.Helper()
			held := 0
			for _, family := range []string{"slot", "head", "log", "seg"} {
				repos, err := filepath.Glob(filepath.Join(laptop.dir, "ur", "s5", "store", "*", family, sidecar.EvsKeyId(sidecar.Id(journey.repoId.Bytes()))))
				if err != nil {
					t.Fatal(err)
				}
				for _, repo := range repos {
					// one deleted while it is listed is gone
					if err := filepath.WalkDir(repo, func(_ string, entry fs.DirEntry, err error) error {
						if err == nil && entry.Type().IsRegular() {
							held += 1
						}
						if errors.Is(err, fs.ErrNotExist) {
							return nil
						}
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			return held
		}
		if held := laptopHolds(); (0 < held) == hosted {
			t.Fatalf("the laptop holds %d objects of the repo while the %s holds the storage", held, holder.Name)
		}
		for _, native := range []*userVariantNative{nas, laptop} {
			awaitFeatFollowed(ctx, t, journey, native, clone.head(ctx, t))
		}

		// asked for, and nothing is signed or moved: every device goes on at the store
		askHome4StopHolding(ctx, t, nas)
		write("Go on before the storage goes back")
		if !hosted {
			// the laptop is named again, which gives it up, and she asks again
			takesHome4Store(ctx, t, laptop)
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the NAS to give up keeping the storage", func(ctx context.Context) (bool, error) {
				words, err := nas.run(ctx, "storage", "status")
				return err == nil && !strings.Contains(words, "the newest pending"), err
			})
			usesHome4Store(ctx, t, nas, laptop)
			photos.awaitExport(ctx, t, nas, photosFiles)
			askHome4StopHolding(ctx, t, nas)
			// the phone is out of reach as the storage goes back
			expectHome4Away(t, closing, "phone", world.Phone.app.Core().Identity().ClientId)
			world.Ingress.SetOffline(userVariantPhone, true)
			reached("the phone cut off")
		} else {
			// the laptop is out of reach as the storage goes back, and she went on there: a commit she pushed, and what
			// she asked Claude Code, neither of which reached the NAS. It learns of it later
			stored = clone.head(ctx, t)
			// her yes to the hooks makes the vault their sessions are recorded in
			installs := laptop.Terminal(ctx, t, "install", "claude")
			if screen := installs.Await("[y/N] "); !strings.Contains(screen, "vault") {
				t.Errorf("ur install does not name the vault it makes: %q", screen)
			}
			installs.Answer("yes")
			installs.Finish()
			claude := newUserTeam6Session(ctx, t, laptop.command(ctx), clone.dir)
			reports := func(event string) {
				t.Helper()
				if code, output := claude.ur(t, event, "hook", "claude", "--required"); code != 0 {
					t.Fatalf("Claude Code reports to the laptop: exit %d\n%s\n%s", code, output, laptop.recentLog())
				}
			}
			reports(fmt.Sprintf(`{"session_id":"on-the-way","cwd":%q,"hook_event_name":"SessionStart","source":"startup"}`, clone.dir))
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the session's record at the NAS", func(ctx context.Context) (bool, error) {
				words, err := laptop.run(ctx, "record", "export", "--log=vault")
				return err == nil && strings.Contains(words, `"seq"`), nil
			})
			world.Ingress.SetOffline(laptop.Name, true)
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the laptop to learn that the NAS is out of reach", func(ctx context.Context) (bool, error) {
				state, err := readHome4Storage(ctx, laptop)
				return err == nil && state != nil && !state.HolderReachable, err
			})
			write("Go on where the NAS is out of reach")
			prompt, err := json.Marshal(waiting)
			if err != nil {
				t.Fatal(err)
			}
			reports(fmt.Sprintf(`{"session_id":"on-the-way","cwd":%q,"hook_event_name":"UserPromptSubmit","prompt":%s}`, clone.dir, prompt))
			if err := errors.Join(claude.asks.Close(), claude.process.Wait()); err != nil {
				t.Fatalf("Claude Code ends: %v", err)
			}
			laptop.Stop()
		}

		if run.Chaos {
			// what she asked for outlives a restart
			nas.Stop()
			nas.Start(ctx, t)
			awaitFeatOffer(ctx, t, nas, "the storage to stay on the NAS alone", "the newest pending")
			run.AddFaults(1)
		}

		// the review, in the words `ur storage migrate` starts with
		review := nas.Terminal(ctx, t, "storage", "migrate")
		shown := review.Await("[y/N] ")
		closing.Screens().Showed("nas", "ur storage migrate", shown)
		said := []string{laptopName + " keeps its own storage again", "starts from the changes it holds waiting, git commits among them",
			"in new repos of the same names, which it makes by itself", "Mail and record entries it could not send by then stay on it alone", "until both sides compare the numbers and pair again",
			"Everything stored so far stays readable on " + keeperName}
		if hosted {
			said = append(said, "stays on "+keeperName+" and becomes that device's own: nothing moves")
		} else {
			said = append(said, "moves from laptop to nas and becomes that device's own", "The old store stays until nas has checked every object")
		}
		for _, words := range said {
			if !strings.Contains(shown, words) {
				t.Errorf("the review does not say %q: %q", words, shown)
			}
		}
		closing.Screens().Says("nas", "ur storage migrate", said...)
		if !hosted {
			// the NAS is killed once some of it is there, and goes on where it stopped
			expectHome4Away(t, closing, "NAS", nas.Binding.ClientId)
			halfMovesHome4Store(ctx, t, world, review, laptop)
			nas.Stop()
			if words, _ := review.End(); strings.Contains(words, "done: ") {
				t.Fatalf("the storage was back on the NAS before it was killed: %q", words)
			}
			world.Ingress.SetOffline(laptop.Name, false)
			nas.Start(ctx, t)
			if run.Chaos {
				run.AddFaults(1)
			}
			awaitFeatMoveEnds(ctx, t, nas, "the storage's move back to the NAS", sidecar.SidecarMigrationStoreRemoved)
			reached("the storage back on the NAS")
			// the phone, cut off since before the review, learned meanwhile that the laptop is out of reach, which takes a
			// stream's silence, and has a change it cannot send
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to learn that the laptop is out of reach", func(ctx context.Context) (bool, error) {
				_, err := photos.repo(photos.core()).ReadHead(ctx, &sidecar.EvsReadArgs{Path: fromTheTrain, Fresh: true, NoWait: true}, io.Discard)
				return errors.Is(err, sidecar.ErrEvsHolderOffline), nil
			})
			if status := photos.save(ctx, t, fromTheTrain, waiting); status != "queued" {
				t.Fatalf("a change the phone could not send is %q", status)
			}
			reached("the phone's change queued")
		} else {
			review.Answer("yes")
			if words := review.Finish(); !strings.Contains(words, "done: ") {
				t.Fatalf("the NAS keeping its storage ended with %q\n%s", words, nas.recentLog())
			}
		}
		awaitHome4Own(ctx, t, nas)
		if hosted {
			world.Ingress.SetOffline(laptop.Name, false)
			laptop.Start(ctx, t)
		}
		awaitHome4Own(ctx, t, laptop)

		// everything opens on the NAS, with its history, and nothing of it from the laptop, whose folder is as it was
		head := cmp.Or(stored, clone.head(ctx, t))
		fresh := journey.clone(ctx, t, nas)
		if have := fresh.head(ctx, t); have != head {
			t.Errorf("a new clone on the NAS is at %s, not %s", have, head)
		}
		if have, want := fresh.run(ctx, t, "rev-list", "--count", "HEAD"), clone.run(ctx, t, "rev-list", "--count", head); have != want {
			t.Errorf("a new clone on the NAS holds %s commits, not %s", have, want)
		}
		if kept := clone.run(ctx, t, "show", "HEAD:notes.txt"); strings.TrimSpace(kept) != strings.TrimSpace(notes.text) {
			t.Error("the laptop's folder lost its notes")
		}
		if words, err := clone.try(ctx, "fetch", "origin"); err == nil {
			t.Errorf("the laptop still reads the NAS's storage: %q", words)
		}
		fresh.commit(ctx, t, "notes.txt", notes.text+privacy.Canary("the NAS's own line")+"\n", "Go on at the NAS alone")
		fresh.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")

		if hosted {
			keepsHome4Waiting(ctx, t, journey, laptop, notes.name, clone.head(ctx, t), waiting)
		}

		// the laptop writes storage of its own, which stands across a restart
		own := &userStore1Journey{world: world, run: run, git: git, tools: journey.tools, author: "Sam", holder: laptop}
		own.repoId = own.makeRepo(ctx, t, laptop, privacy.Capture.CanaryText("the name of the laptop's own repo"))
		list := own.clone(ctx, t, laptop)
		list.commit(ctx, t, "list.txt", privacy.Capture.CanaryText("the laptop's own list")+"\n", "Start a list")
		list.run(ctx, t, "push", "origin", "HEAD:refs/heads/main")
		for _, native := range []*userVariantNative{laptop, nas} {
			native.Stop()
			native.Start(ctx, t)
			awaitHome4Own(ctx, t, native)
		}
		if have, want := own.clone(ctx, t, laptop).head(ctx, t), list.head(ctx, t); have != want {
			t.Errorf("the laptop's own repo is at %s after its restart, not %s", have, want)
		}
		if have, want := journey.clone(ctx, t, nas).head(ctx, t), fresh.head(ctx, t); have != want {
			t.Errorf("the NAS's repo is at %s after its restart, not %s", have, want)
		}

		if !hosted {
			// the copy the NAS took goes from the laptop's disk, which took longer than the move
			freesCtx, cancel := context.WithTimeout(ctx, featMoveFreesTimeout)
			defer cancel()
			if err := s5WaitEvery(freesCtx, time.Second, func() error {
				if held := laptopHolds(); held != 0 {
					return fmt.Errorf("the laptop still holds %d objects of the repo the NAS took", held)
				}
				return nil
			}); err != nil {
				t.Errorf("%v\n%s", err, laptop.recentLog())
			}
			photos.awaitExport(ctx, t, nas, photosFiles)
			phone := world.Phone.app
			reached("the NAS and the laptop on storage of their own")
			world.Ingress.SetOffline(userVariantPhone, false)
			// as the phone's system tells the app of a network that came up
			world.Phone.device.NetworkChanged()
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to go on with storage of its own", func(ctx context.Context) (bool, error) {
				status := homeStorageStatus(ctx, t, phone)
				return status.Mode == string(sidecar.StorageModeIsland) && status.HolderId != nil &&
					status.HolderId.String() == phone.Core().Identity().SidecarId.String(), nil
			})
			reached("the phone on storage of its own")
			// she makes a repo as soon as the app shows that: it waits for the new storage's first state by itself
			repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create a repo on the phone's own storage", func(callback sdk.SidecarResultCallback) {
				phone.GetEvs().CreateRepo("general", privacy.Capture.CanaryText("the name of the phone's own repo"), false, callback)
			}))
			if err != nil {
				t.Fatal(err)
			}
			world.standAppOn(ctx, t, world.Phone, sidecar.StorageModeIsland)
			shots := &home3Store{world: world, run: run, laptop: laptop, repoId: repoId}
			shot := privacy.Capture.CanaryText("the phone's own shot")
			shots.save(ctx, t, "shot.txt", shot)
			shots.awaitOpen(ctx, t, phone, "shot.txt", shot)
			// what it held waiting is there too, in a repo of that name, and nothing stays that its own cannot take
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone's own repo of what it held waiting", func(ctx context.Context) (bool, error) {
				names, _ := phone.Core().RepoNames()
				for id, name := range names {
					if name != photosName || id.String() == photos.repoId.String() {
						continue
					}
					repoId, err := sdk.ParseId(id.String())
					if err != nil {
						return false, err
					}
					kept := &home3Store{world: world, run: run, laptop: laptop, repoId: repoId}
					file := kept.open(ctx, t, phone, fromTheTrain)
					return file.Ok && string(file.Data) == waiting, nil
				}
				return false, nil
			})
			awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone to keep nothing for the store that left it", func(ctx context.Context) (bool, error) {
				left, err := phone.Core().StorageLeft()
				return err == nil && len(left) == 0 && homeStorageStatus(ctx, t, phone).LeftCount == 0, err
			})
			// unpaired until both sides say so, as any two of her devices
			pairUserHome(ctx, t, nas, world.Phone)
		}
		if !hosted {
			photos.serversHoldNothing(ctx, t)
		} else if tip := world.HostedTip(ctx, t); tip != stopped {
			t.Errorf("api's log went on from %d to %d after the store went home", stopped, tip)
		}
		privacy.Check(ctx, t)
		// each device ends on storage of its own, whose log is on its own disk alone, and the network's old one, which
		// the NAS took with every version, has nobody left who follows it
		for native, notes := range map[*userVariantNative]*userStore1Clone{nas: fresh, laptop: list} {
			closing.Screens().Reads(native.Name, "git log", func(ctx context.Context) (string, error) { return notes.try(ctx, "log", "--format=%s") })
		}
		closing.Screens().Showed("nas", "the notes", fresh.run(ctx, t, "show", "HEAD:notes.txt"))
		closing.Screens().Showed("laptop", "the notes", clone.run(ctx, t, "show", "HEAD:notes.txt"))
		closing.Screens().Says("nas", "git log", "Go on at the NAS alone", "Go on before the storage goes back", "Start the notes")
		closing.Screens().Says("laptop", "git log", "Start a list")
		if !hosted {
			closing.keepsItsOwnStore(world.Network, []sidecar.Id{nas.Binding.SidecarId, laptop.Binding.SidecarId, world.Phone.app.Core().Identity().SidecarId})
		} else if plan := model.GetNetworkStoragePlan(ctx, world.Network.NetworkId); plan.Hosted || !plan.OnCredits {
			// what api still holds of her network, its stopped log, stays there for the while after a move home (§20.7;
			// DESIGN-COMPUTE.md §48.11), so api is not held to nothing, as the hosted store is below
			t.Errorf("after her plan the network's storage plan is %+v", plan)
		}
		closing.leaveOut("each device's log is on its own disk alone, and the case reads it through that device's `ur`",
			sidecartest.CaseCheckOnce, sidecartest.CaseCheckRecord)
		closing.leaveOut("the storage left api after the plan, and a store at home files nothing with a service that counts", sidecartest.CaseCheckMoney)
		closing.finish(ctx, t)
		if hosted {
			// last, since it frees what the shared close reads
			freesHome4Hosted(ctx, t, world, *journey.repoId)
		}
		run.Complete()
	})
}
