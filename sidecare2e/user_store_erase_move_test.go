//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Files erased before their store moves (§11.12's file row, §11.13.1's copy and take rows; EVS2-M10-22; HOME-4, HOME-8,
// STORE-4): the store serves a dropped version's content as zeros or not at all, and its history still moves whole.
//
//	device to device  Sam's NAS holds the network's store. At her laptop's terminal she erases a small file, whose
//	                  versions rode inline in their pushes, and a large one, and moves the store to the laptop
//	hosted to held    Kim erases the same two files in the hosted store, whose job deletes the large one's segments, and
//	                  moves home to her phone when Pro ends
//
// Afterwards every device reads the file she kept, no device opens any version of the erased ones, their history still
// lists each version as dropped, and the store that went away's successor holds none of their segments.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	"github.com/urnetwork/server/model"
)

const (
	eraseMoveSmallPath = "archive/small.txt"
	eraseMoveLargePath = "archive/large.bin"
	eraseMoveKeptPath  = "archive/kept.bin"
	eraseMoveAfterPath = "archive/after.txt"
	// inline in the push's record, and past what a record holds
	eraseMoveSmallByteCount = 900
	eraseMoveLargeByteCount = 150 * 1024
)

// The files before the erasure: two versions of the small one and of the large one, and one of the one that stays.
func writeEraseMoveFiles(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo) (erased []userStoreRetentionVersion, kept userStoreRetentionVersion) {
	t.Helper()
	for seed := range byte(2) {
		erased = append(erased, userStoreRetentionWrite(ctx, t, repo, eraseMoveSmallPath, 11+seed, eraseMoveSmallByteCount),
			userStoreRetentionWrite(ctx, t, repo, eraseMoveLargePath, 21+seed, eraseMoveLargeByteCount))
	}
	return erased, userStoreRetentionWrite(ctx, t, repo, eraseMoveKeptPath, 31, eraseMoveLargeByteCount)
}

// Erases path, of two versions, at a device's terminal.
func eraseAtTerminal(ctx context.Context, t testing.TB, native *userVariantNative, repoId *sdk.Id, path string) {
	t.Helper()
	shown, words := "", ""
	if err := native.world.Nas.AskPastClockStep(ctx, t, func() { native.world.awaitStoreAgain(ctx, t, repoId, native) }, func() error {
		terminal := native.Terminal(ctx, t, "evs", "erase", repoId.String(), path)
		asked, err := terminal.await("type the file's path to erase it: ")
		if err != nil {
			return err
		}
		// an erasure that stopped at its own dry run has removed the file, and the next one's question says so
		shown = cmp.Or(shown, asked)
		terminal.Answer(path)
		terminal.Await("type " + sidecar.EvsFileEraseConfirmWord + " to go on: ")
		terminal.Answer(sidecar.EvsFileEraseConfirmWord)
		if words, err = terminal.End(); err != nil {
			return fmt.Errorf("%w: %s", err, words)
		}
		return nil
	}); err != nil || !strings.Contains(words, path+" is erased, erasure ") {
		t.Fatalf("ur evs erase of %s: %v, %q\n%s", path, err, words, native.recentLogs())
	}
	if !strings.Contains(shown, path+": the file and its history, 2 version(s), destroyed for good") {
		t.Errorf("what Sam is shown before she types:\n%s", shown)
	}
}

