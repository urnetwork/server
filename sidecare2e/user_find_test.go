//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The FIND cases drive the phone's bound search views against data written by
// another enrolled device through the real EVS and GKM services.
package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// FIND-1: a search over everything Dana has, on her phone, through MCP and at her terminal, on a hosted store and on
// her own NAS.
func TestE2eUserFind1(t *testing.T) {
	runUserFind1(t, newUserVariantRun(t, "FIND-1", userVariantHosted, userVariantStore))
}

// FIND-1 in a team: a phone parked for Dana's consent, and a vault Ben shares with it. Only a Team keeps its records on
// the hosted store, so it runs there alone.
func TestE2eUserFind1Team(t *testing.T) {
	runUserFind1Team(t, newUserVariantRun(t, "FIND-1", userVariantHosted))
}

// FIND-1's results held to the shared corpus oracle, version by version, through a dropped cache, the store's outage
// and the repo's index going off, from an enrolled app on hosted.
func TestE2eUserFind1Corpus(t *testing.T) {
	requireUserFindHosted(t)
	stock := readUserFind1StockRun(t)
	if stock != nil {
		t.Cleanup(func() { stock.report(t) })
	}
	closing := newCaseClose(t, "FIND-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		if stock != nil {
			world.T3().Net().Faults().SetOnFire(func(*sidecartest.FaultPlan) {
				stock.storeFaults.Add(1)
			})
		}
		privacy := sidecartest.NewPrivacyCapture()
		userFindCaptureEvs(t, world, privacy)
		queryCanary := privacy.CanaryText("file query")
		noteCanary := privacy.CanaryText("vault note")
		closing.Plant(world.T3().Net().Capture(), "file query", queryCanary)
		closing.Plant(world.T3().Net().Capture(), "vault note", noteCanary)
		network, err := world.AddNetwork(ctx, "dana", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		device := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer device.close(t)
		phone := device.app
		search, evs := phone.GetSearch(), phone.GetEvs()
		if search == nil || evs == nil {
			t.Fatal("the phone did not expose search and EVS")
		}
		pendingPages, pending := startUserFindSearch(ctx, search, &sdk.SidecarSearchQuery{
			Text: queryCanary, Remote: sdk.SidecarSearchRemoteOff,
		})
		defer pending.Cancel()
		page := awaitUserFindPage(ctx, t, pendingPages, 1)
		if !page.done || page.hits.Len() != 0 || page.progress.Code != sdk.SidecarSearchCodeUnavailable {
			t.Fatalf("the phone's search before admission returned %+v with %d hits", page.progress, page.hits.Len())
		}
		pending.Cancel()
		userFindAdmitPhone(ctx, t, owner, phone)
		search.SetConditions(true, true, false)
		search.SetForeground(true)
		s12SdkResult(ctx, t, "keep search on the phone", func(callback sdk.SidecarResultCallback) {
			search.SetRemote(sidecar.SearchRemoteOff, callback)
		})
		writer, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if err := owner.Sidecar().BindSearchWrites(writer); err != nil {
			t.Fatal(err)
		}
		files := exerciseUserFindFiles(ctx, t, world, network, phone, writer, privacy, queryCanary, stock)
		t.Log("the phone checked its hosted file results against the corpus oracle")
		exerciseUserFindVault(ctx, t, world, network, phone, writer, noteCanary, true)
		for _, finding := range privacy.Scan() {
			t.Errorf("EVS exposed %s as %s in %s", finding.Needle, finding.Form, finding.Class)
		}
		closing.Screens().Says(userVariantPhone, userFind1Opened, "Kingfishers on the river", "The first survey.")
		closing.Screens().Says(userVariantPhone, userFind1Reopened, "Marshland at the inlet")
		finishUserFindPhone(ctx, t, closing, network, phone, files, "repo_create by laptop", "repo_grant by laptop", userFind1ErasesFirst)
		if stock != nil {
			stock.completed = true
		}
	})
}

// FIND-2: a phone asks its person's own indexers, then a team's, for older mail and files, on a hosted store and on her
// own NAS.
func TestE2eUserFind2(t *testing.T) {
	runUserFind2(t, newUserVariantRun(t, "FIND-2", userVariantHosted, userVariantStore))
}

// FIND-2's lying indexer: the phone's own check names it, and a false match goes once a device with the text looked.
func TestE2eUserFind2Lies(t *testing.T) {
	runUserFind2Lies(t, newUserVariantRun(t, "FIND-2", userVariantHosted, userVariantStore))
}

// FIND-3: an agent searches a repository of 5,000 files with rg and with grep, and gets what each program prints.
func TestE2eUserFind3(t *testing.T) {
	runUserFind3(t, newUserVariantRun(t, "FIND-3", "default"))
}

// FIND-3's other ways in: grep, a regex `search`, the terminal and MCP. Also a refused flag, the workspace, a tainted
// run's file, and the index off.
func TestE2eUserFind3Tools(t *testing.T) {
	runUserFind3Tools(t, newUserVariantRun(t, "FIND-3", "default"))
}

// What FIND-3 holds for every flag of DESIGN-COMPUTE §32.4's table, on the laptop and on the phone.
func TestE2eUserFind3Flags(t *testing.T) {
	runUserFind3Flags(t, newUserVariantRun(t, "FIND-3", "default"))
}

