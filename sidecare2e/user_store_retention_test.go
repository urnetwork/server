//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/evsservice/dropverify"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

const userStoreRetentionFormat = "  format2: {enabled: true, percent: 100, purge: observe, drop: on}"

// STORE-4's hosted administrator workflow over the actual EVS block and
// stores. The isolated maintenance worker advances through the waiting window.
func TestE2eUserStore4HostedRetention(t *testing.T) {
	runUserStoreRetention(t, false, nil)
}

// Verifies the agent's read-only preview before the person signs the drop.
func TestE2eUserStore4(t *testing.T) {
	qualification := readUserStore4Qualification(t)
	if qualification != nil {
		t.Cleanup(func() { qualification.report(t) })
	}
	runUserStoreRetention(t, true, qualification)
}

// Shares the administrator's retention and erasure workflow across the two selectors.
func runUserStoreRetention(t *testing.T, withMcpPreview bool, qualification *userStore4Qualification) {
	closing := newCaseClose(t, "STORE-4", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.SidecarYamlLines = slices.DeleteFunc(settings.SidecarYamlLines, func(line string) bool {
				return strings.HasPrefix(line, "  format2:")
			})
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, userStoreRetentionFormat,
				"  file_clusters:", "    seg-1:", "      hdd_capacity_ops: 1000")
		})
		defer world.Close()
		defer space.Close()
		network := userStoreNetwork(ctx, t, world, 1)
		owner := network.Owner()
		admin := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer admin.close(t)
		userFindAdmitPhone(ctx, t, owner, admin.app)
		peer := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer peer.close(t)
		userFindAdmitPhone(ctx, t, owner, peer.app)
		adminEvs, peerEvs := admin.app.GetEvs(), peer.app.GetEvs()
		appId := userStoreCreateRepo(ctx, t, network, adminEvs, "Retention fixture")
		repoId, err := sidecar.ParseId(appId.String())
		if err != nil {
			t.Fatal(err)
		}
		ownerIdentity := owner.Sidecar().Identity().SidecarId
		if _, err := network.FileStatement(ctx, owner, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
			RepoId: repoId.Bytes(), SidecarId: ownerIdentity.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
		}); err != nil {
			t.Fatalf("authorize the second repo admin: %v", err)
		}
		var mcpPolicyPin *bridge.AuthPin
		if withMcpPreview {
			// The implicit policy lets every member administer general repos.
			// Use the repo's signed admin assignments and writer grant here.
			mcpPolicyPin, err = world.SaveAclPolicy(ctx, network, owner, `{"grants":[]}`)
			if err != nil || mcpPolicyPin == nil {
				t.Fatalf("confirm the fixture's explicit repo policy: %v", err)
			}
		}
		userStoreCatchUp(ctx, t, admin)
		userStoreCatchUp(ctx, t, peer)
		ownerClient, err := owner.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, owner, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		adminClient, peerClient := admin.app.Core().EvsClient(), peer.app.Core().EvsClient()
		awaitPassiveVaultT3(t, ctx, "the retention devices' Format 2 admission", func(context.Context) (bool, error) {
			return ownerClient.Format2Admitted() && adminClient.Format2Admitted() && peerClient.Format2Admitted(), nil
		})
		ownerRepo, adminRepo, peerRepo := ownerClient.Repo(repoId), adminClient.Repo(repoId), peerClient.Repo(repoId)
		worker, err := newEvsConcurrencyWorker(world)
		if err != nil {
			t.Fatal(err)
		}
		defer worker.close()
		budget, stopBudget := userStoreRetentionBudget(ctx, t, worker.host)
		defer stopBudget()
		clusterId, err := worker.repoClusterId(ctx, repoId)
		if err != nil {
			t.Fatal(err)
		}
		archivePaths := []string{"archive/first.bin", "archive/second.bin"}
		var archived []userStoreRetentionVersion
		for index, path := range archivePaths {
			for revision := range 2 {
				archived = append(archived, userStoreRetentionWrite(ctx, t, ownerRepo, path, byte(1+index*2+revision), 128*1024))
			}
		}
		segments := userStoreRetentionSegments(ctx, t, worker.host, repoId)
		if len(segments) == 0 {
			t.Fatal("the archive histories contain no stored segments")
		}
		var retained []userStoreRetentionVersion
		for revision := range 2 {
			retained = append(retained, userStoreRetentionWrite(ctx, t, ownerRepo, "keep/outline.bin", byte(20+revision), 128*1024))
		}
		for _, version := range slices.Concat(archived, retained) {
			userStoreRetentionRead(ctx, t, peerRepo, version, ownerIdentity)
		}

		var checkMcpPreview func(*sdk.SidecarDropPreview)
		if withMcpPreview {
			checkMcpPreview = func(appPreview *sdk.SidecarDropPreview) {
				checkUserStoreRetentionMcpPreview(ctx, t, worker, clusterId, repoId, mcpPolicyPin,
					owner, ownerClient, peer.app.Core(), peerClient, appPreview, slices.Concat(archived, retained))
			}
		}
		preview, cancelPreview := userStoreRetentionPreviews(ctx, t, worker, adminRepo, adminEvs, appId, repoId, retained[0].path, checkMcpPreview)
		paths := make([]string, 0, len(preview.Lineages))
		for _, lineage := range preview.Lineages {
			paths = append(paths, lineage.Path)
			if lineage.DropPath.GetCount() != 2 || lineage.Listed.Count() != 2 {
				t.Fatalf("previewed lineage %s listed %d versions and %d entry hashes", lineage.Path, lineage.DropPath.GetCount(), lineage.Listed.Count())
			}
			history, err := peerRepo.History(ctx, &sidecar.EvsReadArgs{Path: lineage.Path, Fresh: true})
			if err != nil || history == nil || len(history.Versions) != 2 {
				t.Fatalf("read the peer's original history for %s: %+v, %v", lineage.Path, history, err)
			}
			expected := [][]byte{history.Versions[0].EntrySha256, history.Versions[1].EntrySha256}
			slices.SortFunc(expected, bytes.Compare)
			listed, err := lineage.Listed.Values()
			if err != nil || !slices.EqualFunc(listed, expected, bytes.Equal) {
				t.Fatalf("the preview's entry hashes differ from the peer's verified history for %s: %v", lineage.Path, err)
			}
		}
		slices.Sort(paths)
		if !slices.Equal(paths, archivePaths) || preview.VersionCount != uint64(len(archived)) || len(preview.Batches) != 1 {
			t.Fatalf("archive preview named %v and %d versions in %d batches", paths, preview.VersionCount, len(preview.Batches))
		}
		segmentBytes := uint64(0)
		for _, size := range segments {
			segmentBytes += uint64(size)
		}
		if preview.FreedBytes+preview.YoungBytes != segmentBytes || preview.SharedBytes != 0 || preview.PackedBytes != 0 {
			t.Fatalf("preview counts %d reclaimable, %d young, %d shared and %d packed bytes for %d archive segment bytes",
				preview.FreedBytes, preview.YoungBytes, preview.SharedBytes, preview.PackedBytes, segmentBytes)
		}
		t.Logf("recursive preview verified two lineages, four versions and %d reclaimable segment bytes", segmentBytes)
		archivePreviewId, err := sdk.IdFromBytes(preview.PreviewId)
		if err != nil {
			t.Fatal(err)
		}
		requestDrop := func(evs *sdk.SidecarEvs, previewId *sdk.Id, path string) *sdk.SidecarResult {
			t.Helper()
			callback, result := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
			evs.DropHistory(appId, previewId, path, false, callback)
			return userStoreAwait(ctx, t, "confirm drop", result)
		}
		if result := requestDrop(adminEvs, archivePreviewId, "keep"); result == nil || result.Ok || result.Code != "EVS_DROP_CONFIRM" || result.Value != "" {
			t.Fatalf("mismatched confirmation returned %+v", result)
		}
		collectId := userStoreRetentionDropId(t, requestDrop(adminEvs, archivePreviewId, sidecar.EvsDropConfirmText(preview)))
		cancelId := userStoreRetentionDropId(t, requestDrop(adminEvs, cancelPreview.PreviewId, cancelPreview.ConfirmPath))
		pending := userStoreRetentionDrop(ctx, t, adminEvs, appId, collectId, "pending")
		cancelPending := userStoreRetentionDrop(ctx, t, adminEvs, appId, cancelId, "pending")
		cutoff := time.UnixMilli(pending.NotBeforeMillis)
		if !time.Now().Add(time.Minute).Before(cutoff) || !time.Now().Add(time.Minute).Before(time.UnixMilli(cancelPending.NotBeforeMillis)) {
			t.Fatal("the approved drops did not leave a cancellation window")
		}
		// evs serves a repo's drops from a table it caches for five seconds (DESIGN-DETAILS 10.2.9's step 0), and the
		// preview above may have read it empty, so another device meets the week-long window up to that much late
		userRecoveryWait(ctx, t, "the reader to meet the pending drop", func() (bool, error) {
			return userStoreRetentionRead(ctx, t, peerRepo, archived[0], ownerIdentity).Drop != nil, nil
		})
		for _, version := range archived {
			info := userStoreRetentionRead(ctx, t, peerRepo, version, ownerIdentity)
			if info.Drop == nil || info.Drop.DropId != collectId || !info.Drop.NotBefore.Equal(cutoff) {
				t.Fatal("the reader did not verify the version's pending drop")
			}
		}
		cancelCallback, cancelResult := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		peerEvs.CancelDrop(appId, cancelPending.DropId, cancelCallback)
		if result := userStoreAwait(ctx, t, "a reader attempts to cancel a drop", cancelResult); result == nil || result.Ok || result.Code != "EVS_DROP_REFUSED" {
			t.Fatalf("a reader without repo admin rights returned %+v", result)
		}
		if result, err := ownerRepo.CancelDrop(ctx, &sidecar.EvsCancelDropArgs{DropId: cancelId}); err != nil || result == nil || result.DropId != cancelId || result.DropVersion != uint64(cancelPending.Version) {
			t.Fatalf("the second repo admin cancels the pending drop: %+v, %v", result, err)
		}
		userStoreRetentionDrop(ctx, t, adminEvs, appId, cancelId, "cancelled")
		var cancelledRead *sidecar.EvsFileInfo
		for _, version := range retained {
			cancelledRead = userStoreRetentionRead(ctx, t, peerRepo, version, ownerIdentity)
			if cancelledRead.Drop != nil {
				t.Fatal("the cancelled history still has a drop attached")
			}
		}
		t.Log("the independent reader verified both versions after the second administrator cancelled their drop")
		qualification.read(ctx, t, world, store4AfterCancellation, peerRepo, retained[len(retained)-1], cancelledRead)
		// A writer advances an unrelated path during the pending drop.
		outside := userStoreRetentionWrite(ctx, t, ownerRepo, "live/update.bin", 40, 128*1024)
		userStoreRetentionCollect(ctx, t, world, network, worker, budget, repoId, clusterId, collectId, cutoff, segments, nil)
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatalf("reopen EVS on the collected history: %v", err)
		}
		collected := userStoreRetentionDrop(ctx, t, peerEvs, appId, collectId, "done")
		if collected.FreedBytes != int64(segmentBytes) {
			t.Fatalf("the drop reports %d freed bytes, want %d", collected.FreedBytes, segmentBytes)
		}
		userStoreRetentionDrop(ctx, t, peerEvs, appId, cancelId, "cancelled")
		for _, version := range archived {
			for _, repo := range []*sidecar.EvsRepo{adminRepo, peerRepo} {
				var body bytes.Buffer
				_, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: version.path, Version: version.written.PathVersion, Fresh: true}, &body)
				var dropped *sidecar.EvsDroppedError
				if !errors.As(err, &dropped) || dropped.Drop.DropId != collectId || body.Len() != 0 {
					t.Fatalf("read of collected %s version %d returned %d bytes and %v", version.path, version.written.PathVersion, body.Len(), err)
				}
			}
		}
		for _, version := range retained {
			userStoreRetentionRead(ctx, t, peerRepo, version, ownerIdentity)
		}
		outsideRead := userStoreRetentionRead(ctx, t, peerRepo, outside, ownerIdentity)
		for _, version := range []userStoreRetentionVersion{archived[1], archived[3]} {
			var body bytes.Buffer
			info, err := peerRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: version.path, Fresh: true}, &body)
			if err != nil || info == nil || info.Version <= version.written.PathVersion || !bytes.Equal(body.Bytes(), version.body) {
				t.Fatalf("the kept head of %s: %+v, %v", version.path, info, err)
			}
		}
		t.Log("the independent reader verified the collected versions were refused, the unrelated write was retained and the archive heads still opened")
		qualification.read(ctx, t, world, store4AfterCollection, peerRepo, outside, outsideRead)
		userStoreRetentionErase(ctx, t, world, network, ownerClient, peer, worker, qualification)
		qualification.verifyRuns(t, world)

		screens := closing.Screens()
		for _, drop := range []*sdk.SidecarDrop{collected, userStoreRetentionDrop(ctx, t, peerEvs, appId, cancelId, "cancelled")} {
			what := "drop " + drop.State
			screens.Showed("peer", what, fmt.Sprintf("%s: %d bytes freed", drop.State, drop.FreedBytes))
		}
		screens.Says("peer", "drop done", "done", fmt.Sprint(segmentBytes))
		screens.Says("peer", "drop cancelled", "cancelled: 0 bytes")
		screens.Showed("admin", "drop preview", strings.Join(paths, "\n"))
		screens.Says("admin", "drop preview", archivePaths...)
		kept := retained[len(retained)-1]
		screens.Reads("peer", "kept file", func(ctx context.Context) (string, error) {
			var content strings.Builder
			_, err := peerRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: kept.path, Fresh: true}, &content)
			return content.String(), err
		})
		screens.Says("peer", "kept file", string(kept.body))
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "dropped file's path", archivePaths[0])
		closing.Plant(capture, "kept file", string(kept.body[:64]))
		written := &caseFileWrite{"first device", 128 * 1024}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: owner.Follower().Client(),
			deviceNames: map[sidecar.Id]string{
				ownerIdentity: "first device", admin.app.Core().Identity().SidecarId: "admin", peer.app.Core().Identity().SidecarId: "peer",
			},
			files: []*caseRepoFile{
				// an approved drop signs the kept head again (D-EVS-63), and its cancel leaves that version standing
				{repo: peerRepo, path: retained[0].path, versions: []*caseFileWrite{written, written, {deviceName: "admin"}}},
				{repo: peerRepo, path: outside.path, versions: []*caseFileWrite{written}},
			},
			// the last two are the repo whose keys the case erases
			statements: []string{
				"sidecar_admit by first device", "sidecar_admit by first device", "repo_create by admin", "repo_grant by first device",
				"repo_admin by first device", "repo_create by first device", "repo_grant by first device",
			},
		})
		closing.finish(ctx, t)
	})
}

