//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Erasing one file, and who may still hold a copy (§11.12's file and holders rows; feature 86, which STORE-4 and REC-5
// need), through two apps' SDK and a first device over the real EVS block and its stores:
//
//	ordinary repo  the app that made the repo writes a file twice, previews its erasure, is refused with a wrong path
//	               typed, and erases it. No device reads either version from then on, the other file still opens, and the
//	               second app lists the erasure by the file's path with the first device as the one that may still hold a
//	               copy, until that device writes to the repo and leaves the list by its own signature
//	               whole push records, which the store then sends with the erased versions as zeros, still give the
//	               second app the repo's storage, an export and a mirror
//	group inbox    the first device erases a file whose keys are in slots: no key of it is left in the store, the other
//	               file still opens, and the erasure reads done on the second app
//	refusals       an app whose device administers nothing previews and erases nothing

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// See the file's comment.
func TestE2eFileEraseAndItsHolders(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = slices.DeleteFunc(settings.SidecarYamlLines, func(line string) bool { return strings.HasPrefix(line, "  format2:") })
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, userStoreRetentionFormat)
		})
		defer world.Close()
		defer space.Close()
		network := userStoreNetwork(ctx, t, world, 1)
		first := network.Owner()
		author := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer author.close(t)
		userFindAdmitPhone(ctx, t, first, author.app)
		reader := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer reader.close(t)
		userFindAdmitPhone(ctx, t, first, reader.app)
		appId := userStoreCreateRepo(ctx, t, network, author.app.GetEvs(), "Erasure fixture")
		repoId, err := sidecar.ParseId(appId.String())
		if err != nil {
			t.Fatal(err)
		}
		// members administer a network's general repos by its implicit policy: only the repo's own admin does here
		if _, err := world.SaveAclPolicy(ctx, network, first, `{"grants":[]}`); err != nil {
			t.Fatalf("name the repo's admins alone: %v", err)
		}
		userStoreCatchUp(ctx, t, author)
		userStoreCatchUp(ctx, t, reader)
		firstClient, err := first.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, first, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		readerClient := reader.app.Core().EvsClient()
		awaitPassiveVaultT3(t, ctx, "the devices' Format 2 admission", func(context.Context) (bool, error) {
			return firstClient.Format2Admitted() && author.app.Core().EvsClient().Format2Admitted() && readerClient.Format2Admitted(), nil
		})
		worker, err := newEvsConcurrencyWorker(world)
		if err != nil {
			t.Fatal(err)
		}
		defer worker.close()
		fileEraseOrdinary(ctx, t, network, author, reader, firstClient.Repo(repoId), worker, appId, repoId)
		fileEraseInbox(ctx, t, network, firstClient, reader, worker)
	})
}

// Erases path in the app, answering its preview and what the erasure answered.
func fileEraseInApp(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repoId *sdk.Id, path string) (*sdk.SidecarFileErasePreview, *sdk.SidecarFileErased) {
	t.Helper()
	previewed, previews := connect.NewBlockingApiCallback[*sdk.SidecarFileErasePreview](ctx)
	evs.FileErasePreview(repoId, path, previewed)
	preview := userStoreAwait(ctx, t, "preview the erasure", previews)
	if preview == nil || !preview.Ok {
		t.Fatalf("preview the erasure of %s: %+v", path, preview)
	}
	refused, refusals := connect.NewBlockingApiCallback[*sdk.SidecarFileErased](ctx)
	evs.EraseFile(repoId, preview.PreviewId, path+"x", preview.ConfirmWord, refused)
	if result := userStoreAwait(ctx, t, "erase with a wrong path typed", refusals); result == nil || result.Ok || result.Code != "EVS_ERASE_CONFIRM" {
		t.Fatalf("a wrong path typed: %+v", result)
	}
	erased, erasures := connect.NewBlockingApiCallback[*sdk.SidecarFileErased](ctx)
	evs.EraseFile(repoId, preview.PreviewId, path, preview.ConfirmWord, erased)
	result := userStoreAwait(ctx, t, "erase the file", erasures)
	if result == nil || !result.Ok || result.Erasure == nil {
		t.Fatalf("erase %s: %+v", path, result)
	}
	return preview, result
}