// Also in FIND-3: rg over a worktree cloned sparse searches the paths the clone left unfetched too, and fetches the
// candidates among them alone.
func TestE2eUserFind3SparseWorktree(t *testing.T) {
	runUserFind3SparseWorktree(t, newUserVariantRun(t, "FIND-3", "default"))
}

// FIND-4: agents change files on Dana's laptop, and the next search on each of her devices shows every change and
// nothing a change took away, on a hosted store and on her own NAS.
func TestE2eUserFind4(t *testing.T) {
	runUserFind4(t, newUserVariantRun(t, "FIND-4", userVariantHosted, userVariantStore))
}

// FIND-4's step 6, and the store away: a phone out of reach of the store answers from its copies and says how old they
// are, and it catches up once it is back, whether the phone went offline or the device that holds the store.
func TestE2eUserFind4Away(t *testing.T) {
	runUserFind4Away(t, newUserVariantRun(t, "FIND-4", userVariantHosted, userVariantStore))
}

// Also in FIND-4: a 3 MiB log changes in its second MiB, a text file turns binary, and rg prints the same with the repo's
// index off.
func TestE2eUserFind4Unindexed(t *testing.T) {
	runUserFind4Unindexed(t, newUserVariantRun(t, "FIND-4", userVariantHosted, userVariantStore))
}

type userFind1StockRun struct {
	seed        uint64
	chaos       bool
	cuts        int
	storeFaults atomic.Int64
	completed   bool
}

func readUserFind1StockRun(t testing.TB) *userFind1StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "hosted" ||
		(chaos != "0" && chaos != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("the FIND-1 schedule requires the hosted stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userFind1StockRun{seed: seed, chaos: chaos == "1"}
}

// Report after the ordinary search and erasure journey and its fixture cleanups.
func (self *userFind1StockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if self.chaos {
		wantCuts = 1
	}
	storeFaults := self.storeFaults.Load()
	if !self.completed || self.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("FIND-1 completed=%t, verified %d EVS cuts (want %d), and observed %d store fault plans",
			self.completed, self.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"FIND-1","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		strconv.FormatUint(self.seed, 10), self.chaos, self.cuts)
}

// Exercises the vault without opening a view or asking the reader to sync.
// The app's running Record component must hear the signed changes on its own.
func TestE2eUserFind1PassiveVault(t *testing.T) {
	run := newUserVariantRun(t, "FIND-1", userVariantHosted)
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "FIND-1", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		privacy := sidecartest.NewPrivacyCapture()
		userFindCaptureEvs(t, world, privacy)
		network, err := world.AddNetwork(ctx, "dana-passive-vault", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
			t.Fatal(err)
		}
		owner := network.Owner()
		device := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer device.close(t)
		phone := device.app
		userFindAdmitPhone(ctx, t, owner, phone)
		search := phone.GetSearch()
		if search == nil {
			t.Fatal("the phone did not expose search")
		}
		search.SetConditions(true, true, false)
		search.SetForeground(true)
		writer, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		note := privacy.CanaryText("passive vault note")
		closing.Plant(world.T3().Net().Capture(), "passive vault note", note)
		vault := exerciseUserFindVault(ctx, t, world, network, phone, writer, note, false)
		loseUserFindEvs(t, world, run, func() {
			hits := readUserFindResults(ctx, t, search, &sdk.SidecarSearchQuery{Text: "marshland", RepoIds: vault, Remote: sdk.SidecarSearchRemoteOff})
			if len(hits) != 1 || hits[0].Title != "Marshland at the inlet" {
				t.Fatalf("with evs away the phone shows %d hits, wanted the note that was not erased", len(hits))
			}
		})
		for _, finding := range privacy.Scan() {
			t.Errorf("EVS exposed %s as %s in %s", finding.Needle, finding.Form, finding.Class)
		}
		closing.Screens().Says(userVariantPhone, userFind1Reopened, "Marshland at the inlet")
		finishUserFindPhone(ctx, t, closing, network, phone, nil, userFind1ErasesFirst)
		run.Complete()
	})
}

// Holds the close of a case on Dana's laptop and one phone to what the two did: the phone's admission, the files, their
// versions and what evs drew for them, and every statement of her log after the admission. Call it last, while the
// phone is open.
func finishUserFindPhone(ctx context.Context, t testing.TB, closing *caseClose, network *WorldNetwork, phone *sdk.Sidecar,
	files []*caseRepoFile, statements ...string) {
	t.Helper()
	closing.expect(userFindPhoneNetwork(network, phone, files, statements...))
	closing.finish(ctx, t)
}

// Dana's network for the close: her laptop, her phone, the files written and the statements signed.
func userFindPhoneNetwork(network *WorldNetwork, phone *sdk.Sidecar, files []*caseRepoFile, statements ...string) *caseNetwork {
	return &caseNetwork{
		network: network.T3Network, client: network.Owner().Follower().Client(),
		deviceNames: map[sidecar.Id]string{
			network.Owner().Sidecar().Identity().SidecarId: userVariantLaptop, phone.Core().Identity().SidecarId: userVariantPhone,
		},
		files: files, draws: map[string]int64{sidecar.QuotaMeterEvs: 1},
		statements: append([]string{"sidecar_admit by laptop"}, statements...),
	}
}

