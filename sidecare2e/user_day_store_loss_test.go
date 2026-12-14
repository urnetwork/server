//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"net/http"
	"path"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// A single private store GET fails on a Team-owned checkpoint. The untouched
// EVS path serves a signed file while the fault is armed. The first reader
// gets no bytes, then opens the same signed checkpoint on its next request.
func checkUserDay4StoreLoss(ctx context.Context, t testing.TB, world *World, team *WorldTeam, writer, reader *sidecart3.T3Device,
	healthyRead func(context.Context, bool) error) {
	t.Helper()
	writerIdentity, readerIdentity := writer.Sidecar().Identity(), reader.Sidecar().Identity()
	if writerIdentity == nil || readerIdentity == nil || writerIdentity.SidecarId == readerIdentity.SidecarId {
		t.Fatal("the store witness needs two independent enrolled devices")
	}

	// This repo is quiet except for the witness. Its ordinary Team quota and
	// usage are part of the final reconciliation across the network's repos.
	repo, err := team.CreateRepo(ctx, writer, protocol.RepoKind_REPO_KIND_GENERAL)
	if err != nil {
		t.Fatalf("create the Team's object-store witness repo: %v", err)
	}
	repoId := repo.RepoId()
	if _, err := team.Grant(ctx, writer, repoId, readerIdentity.SidecarId, protocol.RepoGrantRole_REPO_GRANT_ROLE_READER); err != nil {
		t.Fatalf("grant the independent reader the checkpoint: %v", err)
	}
	if _, err := worldKeysAwaitGeneration(ctx, reader, repoId, 1, defaultWorldKeysSettings()); err != nil {
		t.Fatalf("open the reader's hosted repo key before the cut: %v", err)
	}
	const filePath = "rehearsal/store-checkpoint.txt"
	payload := bytes.Repeat([]byte("The Team checkpoint remains signed while its object is unavailable.\n"), 512)
	ack, err := repo.Write(ctx, &sidecar.EvsWriteArgs{
		Path: filePath, Content: bytes.NewReader(payload), Size: int64(len(payload)),
		Versioning: sidecar.EvsVersioningOn, ForceCheckpoint: true,
	})
	if err != nil || ack == nil || ack.PushId == (sidecar.Id{}) || ack.Version != 1 || ack.PathVersion != 1 {
		t.Fatalf("commit the Team's one out-of-line checkpoint: %v", err)
	}
	readerEvs, err := reader.EvsClient()
	if err != nil {
		t.Fatalf("open the independent checkpoint reader: %v", err)
	}
	readerRepo := readerEvs.Repo(repoId)
	refId, err := readerRepo.RefIdOf(ctx, nil)
	if err != nil || refId == (sidecar.Id{}) {
		t.Fatalf("derive the fresh reader's checkpoint ref: %v", err)
	}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		step, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var body bytes.Buffer
		file, err := readerRepo.ReadHead(step, &sidecar.EvsReadArgs{Path: filePath, RefId: &refId, Fresh: true}, &body)
		return file, body.Bytes(), err
	}

	cluster, err := world.T3().Host().Blobs.SegmentCluster()
	if err != nil {
		t.Fatalf("open the private World's segment cluster: %v", err)
	}
	prefix := path.Dir(evsservice.SegmentKey(repoId, [32]byte{})) + "/"
	objects, more, err := cluster.List(sidecartest.InspectContext(ctx), prefix, "", 2)
	if err != nil || more || len(objects) != 1 || objects[0] == nil || objects[0].ByteCount <= 0 {
		t.Fatalf("locate the dedicated repo's one stored checkpoint segment: %v", err)
	}

	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	evsRun, gkmRun := evs.RunCount(), gkm.RunCount()
	fired, err := world.T3().Net().Faults().Add(&sidecartest.FaultPlan{
		Op: sidecartest.FaultOpGet, ClusterId: cluster.ClusterId(), KeyPrefix: objects[0].Key, Result: sidecartest.FailBeforeApply,
	})
	if err != nil {
		t.Fatalf("arm the private one-shot segment read fault: %v", err)
	}
	if err := healthyRead(ctx, true); err != nil {
		t.Fatalf("the other fresh signed Team read while the fault was armed: %v", err)
	}
	select {
	case <-fired:
		t.Fatal("the checkpoint fault fired before its reader requested the segment")
	default:
	}

	file, body, err := read()
	select {
	case <-fired:
	default:
		t.Fatal("the fresh EVS read did not reach the targeted object-store GET")
	}
	refusal, ok := sidecar.EvsErrorOf(err)
	if file != nil || len(body) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable ||
		refusal.Code != protocol.EvsRefusalCode_EVS_REFUSAL_UNAVAILABLE || !refusal.RefusesNothing() || refusal.RetryAfter <= 0 {
		t.Fatalf("the targeted store GET did not return a typed availability refusal with zero file bytes: %v", err)
	}

	// The framed refusal is terminal for that read. The one-shot plan is
	// consumed by the failed GET, so a new read can use the original object.
	file, body, err = read()
	if err != nil || file == nil || file.RefId != refId || file.PushId != ack.PushId || file.CommitVersion != ack.Version ||
		file.HeadVersion != ack.Version || file.Version != ack.PathVersion || file.SignerSidecarId != writerIdentity.SidecarId ||
		file.ClientId != writerIdentity.ClientId || !bytes.Equal(body, payload) {
		t.Fatalf("the independent reader did not recover the exact original signed checkpoint: %v", err)
	}
	_, evsServing := evs.Status()
	_, gkmServing := gkm.Status()
	if !evsServing || !gkmServing || evs.RunCount() != evsRun || gkm.RunCount() != gkmRun {
		t.Fatal("the segment outage interrupted a hosted service generation")
	}
	t.Log("DAY-4 verified one private segment GET failure, zero unverified bytes, and the same signed checkpoint on a fresh retry with EVS and GKM still running")
}