// The one erasure evs lists for the repo, with the words beside its holders.
func fileEraseListed(ctx context.Context, t testing.TB, evs *sdk.SidecarEvs, repoId *sdk.Id) *sdk.SidecarErasure {
	t.Helper()
	callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarErasures](ctx)
	evs.Erasures(repoId, callback)
	listed := userStoreAwait(ctx, t, "list the erasures", reply)
	if listed == nil || !listed.Ok || listed.Erasures.Len() != 1 || listed.UnknownCopies != sidecar.SidecarErasureUnknownCopies {
		t.Fatalf("the repo's erasures: %+v", listed)
	}
	return listed.Erasures.Get(0)
}

// The devices an erasure's holders name, sorted.
func fileEraseHolders(holders *sdk.SidecarErasureHolderList) []string {
	ids := []string{}
	if holders != nil {
		for index := range holders.Len() {
			ids = append(ids, holders.Get(index).SidecarId.String())
		}
	}
	slices.Sort(ids)
	return ids
}

// The readers of whole push records on a device that reads the repo, once evs sends the erased versions, which rode
// inline in their pushes' records, as zeros: the repo's storage, its export and a mirror of it answer for the rest.
func fileEraseWholeRecords(ctx context.Context, t testing.TB, client *sidecar.EvsClient, repoId sidecar.Id, path string) {
	t.Helper()
	repo := client.Repo(repoId)
	status, err := repo.StorageStatus(ctx, nil)
	if err != nil {
		t.Fatalf("the repo's storage after the erasure: %v", err)
	}
	for _, held := range status.Paths {
		if held.Path == path {
			t.Fatalf("the repo's storage still counts %d bytes of the erased file", held.ByteCount)
		}
	}
	if exported, err := repo.Export(ctx, &sidecar.EvsExportArgs{Dir: filepath.Join(t.TempDir(), "export")}); err != nil || len(exported.Refs) == 0 {
		t.Fatalf("the repo's export after the erasure: %+v, %v", exported, err)
	}
	mirror, err := sidecar.NewEvsMirror(client, repoId, nil)
	if err != nil {
		t.Fatal(err)
	}
	synced, err := mirror.Sync(ctx)
	if err != nil || synced.MissingCount != 0 {
		t.Fatalf("a mirror made after the erasure: %+v, %v", synced, err)
	}
	if checked, err := mirror.Check(ctx); err != nil || len(checked.Failures) != 0 {
		t.Fatalf("the check of a mirror made after the erasure: %+v, %v", checked, err)
	}
}

