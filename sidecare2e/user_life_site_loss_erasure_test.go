//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// LIFE-5's loss of a site, for files their person erased before it (§11.12's file row, §11.13, §19.10; EVS2-M10-22). The
// devices' copies bring the repos back, and no copy brings back what she erased:
//
//	drawer  Dana's laptop alone keeps a copy, from before the erasure and synced since. It gave the erased files up at
//	        the sync after the one that brought the erasures, when the store said that both were done, and sends zeros
//	        in their place
//	shelf   her desktop keeps a copy from before the erasure and was off since. It comes back first, so the store
//	        holds the erased files again, until her laptop, whose copy has heard of the erasures and not yet of their
//	        end, brings them and the store's own job takes the files
//
// Before the loss the case keeps each write's objects as the stores had them. What the stores hold of those afterwards
// says whether an erased file's bytes are anywhere, whatever object they would lie in. A new copy, taken at the end,
// says what of them the new store still gives out: nothing.

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecarrestore"
)

const (
	life5ErasureNotePath = "archive/note.txt"
	life5ErasureNoteText = "The spare key hangs behind the drawer.\n"
	// A write's objects are looked for in pieces of this many bytes, one after another.
	life5ErasurePieceByteCount = 32
	// Of an object past this size, a segment, one piece in every life5ErasureLargeStep bytes is looked for.
	life5ErasureLargeByteCount = 64 * 1024
	life5ErasureLargeStep      = 1024
)

// How far apart the pieces of byteCount bytes are looked for.
func life5ErasureStep(byteCount int) int {
	if life5ErasureLargeByteCount < byteCount {
		return life5ErasureLargeStep
	}
	return life5ErasurePieceByteCount
}

// Every object of the site's stores, by cluster and key.
func (self *life5Site) objects(ctx context.Context, t testing.TB) map[string][]byte {
	t.Helper()
	objects := map[string][]byte{}
	for _, cluster := range self.clusters(t) {
		startAfter := ""
		for more := true; more; {
			page, pageMore, err := cluster.List(ctx, "", startAfter, self.settings.ListPageCount)
			if err != nil {
				t.Fatal(err)
			}
			for _, info := range page {
				startAfter = info.Key
				object, err := cluster.Get(ctx, info.Key)
				if err != nil {
					t.Fatalf("read %s of %s: %v", info.Key, cluster.ClusterId(), err)
				}
				body, err := io.ReadAll(object.Body)
				object.Body.Close()
				if err != nil {
					t.Fatal(err)
				}
				objects[cluster.ClusterId()+" "+info.Key] = body
			}
			more = pageMore && 0 < len(page)
		}
	}
	return objects
}

// One write of the case and the objects it made, as the stores had them before anything was erased.
type life5ErasureWrite struct {
	userStoreRetentionVersion
	objects map[string][]byte
}

// The longest run of the write's bytes that stored holds nowhere. A record that comes back with zeros for a file's bytes
// lacks a run of at least the file; one that comes back whole lacks nothing as long.
func (self *life5ErasureWrite) longestGone(stored []byte) int {
	longest := 0
	for _, body := range self.objects {
		gone, step := 0, life5ErasureStep(len(body))
		for start := 0; start+life5ErasurePieceByteCount <= len(body); start += step {
			if bytes.Contains(stored, body[start:start+life5ErasurePieceByteCount]) {
				gone = 0
				continue
			}
			gone += step
			longest = max(longest, gone)
		}
	}
	return longest
}

// A repo of Dana's, with the files she erases and those she keeps.
type life5ErasureRepo struct {
	name   string
	repoId sidecar.Id
	erased []*life5ErasureWrite
	// one inline in its push's record, and one in a segment
	kept []*life5ErasureWrite
	note *life5Write
}

// Writes the repo's files, and keeps what each write put in the store.
func (self *life5ErasureRepo) fill(ctx context.Context, t testing.TB, site *life5Site, device *life5Device) {
	t.Helper()
	write := func(path string, seed byte, size int) *life5ErasureWrite {
		t.Helper()
		before := site.objects(ctx, t)
		version := userStoreRetentionWrite(ctx, t, device.evs.Repo(self.repoId), path, seed, size)
		made := map[string][]byte{}
		for key, body := range site.objects(ctx, t) {
			if _, had := before[key]; !had {
				made[key] = body
			}
		}
		if len(made) == 0 {
			t.Fatalf("the write of %s made no object", path)
		}
		return &life5ErasureWrite{userStoreRetentionVersion: version, objects: made}
	}
	for seed := range byte(2) {
		self.erased = append(self.erased, write(eraseMoveSmallPath, 11+seed, eraseMoveSmallByteCount), write(eraseMoveLargePath, 21+seed, eraseMoveLargeByteCount))
	}
	self.kept = append(self.kept, write(eraseMoveKeptPath, 31, eraseMoveLargeByteCount), write("archive/kept.txt", 41, eraseMoveSmallByteCount))
	self.note = device.write(ctx, t, self.repoId, life5ErasureNotePath, life5ErasureNoteText)
}