const (
	store4AfterCancellation = "after-cancellation"
	store4AfterCollection   = "after-collection"
	store4AfterErasure      = "after-erasure"
)

type userStore4Qualification struct {
	seed       string
	checkpoint string
	chaos      bool
	verified   bool
	faults     int
}

func readUserStore4Qualification(t *testing.T) *userStore4Qualification {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "hosted" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("STORE-4 scheduling requires the hosted stack variant, an explicit chaos mode and a canonical decimal seed")
	}
	checkpoints := [...]string{store4AfterCancellation, store4AfterCollection, store4AfterErasure}
	return &userStore4Qualification{seed: seedText, checkpoint: checkpoints[seed%uint64(len(checkpoints))], chaos: chaos == "1"}
}

// The already admitted peer reads the same immutable version through hosted EVS on both sides of the outage.
func (qualification *userStore4Qualification) read(ctx context.Context, t testing.TB, world *World, checkpoint string,
	repo *sidecar.EvsRepo, version userStoreRetentionVersion, before *sidecar.EvsFileInfo,
) {
	t.Helper()
	if qualification == nil || qualification.checkpoint != checkpoint {
		return
	}
	if qualification.verified || before == nil || before.RefId == (sidecar.Id{}) || before.Path != version.path ||
		before.CommitVersion != version.written.Version || before.Drop != nil {
		t.Fatalf("STORE-4 %s did not select one committed, retained version from the peer's signed read", checkpoint)
	}
	pins := repo.Client().Pins()
	original, pinned, err := pins.Pin(repo.RepoId(), before.RefId)
	if err != nil || !pinned || original == nil || original.Version != before.HeadVersion || original.Chain == ([sha256.Size]byte{}) {
		t.Fatalf("STORE-4 %s the peer did not pin the original signed head: %v", checkpoint, err)
	}
	t.Logf("STORE-4 %s the enrolled peer verified signed path version %d at ref head %d", checkpoint, before.Version, before.HeadVersion)
	if !qualification.chaos {
		qualification.verified = true
		return
	}
	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if evs == nil || gkm == nil || gkm.RunCount() != 1 {
		t.Fatal("STORE-4 requires the private EVS block and the original GKM run")
	}
	runs := evs.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop private EVS for %s: %v", checkpoint, err)
	}
	args := &sidecar.EvsReadArgs{Path: version.path, RefId: &before.RefId, Version: before.Version, Fresh: true, MaxByteCount: int64(len(version.body))}
	var body bytes.Buffer
	readCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	file, err := repo.ReadVersion(readCtx, args, &body)
	cancel()
	unavailable, ok := sidecar.EvsErrorOf(err)
	if file != nil || body.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
		t.Fatalf("STORE-4 %s expected a retryable EVS 503 with zero file bytes, received %d bytes: %v", checkpoint, body.Len(), err)
	}
	if _, available := evs.Status(); available || evs.RunCount() != runs {
		t.Fatalf("STORE-4 private EVS was not still stopped during %s", checkpoint)
	}
	if _, available := gkm.Status(); !available || gkm.RunCount() != 1 {
		t.Fatalf("STORE-4 private GKM did not stay available during %s", checkpoint)
	}
	t.Logf("STORE-4 %s the enrolled peer witnessed one retryable private EVS 503 with zero file bytes", checkpoint)
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart private EVS on the existing stores after %s: %v", checkpoint, err)
	}
	if evs.RunCount() != runs+1 || gkm.RunCount() != 1 {
		t.Fatalf("STORE-4 expected exactly one additional EVS run at %s and the original GKM run", checkpoint)
	}
	readCtx, cancel = context.WithTimeout(ctx, 20*time.Second)
	after, err := repo.ReadVersion(readCtx, args, &body)
	cancel()
	if err != nil || after == nil || after.RefId != before.RefId || after.Version != before.Version || after.Path != before.Path ||
		after.CommitVersion != before.CommitVersion || after.PushId != before.PushId || after.SignerSidecarId != before.SignerSidecarId ||
		after.ClientId != before.ClientId || after.HeadVersion != before.HeadVersion || after.GitOid != before.GitOid || after.Drop != nil ||
		!bytes.Equal(body.Bytes(), version.body) {
		t.Fatalf("STORE-4 %s the peer did not recover the same signed retained version: %v", checkpoint, err)
	}
	recovered, pinned, err := pins.Pin(repo.RepoId(), after.RefId)
	if err != nil || !pinned || recovered == nil || recovered.Version != original.Version || recovered.Chain != original.Chain {
		t.Fatalf("STORE-4 %s the peer did not recover the original signed ref chain: %v", checkpoint, err)
	}
	qualification.faults++
	qualification.verified = true
	t.Logf("STORE-4 %s the enrolled peer recovered signed path version %d at the same ref head %d", checkpoint, after.Version, after.HeadVersion)
}

