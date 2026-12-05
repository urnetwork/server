//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// A real stored-byte limit remains in force across a hosted EVS restart.
// The original edit resumes once space is available, with its history intact.
func TestE2eUserDay4HostedQuotaRecovery(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultWorldSettings()
		settings.NetworkCount = 0
		settings.Blocks = []string{WorldBlockEvs, WorldBlockGkm}
		settings.KeyResyncInterval = time.Second
		settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		world := NewWorld(t, settings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		network, err := world.AddNetwork(ctx, "bad-day-quota", 2, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1<<30, 100_000_000, time.Hour); err != nil {
			t.Fatalf("fund the synthetic personal Pro network: %v", err)
		}
		writer, reader := network.Clients[0], network.Clients[1]
		writerIdentity, readerIdentity := writer.Sidecar().Identity(), reader.Sidecar().Identity()
		if writerIdentity.SidecarId == readerIdentity.SidecarId || writerIdentity.ClientId == readerIdentity.ClientId {
			t.Fatal("the independent reader has the writer's identity")
		}
		readerEvs, err := reader.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		prepareRepo := func() (*sidecar.EvsRepo, *sidecar.EvsRepo) {
			repo, err := network.CreateRepo(ctx, writer, protocol.RepoKind_REPO_KIND_GENERAL)
			if err != nil {
				t.Fatal(err)
			}
			grant, err := network.Grant(ctx, writer, repo.RepoId(), readerIdentity.SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER)
			if err != nil || grant == nil {
				t.Fatalf("sign the independent device's repository reader grant: %v", err)
			}
			state, err := reader.Follower().Client().WaitFor(ctx, grant.GetVersion())
			if err != nil || state == nil || !state.OnChain(grant) {
				t.Fatalf("the independent reader did not verify its repository grant: %v", err)
			}
			writerKey, err := writer.Gkm.CurrentRepoKey(ctx, repo.RepoId())
			if err != nil || writerKey == nil {
				t.Fatalf("open the writer's repository key: %v", err)
			}
			readerKey, err := worldKeysAwaitGeneration(ctx, reader, repo.RepoId(), writerKey.Generation(), defaultWorldKeysSettings())
			if err != nil || readerKey == nil || !bytes.Equal(readerKey.Commitment(), writerKey.Commitment()) {
				t.Fatalf("the independent device did not receive the signed repository generation: %v", err)
			}
			return repo, readerEvs.Repo(repo.RepoId())
		}
		files, readerFiles := prepareRepo()
		capacity, readerCapacity := prepareRepo()
		const path = "field-notes.txt"
		original := userDay4QuotaRevision{path: path, body: strings.Repeat("Field notes from before the storage interruption.\n", 1200)}
		original.ack, err = writeUserDay4QuotaRevision(ctx, files, original)
		if err != nil || original.ack == nil || original.ack.PathVersion != 1 {
			t.Fatalf("write the initial signed checkpoint: %v", err)
		}
		before := readUserDay4QuotaRevision(ctx, t, readerFiles, writerIdentity, original, true)
		if before.HeadVersion != original.ack.Version {
			t.Fatal("the original signed revision was not the entire initial ref head")
		}

		quotaSettings := defaultControlPlaneQuotaSettings()
		quota := &controlPlaneQuota{controlPlaneCase: &controlPlaneCase{t: t, world: world}, quota: quotaSettings}
		nightly, err := newWorldNightlyCount(world)
		if err != nil {
			t.Fatal(err)
		}
		defer nightly.close()
		stored, err := quota.awaitStoredReconciled(ctx, network, nightly)
		if err != nil {
			t.Fatal(err)
		}
		originalLimit := model.NetworkStorageLimitByteCount(ctx, network.NetworkId)
		limit := stored + 1
		if originalLimit >= 0 && originalLimit <= limit {
			t.Fatalf("the original storage allowance %d has no room above the fixture limit %d", originalLimit, limit)
		}
		liftLimit, err := worldSetNetworkLimit(ctx, network.NetworkId, "storage", limit)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if liftLimit != nil {
				liftLimit()
			}
		}()
		if err := worldReconcileSidecarCounters(ctx, quotaSettings.ReconcilePageCount); err != nil {
			t.Fatal(err)
		}
		if effective := model.NetworkStorageLimitByteCount(ctx, network.NetworkId); effective != limit {
			t.Fatalf("the private storage limit is %d, want %d", effective, limit)
		}
		if refusal, err := worldStorageOverLimit(ctx, network.NetworkId); err != nil || refusal != nil {
			t.Fatalf("the signed baseline must leave room for the capacity write: %+v, %v", refusal, err)
		}

		// EVS polls the quota list. Any ordinary probe accepted before that
		// bounded refresh has its own path and a retained signed receipt.
		capacityRevisions := []userDay4QuotaRevision{}
		writeCapacity := func(writeCtx context.Context) ([]byte, error) {
			index := len(capacityRevisions) + 1
			file := userDay4QuotaRevision{
				path: fmt.Sprintf("capacity-%d.txt", index),
				body: strings.Repeat(fmt.Sprintf("Synthetic capacity file number %d.\n", index), 1200),
			}
			ack, err := writeUserDay4QuotaRevision(writeCtx, capacity, file)
			if err != nil {
				return nil, err
			}
			if ack == nil || ack.PathVersion != 1 {
				return nil, fmt.Errorf("the capacity write returned no initial file revision")
			}
			file.ack = ack
			capacityRevisions = append(capacityRevisions, file)
			return nil, nil
		}
		if _, err := writeCapacity(ctx); err != nil {
			t.Fatalf("fill the remaining storage allowance with an acknowledged file: %v", err)
		}
		listedAt, full, err := quota.awaitStorageListed(ctx, network, true)
		if err != nil || full == nil || full.LimitKey != "storage" || full.Limit != limit || full.Used < limit || full.Upgrade || full.RetryAfterMs != 0 {
			t.Fatalf("real stored usage did not reach the configured storage limit %d: %+v, %v", limit, full, err)
		}
		pending := userDay4QuotaRevision{path: path, body: strings.Repeat("Field notes continued after storage became available again.\n", 1200)}
		checkRefusal := func(since time.Time) {
			t.Helper()
			gateCtx, stopGate := context.WithDeadline(ctx, since.Add(quotaSettings.StorageGateBound))
			_, err := quota.awaitWriteJudged(gateCtx, func() ([]byte, error) { return writeCapacity(gateCtx) }, since, false)
			stopGate()
			if err != nil {
				t.Fatalf("the hosted EVS gate did not pick up the full storage ledger: %v", err)
			}
			ack, err := writeUserDay4QuotaRevision(ctx, files, pending)
			if ack != nil || !userDay4StorageLimitRefused(err, limit) {
				t.Fatalf("the original edit did not report the typed storage limit at %d: %v", limit, err)
			}
			read := readUserDay4QuotaRevision(ctx, t, readerFiles, writerIdentity, original, true)
			if read.RefId != before.RefId || read.HeadVersion != before.HeadVersion {
				t.Fatal("the refused edit changed the independently verified file head")
			}
		}
		checkRefusal(listedAt)

		evsRuns, gkmRuns := world.Block(WorldBlockEvs).RunCount(), world.Block(WorldBlockGkm).RunCount()
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if _, available := world.Block(WorldBlockEvs).Status(); available {
			t.Fatal("the private EVS origin stayed available during the cut")
		}
		readCtx, stopRead := context.WithTimeout(ctx, 20*time.Second)
		var unavailableBody bytes.Buffer
		file, err := readerFiles.ReadHead(readCtx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &unavailableBody)
		stopRead()
		unavailable, ok := sidecar.EvsErrorOf(err)
		if file != nil || unavailableBody.Len() != 0 || !ok || unavailable.Status != http.StatusServiceUnavailable || !unavailable.RefusesNothing() {
			t.Fatalf("the storage interruption did not report a typed availability refusal without data: %v", err)
		}
		configId, err := gkmConcurrencyConfigRepoId(reader)
		if err != nil {
			t.Fatal(err)
		}
		if err := openUserDay4GkmProbe(t, reader, configId)(ctx, true); err != nil {
			t.Fatalf("the independent GKM service did not verify the reader's signed key during the EVS stop: %v", err)
		}
		if err := world.Start(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}
		if world.Block(WorldBlockEvs).RunCount() != evsRuns+1 || world.Block(WorldBlockGkm).RunCount() != gkmRuns {
			t.Fatal("the cut did not replace only the EVS run")
		}
		relistedAt, _, err := quota.awaitStorageListed(ctx, network, true)
		if err != nil {
			t.Fatal(err)
		}
		checkRefusal(relistedAt)
		atLimit, err := quota.awaitStoredReconciled(ctx, network, nightly)
		if err != nil || atLimit < limit {
			t.Fatalf("the stored quota and nightly object count did not agree at the limit: %d, %v", atLimit, err)
		}
		t.Logf("ordinary writes met storage limit %d before and after the EVS restart, while the independent GKM key and original file stayed verifiable", limit)

		liftLimit()
		liftLimit = nil
		if err := worldReconcileSidecarCounters(ctx, quotaSettings.ReconcilePageCount); err != nil {
			t.Fatal(err)
		}
		if restored := model.NetworkStorageLimitByteCount(ctx, network.NetworkId); restored != originalLimit {
			t.Fatalf("the original storage allowance was %d and came back as %d", originalLimit, restored)
		}
		if _, _, err := quota.awaitStorageListed(ctx, network, false); err != nil {
			t.Fatal(err)
		}
		resumeCtx, stopResume := context.WithTimeout(ctx, quotaSettings.StorageGateBound)
		err = controlPlaneAwait(resumeCtx, quotaSettings.StorageGateBound, quotaSettings.StorageTryInterval, func() (bool, error) {
			ack, err := writeUserDay4QuotaRevision(resumeCtx, files, pending)
			if ack == nil && userDay4StorageLimitRefused(err, limit) {
				return false, nil
			}
			if err != nil || ack == nil {
				return false, fmt.Errorf("the recovered write did not acknowledge the pending file edit: %v", err)
			}
			pending.ack = ack
			return true, nil
		})
		stopResume()
		if err != nil {
			t.Fatal(err)
		}
		if pending.ack.PathVersion != original.ack.PathVersion+1 || pending.ack.Version != before.HeadVersion+1 || pending.ack.PushId == original.ack.PushId {
			t.Fatal("the resumed edit did not advance the original signed lineage exactly once")
		}
		latest := readUserDay4QuotaRevision(ctx, t, readerFiles, writerIdentity, pending, true)
		historical := readUserDay4QuotaRevision(ctx, t, readerFiles, writerIdentity, original, false)
		if latest.RefId != before.RefId || historical.RefId != before.RefId || latest.HeadVersion != pending.ack.Version {
			t.Fatal("the retained history and resumed checkpoint did not share the original verified ref")
		}
		for _, file := range capacityRevisions {
			readUserDay4QuotaRevision(ctx, t, readerCapacity, writerIdentity, file, false)
		}
		if world.Block(WorldBlockEvs).RunCount() != evsRuns+1 {
			t.Fatal("the restored quota did not take effect on the same EVS run")
		}
		if err := world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("drain the EVS usage after the recovered write: %v", err)
		}
		retained, err := quota.awaitStoredReconciled(ctx, network, nightly)
		if err != nil || retained <= atLimit {
			t.Fatalf("the recovered files did not reconcile to increased actual storage: %d after %d, %v", retained, atLimit, err)
		}
		ledgers, err := world.ReadLedgers(ctx, time.Time{})
		if err != nil {
			t.Fatal(err)
		}
		ledger := ledgers.Networks[network.NetworkId]
		meters := ledgers.Meters
		if ledger == nil || ledger.Spent || ledger.BalanceByteCount < 0 || ledger.StoredByteCount != retained ||
			meters.Applied[network.NetworkId][sidecar.QuotaMeterEvs] <= 0 || meters.TotalByteCount(network.NetworkId) != ledger.DebitedByteCount() {
			t.Fatalf("the retained object count and drained usage ledger disagree: %+v, %s", ledger, meters.Describe(network.NetworkId))
		}
		for meter, count := range meters.Unapplied[network.NetworkId] {
			if count != 0 {
				t.Fatalf("the recovered network left unapplied %s usage: %d", meter, count)
			}
		}
		t.Logf("the same edit resumed once, both signed file versions and %d capacity receipts verified, and %d retained bytes reconciled with %d metered debit bytes",
			len(capacityRevisions), retained, ledger.DebitedByteCount())
	})
}