// What the repo shows a device: the note and the kept files whole, and of the erased ones no version.
func (self *life5ErasureRepo) check(ctx context.Context, t testing.TB, when string, client *sidecar.EvsClient) {
	t.Helper()
	erased := []userStoreRetentionVersion{}
	for _, write := range self.erased {
		erased = append(erased, write.userStoreRetentionVersion)
	}
	for _, kept := range self.kept {
		checkEraseMoveFiles(ctx, t, when+", in the "+self.name+",", client, self.repoId, erased, kept.userStoreRetentionVersion)
	}
	readLifeRecoveryFile(t, ctx, client.Repo(self.repoId), self.note.path, self.note.content, self.note.ack, self.note.signer)
}

// The erased writes of which objects hold every byte, by the longest run each lacks. The kept ones must be whole.
func (self *life5ErasureRepo) heldErased(t testing.TB, when string, objects map[string][]byte) []*life5ErasureWrite {
	t.Helper()
	bodies := [][]byte{}
	for _, body := range objects {
		bodies = append(bodies, body)
	}
	stored := bytes.Join(bodies, nil)
	held := []*life5ErasureWrite{}
	for _, write := range self.erased {
		gone := write.longestGone(stored)
		t.Logf("%s %d bytes in a row are nowhere of version %d of the %s's %s", when, gone, write.written.PathVersion, self.name, write.path)
		if gone < len(write.body)-2*life5ErasureStep(len(write.body)) {
			held = append(held, write)
		}
	}
	for _, write := range self.kept {
		if gone := write.longestGone(stored); eraseMoveSmallByteCount-2*life5ErasurePieceByteCount <= gone {
			t.Errorf("%s %d bytes in a row are nowhere of the %s's %s, which she kept", when, gone, self.name, write.path)
		}
	}
	return held
}

// Throws the device's copy of the repo away and takes a new one from evs: every object of it, by family.
func life5NewMirror(ctx context.Context, t testing.TB, client *sidecar.EvsClient, repoId sidecar.Id) map[string][]byte {
	t.Helper()
	store, err := client.Mirror(repoId)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Forget(); err != nil {
		t.Fatal(err)
	}
	mirror, err := sidecar.NewEvsMirror(client, repoId, nil)
	if err != nil {
		t.Fatal(err)
	}
	if result, err := mirror.Sync(ctx); err != nil || result.MissingCount != 0 {
		t.Fatalf("a new mirror: %+v, %v", result, err)
	}
	return life5MirrorObjects(t, mirror)
}

// Every object of a device's copy, by family.
func life5MirrorObjects(t testing.TB, mirror *sidecar.EvsMirror) map[string][]byte {
	t.Helper()
	objects := map[string][]byte{}
	for _, family := range []sidecar.EvsMirrorFamily{sidecar.EvsMirrorStatements, sidecar.EvsMirrorLogPages, sidecar.EvsMirrorRecords, sidecar.EvsMirrorSegments, sidecar.EvsMirrorSlots, sidecar.EvsMirrorMapParts} {
		keys, err := mirror.Store().List(family, nil)
		if err != nil {
			t.Fatal(err)
		}
		for i, key := range keys {
			body, err := mirror.Store().Open(key)
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(body)
			body.Close()
			if err != nil {
				t.Fatal(err)
			}
			objects[fmt.Sprintf("%s %d", family, i)] = content
		}
	}
	return objects
}

// The device's next sync after the one that brought the two erasures: the store says that both are done, so the copy gives
// up what they took and holds none of it.
func (self *life5ErasureRepo) giveUp(ctx context.Context, t testing.TB, device *life5Device) {
	t.Helper()
	mirror := device.mirrors[self.repoId]
	if synced, err := mirror.Sync(ctx); err != nil || synced.MissingCount != 0 || synced.DropCount != 2 {
		t.Fatalf("%s's copy of the %s takes the two erasures that are done: %+v, %v", device.Name, self.name, synced, err)
	}
	if held := self.heldErased(t, "in "+device.Name+"'s copy, once the erasures were done,", life5MirrorObjects(t, mirror)); len(held) != 0 {
		t.Errorf("%s's copy still holds %d of the %s's %d erased versions", device.Name, len(held), self.name, len(self.erased))
	}
}