// What a device's own client reads after the erasure: the kept file whole, no version of the erased ones, each of them
// still in its history as dropped, and the readers of whole records.
func checkEraseMoveFiles(ctx context.Context, t testing.TB, where string, client *sidecar.EvsClient, repoId sidecar.Id, erased []userStoreRetentionVersion, kept userStoreRetentionVersion) {
	t.Helper()
	repo := client.Repo(repoId)
	var content bytes.Buffer
	if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: kept.path, Fresh: true}, &content); err != nil || !bytes.Equal(content.Bytes(), kept.body) {
		t.Fatalf("%s the kept file reads %d bytes: %v", where, content.Len(), err)
	}
	for _, version := range erased {
		// evs's reads take the drop within the five seconds they cache a repo's drops for
		userRecoveryWait(ctx, t, where+" the store to read the drop", func() (bool, error) {
			var gone bytes.Buffer
			_, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: version.path, Version: version.written.PathVersion, Fresh: true}, &gone)
			if err == nil || gone.Len() != 0 {
				return false, fmt.Errorf("version %d of %s opens with %d bytes", version.written.PathVersion, version.path, gone.Len())
			}
			return errors.Is(err, sidecar.ErrEvsDropped), err
		})
	}
	for _, path := range []string{eraseMoveSmallPath, eraseMoveLargePath} {
		history, err := repo.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
		if err != nil {
			t.Fatalf("%s the history of %s: %v", where, path, err)
		}
		dropped := 0
		for _, version := range history.Versions {
			if version.State == sidecar.EvsVersionStateDropped {
				dropped += 1
			}
		}
		if dropped != 2 {
			t.Errorf("%s the history of %s lists %d of its 2 versions as dropped", where, path, dropped)
		}
		fileEraseWholeRecords(ctx, t, client, repoId, path)
	}
}