// The laptop becomes the vault's admin with the person's first erasure there. The phone, which made the vault, is one from
// the start.
const userFind1ErasesFirst = "repo_admin by laptop"

// What the phone of FIND-1's own worlds shows, by the name its close reads it under.
const (
	userFind1Opened   = "an opened hit"
	userFind1Hits     = "its hits"
	userFind1Reopened = "its hits after the erasure"
)

// Tells the case's close what the phone shows.
func showUserFind1(what string, text string) {
	caseCloseRunning.Load().Screens().Showed(userVariantPhone, what, text)
}

// Gives the close each hit as the phone shows it.
func showUserFind1Hits(hits ...*sdk.SidecarSearchHit) {
	for _, hit := range hits {
		showUserFind1(userFind1Hits, strings.Join([]string{hit.Title, hit.Path, hit.Snippet}, "\n"))
	}
}

// With chaos, the hosted evs stops while check runs, and starts again.
func loseUserFindEvs(t testing.TB, world *World, run *userVariantRun, check func()) {
	t.Helper()
	if !run.Chaos {
		return
	}
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop evs: %v", err)
	}
	check()
	if _, available := world.Block(WorldBlockEvs).Status(); available {
		t.Fatal("evs did not stay stopped")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("start evs again: %v", err)
	}
	run.AddFaults(1)
}

// The hosted fixture has no Community store indexer.
func requireUserFindHosted(t *testing.T) {
	t.Helper()
	if variant := os.Getenv("SIDECAR_E2E_VARIANT"); variant != "" && variant != "hosted" {
		t.Skipf("the FIND %s fixture is pending", variant)
	}
	requireUserSdkFixture(t)
}

// The same EVS origin answers every request. The recorder sees encrypted traffic
// as the service receives and returns it.
func userFindCaptureEvs(t testing.TB, world *World, privacy *sidecartest.PrivacyCapture) {
	t.Helper()
	block := world.Block(WorldBlockEvs)
	api := world.T3().Api()
	if err := api.ServeService(block.service, nil); err != nil {
		t.Fatal(err)
	}
	if err := api.ServeService(block.service, privacy.WrapHandler("evs", &worldLb{block: block})); err != nil {
		t.Fatal(err)
	}
}