type userDay4QuotaRevision struct {
	path string
	body string
	ack  *sidecar.EvsWriteResult
}

func writeUserDay4QuotaRevision(ctx context.Context, repo *sidecar.EvsRepo, file userDay4QuotaRevision) (*sidecar.EvsWriteResult, error) {
	return repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: file.path, Content: strings.NewReader(file.body), Size: int64(len(file.body)),
		Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
	})
}

func userDay4StorageLimitRefused(err error, limit int64) bool {
	refused, ok := sidecar.EvsErrorOf(err)
	if !ok || refused.Status != http.StatusForbidden || refused.Code != protocol.EvsRefusalCode_EVS_REFUSAL_QUOTA_LIMIT ||
		refused.Quota == nil || refused.RetryAfter != 0 || refused.OutcomeUnknown {
		return false
	}
	quota := refused.Quota
	return quota.GetLimitKey() == "storage" && quota.GetLimit() == limit && quota.GetUsed() >= limit && !quota.GetUpgrade() && quota.GetRetryAfterMs() == 0
}

// The independent device opens the exact signed receipt through stock EVS.
func readUserDay4QuotaRevision(ctx context.Context, t testing.TB, repo *sidecar.EvsRepo, author *sidecar.SidecarIdentity,
	file userDay4QuotaRevision, head bool,
) *sidecar.EvsFileInfo {
	t.Helper()
	args := &sidecar.EvsReadArgs{Path: file.path, Fresh: true}
	var body bytes.Buffer
	var read *sidecar.EvsFileInfo
	var err error
	if head {
		read, err = repo.ReadHead(ctx, args, &body)
	} else {
		args.Version = file.ack.PathVersion
		read, err = repo.ReadVersion(ctx, args, &body)
	}
	if err != nil || read == nil || read.RefId == (sidecar.Id{}) || read.Path != file.path || read.SignerSidecarId != author.SidecarId || read.ClientId != author.ClientId ||
		read.PushId != file.ack.PushId || read.PushId == (sidecar.Id{}) || read.Version != file.ack.PathVersion || read.CommitVersion != file.ack.Version || body.String() != file.body {
		t.Fatalf("the independent device could not verify %s version %d under its original author and push: %v", file.path, file.ack.PathVersion, err)
	}
	return read
}