// Erases a file of an ordinary repo in the app: no version opens any more, the file beside it stays, and a device
// leaves the list of holders once it signs over the erasure.
func fileEraseOrdinary(ctx context.Context, t testing.TB, network *WorldNetwork, author *userSdkPhone, reader *userSdkPhone,
	firstRepo *sidecar.EvsRepo, worker *evsConcurrencyWorker, appId *sdk.Id, repoId sidecar.Id,
) {
	t.Helper()
	const path = "plans/secret.txt"
	authorEvs, readerEvs := author.app.GetEvs(), reader.app.GetEvs()
	authorId, readerId := author.app.Core().Identity().SidecarId, reader.app.Core().Identity().SidecarId
	firstId := network.Owner().Sidecar().Identity().SidecarId
	write := func(path string, content string) {
		t.Helper()
		callback, reply := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		authorEvs.Write(appId, path, []byte(content), "on", callback)
		if result := userStoreAwait(ctx, t, "write "+path, reply); result == nil || !result.Ok {
			t.Fatalf("write %s: %+v", path, result)
		}
	}
	write(path, "the first secret")
	write(path, "the second secret")
	write("plans/keep.txt", "the plan that stays")
	readerRepo := reader.app.Core().EvsClient().Repo(repoId)
	history, err := readerRepo.History(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
	if err != nil || len(history.Versions) != 2 {
		t.Fatalf("the reader's history before the erasure: %+v, %v", history, err)
	}

	// a device that administers nothing is refused before evs hears of it
	refused, refusal := connect.NewBlockingApiCallback[*sdk.SidecarFileErasePreview](ctx)
	readerEvs.FileErasePreview(appId, path, refused)
	if result := userStoreAwait(ctx, t, "preview on a device that administers nothing", refusal); result == nil || result.Ok || result.Code != "EVS_ERASE_REFUSED" {
		t.Fatalf("a device that administers nothing: %+v", result)
	}

	done, finished := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := worker.runDryRuns(ctx, repoId, 50*time.Millisecond, done)
		finished <- err
	}()
	preview, erased := fileEraseInApp(ctx, t, authorEvs, appId, path)
	close(done)
	if err := <-finished; err != nil {
		t.Fatalf("run the EVS dry runs: %v", err)
	}
	both := []string{firstId.String(), readerId.String()}
	slices.Sort(both)
	if preview.VersionCount != 2 || preview.Removed || !slices.Equal(fileEraseHolders(preview.Holders), both) {
		t.Fatalf("the preview %+v names the devices %v, want %v", preview, fileEraseHolders(preview.Holders), both)
	}
	if erased.Erasure.State != "rewriting" || erased.Erasure.FinishMillis <= time.Now().UnixMilli() {
		t.Fatalf("the erasure as it ran: %+v", erased.Erasure)
	}

	// evs's reads take a repo's drops from a table it caches for five seconds (DESIGN-DETAILS 10.2.9's step 0), which its
	// list of drops reads past: the bound is the reads' own
	open := func(version uint64) (int, error) {
		var body bytes.Buffer
		_, err := readerRepo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: version, Fresh: true}, &body)
		return body.Len(), err
	}
	userRecoveryWait(ctx, t, "evs to read the drop", func() (bool, error) {
		byteCount, err := open(history.Versions[0].Version)
		return byteCount == 0 && errors.Is(err, sidecar.ErrEvsDropped), err
	})
	for _, version := range history.Versions {
		if byteCount, err := open(version.Version); byteCount != 0 || !errors.Is(err, sidecar.ErrEvsDropped) {
			t.Fatalf("version %d of the erased file returned %d bytes, %v", version.Version, byteCount, err)
		}
	}
	if _, err := readerRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &bytes.Buffer{}); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		t.Fatalf("the erased path reads: %v", err)
	}
	var kept bytes.Buffer
	if _, err := readerRepo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: "plans/keep.txt", Fresh: true}, &kept); err != nil || kept.String() != "the plan that stays" {
		t.Fatalf("the file beside it reads %q: %v", kept.String(), err)
	}

	fileEraseWholeRecords(ctx, t, reader.app.Core().EvsClient(), repoId, path)

	listed := fileEraseListed(ctx, t, readerEvs, appId)
	if listed.Path != path || listed.ErasureId.String() != erased.Erasure.ErasureId.String() || listed.EraserSidecarId.String() != authorId.String() ||
		!listed.HoldersKnown || !slices.Equal(fileEraseHolders(listed.Holders), []string{firstId.String()}) {
		t.Fatalf("the erasure on the reader %+v, held by %v", listed, fileEraseHolders(listed.Holders))
	}
	// the first device signs a commit over the erasure, and is off the list by it
	if _, err := firstRepo.Write(ctx, &sidecar.EvsWriteArgs{Path: "plans/after.txt", Content: strings.NewReader("synced"), Size: 6}); err != nil {
		t.Fatalf("write on the first device after the erasure: %v", err)
	}
	if listed := fileEraseListed(ctx, t, readerEvs, appId); !listed.HoldersKnown || len(fileEraseHolders(listed.Holders)) != 0 {
		t.Fatalf("once the first device wrote, held by %v", fileEraseHolders(listed.Holders))
	}
	t.Logf("erasure %s of an ordinary repo's file: no version opens, and the first device left the holders by its next commit", listed.ErasureId)
}