// The laptop writes a small corpus into an indexed repo. The phone warms its
// cache as an app does, then checks local result pages against the corpus oracle.
func exerciseUserFindFiles(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, phone *sdk.Sidecar,
	writer *sidecar.EvsClient, privacy *sidecartest.PrivacyCapture, queryCanary string, stock *userFind1StockRun) []*caseRepoFile {
	t.Helper()
	owner := network.Owner()
	ownerId, phoneId := owner.Sidecar().Identity().SidecarId, phone.Core().Identity().SidecarId
	repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatal(err)
	}
	repo := writer.Repo(repoId)
	ref, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
	if err != nil {
		t.Fatal(err)
	}
	key, err := owner.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil {
		t.Fatal(err)
	}
	ledger := sidecartest.NewSearchLedger()
	if err := ledger.AddRepo(&sidecartest.SearchLedgerRepo{
		RepoId: repoId, NetworkId: sidecar.Id(network.NetworkId), Kind: protocol.RepoKind_REPO_KIND_GENERAL,
		DefaultRefId: ref, Key: key, ReaderIds: []sidecar.Id{phoneId},
	}); err != nil {
		t.Fatal(err)
	}
	const warmPath = "notes/terns.md"
	documents := []struct{ path, content string }{
		{path: "notes/kingfishers.md", content: "Kingfishers on the river " + queryCanary + "\nThe first survey."},
		{path: "src/kingfishers.go", content: "// Kingfishers counted per site\npackage survey\nconst counts = 3\n"},
		{path: warmPath, content: "Terns at the inlet\nA control outside the search results."},
	}
	contents := map[string]string{}
	files := []*caseRepoFile{}
	witnessIndex := -1
	if stock != nil {
		witnessIndex = int(stock.seed % uint64(len(documents)))
	}
	var witness *sidecar.EvsFileInfo
	for index, doc := range documents {
		wrote, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: doc.path, Content: strings.NewReader(doc.content), Size: int64(len(doc.content))})
		if err != nil {
			t.Fatalf("save %s on the laptop: %v", doc.path, err)
		}
		var read bytes.Buffer
		info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: doc.path, Version: wrote.PathVersion}, &read)
		if err != nil || info == nil || info.CommitVersion != wrote.Version || info.RefId != ref ||
			info.SignerSidecarId != ownerId || read.String() != doc.content {
			t.Fatalf("verify the laptop's committed version of %s: %v", doc.path, err)
		}
		if err := ledger.Commit(&sidecartest.SearchCommit{
			RepoId: repoId, RefId: ref, RefVersion: wrote.Version, Time: info.Time, WriterId: ownerId, Indexed: true,
			Changes: []*sidecartest.SearchChange{{Path: doc.path, Version: wrote.PathVersion, Content: []byte(doc.content)}},
		}); err != nil {
			t.Fatal(err)
		}
		contents[doc.path] = doc.content
		files = append(files, &caseRepoFile{repo: repo, path: doc.path, versions: []*caseFileWrite{{deviceName: userVariantLaptop, byteCount: len(doc.content)}}})
		if index == witnessIndex {
			witness = info
		}
	}
	oracle := sidecartest.NewSearchOracle(ledger)
	scope := &sidecartest.SearchScope{
		Partitions: sidecartest.SearchScopeLatest, ReaderId: phoneId,
		NetworkIds: []sidecar.Id{sidecar.Id(network.NetworkId)},
	}
	sdkRepoId, err := sdk.IdFromBytes(repoId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	config := phone.Core().ConfigFollower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	search := phone.GetSearch()
	evs := phone.GetEvs()
	open := func(path string, version int64) *sdk.SidecarBytes {
		t.Helper()
		file := userFindRead(ctx, t, evs, sdkRepoId, path, version)
		if string(file.Data) != contents[path] || file.SignerSidecarId == nil ||
			file.SignerSidecarId.String() != ownerId.String() || (version > 0 && file.Version != version) {
			t.Fatalf("open %s from the phone: wrong content, version or signer", path)
		}
		showUserFind1(userFind1Opened, string(file.Data))
		return file
	}
	readStart := len(privacy.RequestLog(""))
	open(warmPath, 0)
	if !slices.ContainsFunc(privacy.RequestLog("")[readStart:], func(request string) bool {
		return strings.Contains(request, sidecar.EvsKeyId(repoId))
	}) {
		t.Fatal("the EVS observer saw no request for the corpus during the phone's first read")
	}
	s12SdkResult(ctx, t, "set the corpus search policy", func(callback sdk.SidecarResultCallback) {
		search.SetPolicy(sdkRepoId, sidecar.SearchPolicyOnDemand, callback)
	})
	sync := func() {
		t.Helper()
		s12SdkResult(ctx, t, "sync the phone's encrypted index", func(callback sdk.SidecarResultCallback) {
			search.RunBackgroundSync(5_000, callback)
		})
	}
	ready := func() {
		t.Helper()
		sync()
		awaitPassiveVaultT3(t, ctx, "the phone's current indexed repo", func(context.Context) (bool, error) {
			status := search.GetStatus(sdkRepoId)
			return status != nil && status.IndexOn && status.FormatSupported && status.LatestFromMillis > 0 &&
				status.Policy == sidecar.SearchPolicyOnDemand && status.Remote == sidecar.SearchRemoteOff, nil
		})
	}
	ready()
	check := func(query, oracleQuery, correction string, repoIds *sdk.IdList) []*sdk.SidecarSearchHit {
		t.Helper()
		wantedScope := *scope
		if repoIds != nil {
			wantedScope.Breadth = sidecartest.SearchBreadthRepo
			wantedScope.Repos = []*sidecartest.SearchScopeRepo{{RepoId: repoId}}
		}
		want := map[string]uint64{}
		for _, match := range oracle.Matches(oracleQuery, &wantedScope) {
			want[match.Name] = match.Version
		}
		hits := readUserFindResults(ctx, t, search, &sdk.SidecarSearchQuery{
			Text: query, Scope: sdk.SidecarSearchScopeLatest, PageSize: 1, RepoIds: repoIds, Remote: sdk.SidecarSearchRemoteOff,
		})
		if len(hits) != len(want) {
			t.Fatalf("search gave %d hits, corpus oracle wants %d", len(hits), len(want))
		}
		for _, hit := range hits {
			if hit.RepoId == nil || hit.RepoId.String() != sdkRepoId.String() || want[hit.Path] != uint64(hit.Version) ||
				hit.Version <= 0 || hit.By != "" || hit.Correction != correction ||
				(correction != "" && hit.State != sdk.SidecarSearchHitNear) {
				t.Fatalf("search returned a duplicate or unexpected corpus version for %q", hit.Path)
			}
			delete(want, hit.Path)
		}
		showUserFind1Hits(hits...)
		return hits
	}
	var hits []*sdk.SidecarSearchHit
	own := &userFindPasses{}
	for {
		listed := userFindLoggedListings(privacy.RequestLog(""))
		start := len(privacy.RequestLog(""))
		hits = check("kingfish", "kingfish", "", nil)
		first := privacy.RequestLog("")[start:]
		start += len(first)
		check(queryCanary, queryCanary, "", nil)
		second := privacy.RequestLog("")[start:]
		fell, err := own.between(listed, userFindLoggedListings(privacy.RequestLog("")))
		if err != nil {
			t.Fatalf("two cached searches: %v", err)
		}
		if len(fell) != 0 {
			// a device's own pass over the repos it follows fell beside the pair, which counts once that is over
			awaitUserFindStill(ctx, t, userFindStill, func() int { return len(privacy.RequestLog("")) })
			continue
		}
		if !slices.Equal(first, second) {
			t.Fatalf("two cached searches caused different EVS request traces (%d and %d requests)", len(first), len(second))
		}
		break
	}
	check("kingfishers", "kingfishers", "", nil)
	check("kingfihsers", "kingfishers", "kingfishers", nil)
	for _, hit := range hits {
		open(hit.Path, hit.Version)
	}
	s12SdkResult(ctx, t, "drop the phone's corpus cache", func(callback sdk.SidecarResultCallback) {
		search.DropCache(sdkRepoId, callback)
	})
	ready()
	check("kingfishers", "kingfishers", "", nil)
	if stock != nil {
		if witness == nil {
			t.Fatal("the laptop did not retain the signed corpus witness")
		}
		stock.checkCorpus(ctx, t, world, phone, repoId, witness, contents[witness.Path], func() {
			check("kingfishers", "kingfishers", "", nil)
		})
	}

	// The laptop disables its index. After both paths are observed at the new
	// head, explicitly naming the repo still matches their local filenames.
	disabled, err := repo.IndexSettings(ctx, &sidecar.EvsIndexSettingsArgs{Action: sidecar.EvsIndexOff})
	if err != nil || disabled == nil || len(disabled.Roots) != 1 || !disabled.Roots[0].Off || disabled.Roots[0].Version == 0 {
		t.Fatalf("turn off the laptop's index: %v", err)
	}
	if err := ledger.SetIndexSettings(repoId, ref, &sidecartest.SearchIndexSettings{Off: true}, time.Now()); err != nil {
		t.Fatal(err)
	}
	sync()
	for _, hit := range hits {
		open(hit.Path, 0)
	}
	status := search.GetStatus(sdkRepoId)
	if status == nil || status.IndexOn || status.Policy != sidecar.SearchPolicyOnDemand {
		t.Fatalf("the phone did not observe the signed index setting: %+v", status)
	}
	check("kingfishers", "kingfishers", "", nil)
	repoIds := sdk.NewIdList()
	repoIds.Add(sdkRepoId)
	check("kingfishers", "kingfishers", "", repoIds)
	return files
}