// How many segments of the repo a store's export at dir holds.
func exportedSegmentCount(t testing.TB, dir string, repoId sidecar.Id) int {
	t.Helper()
	count := 0
	if err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.Contains(filepath.ToSlash(path), "/seg/"+sidecar.EvsKeyId(repoId)+"/") {
			count += 1
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return count
}

// HOME-4 with files erased before the move. See the file's comment.
func TestE2eUserHome4StoreMovesPastAnErasure(t *testing.T) {
	run := newUserVariantRun(t, "HOME-4", userVariantStore)
	closing := newCaseClose(t, run.Case, nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Configure = append(settings.Configure, closing.join)
		// the store's dry runs and its drops wait for a clock it can trust, on the NAS and then on the laptop
		settings.ClockGuarded = []string{userVariantNas, userVariantLaptop}
		world := newUserVariantBase(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		world.SignUp(ctx, t)
		world.OpenDevices(ctx, t)
		phone, nas, laptop := world.Phone, world.Nas, world.Laptop
		core := phone.app.Core()
		const repoName, after = "erased and moved", "Written at the laptop's store"
		closing.Plant(privacy.Capture, "the repo's name", repoName)
		closing.settings.Privacy.UnshownKindReasons["the repo's name"] = "Sam reads the repo's files by its id, and opens no list"
		closing.Plant(privacy.Capture, "a file's words", after)
		repoId, err := sdk.ParseId(userVariantResult(ctx, t, "create the repo", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().CreateRepo("general", repoName, false, callback)
		}))
		if err != nil {
			t.Fatal(err)
		}
		world.Grant(ctx, t, repoId, world.Network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		// her laptop administers the repo too, so it signs the erasure
		laptop.AwaitConfig(ctx, t, world.FileStatement(ctx, t, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: repoId.Bytes(), SidecarId: laptop.Binding.SidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}))
		nas.TurnOnFormat2(ctx, t, userFormat2Drop)
		awaitUserFormat2(ctx, t, "the phone", core)
		evsRepoId := sidecar.Id(repoId.Bytes())
		erased, kept := writeEraseMoveFiles(ctx, t, core.EvsClient().Repo(evsRepoId))
		readOnLaptop := func(version userStoreRetentionVersion) ([]byte, string) {
			return readUserStore4Version(ctx, t, privacy, laptop, repoId, version, core.Identity().SidecarId)
		}
		userRecoveryWait(ctx, t, "the files on the laptop", func() (bool, error) {
			output, err := laptop.run(ctx, "evs", "log", repoId.String(), eraseMoveKeptPath)
			return err == nil && strings.Count(output, ", kept") == 1, fmt.Errorf("%w: %s", err, output)
		})
		for _, version := range erased {
			if content, refusal := readOnLaptop(version); !bytes.Equal(content, version.body) {
				t.Fatalf("before the erasure the laptop does not open %s version %d: %s", version.path, version.written.PathVersion, refusal)
			}
		}

		eraseAtTerminal(ctx, t, laptop, repoId, eraseMoveSmallPath)
		eraseAtTerminal(ctx, t, laptop, repoId, eraseMoveLargePath)
		checkEraseMoveFiles(ctx, t, "at the NAS", core.EvsClient(), evsRepoId, erased, kept)

		naming := laptop.Terminal(ctx, t, "indexer", "add", "--store")
		naming.Await("[y/N] ")
		naming.Answer("yes")
		if words := naming.Finish(); !strings.Contains(words, "ur storage migrate") {
			t.Errorf("naming the laptop does not say how the store gets there: %q", words)
		}
		awaitFeatOffer(ctx, t, laptop, "the store's move to the laptop", "the newest pending")
		if words := moveFeatNativeWhole(ctx, t, laptop); !strings.Contains(words, "done: ") {
			t.Fatalf("the store's move ended with %q\n%s\n%s", words, laptop.recentLog(), nas.recentLog())
		}
		onLaptop := func(native *userVariantNative) {
			t.Helper()
			awaitPassiveVaultT3(t, ctx, "the "+native.Name+" to use the laptop's store", func(ctx context.Context) (bool, error) {
				words, err := native.run(ctx, "storage", "status")
				named := featStoreHolderLine.FindStringSubmatch(words)
				return named != nil && strings.Contains(named[1], laptop.Binding.SidecarId.String()), err
			})
			native.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		onLaptop(laptop)
		onLaptop(nas)
		if run.Chaos {
			laptop.Stop()
			laptop.Start(ctx, t)
			onLaptop(laptop)
			run.AddFaults(1)
		}
		for _, version := range erased {
			if content, refusal := readOnLaptop(version); content != nil || !strings.HasPrefix(refusal, "EVS_DROPPED") {
				t.Errorf("after the move the laptop opens %d bytes of %s version %d: %q", len(content), version.path, version.written.PathVersion, refusal)
			}
		}
		if content, refusal := readOnLaptop(kept); !bytes.Equal(content, kept.body) {
			t.Errorf("after the move the laptop reads %d bytes of the kept file: %s", len(content), refusal)
		}
		// her phone follows the store by itself, and goes on in it
		if _, err := core.EvsClient().Repo(evsRepoId).Write(ctx, &sidecar.EvsWriteArgs{Path: eraseMoveAfterPath, Content: strings.NewReader(after),
			Size: int64(len(after))}); err != nil {
			t.Fatalf("write on the phone after the move: %v", err)
		}
		// a change the phone's queue took as the store moved, which the NAS no longer takes, lands by itself at the laptop
		awaitPassiveVaultWithinT3(t, ctx, home3Redial, "the phone's file in the laptop's store", func(ctx context.Context) (bool, error) {
			var body strings.Builder
			_, err := core.EvsClient().Repo(evsRepoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: eraseMoveAfterPath, Fresh: true}, &body)
			if errors.Is(err, sidecar.ErrEvsPathAbsent) {
				return false, nil
			}
			return body.String() == after, err
		})
		checkEraseMoveFiles(ctx, t, "at the laptop", core.EvsClient(), evsRepoId, erased, kept)
		repo := core.EvsClient().Repo(evsRepoId)
		closing.Screens().Reads("phone", eraseMoveAfterPath, func(ctx context.Context) (string, error) {
			var body strings.Builder
			_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: eraseMoveAfterPath, Fresh: true}, &body)
			return body.String(), err
		})
		closing.Screens().Says("phone", eraseMoveAfterPath, after)
		files := []*caseRepoFile{{repo: repo, path: eraseMoveKeptPath, versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(kept.body)}}},
			{repo: repo, path: eraseMoveAfterPath, versions: []*caseFileWrite{{deviceName: "phone", byteCount: len(after)}}}}
		for _, path := range []string{eraseMoveSmallPath, eraseMoveLargePath} {
			// both versions stand in the history, dropped, and the erasure at the laptop removed the path with a change of its own
			files = append(files, &caseRepoFile{repo: repo, path: path, versions: []*caseFileWrite{{deviceName: "phone"}, {deviceName: "phone"},
				{deviceName: "laptop"}}})
		}
		privacy.Check(ctx, t)
		store := &home3Store{world: world, run: run, laptop: laptop, repoId: repoId}
		closing.expect(store.caseNetwork(files, "indexer_set by nas", "sidecar_admit by nas", "sidecar_admit by nas",
			"repo_create by phone", "repo_grant by phone", "repo_admin by phone",
			// the laptop is named for the store and holds it, and then is an admin of the repo in it
			"indexer_set by laptop", "indexer_set by laptop", "repo_admin by laptop"))
		closing.finish(ctx, t)
		run.Complete()
	})
}

