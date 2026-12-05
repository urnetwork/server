//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"strings"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
)

// Holds the same team's storage cap across DAY-4's original service outage.
// Every accepted write goes into the main repo's ordinary churn journal.
type userDay4TeamQuota struct {
	churn         *churnLoadCase
	quota         *controlPlaneQuota
	writer        *churnLoadDevice
	author        *sidecar.SidecarIdentity
	files         *sidecar.EvsRepo
	reader        *sidecar.EvsRepo
	original      userDay4QuotaRevision
	originalRefId sidecar.Id
	pending       userDay4QuotaRevision
	sequence      int
	pressureCount int
	originalLimit int64
	limit         int64
	restoreLimit  func()
}

func newUserDay4TeamQuota(ctx context.Context, churn *churnLoadCase, writer, observer *churnLoadDevice) *userDay4TeamQuota {
	t := churn.t
	t.Helper()
	network := churn.team
	if tier := model.NetworkTierOf(ctx, network.NetworkId); tier != model.NetworkTierTeam {
		t.Fatalf("test the storage limit on the signed Team's own network: got tier %s", tier)
	}
	author, reader := writer.device.Sidecar().Identity(), observer.device.Sidecar().Identity()
	networkId := sidecar.Id(network.NetworkId)
	if author.NetworkId != networkId || reader.NetworkId != networkId || author.SidecarId == reader.SidecarId || author.ClientId == reader.ClientId {
		t.Fatal("the quota witness needs distinct author and reader devices admitted to the same Team")
	}
	writerEvs, err := writer.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	readerEvs, err := observer.device.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	path := churn.evsPath(writer)
	baseline := network.evs.pathCommits()[path]
	if len(baseline) != 1 || baseline[0].writer != writer.device {
		t.Fatal("the quota witness needs the participant's acknowledged baseline file")
	}
	first := baseline[0]
	original := userDay4QuotaRevision{path: path, body: string(first.content), ack: &sidecar.EvsWriteResult{
		PushId: first.pushId, Version: first.version, PathVersion: first.pathVersion,
	}}
	readerRepo := readerEvs.Repo(network.evs.repoId)
	read := readUserDay4QuotaRevision(ctx, t, readerRepo, author, original, true)
	if read.HeadVersion != network.evs.headVersion() {
		t.Fatal("the quota reader's base does not cover the Team's acknowledged writes")
	}
	writer.stateLock.Lock()
	sequence := writer.evsSequence
	writer.evsSequence++
	writer.stateLock.Unlock()
	if sequence != first.sequence+1 {
		t.Fatalf("the quota edit reserved file sequence %d after baseline %d", sequence, first.sequence)
	}
	return &userDay4TeamQuota{
		churn: churn,
		quota: &controlPlaneQuota{
			controlPlaneCase: &controlPlaneCase{t: t, world: churn.world}, quota: defaultControlPlaneQuotaSettings(),
		},
		writer: writer, author: author, files: writerEvs.Repo(network.evs.repoId), reader: readerRepo,
		original: original, originalRefId: read.RefId, sequence: sequence,
		pending: userDay4QuotaRevision{path: path, body: string(evsConcurrencyContent(network.evs.name, path, sequence))},
	}
}

// Fills real EVS capacity immediately before the existing overlapping stop.
func (self *userDay4TeamQuota) fill(ctx context.Context) {
	t := self.churn.t
	t.Helper()
	network := self.churn.team
	nightly, err := newWorldNightlyCount(self.churn.world)
	if err != nil {
		t.Fatal(err)
	}
	defer nightly.close()
	stored, err := self.quota.awaitStoredReconciled(ctx, network.WorldNetwork, nightly)
	if err != nil {
		t.Fatal(err)
	}
	self.originalLimit = model.NetworkStorageLimitByteCount(ctx, network.NetworkId)
	self.limit = stored + 1
	if self.originalLimit >= 0 && self.originalLimit <= self.limit {
		t.Fatalf("the Team's original allowance %d leaves no room above the fixture limit %d", self.originalLimit, self.limit)
	}
	teamPolicy := &model.Pro().Team
	if _, priced := teamPolicy.OverageStorageGibMonthUsd(); priced && int64(teamPolicy.StorageOverageMax) > self.limit {
		t.Fatalf("the priced Team storage floor %d prevents the private limit %d", teamPolicy.StorageOverageMax, self.limit)
	}
	self.restoreLimit, err = worldSetNetworkLimit(ctx, network.NetworkId, "storage", self.limit)
	if err != nil {
		t.Fatal(err)
	}
	if err := worldReconcileSidecarCounters(ctx, self.quota.quota.ReconcilePageCount); err != nil {
		t.Fatal(err)
	}
	if effective := model.NetworkStorageLimitByteCount(ctx, network.NetworkId); effective != self.limit {
		t.Fatalf("the Team's effective storage limit is %d, want %d", effective, self.limit)
	}
	if refusal, err := worldStorageOverLimit(ctx, network.NetworkId); err != nil || refusal != nil {
		t.Fatalf("the private Team starts below its new allowance: %+v, %v", refusal, err)
	}
	if _, err := self.writeCapacity(ctx); err != nil {
		t.Fatalf("fill the Team's remaining allowance with an acknowledged checkpoint: %v", err)
	}
	self.requireFull(ctx, "before the overlapping outage")
}

func (self *userDay4TeamQuota) close() {
	if self.restoreLimit != nil {
		self.restoreLimit()
		self.restoreLimit = nil
	}
}