func (qualification *userStore4Qualification) verifyRuns(t testing.TB, world *World) {
	t.Helper()
	if qualification == nil {
		return
	}
	evsRuns, gkmRuns := world.Block(WorldBlockEvs).RunCount(), world.Block(WorldBlockGkm).RunCount()
	if evsRuns != 2+qualification.faults || gkmRuns != 1 {
		t.Fatalf("STORE-4 got %d EVS runs and %d GKM runs after the original collection restart and %d added outages", evsRuns, gkmRuns, qualification.faults)
	}
	t.Logf("STORE-4 completed the prescribed post-collection EVS restart and %d added EVS outages", qualification.faults)
}

func (qualification *userStore4Qualification) report(t *testing.T) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantFaults := 0
	if qualification.chaos {
		wantFaults = 1
	}
	if !qualification.verified || qualification.faults != wantFaults {
		t.Fatalf("STORE-4 verified=%t with %d added EVS outages, want %d", qualification.verified, qualification.faults, wantFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"STORE-4","leg":"stack","variant":"hosted","seed":%q,"chaos":%t,"faults":%d}`,
		qualification.seed, qualification.chaos, qualification.faults)
}

type userStoreRetentionVersion struct {
	path    string
	body    []byte
	written *sidecar.EvsWriteResult
}

func userStoreRetentionWrite(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, path string, seed byte, size int) userStoreRetentionVersion {
	t.Helper()
	body := make([]byte, size)
	if _, err := rand.NewChaCha8([32]byte{seed}).Read(body); err != nil {
		t.Fatal(err)
	}
	written, err := repo.Write(ctx, &sidecar.EvsWriteArgs{Path: path, Content: bytes.NewReader(body), Size: int64(size), Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true})
	if err != nil || written == nil {
		t.Fatalf("write %s: %+v, %v", path, written, err)
	}
	return userStoreRetentionVersion{path: path, body: body, written: written}
}

func userStoreRetentionRead(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, version userStoreRetentionVersion, signer sidecar.Id) *sidecar.EvsFileInfo {
	t.Helper()
	var body bytes.Buffer
	info, err := repo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: version.path, Version: version.written.PathVersion, Fresh: true}, &body)
	if err != nil || info == nil || info.PushId != version.written.PushId || info.Version != version.written.PathVersion || info.SignerSidecarId != signer || !bytes.Equal(version.body, body.Bytes()) {
		t.Fatalf("read %s's acknowledged version %d: %+v, %v", version.path, version.written.PathVersion, info, err)
	}
	return info
}

// Keeps the real dry-run worker available for the app and the optional MCP comparison.
func userStoreRetentionPreviews(ctx context.Context, t testing.TB, worker *evsConcurrencyWorker, repo *sidecar.EvsRepo, evs *sdk.SidecarEvs,
	appId *sdk.Id, repoId sidecar.Id, cancelPath string, checkMcpPreview func(*sdk.SidecarDropPreview),
) (*sidecar.EvsDropPreview, *sdk.SidecarDropPreview) {
	t.Helper()
	done := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		_, err := worker.runDryRuns(ctx, repoId, 50*time.Millisecond, done)
		finished <- err
	}()
	defer func() {
		close(done)
		if err := <-finished; err != nil {
			t.Errorf("run the EVS dry runs: %v", err)
		}
	}()
	preview, err := repo.DropHistoryPreview(ctx, &sidecar.EvsDropPreviewArgs{Paths: []string{"archive"}, Recursive: true})
	if err != nil {
		t.Fatalf("preview the archive folder: %v", err)
	}
	callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarDropPreview](ctx)
	evs.DropHistoryPreview(appId, cancelPath, false, callback)
	cancelPreview := userStoreAwait(ctx, t, "preview the history to keep", reply)
	if cancelPreview == nil || !cancelPreview.Ok || !cancelPreview.ListMatch || cancelPreview.PreviewId == nil || cancelPreview.ConfirmPath != cancelPath ||
		cancelPreview.VersionCount != 2 || cancelPreview.Lineages == nil || cancelPreview.Lineages.Len() != 1 || cancelPreview.Lineages.Get(0).Path != cancelPath {
		t.Fatalf("app preview of %s: %+v", cancelPath, cancelPreview)
	}
	if checkMcpPreview != nil {
		checkMcpPreview(cancelPreview)
	}
	return preview, cancelPreview
}

func userStoreRetentionDropId(t testing.TB, result *sdk.SidecarResult) sidecar.Id {
	t.Helper()
	if result == nil || !result.Ok {
		t.Fatalf("sign the reviewed drop: %+v", result)
	}
	id, err := sidecar.ParseId(result.Value)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func userStoreRetentionDrop(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repoId *sdk.Id, dropId sidecar.Id, state string) *sdk.SidecarDrop {
	t.Helper()
	var found *sdk.SidecarDrop
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the app's %s drop %s", state, dropId), func(ctx context.Context) (bool, error) {
		callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarDrops](ctx)
		evs.Drops(repoId, callback)
		drops := userStoreAwait(ctx, t, "read drops", reply)
		if drops == nil || !drops.Ok || drops.Drops == nil {
			return false, fmt.Errorf("read drops: %+v", drops)
		}
		for index := range drops.Drops.Len() {
			drop := drops.Drops.Get(index)
			if drop.DropId != nil && drop.DropId.String() == dropId.String() && drop.State == state {
				found = drop
				return true, nil
			}
		}
		return false, nil
	})
	return found
}

// The worker's eligibility clock can move between runs. Its timers keep real
// time so scan pacing and lease waits still run through the shipped jobs.
type userStoreRetentionClock struct {
	sidecar.RealClock
	offset time.Duration
}

func (self userStoreRetentionClock) Now() time.Time {
	return self.RealClock.Now().Add(self.offset)
}

type userStoreRetentionCounters struct{}

func (userStoreRetentionCounters) ReadDriveCounters(context.Context, string) (*evsservice.DriveCounterReading, error) {
	return &evsservice.DriveCounterReading{Drives: []*evsservice.DriveCounter{{DriveId: "private-fixture"}}}, nil
}

func userStoreRetentionBudget(parent context.Context, t testing.TB, host *sidecar.ServiceHost) (sidecar.WriteBudget, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	settings := evsservice.DefaultBudgetLoopSettings()
	settings.Budget.Interval = 500 * time.Millisecond
	budget, err := evsservice.NewWriteBudget(ctx, host, nil, settings.Budget)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	var loops sync.WaitGroup
	close := func() {
		cancel()
		budget.Close()
		loops.Wait()
	}
	for _, clusterId := range host.Blobs.MetadataClusterIds() {
		loop, err := evsservice.NewBudgetLoop(host, clusterId, userStoreRetentionCounters{}, nil, settings)
		if err != nil {
			close()
			t.Fatal(err)
		}
		loops.Go(func() { loop.Run(ctx) })
	}
	segmentCluster, err := host.Blobs.SegmentCluster()
	if err != nil {
		close()
		t.Fatal(err)
	}
	hdd, err := evsservice.NewHddLoop(host, segmentCluster.ClusterId(), userStoreRetentionCounters{}, nil, nil)
	if err != nil {
		close()
		t.Fatal(err)
	}
	loops.Go(func() { hdd.Run(ctx) })
	return budget, close
}

// The private MinIO fixture has no hardware settle certification. Give the
// worker that attestation while leaving its object operations on the real store.
type userStoreRetentionBlobs struct{ sidecar.BlobStore }
type userStoreRetentionCluster struct{ sidecar.BlobCluster }

func (userStoreRetentionCluster) SettlePassed() bool { return true }

func (self userStoreRetentionBlobs) Cluster(id string) (sidecar.BlobCluster, error) {
	return userStoreRetentionAttested(self.BlobStore.Cluster(id))
}

func (self userStoreRetentionBlobs) FirstCluster() (sidecar.BlobCluster, error) {
	return userStoreRetentionAttested(self.BlobStore.FirstCluster())
}

func (self userStoreRetentionBlobs) SegmentCluster() (sidecar.BlobCluster, error) {
	return userStoreRetentionAttested(self.BlobStore.SegmentCluster())
}

func userStoreRetentionAttested(cluster sidecar.BlobCluster, err error) (sidecar.BlobCluster, error) {
	if err != nil {
		return nil, err
	}
	return userStoreRetentionCluster{cluster}, nil
}

// Dispatch the same independent verifier as taskworker.
type userStoreRetentionVerifier struct{}

func (userStoreRetentionVerifier) Verify(ctx context.Context, request *evsservice.DropVerifyRequest) (*evsservice.DropVerifyResult, error) {
	drops := make([]*dropverify.Drop, 0, len(request.Drops))
	for _, drop := range request.Drops {
		drops = append(drops, &dropverify.Drop{DropId: drop.DropId, RefId: drop.RefId, Version: drop.Version})
	}
	result, err := dropverify.Verify(ctx, &dropverify.Request{
		Cluster: request.Cluster, SegmentCluster: request.SegmentCluster, RepoId: request.RepoId, JobId: request.JobId,
		Round: request.Round, Marked: request.Marked, Since: request.Since, Drops: drops,
		Executed: request.Liveness.Executed, LockStanding: request.LockStanding, Pace: request.Pace,
	})
	if err != nil {
		return nil, err
	}
	lateMarks := make([]evsservice.DropScanId, 0, len(result.LateMarks))
	for _, id := range result.LateMarks {
		lateMarks = append(lateMarks, evsservice.DropScanId{Id: id.Id, Kind: evsservice.DropIdKind(id.Kind)})
	}
	return &evsservice.DropVerifyResult{Snapshot: result.Snapshot, Disagree: result.Disagree, Detail: result.Detail,
		LateMarks: lateMarks, Cancelled: result.Cancelled, Locked: result.Locked, ScanByteCount: result.ScanByteCount}, nil
}

// The hold the retention job meets: how it is placed, what ends it, which may run twice, and what a case looks at while
// the job defers to it, nil for nothing.
type userStoreRetentionHold struct {
	place func(ctx context.Context) (release func(ctx context.Context) error, err error)
	held  func(ctx context.Context)
}

// Runs the repo's retention job over the drop's clock: it waits for the window, defers to a hold and collects the
// drop's segments once the hold ended. Without a hold of the caller's it places one of the harness's own.
func userStoreRetentionCollect(parent context.Context, t testing.TB, world *World, network *WorldNetwork, worker *evsConcurrencyWorker, budget sidecar.WriteBudget, repoId sidecar.Id, clusterId string, dropId sidecar.Id, cutoff time.Time, archived map[string]int64, hold *userStoreRetentionHold) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 2*time.Minute)
	defer cancel()
	gate, closeGate, err := world.T3().AddGate("store-retention")
	if err != nil {
		t.Fatal(err)
	}
	defer closeGate()
	locks := evsservice.NewAclDropLocks(gate)
	awaitPassiveVaultT3(t, ctx, "the retention worker's verified repo policy", func(context.Context) (bool, error) {
		locked, answer := locks.LockStanding(sidecar.Id(network.NetworkId), repoId)
		return !locked && answer == evsservice.EvsAuthAllowed, nil
	})
	// Evacuate the activity batches after they age, before the drops are due.
	host := *worker.host
	host.Clock = userStoreRetentionClock{offset: 52 * time.Hour}
	host.Budget = budget
	host.Blobs = userStoreRetentionBlobs{host.Blobs}
	format2 := evsservice.NewFormat2Gate(&host)
	if format2.DropMode() != sidecar.Format2On {
		t.Fatal("the private retention worker did not see the drop gate")
	}
	settings := evsservice.DefaultEvsSettings()
	evacuate := func(at time.Time) *evsservice.EvacuationResult {
		t.Helper()
		runHost := host
		runHost.Clock = userStoreRetentionClock{offset: time.Until(at)}
		table, err := evsservice.NewDropTable(&runHost, evsservice.NewBudgetedBlobs(host.Blobs), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		evacuator, err := evsservice.NewEvacuator(&runHost, &evsservice.EvacuatorDeps{EvsSettings: settings, Format2: format2, Drops: table})
		if err != nil {
			t.Fatal(err)
		}
		result, err := evacuator.Run(ctx, clusterId)
		if err != nil || result == nil {
			t.Fatalf("evacuate the aged activity batches: %+v, %v", result, err)
		}
		return result
	}
	if result := evacuate(host.Clock.Now()); result.BatchDeletedCount == 0 {
		t.Fatalf("the evacuation moved no aged activity batch: %+v", result)
	}
	t.Log("evacuated the aged activity batches before the pending drop's cutoff")
	if hold == nil {
		hold = &userStoreRetentionHold{place: func(ctx context.Context) (func(context.Context) error, error) {
			placed, err := placeEvsConcurrencyHold(ctx, world, network.NetworkId, []sidecar.Id{repoId}, 14*24*time.Hour)
			if err != nil {
				return nil, err
			}
			return placed.release, nil
		}}
	}
	release, err := hold.place(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
		defer cancel()
		if err := release(cleanup); err != nil {
			t.Errorf("release the fixture's hold: %v", err)
		}
	}()
	run := func(at time.Time) *evsservice.DropJobResult {
		t.Helper()
		runHost := host
		runHost.Clock = userStoreRetentionClock{offset: time.Until(at)}
		resolver, err := evsservice.NewDropResolve(&runHost, &evsservice.DropResolveDeps{EvsSettings: settings})
		if err != nil {
			t.Fatal(err)
		}
		marker, err := evsservice.NewDropMark(&runHost, &evsservice.DropMarkDeps{EvsSettings: settings})
		if err != nil {
			t.Fatal(err)
		}
		deleter, err := evsservice.NewDropDelete(&runHost, &evsservice.DropDeleteDeps{EvsSettings: settings, Format2: format2})
		if err != nil {
			t.Fatal(err)
		}
		job, err := evsservice.NewDropJob(&runHost, &evsservice.DropJobDeps{
			Resolver: resolver, Marker: marker, Verifier: userStoreRetentionVerifier{}, Deleter: deleter,
			Locks: locks, Format2: format2, EvsSettings: settings,
		})
		if err != nil {
			t.Fatal(err)
		}
		result, err := job.Run(ctx, clusterId, repoId)
		if err != nil || result == nil {
			t.Fatalf("run the repository's retention job: %+v, %v", result, err)
		}
		return result
	}
	// The job once its drop is due. A device of this network may push at any time, and the job rightly waits while the
	// cluster's oldest batch is not past its fence (F4 of DESIGN-DETAILS 10.2.8). In a fleet the evacuator runs on, and
	// the job comes back when it said: so does this, until the job has a horizon or the caller's time ends.
	due := func(at time.Time) *evsservice.DropJobResult {
		t.Helper()
		for {
			evacuated := evacuate(at)
			result := run(at)
			if result.Waiting != evsservice.DropWaitHorizon {
				return result
			}
			if !result.Next.After(at) {
				t.Fatalf("the collection job waits for its horizon and names no later time: %+v", result)
			}
			t.Logf("the collection job waited for the horizon until %s; the evacuation before it moved %d batches",
				result.Next.UTC().Format(time.RFC3339), evacuated.BatchDeletedCount)
			at = result.Next
		}
	}
	if early := run(host.Clock.Now()); early.Waiting != evsservice.DropWaitStart || !early.Next.After(cutoff) {
		t.Fatalf("the collection job did not wait until after the approved cutoff: %+v", early)
	}
	t.Log("the collection job waited while the approved drop was still inside its cancellation window")
	// The real evacuation horizon must pass the approved drop's fence before
	// the verifier can approve any deletion.
	held := due(cutoff.Add(52 * time.Hour))
	if held.Waiting != evsservice.DropWaitHold || held.Next.IsZero() || held.Moved[evsservice.DropStateHeld] != 1 {
		t.Fatalf("the collection job did not defer to the hold: %+v", held)
	}
	current := userStoreRetentionSegments(ctx, t, &host, repoId)
	for id, length := range archived {
		if current[id] != length {
			t.Fatal("the collection job removed archived bytes while the hold stood")
		}
	}
	if hold.held != nil {
		hold.held(ctx)
	}
	if err := release(ctx); err != nil {
		t.Fatal(err)
	}
	collected := due(held.Next.Add(time.Second))
	if !collected.Ended || collected.Moved[evsservice.DropStateDone] != 1 {
		t.Fatalf("the collection job did not finish after the hold ended: %+v", collected)
	}
	left := userStoreRetentionSegments(ctx, t, &host, repoId)
	for id := range archived {
		if _, ok := left[id]; ok {
			t.Fatal("the verified collection left an archived segment")
		}
		delete(current, id)
	}
	if !maps.Equal(left, current) {
		t.Fatal("the collection changed the segments outside its preview")
	}
	t.Logf("drop %s held %d candidate segments and released exactly those after the hold ended", dropId, len(archived))
}

func userStoreRetentionSegments(ctx context.Context, t testing.TB, host *sidecar.ServiceHost, repoId sidecar.Id) map[string]int64 {
	t.Helper()
	cluster, err := host.Blobs.SegmentCluster()
	if err != nil {
		t.Fatal(err)
	}
	objects, more, err := cluster.List(ctx, "seg/"+sidecar.EvsKeyId(repoId)+"/", "", 128)
	if err != nil || more {
		t.Fatalf("list the fixture's segments: %d objects, more %t, %v", len(objects), more, err)
	}
	result := make(map[string]int64, len(objects))
	for _, object := range objects {
		result[object.Key] = object.ByteCount
	}
	return result
}

// A record-class group inbox stores each version's content key in a slot.
// Two signed ERASE statements destroy those keys and record completion.
func userStoreRetentionErase(ctx context.Context, t testing.TB, world *World, network *WorldNetwork, client *sidecar.EvsClient,
	peer *userSdkPhone, worker *evsConcurrencyWorker, qualification *userStore4Qualification,
) {
	t.Helper()
	repo, err := client.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Inbox: protocol.RepoInbox_REPO_INBOX_GROUP, Confirmed: true})
	if err != nil || repo == nil {
		t.Fatalf("create the private group inbox: %+v, %v", repo, err)
	}
	repoId := repo.RepoId()
	owner := network.Owner()
	grant, err := network.Grant(ctx, owner, repoId, network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil || grant == nil {
		t.Fatalf("sign the erasure repository's original grant: %v", err)
	}
	userStoreCatchUp(ctx, t, peer)
	peerCore := peer.app.Core()
	peerRepo := peerCore.EvsClient().Repo(repoId)
	secret := []userStoreRetentionVersion{
		userStoreRetentionWrite(ctx, t, repo, "secret.bin", 71, 128*1024),
		userStoreRetentionWrite(ctx, t, repo, "secret.bin", 72, 128*1024),
	}
	other := userStoreRetentionWrite(ctx, t, repo, "keep.bin", 73, 128*1024)
	ownerId := owner.Sidecar().Identity().SidecarId
	if identity := peerCore.Identity(); identity == nil || identity.SidecarId == ownerId {
		t.Fatal("the erasure history requires its separate enrolled reader")
	}
	key, err := owner.Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil || key == nil || key.RepoId() != repoId || key.Generation() == 0 || key.GroupId() == (sidecar.Id{}) {
		t.Fatalf("read the erasure writer's verified repository generation: %v", err)
	}
	awaitUserStoreRetentionErasureKey(ctx, t, peerCore, peerRepo, grant, key)
	for _, version := range slices.Concat(secret, []userStoreRetentionVersion{other}) {
		userStoreRetentionRead(ctx, t, peerRepo, version, ownerId)
	}
	t.Log("STORE-4 the peer verified both original signed secret versions and the unaffected file before erasure")
	keys, err := repo.SlotKeysOf(ctx, nil, []string{secret[0].path})
	if err != nil || len(keys) != len(secret) {
		t.Fatalf("the secret's verified histories name %d keys: %v", len(keys), err)
	}
	clusterId, err := worker.repoClusterId(ctx, repoId)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := worker.host.Blobs.Cluster(clusterId)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if !userStoreRetentionHasKey(ctx, t, cluster, repoId, key) {
			t.Fatal("the secret's signed history named an absent slot key before erasure")
		}
	}
	erasureId := sidecar.NewId()
	args := &sidecar.EvsEraseArgs{ErasureId: erasureId, Keys: keys, Note: []byte("Erase the fixture secret")}
	destroyed, err := repo.Erase(ctx, args)
	if err != nil || destroyed == nil || destroyed.Version == 0 {
		t.Fatalf("destroy the secret's verified keys: %+v, %v", destroyed, err)
	}
	args.Complete, args.Completion = true, true
	completed, err := repo.Erase(ctx, args)
	if err != nil || completed == nil || completed.Version <= destroyed.Version {
		t.Fatalf("sign the erasure completion: %+v, %v", completed, err)
	}
	for _, key := range keys {
		if userStoreRetentionHasKey(ctx, t, cluster, repoId, key) {
			t.Fatal("the erasure left the secret's slot key in the store")
		}
	}
	for _, version := range secret {
		var body bytes.Buffer
		_, err := peerRepo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: version.path, Version: version.written.PathVersion, Fresh: true}, &body)
		if !errors.Is(err, sidecar.ErrEvsErased) || body.Len() != 0 {
			t.Fatalf("the erased version %d returned %d bytes with %v", version.written.PathVersion, body.Len(), err)
		}
	}
	otherRead := userStoreRetentionRead(ctx, t, peerRepo, other, ownerId)
	statements, err := peerRepo.ReadErasures(ctx, 0)
	if err != nil || len(statements) != 2 || statements[0].PushId != destroyed.PushId || statements[1].PushId != completed.PushId ||
		statements[1].EraserSidecarId != ownerId || statements[1].ErasureId != erasureId || !statements[1].Complete {
		t.Fatalf("the peer did not verify the signed erasure and completion: %v", err)
	}
	appId, err := sdk.ParseId(repoId.String())
	if err != nil {
		t.Fatal(err)
	}
	callback, result := connect.NewBlockingApiCallback[*sdk.SidecarErasures](ctx)
	peer.app.GetEvs().Erasures(appId, callback)
	erasures := userStoreAwait(ctx, t, "read the app's completed erasure", result)
	if erasures == nil || !erasures.Ok || erasures.Erasures == nil || erasures.Erasures.Len() != 1 {
		t.Fatalf("the app's erasures: %+v", erasures)
	}
	erasure := erasures.Erasures.Get(0)
	if erasure.ErasureId == nil || erasure.ErasureId.String() != erasureId.String() || erasure.State != "done" {
		t.Fatalf("the app's erasure state: %+v", erasure)
	}
	t.Logf("the peer verified the eraser's signed completion and refusal of both versions after two slot keys were removed")
	qualification.read(ctx, t, world, store4AfterErasure, peerRepo, other, otherRead)
}

// Resolve the peer's ordinary named ref only after its verified grant arrives. The key
// can arrive later than the grant, so settle that boundary before the first content read.
func awaitUserStoreRetentionErasureKey(parent context.Context, t testing.TB, peer *sidecar.Sidecar, repo *sidecar.EvsRepo,
	grant *bridge.AuthPin, writerKey *sidecar.EvsRepoKey,
) {
	t.Helper()
	ctx, cancel := context.WithTimeout(parent, 30*time.Second)
	defer cancel()
	auth := writerKey.Auth()
	state, err := peer.ConfigFollower().Client().WaitFor(ctx, max(grant.GetVersion(), auth.GetVersion()))
	if err != nil || state == nil || !state.OnChain(grant) || !state.OnChain(auth) {
		t.Fatalf("the independent peer did not verify the signed erasure repo grant and writer generation pin: %v", err)
	}
	generation := writerKey.Generation()
	poll := time.NewTicker(150 * time.Millisecond)
	defer poll.Stop()
	pending := 0
	for {
		ref, err := repo.RefIdOf(ctx, sidecar.EvsMainRefName)
		if err == nil {
			held := peer.GkmHeldKey(repo.RepoId(), generation)
			if ref == (sidecar.Id{}) || held == nil || held.RepoId() != writerKey.RepoId() || held.GroupId() != writerKey.GroupId() ||
				held.Generation() != generation || !bytes.Equal(held.Commitment(), writerKey.Commitment()) ||
				held.Auth().GetVersion() != auth.GetVersion() || !bytes.Equal(held.Auth().GetChain(), auth.GetChain()) {
				t.Fatalf("the peer's held erasure repo generation %d did not match the writer's signed key", generation)
			}
			t.Logf("STORE-4 the enrolled peer verified the erasure repo grant and held signed generation %d before reading content (%d pending observations)", generation, pending)
			return
		}
		// CurrentRepoKey reports an empty local keychain with this specific single-wrap diagnostic.
		missingLocalGeneration := errors.Unwrap(err) == sidecar.ErrGkmUnavailable && err.Error() == "gkm unavailable: no generation of the repo is held"
		if !errors.Is(err, sidecar.ErrGkmKeyMissing) && !errors.Is(err, sidecar.ErrGkmAuthAhead) && !missingLocalGeneration {
			t.Fatalf("resolve the independent peer's erasure repo ref: %v", err)
		}
		pending++
		select {
		case <-ctx.Done():
			t.Fatalf("wait for the peer's signed generation %d on the erasure repo: %v", generation, errors.Join(ctx.Err(), err))
		case <-poll.C:
		}
	}
}

func userStoreRetentionHasKey(ctx context.Context, t testing.TB, cluster sidecar.BlobCluster, repoId sidecar.Id, key *sidecar.EvsErasedKey) bool {
	t.Helper()
	object, err := cluster.Get(ctx, evsservice.SlotKey(repoId, key.SlotId))
	if errors.Is(err, sidecar.ErrBlobNotFound) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	defer object.Body.Close()
	body, err := io.ReadAll(io.LimitReader(object.Body, 16*1024))
	if err != nil {
		t.Fatal(err)
	}
	slot, err := sidecar.EvsDecodeSlotObject(body)
	if err != nil {
		t.Fatal(err)
	}
	_, exists := sidecar.EvsSlotKeyAt(slot, uint32(key.KeyIndex))
	return exists
}