// HOME-8 with files erased before the move. See the file's comment.
func TestE2eUserHome8MovesHomePastAnErasure(t *testing.T) {
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "HOME-8", userHome8HostedToStore)
	closing := newCaseClose(t, "HOME-8", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		graces := model.DefaultNetworkDowngradeGraceSettings()
		graces.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(graces)()
		world, space := newUserHome8World(t, closing.join, func(settings *WorldSettings) {
			for i, line := range settings.SidecarYamlLines {
				if strings.HasPrefix(line, "  format2: ") {
					settings.SidecarYamlLines[i] = userStoreRetentionFormat
				}
			}
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  file_clusters:", "    seg-1:", "      hdd_capacity_ops: 1000")
		})
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 9*time.Minute)
		defer cancel()
		journey := newUserHome8Journey(ctx, t, world, closing)
		defer journey.jobs.close()
		kim := journey.open(ctx, "kim", privacy.Canary("hosted note"))
		phone := journey.openPhone(ctx, space, kim)
		defer func() {
			phone.close(t)
			closing.readHeldStores("kim's phone", phone.settings.StateDir)
		}()
		defer model.Testing_SetNetworkLogLocalSettings(&model.NetworkLogLocalSettings{CommunityLocal: true})()

		// she erases both files on her laptop, and the store's job deletes what they alone named
		repoId, core := kim.repo.RepoId(), phone.app.Core()
		erased, kept := []userStoreRetentionVersion{}, userStoreRetentionVersion{}
		// the job's days pass on a clock of its own, which moves nothing else of the case
		jobClock := sidecartest.NewFakeClock(journey.clock.Now())
		retention := newUserTierStorageRetention(ctx, t, &userTierStorageWorld{computeLedgerWorld: &computeLedgerWorld{World: world, clock: jobClock}})
		defer retention.close()
		journey.hosted(ctx, kim.WorldNetwork, func() {
			laptop, err := kim.Owner().EvsClient()
			if err != nil {
				t.Fatal(err)
			}
			awaitPassiveVaultT3(t, ctx, "the devices' Format 2 admission", func(context.Context) (bool, error) {
				return laptop.Format2Admitted() && core.EvsClient().Format2Admitted(), nil
			})
			erased, kept = writeEraseMoveFiles(ctx, t, kim.repo)
			done, finished := make(chan struct{}), make(chan error, 1)
			go func() {
				_, err := retention.worker.runDryRuns(ctx, repoId, 50*time.Millisecond, done)
				finished <- err
			}()
			for _, path := range []string{eraseMoveSmallPath, eraseMoveLargePath} {
				preview, err := kim.repo.PreviewFileErase(ctx, &sidecar.EvsFileErasePreviewArgs{Path: path})
				if err != nil || preview.VersionCount != 2 {
					t.Fatalf("preview the erasure of %s: %+v, %v", path, preview, err)
				}
				if _, err := kim.repo.EraseFile(ctx, &sidecar.EvsFileEraseArgs{PreviewId: preview.PreviewId, ConfirmPath: path, ConfirmWord: sidecar.EvsFileEraseConfirmWord}); err != nil {
					t.Fatalf("erase %s: %v", path, err)
				}
			}
			close(done)
			if err := <-finished; err != nil {
				t.Fatalf("run the store's dry runs: %v", err)
			}
			before := len(userStoreRetentionSegments(ctx, t, &retention.host, repoId))
			// each erasure is a drop, and a segment written within the last day is not collected before that day is over
			for done := 0; done < 2; {
				collected := retention.world.collectDrop(ctx, t, retention, repoId, jobClock.Now().Add(retention.settings.Drop.AdoptionBound))
				if done += collected.Moved[evsservice.DropStateDone]; collected.Moved[evsservice.DropStateHeld] != 0 {
					t.Fatalf("an erasure met a hold: %+v", collected)
				}
			}
			if left := len(userStoreRetentionSegments(ctx, t, &retention.host, repoId)); left == 0 || before <= left {
				t.Fatalf("the hosted store's job left %d of the repo's %d segments", left, before)
			}
			checkEraseMoveFiles(ctx, t, "in the hosted store", core.EvsClient(), repoId, erased, kept)
		})

		// her Pro ends, and the phone takes everything home
		store := openUserHome8Store(t, world)
		store.subscribe(ctx, kim)
		store.cancel(ctx, kim, server.NowUtc().Add(-time.Hour))
		journey.count(ctx, kim)
		journey.pass(ctx)
		journey.requireGrace(ctx, kim, model.NetworkDowngradeGraceKindChosen, kim.fell.AddDate(0, 0, 30))
		status := journey.awaitPhone(ctx, phone.app, kim)
		closing.Screens().Showed("phone", "storage", fmt.Sprintf("%s until %s", status.GraceKind, time.UnixMilli(status.GraceEndMillis).UTC().Format("January 2, 2006")))
		closing.Screens().Says("phone", "storage", sidecar.StorageGraceKindChosen, kim.end.UTC().Format("January 2, 2006"))
		if run.Chaos {
			if err := world.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			run.AddFaults(1)
		}
		files := journey.moveHome(ctx, kim, phone, sidecar.SidecarMigrationDowngrade)
		checkEraseMoveFiles(ctx, t, "at home", core.EvsClient(), repoId, erased, kept)
		dir := filepath.Join(t.TempDir(), "kim's store")
		if words, ok := exportUserHome6InApp(ctx, t, phone.app, dir); !ok {
			t.Fatalf("export the store at home: %s", words)
		}
		// one segment for the file she kept, as each of her versions lay in one
		if count := exportedSegmentCount(t, dir, repoId); count != 1 {
			t.Errorf("the store at home holds %d segments of the repo, not the kept file's one", count)
		}
		closing.Screens().Showed("phone", userHome8FilePath, kim.text)

		// the hosted copy goes, what the erasures left of their drops with it, and nothing at home does
		journey.requireFreed(ctx, kim)
		journey.pass(ctx)
		journey.requireGrace(ctx, kim, model.NetworkDowngradeGraceKindChosen, kim.end)
		journey.walk(ctx, kim.end.AddDate(0, 0, 2))
		journey.requireEmptied(ctx, kim)
		journey.requireAtHome(ctx, kim, phone.app)
		checkEraseMoveFiles(ctx, t, "at home once the hosted copy is gone", core.EvsClient(), repoId, erased, kept)

		privacy.Check(ctx, t)
		byteCount := len(kim.text) + len(kept.body)
		for _, version := range erased {
			byteCount += len(version.body)
		}
		closing.expect(&caseNetwork{
			network: kim.T3Network, client: core.ConfigFollower().Client(), community: true,
			draws: map[string]int64{sidecar.QuotaMeterEvs: int64(byteCount)},
			deviceNames: map[sidecar.Id]string{
				kim.Owner().Sidecar().Identity().SidecarId: "laptop", core.Identity().SidecarId: "phone",
			},
			files:      files,
			statements: []string{"repo_create by laptop", "repo_grant by laptop", "sidecar_admit by laptop", "repo_create by phone"},
		})
		closing.finish(ctx, t)
		run.Complete()
	})
}