// A fresh read through the enrolled phone's EVS client witnesses the outage
// while the SDK can still page the corpus already held in its search cache.
func (self *userFind1StockRun) checkCorpus(ctx context.Context, t testing.TB, world *World, phone *sdk.Sidecar,
	repoId sidecar.Id, signed *sidecar.EvsFileInfo, content string, checkCached func()) {
	t.Helper()
	client := phone.Core().EvsClient()
	if client == nil {
		t.Fatal("the phone has no enrolled EVS client for the corpus probe")
	}
	repo := client.Repo(repoId)
	read := func() (*sidecar.EvsFileInfo, string, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		info, err := repo.ReadVersion(window, &sidecar.EvsReadArgs{Path: signed.Path, Version: signed.Version, Fresh: true}, &body)
		return info, body.String(), err
	}
	checkSigned := func() {
		t.Helper()
		info, body, err := read()
		if err != nil || info == nil || info.Path != signed.Path || info.RefId != signed.RefId ||
			info.Version != signed.Version || info.CommitVersion != signed.CommitVersion ||
			info.PushId != signed.PushId || info.SignerSidecarId != signed.SignerSidecarId || body != content {
			t.Fatalf("the phone did not verify the original signed corpus file %s: %v", signed.Path, err)
		}
	}
	checkSigned()
	if !self.chaos {
		return
	}
	block := world.Block(WorldBlockEvs)
	run := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the corpus's hosted EVS block: %v", err)
	}
	info, body, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || body != "" || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("the phone did not see a retryable EVS 503 with zero bytes: %v", err)
	}
	checkCached()
	if _, available := block.Status(); available || block.RunCount() != run {
		t.Fatal("EVS did not stay stopped through the read and cached search")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the corpus's hosted EVS block: %v", err)
	}
	if block.RunCount() != run+1 {
		t.Fatal("the hosted EVS block did not start exactly once")
	}
	checkSigned()
	self.cuts++
	t.Logf("FIND-1 paged the cached corpus during an EVS 503 and recovered the original signed file %s", signed.Path)
}

