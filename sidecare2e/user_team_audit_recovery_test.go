//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

func TestE2eUserTeam8HostedAuditRecovery(t *testing.T) {
	interfaces, err := net.Interfaces()
	if err != nil || len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 || interfaces[0].Flags&net.FlagUp == 0 {
		t.Fatalf("the hosted audit recovery fixture needs an isolated, up loopback interface: %v", err)
	}
	runUserTeam8HostedAudit(t, true, true)
}

// Finds Ana's filed checkpoint among the entries Gil has already opened and verified.
func (checkpoint *userTeam8Checkpoint) signedPlacement(t testing.TB) (*sidecar.RecordReadEntry, *sidecar.RecordEntryCopy) {
	t.Helper()
	entries, _ := checkpoint.reader.Reader().EntriesOfKinds(checkpoint.ref.LogId, 0, sidecar.RecordKindCheckpoint)
	var signed *sidecar.RecordReadEntry
	for _, entry := range entries {
		var body protocol.LogCheckpointBody
		if entry == nil || proto.Unmarshal(entry.Body, &body) != nil || body.GetBatch() != checkpoint.result.Batch {
			continue
		}
		if signed != nil || !bytes.Equal(body.GetNote(), checkpoint.result.Note) || entry.BodyInvalid ||
			entry.State != sidecar.RecordEntryLive || entry.Header == nil || entry.Header.Header == nil ||
			!bytes.Equal(entry.Header.Header.GetWriterSidecarId(), checkpoint.writer.Bytes()) {
			t.Fatal("Gil's checkpoint stream did not contain the one authorized signed note")
		}
		signed = entry
	}
	if signed == nil || len(signed.Copies) != 1 || signed.Copies[0] == nil {
		t.Fatal("Gil could not locate exactly one verified EVS placement for the checkpoint")
	}
	placement := signed.Copies[0]
	if _, ok := sidecar.RecordStreamPathCounter(placement.Path); !ok || placement.StreamSidecarId != checkpoint.writer || placement.Version == 0 {
		t.Fatal("the checkpoint was not placed in Ana's original signed record stream")
	}
	return signed, placement
}

// Repeats Gil's own file-version read against the hosted EVS block, while the
// authenticated admin API serves the same verified audit chain throughout.
func userTeam8RecoverHostedAudit(ctx context.Context, t testing.TB, world *World, gil *sidecart3.T3Device, checkpoint *userTeam8Checkpoint, checkPages func()) {
	t.Helper()
	entry, placement := checkpoint.signedPlacement(t)
	var signature bridge.Signed
	if err := proto.Unmarshal(entry.SignedBytes, &signature); err != nil || len(signature.GetSignature()) == 0 {
		t.Fatalf("decode Gil's verified checkpoint entry signature: %v", err)
	}
	repo := evsFileModeEvs(t, gil).Repo(checkpoint.ref.LogId)
	args := &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(checkpoint.writer), Path: placement.Path, Fresh: true}
	var original bytes.Buffer
	before, err := repo.ReadHead(ctx, args, &original)
	if err != nil || before == nil || before.Path != placement.Path || before.Version == 0 || before.CommitVersion != placement.Version ||
		before.RefId == (sidecar.Id{}) || before.PushId == (sidecar.Id{}) || before.SignerSidecarId != checkpoint.writer {
		t.Fatalf("Gil could not read Ana's original signed checkpoint version from hosted EVS: %v", err)
	}
	var stored protocol.RecordEntry
	if err := proto.Unmarshal(original.Bytes(), &stored); err != nil || !proto.Equal(stored.GetHeader(), &signature) ||
		sidecar.RecordLeafHash(stored.GetHeader().GetBody()) != entry.Leaf {
		t.Fatalf("the checkpoint's stored bytes did not match Gil's verified signed leaf: %v", err)
	}
	args.Version = before.Version
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var data bytes.Buffer
		info, err := repo.ReadVersion(window, args, &data)
		return info, data.Bytes(), err
	}

	evs, gkm := world.Block(WorldBlockEvs), world.Block(WorldBlockGkm)
	if evs == nil || gkm == nil || evs.RunCount() != 1 || gkm.RunCount() != 1 {
		t.Fatal("the companion requires its original owned EVS and GKM runs")
	}
	// Verify the paged response, including its redaction canaries, before the cut.
	checkPages()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the fixture's hosted EVS: %v", err)
	}
	info, data, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(data) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("Gil's fresh checkpoint read did not return a retryable EVS 503 with zero bytes: %v", err)
	}
	t.Log("TEAM-8 Gil observed hosted EVS 503 with zero checkpoint bytes")
	checkPages()
	if _, available := evs.Status(); available || evs.RunCount() != 1 {
		t.Fatal("the owned EVS block did not stay stopped through Gil's checkpoint read and audit pages")
	}
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the fixture's hosted EVS on its original stores: %v", err)
	}
	if _, available := evs.Status(); !available || evs.RunCount() != 2 {
		t.Fatal("the owned EVS block did not return for exactly one new run")
	}
	if _, available := gkm.Status(); !available || gkm.RunCount() != 1 {
		t.Fatal("the original GKM block did not stay available")
	}
	info, data, err = read()
	if err != nil || info == nil || info.Path != before.Path || info.RefId != before.RefId || info.Version != before.Version ||
		info.CommitVersion != before.CommitVersion || info.PushId != before.PushId || info.SignerSidecarId != before.SignerSidecarId ||
		info.GitOid != before.GitOid || !bytes.Equal(data, original.Bytes()) {
		t.Fatalf("Gil did not recover the original verified signed checkpoint bytes and placement: %v", err)
	}
	checkpoint.verify(ctx, t)
	checkPages()
	t.Log("TEAM-8 Gil recovered the same signed checkpoint, inclusion proof and ordered audit pages after one EVS restart")
}