// The soft gate can accept a small number of ordinary probes before it reads
// the over-limit list. Each accepted probe keeps its own signed path receipt.
func (self *userDay4TeamQuota) writeCapacity(ctx context.Context) ([]byte, error) {
	index := self.pressureCount + 1
	file := userDay4QuotaRevision{
		path: fmt.Sprintf("%s/quota/capacity-%d.txt", self.churn.settings.EvsDirectory, index),
		body: strings.Repeat(fmt.Sprintf("Private Team capacity checkpoint %d.\n", index), 800),
	}
	headVersion := self.churn.team.evs.headVersion()
	ack, err := writeUserDay4QuotaRevision(ctx, self.files, file)
	if err != nil {
		return nil, err
	}
	// The first version of a fresh path starts at the next main version.
	if ack == nil || ack.PushId == (sidecar.Id{}) || ack.PathVersion != headVersion+1 || ack.Version != headVersion+1 {
		return nil, fmt.Errorf("the capacity checkpoint did not acknowledge its new path and Team ref at version %d", headVersion+1)
	}
	file.ack = ack
	self.record(file, 0)
	self.pressureCount++
	return nil, nil
}

func (self *userDay4TeamQuota) requireFull(ctx context.Context, phase string) {
	t := self.churn.t
	t.Helper()
	since, full, err := self.quota.awaitStorageListed(ctx, self.churn.team.WorldNetwork, true)
	if err != nil || full == nil || full.LimitKey != "storage" || full.Limit != self.limit || full.Used < self.limit || full.Upgrade || full.RetryAfterMs != 0 {
		t.Fatalf("%s, real Team storage did not reach limit %d: %+v, %v", phase, self.limit, full, err)
	}
	gateCtx, stopGate := context.WithDeadline(ctx, since.Add(self.quota.quota.StorageGateBound))
	_, err = self.quota.awaitWriteJudged(gateCtx, func() ([]byte, error) { return self.writeCapacity(gateCtx) }, since, false)
	stopGate()
	if err != nil {
		t.Fatalf("%s, EVS did not pick up the Team's full storage ledger: %v", phase, err)
	}
	ack, err := writeUserDay4QuotaRevision(ctx, self.files, self.pending)
	if ack != nil || !userDay4StorageLimitRefused(err, self.limit) {
		t.Fatalf("%s, the participant's edit did not receive the typed Team storage refusal at %d: %v", phase, self.limit, err)
	}
	read := readUserDay4QuotaRevision(ctx, t, self.reader, self.author, self.original, true)
	if read.RefId != self.originalRefId || read.HeadVersion != self.churn.team.evs.headVersion() {
		t.Fatalf("%s, the refused edit changed the independently verified Team file head", phase)
	}
	t.Logf("DAY-4 %s received the typed Team storage refusal at %d bytes and verified the original signed file", phase, self.limit)
}

// Verifies the persisted quota on the restored service, then permits the
// same ordinary edit by restoring the original ops-configured allowance.
func (self *userDay4TeamQuota) recover(ctx context.Context) int {
	t := self.churn.t
	t.Helper()
	self.requireFull(ctx, "after the overlapping outage")
	network := self.churn.team
	block := self.churn.world.Block(WorldBlockEvs)
	evsRun, headVersion := block.RunCount(), network.evs.headVersion()
	self.close()
	if err := worldReconcileSidecarCounters(ctx, self.quota.quota.ReconcilePageCount); err != nil {
		t.Fatal(err)
	}
	if restored := model.NetworkStorageLimitByteCount(ctx, network.NetworkId); restored != self.originalLimit {
		t.Fatalf("the Team storage allowance returned to %d, want %d", restored, self.originalLimit)
	}
	if _, _, err := self.quota.awaitStorageListed(ctx, network.WorldNetwork, false); err != nil {
		t.Fatal(err)
	}
	resumeCtx, stopResume := context.WithTimeout(ctx, self.quota.quota.StorageGateBound)
	err := controlPlaneAwait(resumeCtx, self.quota.quota.StorageGateBound, self.quota.quota.StorageTryInterval, func() (bool, error) {
		ack, err := writeUserDay4QuotaRevision(resumeCtx, self.files, self.pending)
		if ack == nil && userDay4StorageLimitRefused(err, self.limit) {
			return false, nil
		}
		if err != nil || ack == nil {
			return false, fmt.Errorf("the recovered Team quota did not acknowledge the same edit: %v", err)
		}
		self.pending.ack = ack
		return true, nil
	})
	stopResume()
	if err != nil {
		t.Fatal(err)
	}
	ack := self.pending.ack
	if ack.PathVersion != self.original.ack.PathVersion+1 || ack.Version != headVersion+1 || ack.PushId == self.original.ack.PushId || block.RunCount() != evsRun {
		t.Fatal("the Team's resumed edit did not advance the same signed lineage once on the recovered EVS run")
	}
	current := readUserDay4QuotaRevision(ctx, t, self.reader, self.author, self.pending, true)
	old := readUserDay4QuotaRevision(ctx, t, self.reader, self.author, self.original, false)
	if current.RefId != self.originalRefId || old.RefId != self.originalRefId || current.HeadVersion != ack.Version {
		t.Fatal("the independently read Team revisions do not share the original signed ref")
	}
	self.record(self.pending, self.sequence)
	t.Logf("DAY-4 restored the Team allowance and verified one signed successor on the recovered EVS run, with %d acknowledged capacity checkpoints for the end ledger", self.pressureCount)
	return self.pressureCount + 1
}

func (self *userDay4TeamQuota) record(file userDay4QuotaRevision, sequence int) {
	self.churn.team.evs.add(&evsConcurrencyCommit{
		path: file.path, writer: self.writer.device, sequence: sequence, content: []byte(file.body),
		pushId: file.ack.PushId, version: file.ack.Version, pathVersion: file.ack.PathVersion,
		run: self.churn.world.Block(WorldBlockEvs).RunCount(),
	})
}