// Holds a page across a signed vault erasure, then opens a fresh search after
// the phone's record reader observes the erased copy. Returns the vault as a search names it: no index is built of it
// here, and a search of every repo leaves out one without an index.
func exerciseUserFindVault(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, phone *sdk.Sidecar,
	writer *sidecar.EvsClient, noteCanary string, watch bool) *sdk.IdList {
	t.Helper()
	owner, member := network.Owner(), network.MemberId()
	// The phone's app makes the member's vault by itself once it is admitted, and the laptop opens that one. A laptop that
	// didn't wait could make a second. The later of the two is deleted by its maker, and a laptop whose own vault stands is
	// its admin already.
	awaitWorldMemberVault(ctx, t, owner.Follower(), member)
	vaultId := openUserFindVault(ctx, t, owner.Sidecar(), writer, owner.Follower().Client(), member)
	// Verify the vault's configuration before checking its effect on the phone.
	config := phone.Core().ConfigFollower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatalf("the phone did not learn the new vault's configuration: %v", err)
	}
	if config.State().Repo(vaultId) == nil {
		t.Fatal("the phone did not verify the vault's creation")
	}
	if !watch {
		awaitUserFindVaultLease(ctx, t, world, phone, vaultId)
		t.Log("the phone's Record component leased the new vault before any view opened")
	}
	record, err := owner.Sidecar().Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := record.BindMemberReplica(owner.Follower().Client(), writer); err != nil {
		t.Fatal(err)
	}
	if err := record.PrepareDirectWrites(ctx); err != nil {
		t.Fatal(err)
	}
	settleUserFindRecord(ctx, t, record)
	note := func(text string) *sidecar.RecordEntryRef {
		t.Helper()
		refs, err := record.Writer().Append(&sidecar.RecordDraft{
			Kind: sidecar.RecordKindNote, Source: sidecar.RecordSourceAgent, NoSession: true,
			Body: &protocol.CoordinationBody{Text: text},
		})
		if err != nil || len(refs) != 1 || refs[0] == nil || refs[0].LogId != vaultId || refs[0].Spooled {
			t.Fatalf("file the signed vault note: %+v, %v", refs, err)
		}
		if err := record.Land(ctx, refs); err != nil {
			t.Fatal(err)
		}
		return refs[0]
	}
	const query = "marshland"
	targetText := "Marshland survey " + noteCanary
	survivorText := "Marshland at the inlet"
	target, survivor := note(targetText), note(survivorText)
	replica, err := phone.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	reader := replica.Reader()
	if watch {
		// The SDK has no bound record view for these notes.
		if err := reader.Sync(ctx, vaultId); err != nil {
			t.Fatalf("open the vault on the phone: %v", err)
		}
	}
	awaitPassiveVaultT3(t, ctx, "both vault notes in the phone's sealed replica", func(context.Context) (bool, error) {
		_, complete := reader.Streams(vaultId)
		entry, found := reader.Entry(vaultId, target.EntryId)
		control, controlFound := reader.Entry(vaultId, survivor.EntryId)
		return complete && found && controlFound && entry != nil && control != nil && entry.State == sidecar.RecordEntryLive &&
			control.State == sidecar.RecordEntryLive && entry.Leaf == target.Leaf && control.Leaf == survivor.Leaf, nil
	})
	repoId, err := sdk.IdFromBytes(vaultId.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	repos := sdk.NewIdList()
	repos.Add(repoId)
	var awaitViewChange func(*sidecar.EvsErasure)
	if watch {
		await, closeView := watchUserFindVault(ctx, t, phone, repoId, vaultId)
		defer closeView()
		awaitViewChange = await
		awaitUserFindVaultLease(ctx, t, world, phone, vaultId)
	}
	search := phone.GetSearch()
	request := &sdk.SidecarSearchQuery{Text: query, RepoIds: repos, PageSize: 1, Remote: sdk.SidecarSearchRemoteOff}
	whole := *request
	whole.PageSize = 50
	original, _, originalHandle := awaitUserFindVaultPage(ctx, t, search, &whole)
	originalHandle.Cancel()
	if !original.done || original.hits.Len() != 2 {
		t.Fatalf("search found %d hits instead of the two signed notes", original.hits.Len())
	}
	titles := []string{original.hits.Get(0).Title, original.hits.Get(1).Title}
	if !slices.Contains(titles, targetText) || !slices.Contains(titles, survivorText) {
		t.Fatal("search returned different notes from those signed by the laptop")
	}
	showUserFind1Hits(original.hits.Get(0), original.hits.Get(1))
	first, pages, handle := awaitUserFindVaultPage(ctx, t, search, request)
	defer handle.Cancel()
	if first.done || first.hits.Len() != 1 {
		t.Fatalf("the phone did not hold open the first vault page: %+v", first.progress)
	}
	erased, err := record.Eraser().Erase(ctx, &sidecar.RecordEraseArgs{
		LogId: vaultId, EntryIds: []sidecar.Id{target.EntryId}, Reason: sidecar.RecordErasureReasonPerson, Confirmed: true,
	})
	if err != nil || erased == nil || erased.ErasureId == (sidecar.Id{}) || !slices.Equal(erased.Erased, []sidecar.Id{target.EntryId}) {
		t.Fatalf("erase the target note from the laptop: %v", err)
	}
	marks, err := writer.Repo(vaultId).ReadErasures(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	position := slices.IndexFunc(marks, func(mark *sidecar.EvsErasure) bool {
		return mark != nil && mark.ErasureId == erased.ErasureId && !mark.Completion
	})
	if position < 0 {
		t.Fatal("the completed action has no signed erasure in EVS")
	}
	if awaitViewChange != nil {
		awaitViewChange(marks[position])
		if err := reader.Sync(ctx, vaultId); err != nil {
			t.Fatalf("refresh the open vault after its change: %v", err)
		}
	}
	awaitPassiveVaultT3(t, ctx, "the signed erasure at the phone", func(context.Context) (bool, error) {
		entry, found := reader.Entry(vaultId, target.EntryId)
		_, complete := reader.Streams(vaultId)
		if !complete || !found || entry == nil || entry.State != sidecar.RecordEntryErased {
			return false, nil
		}
		if len(entry.Body) != 0 || len(entry.Salt) != 0 || len(entry.Sealed) != 0 || entry.Leaf != target.Leaf {
			return false, errors.New("the erased note did not become a signed stub")
		}
		return true, nil
	})
	handle.More(1)
	stale := awaitUserFindPage(ctx, t, pages, 1)
	if !stale.done || stale.hits.Len() != 0 || stale.progress.Code != sdk.SidecarSearchCodeExpired {
		t.Fatalf("paging after erasure returned %+v with %d hits", stale.progress, stale.hits.Len())
	}
	fresh, _, freshHandle := awaitUserFindVaultPage(ctx, t, search, &whole)
	freshHandle.Cancel()
	if !fresh.done || fresh.hits.Len() != 1 {
		t.Fatalf("the reopened search did not retain only the other note (%d hits)", fresh.hits.Len())
	}
	survivingHit := fresh.hits.Get(0)
	if survivingHit.Title != survivorText || survivingHit.RepoId == nil || survivingHit.RepoId.String() != repoId.String() {
		t.Fatal("the reopened search returned a different note")
	}
	showUserFind1(userFind1Reopened, survivingHit.Title)
	return repos
}

// A new search may race an in-flight passive refresh. Reopen only the starting
// page in that case, leaving an acquired cursor for the erasure assertion.
func awaitUserFindVaultPage(ctx context.Context, t testing.TB, search *sdk.SidecarSearch, request *sdk.SidecarSearchQuery) (
	userFindPage, <-chan userFindPage, *sdk.SidecarSearchHandle,
) {
	t.Helper()
	var result userFindPage
	var pages <-chan userFindPage
	var handle *sdk.SidecarSearchHandle
	awaitPassiveVaultT3(t, ctx, "a search page at the vault's current replica", func(waitCtx context.Context) (bool, error) {
		pages, handle = startUserFindSearch(ctx, search, request)
		result = awaitUserFindPage(waitCtx, t, pages, int(request.PageSize))
		switch result.progress.Code {
		case "":
			return true, nil
		case sdk.SidecarSearchCodeExpired:
			handle.Cancel()
			return false, nil
		default:
			handle.Cancel()
			return false, fmt.Errorf("vault search returned %+v", result.progress)
		}
	})
	return result, pages, handle
}

// A device keeps the entries it makes before its person has a vault, and any newer one waits behind them for the time of
// its next try. They are filed now.
func settleUserFindRecord(ctx context.Context, t testing.TB, record *sidecar.SidecarRecord) {
	t.Helper()
	if err := s5Wait(ctx, func() error { return flushCaseRecord(ctx, record) }); err != nil {
		t.Fatalf("file the entries the device kept: %v", err)
	}
}

// The member's vault, made here where none of their devices has made one. A device files it by itself once it has
// something to write there, so two can: the earlier RepoCreate names the vault, and RecordVault deletes the other.
func openUserFindVault(ctx context.Context, t testing.TB, core *sidecar.Sidecar, evs *sidecar.EvsClient, config *sidecar.ConfigClient, memberId sidecar.Id) sidecar.Id {
	t.Helper()
	// a journal beside the device's own, whose filing may be under way
	store, err := core.LocalStore().Directory("find-vault", "record")
	if err != nil {
		t.Fatal(err)
	}
	writerId := core.Identity().SidecarId
	vault, err := sidecar.NewRecordVault(&sidecar.RecordVaultArgs{
		SidecarId: writerId, Client: evs, Store: store, Authority: &userFindVaultAuthority{config: config},
		Auth: func() sidecar.RecordAuthView { return sidecar.NewRecordAuthView(config.State()) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	vaultId, err := vault.Ensure(ctx)
	if err != nil {
		t.Fatalf("make the member's encrypted vault: %v", err)
	}
	var last error
	awaitPassiveVaultT3(t, ctx, "the device's key of the member's vault", func(ctx context.Context) (bool, error) {
		if _, err := evs.Repo(vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(writerId)); err != nil {
			if last == nil || last.Error() != err.Error() {
				t.Logf("the vault %s has no key here yet: %v", vaultId, err)
			}
			last = err
			return false, nil
		}
		return true, nil
	})
	return vaultId
}

// Says which device may make its member's vault: one the member consented to.
type userFindVaultAuthority struct {
	config *sidecar.ConfigClient
}

// See sidecar.RecordVaultAuthority.
func (self *userFindVaultAuthority) VaultCreator(sidecarId sidecar.Id, memberId sidecar.Id) bool {
	acl, err := self.config.State().Acl()
	return err == nil && acl.ConsentedFor(sidecarId, memberId)
}

// Longer than the pause between two calls of one round of an app's.
const userFindStill = 2 * time.Second

// Waits until count has stood for still: the devices' own work, which their person asked nothing of, is at rest.
func awaitUserFindStill(ctx context.Context, t testing.TB, still time.Duration, count func() int) {
	t.Helper()
	last, since := -1, time.Time{}
	awaitPassiveVaultT3(t, ctx, "the app's own requests to end", func(context.Context) (bool, error) {
		if now := count(); now != last {
			last, since = now, time.Now()
		}
		return still <= time.Since(since), nil
	})
}

// Counts only a current whole-repo lease for the enrolled phone.
func awaitUserFindVaultLease(ctx context.Context, t testing.TB, world *World, phone *sdk.Sidecar, vaultId sidecar.Id) {
	t.Helper()
	identity := phone.Core().Identity()
	awaitPassiveVaultT3(t, ctx, "the phone's whole-vault lease", func(ctx context.Context) (bool, error) {
		leases, err := evsservice.ReadLeases(ctx, world.T3().Host().Redis, vaultId)
		return slices.ContainsFunc(leases, func(lease *evsservice.EvsLease) bool {
			return lease.SidecarId == identity.SidecarId && lease.ClientId == identity.ClientId &&
				lease.EveryRef && time.Now().Before(lease.ExpiresAt)
		}), err
	})
}

// Holds the SDK view open and waits for the committed erasure's signed change.
func watchUserFindVault(ctx context.Context, t testing.TB, phone *sdk.Sidecar, repoId *sdk.Id, vaultId sidecar.Id) (func(*sidecar.EvsErasure), func()) {
	t.Helper()
	eraseRef := sidecar.EvsErasureRefId(vaultId)
	changes := make(chan *sdk.SidecarRepoChange, 8)
	// Keep the vault view open while searching. Its SDK listener leases the
	// newly created vault and receives verified changes through the exchange.
	lease := phone.GetEvs().AddRepoChangeListener(repoId, userFindVaultChangeListener(func(change *sdk.SidecarRepoChange) {
		if change.RefId != nil && change.RefId.String() == eraseRef.String() {
			select {
			case changes <- change:
			case <-ctx.Done():
			}
		}
	}))
	await := func(mark *sidecar.EvsErasure) {
		t.Helper()
		notified, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		for {
			select {
			case change := <-changes:
				if change.Version != int64(mark.Version) {
					continue
				}
				if change.Gap || change.PushId == nil || change.PushId.String() != mark.PushId.String() ||
					change.SignerSidecarId == nil || change.SignerSidecarId.String() != mark.EraserSidecarId.String() {
					t.Fatal("the SDK did not observe the laptop's signed erasure")
				}
				return
			case <-notified.Done():
				t.Fatalf("the phone did not hear the signed erasure: %v", notified.Err())
			}
		}
	}
	return await, lease.Close
}

// Observes changes to the vault while its view is open.
type userFindVaultChangeListener func(*sdk.SidecarRepoChange)

// Forwards the SDK's verified repo change to the open view.
func (self userFindVaultChangeListener) RepoChanged(change *sdk.SidecarRepoChange) {
	self(change)
}

// One presentation update: hits replace the previous update for this page.
type userFindPage struct {
	hits     *sdk.SidecarSearchHitList
	progress *sdk.SidecarSearchProgress
	done     bool
}

// Receives SDK search callbacks without keeping its delivery goroutine blocked at teardown.
type userFindListener func(*sdk.SidecarSearchHitList, *sdk.SidecarSearchProgress, bool)

// Forwards a presentation update to the reader's page stream.
func (self userFindListener) SearchPage(hits *sdk.SidecarSearchHitList, progress *sdk.SidecarSearchProgress, done bool) {
	self(hits, progress, done)
}

// Starts a phone search without requesting another page.
func startUserFindSearch(ctx context.Context, search *sdk.SidecarSearch, query *sdk.SidecarSearchQuery) (<-chan userFindPage, *sdk.SidecarSearchHandle) {
	pages := make(chan userFindPage, 32)
	handle := search.Search(query, userFindListener(func(hits *sdk.SidecarSearchHitList, progress *sdk.SidecarSearchProgress, done bool) {
		select {
		case pages <- userFindPage{hits: hits, progress: progress, done: done}:
		case <-ctx.Done():
		}
	}))
	return pages, handle
}

// A page is ready when it fills, waits for a user decision or reaches the end.
func awaitUserFindPage(ctx context.Context, t testing.TB, pages <-chan userFindPage, pageSize int) userFindPage {
	t.Helper()
	for {
		select {
		case page := <-pages:
			if page.progress == nil || page.hits == nil {
				t.Fatal("the phone omitted the current search state")
			}
			if page.done || page.hits.Len() >= pageSize || page.progress.Waiting != "" {
				return page
			}
		case <-ctx.Done():
			t.Fatalf("wait for a search page: %v", ctx.Err())
		}
	}
}

// Reads each full page and checks that the app can reach its terminal state.
func readUserFindResults(ctx context.Context, t testing.TB, search *sdk.SidecarSearch, query *sdk.SidecarSearchQuery) []*sdk.SidecarSearchHit {
	t.Helper()
	hits, last, whole := listUserFindResults(ctx, t, search, query)
	if !whole {
		t.Fatalf("search did not complete: %+v", last)
	}
	return hits
}

// Reads each full page of one search. last is what the search said beside its last page, and whole is false where that
// is how it stopped short of its end.
func listUserFindResults(ctx context.Context, t testing.TB, search *sdk.SidecarSearch, query *sdk.SidecarSearchQuery) (
	hits []*sdk.SidecarSearchHit, last *sdk.SidecarSearchProgress, whole bool) {
	t.Helper()
	pageSize := int(query.PageSize)
	if pageSize == 0 {
		pageSize = 50
	}
	pages, handle := startUserFindSearch(ctx, search, query)
	defer handle.Cancel()
	for {
		page := awaitUserFindPage(ctx, t, pages, pageSize)
		if page.progress.Code != "" || page.progress.Waiting != "" {
			return nil, page.progress, false
		}
		for index := 0; index < page.hits.Len(); index++ {
			hit := page.hits.Get(index)
			if hit == nil {
				t.Fatal("the phone returned an empty hit")
			}
			hits = append(hits, hit)
		}
		if page.done {
			return hits, page.progress, true
		}
		handle.More(query.PageSize)
	}
}
