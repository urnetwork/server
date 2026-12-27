//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// FIND-2's hosted search opens a signed archived file through the member's own indexer, with a cut of EVS on the way.
func TestE2eUserFind2Archive(t *testing.T) {
	requireUserFindHosted(t)
	const (
		beforeIndexer = "before hosting the designated indexer"
		beforeSearch  = "before typing and Search more"
		beforeOpen    = "before opening the archived hit"
	)
	archiveAge := 120 * 24 * time.Hour
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaosMode, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	scheduled := legSet || chaosSet
	chaos := chaosMode == "1"
	var faultCheckpoint string
	var verifiedCuts int
	var injectedFaults atomic.Int64
	var completed bool
	if scheduled {
		variant := os.Getenv("SIDECAR_E2E_VARIANT")
		seedText := os.Getenv(worldBurstSeedEnv)
		seed, err := strconv.ParseUint(seedText, 10, 64)
		if leg != "stack" || variant != "hosted" || (chaosMode != "0" && chaosMode != "1") ||
			err != nil || strconv.FormatUint(seed, 10) != seedText {
			t.Fatal("FIND-2 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
		}
		// Both seed-selected ages keep the signed revision in the archive.
		archiveAge = time.Duration(119+seed%2) * 24 * time.Hour
		wantCuts := 0
		if chaos {
			checkpoints := [...]string{beforeIndexer, beforeSearch, beforeOpen}
			faultCheckpoint = checkpoints[seed%uint64(len(checkpoints))]
			wantCuts = 1
		}
		// This cleanup runs after the fixture cleanups registered below.
		t.Cleanup(func() {
			if t.Failed() || t.Skipped() {
				return
			}
			storeFaults := injectedFaults.Load()
			if !completed || verifiedCuts != wantCuts || storeFaults != 0 {
				t.Fatalf("FIND-2 finished=%t, verified %d EVS cuts (want %d), and observed %d store fault plans",
					completed, verifiedCuts, wantCuts, storeFaults)
			}
			t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"FIND-2","leg":%q,"variant":%q,"seed":%q,"chaos":%t,"faults":%d}`,
				leg, variant, seedText, chaos, verifiedCuts)
		})
	}
	closing := newCaseClose(t, "FIND-2", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		if scheduled {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				injectedFaults.Add(1)
			})
		}
		privacy := sidecartest.NewPrivacyCapture()
		userFindCaptureEvs(t, world, privacy)
		olderQuery := privacy.CanaryText("older file query")
		closing.Plant(world.T3().Net().Capture(), "older file query", olderQuery)

		network, err := world.AddNetwork(ctx, "sam", 1, func(_ string, settings *sidecar.SidecarSettings) {
			settings.Search.RemoteServe = true
		})
		if err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		ownerId := owner.Sidecar().Identity().SidecarId
		device := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer device.close(t)
		phone := device.app
		userFindAdmitPhone(ctx, t, owner, phone)
		search, evs := phone.GetSearch(), phone.GetEvs()
		if search == nil || evs == nil {
			t.Fatal("the phone did not expose search and EVS")
		}
		search.SetForeground(true)
		search.SetConditions(true, false, false)
		s12SdkResult(ctx, t, "use the member's own indexers", func(callback sdk.SidecarResultCallback) {
			search.SetRemote(sdk.SidecarSearchRemoteOwn, callback)
		})

		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the indexer's format-2 admission", func(context.Context) (bool, error) {
			return writer.Format2Admitted(), nil
		})
		repo := writer.Repo(repoId)
		const oldPath = "notes/winter.txt"
		const recentPath, recentTitle = "notes/summer.txt", "Summer meadow survey"
		oldTitle := "Winter orchard inventory " + olderQuery
		write := func(path, title string) *sidecar.EvsFileInfo {
			t.Helper()
			wrote, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: strings.NewReader(title), Size: int64(len(title))})
			if err != nil || wrote == nil {
				t.Fatalf("save %s on the indexer: %v", path, err)
			}
			info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: wrote.PathVersion}, io.Discard)
			if err != nil || info == nil || info.CommitVersion != wrote.Version || info.SignerSidecarId != ownerId {
				t.Fatalf("verify the signed version of %s: %v", path, err)
			}
			return info
		}
		older := write(oldPath, oldTitle)
		if err := owner.Sidecar().BindSearchWrites(writer); err != nil {
			t.Fatal(err)
		}
		recent := write(recentPath, recentTitle)
		// Set the archive's index age while preserving the original file's signed revision.
		archivedAt := older.Time.Truncate(time.Second).Add(-archiveAge)
		if err := sidecar.WriteSearchTestEvsArchive(ctx, repo, nil, sidecar.SearchTestBucketStartDay(archivedAt), []*sidecar.SearchTestDocument{
			{Path: oldPath, Version: older.Version, Title: oldTitle, Text: oldTitle, Time: archivedAt},
		}); err != nil {
			t.Fatalf("save the archive index in the member's repo: %v", err)
		}

		sdkRepoId, err := sdk.IdFromBytes(repoId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		follower := phone.Core().ConfigFollower().Client()
		if err := follower.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if file := userFindRead(ctx, t, evs, sdkRepoId, recentPath, 0); string(file.Data) != recentTitle || file.Version != int64(recent.Version) {
			t.Fatal("the phone did not open the recent version")
		}
		s12SdkResult(ctx, t, "download older files on demand", func(callback sdk.SidecarResultCallback) {
			search.SetPolicy(sdkRepoId, sidecar.SearchPolicyOnDemand, callback)
		})
		s12SdkResult(ctx, t, "sync the phone's recent files", func(callback sdk.SidecarResultCallback) {
			search.RunBackgroundSync(5_000, callback)
		})
		awaitPassiveVaultT3(t, ctx, "recent index and cold archive on the phone", func(context.Context) (bool, error) {
			status := search.GetStatus(sdkRepoId)
			return status != nil && status.IndexOn && status.LatestFromMillis > 0 &&
				status.AllCachedByteCount == 0 && status.AllMissingByteCount > 0, nil
		})
		repos := sdk.NewIdList()
		repos.Add(sdkRepoId)
		local := readUserFindResults(ctx, t, search, &sdk.SidecarSearchQuery{Text: "meadow", RepoIds: repos})
		if len(local) != 1 || local[0].Path != recentPath || local[0].By != "" {
			t.Fatal("the ordinary phone search did not show its recent file")
		}
		cutEvsAt := func(checkpoint string) {
			if faultCheckpoint != checkpoint {
				return
			}
			checkUserFindEvsAvailability(ctx, t, world, phone, repoId, recent, recentTitle, checkpoint)
			verifiedCuts++
		}
		cutEvsAt(beforeIndexer)

		stopIndexer := hostUserFindIndexer(ctx, t, sidecar.Id(network.NetworkId), owner, repoId, recentPath)
		defer stopIndexer()
		ownerFollower := owner.Follower()
		if err := owner.Sidecar().DesignateIndexer(ctx, protocol.IndexerScope_INDEXER_SCOPE_NETWORK,
			[]protocol.IndexerService{protocol.IndexerService_INDEXER_SERVICE_SEARCH}, false,
			ownerFollower.CurrentConfigKey, sidecar.SidecarActConfirmed, nil); err != nil {
			t.Fatalf("designate the member's search indexer: %v", err)
		}
		config := ownerFollower.Client()
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		pin := config.Pin().GetVersion()
		if err := network.Sync(ctx, pin); err != nil {
			t.Fatal(err)
		}
		if _, err := follower.WaitFor(ctx, pin); err != nil {
			t.Fatalf("the phone did not verify the indexer designation: %v", err)
		}
		indexers := search.GetIndexers()
		if indexers == nil || indexers.Len() != 1 {
			t.Fatal("the phone did not list one designated member indexer")
		}
		indexer := indexers.Get(0)
		if indexer == nil || indexer.SidecarId == nil || indexer.SidecarId.String() != ownerId.String() || !indexer.Own || indexer.Name == "" {
			t.Fatal("the phone listed an unexpected indexer identity")
		}
		cutEvsAt(beforeSearch)

		var hit *sdk.SidecarSearchHit
		own := &userFindPasses{}
		for {
			// the phone's own start, as its leases and the first rounds of its indexes, is no part of typing
			awaitUserFindStill(ctx, t, userFindStill, func() int { return len(privacy.RequestLog("")) })
			listed := userFindLoggedListings(privacy.RequestLog(""))
			beforeTyping := len(privacy.RequestLog(""))
			typed := readUserFindResults(ctx, t, search, &sdk.SidecarSearchQuery{
				Text: olderQuery, RepoIds: repos, Scope: sdk.SidecarSearchScopeLatest,
			})
			if len(typed) != 0 {
				t.Fatal("the recent search returned the archived file")
			}
			beforeMore := len(privacy.RequestLog(""))
			pages, handle := startUserFindSearch(ctx, search, &sdk.SidecarSearchQuery{
				Text: olderQuery, RepoIds: repos, Scope: sdk.SidecarSearchScopeAll,
			})
			defer handle.Cancel()
			page := awaitUserFindPage(ctx, t, pages, 50)
			progress := page.progress
			if !page.done || progress.Code != "" || progress.Waiting != "" || page.hits.Len() != 1 ||
				progress.Remote != sdk.SidecarSearchRemoteStateAnswered || progress.RemoteBy == nil || progress.RemoteBy.SidecarId == nil ||
				progress.RemoteBy.SidecarId.String() != ownerId.String() || progress.FallbackReason != "" || progress.FetchedByteCount != 0 {
				t.Fatalf("Search more did not finish through the designated indexer: %+v, %d hits", progress, page.hits.Len())
			}
			hit = page.hits.Get(0)
			if hit == nil || hit.RepoId == nil || hit.RepoId.String() != sdkRepoId.String() || hit.Path != oldPath ||
				hit.Version != int64(older.Version) || hit.Partition != sdk.SidecarSearchPartitionAll || hit.By != indexer.Name {
				t.Fatal("Search more returned an unexpected source, file or revision")
			}
			afterMore := len(privacy.RequestLog(""))
			fell, err := own.between(listed, userFindLoggedListings(privacy.RequestLog("")))
			if err != nil {
				t.Fatalf("Search more: %v", err)
			}
			if len(fell) != 0 {
				// a device's own pass over the repos it follows fell beside the searches, and the log holds its requests too
				continue
			}
			if beforeMore != beforeTyping || afterMore != beforeMore {
				t.Fatalf("the ready snapshots made %d EVS requests while typing and %d on Search more", beforeMore-beforeTyping, afterMore-beforeMore)
			}
			break
		}
		cutEvsAt(beforeOpen)

		file := userFindRead(ctx, t, evs, hit.RepoId, hit.Path, hit.Version)
		if string(file.Data) != oldTitle || file.Version != hit.Version || file.CommitVersion != int64(older.CommitVersion) ||
			file.SignerSidecarId == nil || file.SignerSidecarId.String() != ownerId.String() {
			t.Fatal("the archived hit did not open the indexer's exact signed revision")
		}
		showUserFind1Hits(local[0], hit)
		showUserFind1(userFind1Opened, string(file.Data))
		for _, finding := range privacy.Scan() {
			t.Errorf("EVS exposed %s as %s in %s", finding.Needle, finding.Form, finding.Class)
		}
		closing.Screens().Says(userVariantPhone, userFind1Hits, recentPath, oldPath)
		closing.Screens().Says(userVariantPhone, userFind1Opened, "Winter orchard inventory")
		expected := userFindPhoneNetwork(network, phone, []*caseRepoFile{
			{repo: repo, path: oldPath, versions: []*caseFileWrite{{deviceName: userVariantLaptop, byteCount: len(oldTitle)}}},
			{repo: repo, path: recentPath, versions: []*caseFileWrite{{deviceName: userVariantLaptop, byteCount: len(recentTitle)}}},
		}, "repo_create by laptop", "repo_grant by laptop", "indexer_set by laptop")
		// the phone asked the laptop's indexer over a stream
		expected.reached = true
		closing.expect(expected)
		closing.finish(ctx, t)
		completed = true
	})
}

// The phone's fresh reads witness the hosted EVS outage independently of the
// block lifecycle and verify that the same signed file survives the restart.
func checkUserFindEvsAvailability(ctx context.Context, t testing.TB, world *World, phone *sdk.Sidecar,
	repoId sidecar.Id, signed *sidecar.EvsFileInfo, content, checkpoint string) {
	t.Helper()
	client := phone.Core().EvsClient()
	if client == nil {
		t.Fatal("the phone has no enrolled EVS client for the availability check")
	}
	repo := client.Repo(repoId)
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var received bytes.Buffer
		info, err := repo.ReadVersion(window, &sidecar.EvsReadArgs{Path: signed.Path, Version: signed.Version, Fresh: true}, &received)
		return info, received.String(), err
	}
	checkSignedFile := func(phase string) {
		t.Helper()
		info, received, err := read()
		if err != nil || info == nil || info.Path != signed.Path || info.RefId != signed.RefId ||
			info.Version != signed.Version || info.CommitVersion != signed.CommitVersion ||
			info.PushId != signed.PushId || info.SignerSidecarId != signed.SignerSidecarId || received != content {
			t.Fatalf("the phone did not verify the signed recent file %s the EVS cut (%s): %v", phase, checkpoint, err)
		}
	}
	checkSignedFile("before")
	block := world.Block(WorldBlockEvs)
	run := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the hosted EVS block %s: %v", checkpoint, err)
	}
	info, received, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || received != "" || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see a retryable EVS 503 with zero bytes %s: %v", checkpoint, err)
	}
	if _, available := block.Status(); available || block.RunCount() != run {
		t.Fatalf("EVS did not stay stopped until the phone observed the outage %s", checkpoint)
	}
	t.Logf("FIND-2 observed a retryable EVS 503 with zero bytes %s", checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the hosted EVS block %s: %v", checkpoint, err)
	}
	if block.RunCount() != run+1 {
		t.Fatalf("EVS did not start exactly one new run %s", checkpoint)
	}
	checkSignedFile("after")
	t.Logf("FIND-2 recovered the same signed recent file %s", checkpoint)
}

// Opens the indexer's verified snapshots and registers the stock daemon search service.
func hostUserFindIndexer(ctx context.Context, t testing.TB, networkId sidecar.Id, device *sidecart3.T3Device,
	repoId sidecar.Id, recentPath string) func() {
	t.Helper()
	running := device.Sidecar()
	evs, err := device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := evs.Repo(repoId).ReadHead(ctx, &sidecar.EvsReadArgs{Path: recentPath, Fresh: true}, io.Discard); err != nil {
		t.Fatalf("open the indexer's signed ref: %v", err)
	}
	running.BindMemberSearch(ctx, device.EvsClient)
	running.SetSearchConditions(true, true, false)
	running.SetSearchForeground(true)
	window, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := running.RunSearchBackgroundSync(window); err != nil {
		t.Fatalf("prepare the indexer's held snapshots: %v", err)
	}
	awaitPassiveVaultT3(t, ctx, "the indexer's sealed archive", func(context.Context) (bool, error) {
		status, err := running.GetSearchStatus(&repoId)
		return status != nil && status.IndexOn && status.AllCachedByteCount > 0 && status.AllMissingByteCount == 0, err
	})

	// Keep the socket below the Unix path-length limit.
	directory, err := os.MkdirTemp("", "ur-find-index-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	settings := sidecar.DefaultSidecarSettings()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: "test", StateDirectory: directory, SocketPath: filepath.Join(directory, "s"), Home: directory,
		Local: settings.LocalSettings, Version: sidecar.Version,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	closeDaemon := sync.OnceFunc(func() {
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("close the search indexer's daemon: %v", err)
		}
	})
	t.Cleanup(closeDaemon)
	if err := daemon.AddSidecar(networkId, running); err != nil {
		t.Fatal(err)
	}
	budget, err := sidecar.NewSidecarRemoteBudget(settings.Search, nil)
	if err != nil {
		t.Fatal(err)
	}
	remove, err := daemon.HostRemoteSearch(networkId, budget)
	if err != nil {
		t.Fatalf("host the designated peer's search service: %v", err)
	}
	return func() {
		remove()
		closeDaemon()
	}
}
