//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// FIND-1's file index moves while a phone holds a page. An ordinary overwrite,
// not an erasure or cache drop, changes the signed state of its local search.
func TestE2eUserFind1SignedIndexMoves(t *testing.T) {
	run := newUserVariantRun(t, "FIND-1", userVariantHosted)
	requireUserSdkFixture(t)
	settings := defaultCaseCloseSettings("FIND-1")
	settings.Privacy.UnshownKindReasons["original query"] = "the laptop replaced the file before the phone opened it"
	closing := newCaseClose(t, "FIND-1", settings)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		privacy := sidecartest.NewPrivacyCapture()
		for _, name := range []string{WorldBlockEvs, WorldBlockGkm} {
			block, api := world.Block(name), world.T3().Api()
			if err := api.ServeService(block.service, nil); err != nil {
				t.Fatal(err)
			}
			if err := api.ServeService(block.service, privacy.WrapHandler(name, &worldLb{block: block})); err != nil {
				t.Fatal(err)
			}
		}

		network, err := world.AddNetwork(ctx, "dana-index-moves", 1, nil)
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
		userFindAdmitPhone(ctx, t, owner, phone)
		search.SetConditions(true, true, false)
		search.SetForeground(true)

		writer, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		awaitPassiveVaultT3(t, ctx, "the laptop's format-2 admission", func(context.Context) (bool, error) {
			return writer.Format2Admitted(), nil
		})
		if err := owner.Sidecar().BindSearchWrites(writer); err != nil {
			t.Fatal(err)
		}
		repoId, err := network.CreateSharedRepo(ctx, protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
		if err != nil {
			t.Fatal(err)
		}
		config := phone.Core().ConfigFollower().Client()
		if err := config.CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		if config.State().Repo(repoId) == nil {
			t.Fatal("the phone did not verify the signed corpus repo")
		}
		sdkRepoId, err := sdk.IdFromBytes(repoId.Bytes())
		if err != nil {
			t.Fatal(err)
		}
		repos := sdk.NewIdList()
		repos.Add(sdkRepoId)
		s12SdkResult(ctx, t, "keep file searches on the phone", func(callback sdk.SidecarResultCallback) {
			search.SetRemote(sidecar.SearchRemoteOff, callback)
		})
		s12SdkResult(ctx, t, "set the file search policy", func(callback sdk.SidecarResultCallback) {
			search.SetPolicy(sdkRepoId, sidecar.SearchPolicyOnDemand, callback)
		})

		repo := writer.Repo(repoId)
		refId, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
		if err != nil || refId == (sidecar.Id{}) {
			t.Fatalf("derive the corpus ref: %v", err)
		}
		signer := owner.Sidecar().Identity().SidecarId
		write := func(path, body string) (*sidecar.EvsFileInfo, *sidecar.EvsPin) {
			t.Helper()
			wrote, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
				Path: path, Content: strings.NewReader(body), Size: int64(len(body)),
			})
			if err != nil || wrote == nil {
				t.Fatalf("write %s on the laptop: %v", path, err)
			}
			var checked bytes.Buffer
			info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{
				Path: path, Version: wrote.PathVersion, Fresh: true,
			}, &checked)
			if err != nil || info == nil || info.Path != path || info.RefId != refId ||
				info.Version != wrote.PathVersion || info.CommitVersion != wrote.Version ||
				info.PushId != wrote.PushId || info.SignerSidecarId != signer || checked.String() != body {
				t.Fatalf("verify the laptop's signed version of %s: %v", path, err)
			}
			pin, ok, err := writer.Pins().Pin(repoId, refId)
			if err != nil || !ok || pin.Version != info.HeadVersion || pin.Version != wrote.Version {
				t.Fatalf("verify the signed corpus head for %s: %v", path, err)
			}
			return info, pin
		}
		const targetPath, controlPath = "notes/revision.md", "src/witness.go"
		oldWord := privacy.CanaryText("original query")
		newWord := privacy.CanaryText("replacement query")
		controlWord := privacy.CanaryText("unchanged query")
		commonWord := privacy.CanaryText("paged query")
		for kind, word := range map[string]string{
			"original query": oldWord, "replacement query": newWord, "unchanged query": controlWord, "paged query": commonWord,
		} {
			closing.Plant(world.T3().Net().Capture(), kind, word)
		}
		oldBody := "Original file\n" + oldWord + " " + commonWord
		newBody := "Replacement file\n" + newWord + " " + commonWord
		controlBody := "// Unchanged file\n// " + controlWord + " " + commonWord + "\npackage witness\n"
		original, _ := write(targetPath, oldBody)
		control, originalPin := write(controlPath, controlBody)

		// the version of each path that the phone opened
		read := map[string]uint64{}
		checkRead := func(path string, version int64, info *sidecar.EvsFileInfo, body string) {
			t.Helper()
			opened := userFindRead(ctx, t, evs, sdkRepoId, path, version)
			if opened.Version != int64(info.Version) || opened.CommitVersion != int64(info.CommitVersion) ||
				opened.SignerSidecarId == nil || opened.SignerSidecarId.String() != signer.String() ||
				opened.TimeMillis != info.Time.UnixMilli() || string(opened.Data) != body {
				t.Fatalf("the phone opened a different signed version of %s", info.Path)
			}
			read[info.Path] = info.Version
			showUserFind1(userFind1Opened, string(opened.Data))
		}

		// Only the control is read by the phone. The target's new word must be
		// discovered by the downloaded index, not a previous file open.
		checkRead(control.Path, int64(control.Version), control, controlBody)
		reader := phone.Core().EvsClient()
		if reader == nil {
			t.Fatal("the phone has no enrolled EVS client")
		}
		cache, err := phone.Core().SearchCache()
		if err != nil {
			t.Fatal(err)
		}
		sync := func(want *sidecar.EvsPin) *sidecar.SearchCacheRef {
			t.Helper()
			s12SdkResult(ctx, t, "sync the signed corpus index", func(callback sdk.SidecarResultCallback) {
				search.RunBackgroundSync(5_000, callback)
			})
			var held *sidecar.SearchCacheRef
			awaitPassiveVaultT3(t, ctx, "the phone's searchable index for the signed corpus head", func(context.Context) (bool, error) {
				pin, ok, err := reader.Pins().Pin(repoId, refId)
				if err != nil || !ok || pin.Version != want.Version || pin.Chain != want.Chain {
					return false, err
				}
				held, err = cache.Ref(repoId, refId)
				if err != nil || held == nil || held.RefVersion != want.Version ||
					!slices.ContainsFunc(held.Files, func(file sidecar.SearchCacheFile) bool { return file.KeysKept }) {
					return false, err
				}
				status := search.GetStatus(sdkRepoId)
				return status != nil && status.IndexOn && status.FormatSupported && status.LatestFromMillis > 0 &&
					status.Policy == sidecar.SearchPolicyOnDemand && status.Remote == sidecar.SearchRemoteOff, nil
			})
			return held
		}
		firstCache := sync(originalPin)

		request := func(term string, limit int32) *sdk.SidecarSearchQuery {
			return &sdk.SidecarSearchQuery{
				Text: term, Scope: sdk.SidecarSearchScopeLatest, PageSize: limit, RepoIds: repos,
				Remote: sdk.SidecarSearchRemoteOff,
			}
		}
		// These words occur only in the body. A phone that holds the index but
		// not that text presents possible hits until the person opens the file,
		// whose text then verifies them.
		checkHit := func(hit *sdk.SidecarSearchHit, want *sidecar.EvsFileInfo) {
			t.Helper()
			state := sdk.SidecarSearchHitPossible
			if want != nil && read[want.Path] == want.Version {
				state = sdk.SidecarSearchHitVerified
			}
			if hit == nil || hit.RepoId == nil || hit.RepoId.String() != sdkRepoId.String() ||
				hit.Path != want.Path || hit.Version != int64(want.Version) ||
				hit.State != state || hit.Partition != sdk.SidecarSearchPartitionLatest ||
				hit.By != "" || hit.Correction != "" {
				t.Fatalf("the phone did not return the exact local indexed version of %s: %+v", want.Path, hit)
			}
		}
		expect := func(term string, want *sidecar.EvsFileInfo) *sdk.SidecarSearchHit {
			t.Helper()
			hits := readUserFindResults(ctx, t, search, request(term, 1))
			if want == nil {
				if len(hits) != 0 {
					t.Fatalf("the phone returned %d hits for the term outside the current corpus", len(hits))
				}
				return nil
			}
			if len(hits) != 1 {
				t.Fatalf("the phone returned %d hits instead of the indexed %s", len(hits), want.Path)
			}
			checkHit(hits[0], want)
			showUserFind1Hits(hits...)
			return hits[0]
		}
		expect(oldWord, original)
		expect(newWord, nil)
		expect(controlWord, control)
		pages, cursor := startUserFindSearch(ctx, search, request(commonWord, 1))
		defer cursor.Cancel()
		first := awaitUserFindPage(ctx, t, pages, 1)
		if first.done || first.progress.Code != "" || first.progress.Waiting != "" || first.hits.Len() != 1 {
			t.Fatalf("the phone did not hold a page over the old signed index: %+v", first.progress)
		}
		if hit := first.hits.Get(0); hit != nil && hit.Path == targetPath {
			checkHit(hit, original)
		} else {
			checkHit(hit, control)
		}

		replacement, replacementPin := write(targetPath, newBody)
		if replacement.Version <= original.Version || replacementPin.Version <= originalPin.Version ||
			replacementPin.Chain == originalPin.Chain || replacement.PushId == original.PushId {
			t.Fatal("the overwrite did not create a new signed file and ref version")
		}
		nextCache := sync(replacementPin)
		if !slices.ContainsFunc(nextCache.Files, func(file sidecar.SearchCacheFile) bool {
			return file.KeysKept && !slices.ContainsFunc(firstCache.Files, func(old sidecar.SearchCacheFile) bool {
				return old.Key == file.Key && old.ContentSha256 == file.ContentSha256
			})
		}) {
			t.Fatal("the phone verified a newer ref without holding a changed encrypted index file")
		}

		cursor.More(1)
		expired := awaitUserFindPage(ctx, t, pages, 1)
		if !expired.done || expired.hits.Len() != 0 || expired.progress.Code != sdk.SidecarSearchCodeExpired {
			t.Fatalf("the old page survived the signed index change: %+v with %d hits", expired.progress, expired.hits.Len())
		}
		expect(oldWord, nil)
		newHit := expect(newWord, replacement)
		controlHit := expect(controlWord, control)
		checkRead(newHit.Path, newHit.Version, replacement, newBody)
		checkRead(controlHit.Path, controlHit.Version, control, controlBody)
		listed := readUserFindResults(ctx, t, search, request(commonWord, 1))
		if len(listed) != 2 {
			t.Fatalf("the latest index paged %d hits, want the two signed files", len(listed))
		}
		if listed[0].Path == controlPath {
			listed[0], listed[1] = listed[1], listed[0]
		}
		checkHit(listed[0], replacement)
		checkHit(listed[1], control)

		// the phone's own index answers with evs away
		loseUserFindEvs(t, world, run, func() { expect(newWord, replacement) })

		// Enrollment (GKM ReaderKey) and the repo's signed reads (EVS) exercised
		// the actual observers. Their heads include all HTTP header fields.
		traffic := privacy.RequestLog("")
		for _, origin := range []string{WorldBlockEvs, WorldBlockGkm} {
			if !slices.ContainsFunc(traffic, func(request string) bool { return strings.HasPrefix(request, origin+" ") }) {
				t.Fatalf("the %s origin observer saw no authenticated fixture work", origin)
			}
		}
		for _, finding := range privacy.Scan() {
			t.Error(finding)
		}
		t.Logf("the enrolled phone moved from signed index v%d to v%d, expired its old page and opened the exact new and unchanged files",
			originalPin.Version, replacementPin.Version)
		closing.Screens().Says(userVariantPhone, userFind1Opened, "Replacement file", "// Unchanged file")
		closing.Screens().Says(userVariantPhone, userFind1Hits, targetPath, controlPath)
		finishUserFindPhone(ctx, t, closing, network, phone, []*caseRepoFile{
			{repo: repo, path: targetPath, versions: []*caseFileWrite{
				{deviceName: userVariantLaptop, byteCount: len(oldBody)}, {deviceName: userVariantLaptop, byteCount: len(newBody)},
			}},
			{repo: repo, path: controlPath, versions: []*caseFileWrite{{deviceName: userVariantLaptop, byteCount: len(controlBody)}}},
		}, "repo_create by laptop", "repo_grant by laptop")
		run.Complete()
	})
}