// Erases a file of a group inbox: its keys leave the store, no version opens again, and the reader's app lists it
// done.
func fileEraseInbox(ctx context.Context, t testing.TB, network *WorldNetwork, firstClient *sidecar.EvsClient, reader *userSdkPhone, worker *evsConcurrencyWorker) {
	t.Helper()
	repo, err := firstClient.CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_GENERAL, Inbox: protocol.RepoInbox_REPO_INBOX_GROUP, Confirmed: true})
	if err != nil {
		t.Fatalf("create the group inbox: %v", err)
	}
	repoId := repo.RepoId()
	grant, err := network.Grant(ctx, network.Owner(), repoId, network.MemberId(), protocol.RepoGrantRole_REPO_GRANT_ROLE_WRITER)
	if err != nil {
		t.Fatalf("share the group inbox: %v", err)
	}
	userStoreCatchUp(ctx, t, reader)
	const path = "notes/secret.bin"
	secret := []userStoreRetentionVersion{
		userStoreRetentionWrite(ctx, t, repo, path, 81, 64*1024),
		userStoreRetentionWrite(ctx, t, repo, path, 82, 64*1024),
	}
	other := userStoreRetentionWrite(ctx, t, repo, "notes/keep.bin", 83, 64*1024)
	key, err := network.Owner().Gkm.CurrentRepoKey(ctx, repoId)
	if err != nil {
		t.Fatal(err)
	}
	readerRepo := reader.app.Core().EvsClient().Repo(repoId)
	awaitUserStoreRetentionErasureKey(ctx, t, reader.app.Core(), readerRepo, grant, key)
	firstId := network.Owner().Sidecar().Identity().SidecarId
	for _, version := range append(slices.Clone(secret), other) {
		userStoreRetentionRead(ctx, t, readerRepo, version, firstId)
	}
	keys, err := repo.SlotKeysOf(ctx, nil, []string{path})
	if err != nil || len(keys) != len(secret) {
		t.Fatalf("the file's histories name %d keys: %v", len(keys), err)
	}
	clusterId, err := worker.repoClusterId(ctx, repoId)
	if err != nil {
		t.Fatal(err)
	}
	cluster, err := worker.host.Blobs.Cluster(clusterId)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := repo.PreviewFileErase(ctx, &sidecar.EvsFileErasePreviewArgs{Path: path})
	if err != nil || preview.Route != sidecar.EvsFileEraseKeys || preview.VersionCount != 2 {
		t.Fatalf("preview the inbox file's erasure: %+v, %v", preview, err)
	}
	erased, err := repo.EraseFile(ctx, &sidecar.EvsFileEraseArgs{PreviewId: preview.PreviewId, ConfirmPath: path, ConfirmWord: sidecar.EvsFileEraseConfirmWord})
	if err != nil || erased.State != sidecar.SidecarErasureDone {
		t.Fatalf("erase the inbox file: %+v, %v", erased, err)
	}
	for _, key := range keys {
		if userStoreRetentionHasKey(ctx, t, cluster, repoId, key) {
			t.Fatal("the erasure left a key of the file in the store")
		}
	}
	for _, version := range secret {
		var body bytes.Buffer
		if _, err := readerRepo.ReadVersion(ctx, &sidecar.EvsReadArgs{Path: path, Version: version.written.PathVersion, Fresh: true}, &body); !errors.Is(err, sidecar.ErrEvsErased) || body.Len() != 0 {
			t.Fatalf("version %d of the erased file returned %d bytes, %v", version.written.PathVersion, body.Len(), err)
		}
	}
	userStoreRetentionRead(ctx, t, readerRepo, other, firstId)
	appId, err := sdk.ParseId(repoId.String())
	if err != nil {
		t.Fatal(err)
	}
	listed := fileEraseListed(ctx, t, reader.app.GetEvs(), appId)
	if listed.State != "done" || listed.Path != path || listed.ErasureId.String() != erased.ErasureId.String() || !listed.HoldersKnown {
		t.Fatalf("the erasure on the reader: %+v", listed)
	}
	t.Logf("erasure %s of a group inbox's file: its %d keys are gone, and the reader lists it done with %d devices that may hold a copy",
		listed.ErasureId, len(keys), len(fileEraseHolders(listed.Holders)))
}