// Runs the store's job over the repo until its two erasures are done.
func (self *life5ErasureRepo) collect(ctx context.Context, t testing.TB, retention *userTierStorageRetention) {
	t.Helper()
	for done := 0; done < 2; {
		collected := retention.world.collectDrop(ctx, t, retention, self.repoId, retention.world.clock.Now().Add(retention.settings.Drop.AdoptionBound))
		if done += collected.Moved[evsservice.DropStateDone]; collected.Moved[evsservice.DropStateHeld] != 0 {
			t.Fatalf("an erasure in the %s met a hold: %+v", self.name, collected)
		}
	}
}

// See the file's comment.
func TestE2eUserLife5SiteLossPastAnErasure(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-5", userVariantHosted)
	closing := newCaseClose(t, "LIFE-5", nil)
	closing.leaveOut("the case reads every file back at its acknowledged version after the loss", sidecartest.CaseCheckOnce)
	closing.leaveOut("debits lost with the dump go unbilled (D-OPS-14), so no ledger of the case equals what its devices did", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case compares the network's log before and after the loss, by position and digest", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case reads every file on each device and on the phone", sidecartest.CaseCheckScreen)
	closing.leaveOut("the case takes every store away under live services and devices, and each says so in its log", sidecartest.CaseCheckSurprises)
	requireUserSdkFixture(t)
	siteSettings := defaultLife5SiteSettings()
	e2eTestEnv().Run(t, func(t testing.TB) {
		database := newLife5Database(t)
		defer database.close()
		blocks := []string{WorldBlockEvs, WorldBlockGkm, WorldBlockSockets}
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.NetworkCount = 0
			settings.Blocks = blocks
			// the site is lost with evs stopped, and the case then reads every object in its stores
			settings.EvsPurgeDrainTimeout = 0
			closing.join(settings)
		})
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), siteSettings.Timeout)
		defer cancel()
		site := &life5Site{world: world, settings: siteSettings, database: database, incidentId: server.NewId()}
		defer func() {
			if site.popGates != nil {
				site.popGates()
			}
		}()

		// Dana's laptop and desktop, and her phone, on which she erases files
		account, err := world.T3().AddNetwork(ctx, "cellar")
		if err != nil {
			t.Fatal(err)
		}
		network, err := world.addNetworkDevices(ctx, account, 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		laptop, desktop := openLife5Device(t, network.Clients[0]), openLife5Device(t, network.Clients[1])
		laptop.screens, desktop.screens = closing.Screens(), closing.Screens()
		configRepoId, err := gkmConcurrencyConfigRepoId(laptop.T3Device)
		if err != nil {
			t.Fatal(err)
		}
		phone := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer phone.close(t)
		userFindAdmitPhone(ctx, t, laptop.T3Device, phone.app)
		site.awaitListenersRepo(ctx, t, laptop)
		drawer, shelf := &life5ErasureRepo{name: "drawer"}, &life5ErasureRepo{name: "shelf"}
		repos := []*life5ErasureRepo{drawer, shelf}
		phoneId := phone.app.Core().Identity().SidecarId
		for _, repo := range repos {
			if repo.repoId, err = network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER); err != nil {
				t.Fatal(err)
			}
			for _, adminId := range []sidecar.Id{desktop.Sidecar().Identity().SidecarId, phoneId} {
				if _, err := network.FileStatement(ctx, laptop.T3Device, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
					RepoId: repo.repoId.Bytes(), SidecarId: adminId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
				}); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := network.Sync(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatal(err)
		}
		// as ur's daemon binds the client it opens: what an erasure took goes from every copy the laptop keeps
		laptop.Sidecar().BindEvs(laptop.evs)
		phoneEvs := phone.app.Core().EvsClient()
		// every device holds the repos' keys of generation, a phone's by its own client
		awaitKeys := func(ctx context.Context, generation uint64) {
			t.Helper()
			keySettings := defaultWorldKeysSettings()
			keySettings.GenerationTimeout = 3 * time.Minute
			for _, repo := range repos {
				for _, device := range []*life5Device{laptop, desktop} {
					if _, err := worldKeysAwaitGeneration(ctx, device.T3Device, repo.repoId, generation, keySettings); err != nil {
						t.Fatalf("%s's key %d of the %s: %v", device.Name, generation, repo.name, err)
					}
				}
				awaitPassiveVaultWithinT3(t, ctx, keySettings.GenerationTimeout, "the phone's key of the "+repo.name, func(context.Context) (bool, error) {
					return phone.app.Core().GkmHeldKey(repo.repoId, generation) != nil, nil
				})
			}
		}
		awaitKeys(ctx, 1)

		for _, repo := range repos {
			repo.fill(ctx, t, site, laptop)
		}
		laptop.mirror(ctx, t, configRepoId, drawer.repoId, shelf.repoId)
		desktop.mirror(ctx, t, configRepoId, shelf.repoId)
		database.dump(ctx, t)
		for _, repo := range repos {
			if held := repo.heldErased(t, "before the erasure", site.objects(ctx, t)); len(held) != len(repo.erased) {
				t.Fatalf("before the erasure the stores hold %d of the %s's %d versions", len(held), repo.name, len(repo.erased))
			}
		}

		// Today she erases a small file and a large one in each, on her phone, and the store's job takes their bytes. The
		// job's days pass on a clock of its own, which moves nothing else of the case.
		openRetention := func() *userTierStorageRetention {
			return newUserTierStorageRetention(ctx, t, &userTierStorageWorld{computeLedgerWorld: &computeLedgerWorld{World: world, clock: sidecartest.NewFakeClock(server.NowUtc())}})
		}
		func() {
			retention := openRetention()
			defer retention.close()
			// evs takes one of the four erasures and its answer is lost, so the phone sends that erasure again
			disturbed := run.Disturb(t, world, 0, 1, userLostPush(1+int(run.Seed%4), drawer.repoId, shelf.repoId))
			for _, repo := range repos {
				done, finished := make(chan struct{}), make(chan error, 1)
				go func() {
					_, err := retention.worker.runDryRuns(ctx, repo.repoId, 50*time.Millisecond, done)
					finished <- err
				}()
				for _, path := range []string{eraseMoveSmallPath, eraseMoveLargePath} {
					preview, _ := fileEraseInApp(ctx, t, phone.app.GetEvs(), userTierStorageAppId(t, repo.repoId), path)
					if preview.VersionCount != 2 {
						t.Errorf("before she erases %s the phone names %d versions, not 2", path, preview.VersionCount)
					}
				}
				close(done)
				if err := <-finished; err != nil {
					t.Fatalf("run the store's dry runs: %v", err)
				}
				repo.collect(ctx, t, retention)
				repo.check(ctx, t, "before the loss", phoneEvs)
			}
			disturbed()
		}()
		// The laptop hears of it, and the desktop is off. A sync that brings an erasure takes nothing yet: the next one lets
		// the laptop's own copy go, once evs says that the store's job is done with it.
		laptop.mirror(ctx, t, configRepoId, drawer.repoId, shelf.repoId)
		drawer.giveUp(ctx, t, laptop)

		before := site.lose(ctx, t, blocks, network.NetworkId)
		for _, device := range []*life5Device{laptop, desktop} {
			device.readTo(t, before)
		}
		site.newFrame(t)
		site.step(ctx, t, sidecarrestore.StepHardware)
		site.step(ctx, t, sidecarrestore.StepOps)
		site.byHand(t, sidecarrestore.StepAbuse, "no abuse mail since the dump")
		site.byHand(t, sidecarrestore.StepDns, "no zone in this story")
		site.apiStep(ctx, t)
		site.setGates(false, true)
		for _, name := range blocks {
			if err := world.Start(name); err != nil {
				t.Fatal(err)
			}
		}
		site.byHand(t, sidecarrestore.StepLabels, "no name in this story")

		// A restore lasts longer than any token lives, so nobody has one from before the loss.
		repoIds := []sidecar.Id{configRepoId, drawer.repoId, shelf.repoId}
		for _, core := range []*sidecar.Sidecar{laptop.Sidecar(), desktop.Sidecar(), phone.app.Core()} {
			forgetLife5Tokens(core, site, repoIds)
		}

		// The desktop comes first, and knows of no erasure: with its copy the store holds the shelf's erased files again.
		first := desktop.reseedWhole(ctx, t, site)
		if first.Resumed == nil {
			t.Fatalf("the log came back and goes on nowhere: %+v", first)
		}
		if tip := first.Log.Tip; tip.GetVersion() != before.GetVersion() || !bytes.Equal(tip.GetChain(), before.GetChain()) {
			t.Fatalf("the log came back at %d, not at the position and digest before the loss, %d", tip.GetVersion(), before.GetVersion())
		}
		if held := shelf.heldErased(t, "after the desktop's re-seed", site.objects(ctx, t)); len(held) != len(shelf.erased) {
			t.Errorf("the desktop's old copy brought back %d of the shelf's %d erased versions, so the case shows nothing of them", len(held), len(shelf.erased))
		}
		// The laptop's copies hold the erasures, and that of the shelf the erased files too. Its copy of the config repo first
		// takes the head the desktop resumed the log with, as a daemon's mirror does by itself: evs keeps an admin's
		// statement only of the head it serves.
		laptop.follows(ctx, t, first.Resumed.GetVersion())
		laptop.mirror(ctx, t, configRepoId)
		second := laptop.reseedWhole(ctx, t, site)
		tip := first.Resumed.GetVersion()
		if second.Resumed != nil {
			tip = max(tip, second.Resumed.GetVersion())
		}
		for _, device := range []*life5Device{laptop, desktop} {
			device.follows(ctx, t, tip)
		}
		awaitKeys(ctx, 2)
		if held := drawer.heldErased(t, "after the laptop's re-seed", site.objects(ctx, t)); len(held) != 0 {
			t.Errorf("the laptop's re-seed gave %d of the drawer's erased versions back to the stores", len(held))
		}
		for _, name := range []string{sidecarrestore.StepAuthority, sidecarrestore.StepRows} {
			site.byHand(t, name, "the devices brought the log back")
		}
		site.step(ctx, t, sidecarrestore.StepBilling)
		for _, name := range []string{sidecarrestore.StepGroups, sidecarrestore.StepRepos, sidecarrestore.StepDrops} {
			site.byHand(t, name, "the devices did this part")
		}

		// The new store's own job runs the erasures that came back with the copies.
		func() {
			retention := openRetention()
			defer retention.close()
			for _, repo := range repos {
				repo.collect(ctx, t, retention)
			}
		}()
		objects := site.objects(ctx, t)
		for _, repo := range repos {
			held := repo.heldErased(t, "at the end", objects)
			if repo == shelf {
				// What the desktop's old copy brought back of a file this small lies within its push's record, and a
				// record keeps its ciphertext for the repo's life, never served (§11.12's bytes row; owner decision 247).
				held = slices.DeleteFunc(held, func(write *life5ErasureWrite) bool { return write.path == eraseMoveSmallPath })
			}
			if len(held) != 0 {
				t.Errorf("the stores hold %d of the %s's %d erased versions after the restore", len(held), repo.name, len(repo.erased))
			}
			repo.check(ctx, t, "after the restore on the laptop", laptop.evs)
			repo.check(ctx, t, "after the restore on the desktop", desktop.evs)
			repo.check(ctx, t, "after the restore on the phone", phoneEvs)
		}
		// Work goes on in both, and the desktop's copy, synced again, comes to what the store has.
		for _, repo := range repos {
			after := desktop.write(ctx, t, repo.repoId, "archive/after.txt", "Found the drawer's spare key.\n")
			laptop.reads(ctx, t, repo.note, after)
		}
		desktop.mirror(ctx, t, shelf.repoId)
		// Last the desktop throws its copies away, and what it copies anew is all that the new store gives out.
		for _, repo := range repos {
			if served := repo.heldErased(t, "in a new copy", life5NewMirror(ctx, t, desktop.evs, repo.repoId)); len(served) != 0 {
				t.Errorf("the new store gives out %d of the %s's %d erased versions", len(served), repo.name, len(repo.erased))
			}
		}

		capture := closing.currentCapture()
		closing.Plant(capture, "a note", strings.TrimSpace(life5ErasureNoteText))
		closing.finish(ctx, t)
	})
	run.Complete()
}

// Drops the tokens a device holds of evs and gkm for repoIds, as their end would.
func forgetLife5Tokens(core *sidecar.Sidecar, site *life5Site, repoIds []sidecar.Id) {
	for _, audience := range []string{"evs", "gkm"} {
		resource := site.world.T3().Api().ServiceOrigin(audience)
		for _, repoId := range repoIds {
			for _, role := range []string{"r", "rw", "admin"} {
				core.ForgetServiceToken(resource, []string{"repo:" + repoId.String() + ":" + role})
			}
		}
	}
}

// Waits until the device's own log is at version, as it reads the log that came back.
func (self *life5Device) follows(ctx context.Context, t testing.TB, version uint64) {
	t.Helper()
	followCtx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	client := self.Follower().Client()
	if _, err := client.WaitFor(followCtx, version); err != nil {
		t.Fatalf("%s follows the log that came back at %d: %v, %v", self.Name, client.Pin().GetVersion(), err, client.FollowError())
	}
}
