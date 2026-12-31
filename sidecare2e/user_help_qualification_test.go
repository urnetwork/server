//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
	"google.golang.org/protobuf/proto"
)

// Sam's phone opens the vault's signed entry of the message he approved, which binds his one-use approval, the run that
// wrote it and the exact bytes the workspace holds. In a chaos run evs stops here: the phone reads nothing of the entry,
// and the same bytes once evs is back.
func (self *help1Desk) checkReport(ctx context.Context, t testing.TB, run *safeQualification, row *sidecar.RecordPendingApproval, message *sidecartest.FakeSupportMessage) {
	t.Helper()
	approvalId := row.Request.ApprovalId()
	status, err := self.gate.Inbox().Status(approvalId)
	if err != nil || status == nil || status.State != sidecar.ApprovalStatusSpent || status.Uses != 1 || status.UsedCount != 1 {
		t.Fatalf("the sent message did not spend Sam's approval once: %+v, %v", status, err)
	}
	if err := flushCaseRecord(ctx, self.laptopRecord); err != nil {
		t.Fatalf("flush the laptop's record: %v", err)
	}
	if err := self.phoneRecord.Reader().Sync(ctx, self.vaultId); err != nil {
		t.Fatalf("read the laptop's record on Sam's phone: %v", err)
	}
	digest := sha256.Sum256(message.Raw)
	clientRef, err := hex.DecodeString(message.ClientRef)
	if err != nil {
		t.Fatal(err)
	}
	writerId := self.laptop.Sidecar().Identity().SidecarId
	entries, _ := self.phoneRecord.Reader().EntriesOfKinds(self.vaultId, 0, sidecar.RecordKindSupportMessage)
	var written *sidecar.RecordReadEntry
	for _, entry := range entries {
		body := &protocol.SupportMessageBody{}
		if proto.Unmarshal(entry.Body, body) != nil || !bytes.Equal(body.GetBodySha256(), digest[:]) {
			continue
		}
		if written != nil || entry.BodyInvalid || entry.State != sidecar.RecordEntryLive ||
			entry.Header == nil || entry.Header.Header == nil || len(entry.SignedBytes) == 0 || len(entry.Copies) != 1 ||
			entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) ||
			!bytes.Equal(entry.Header.Header.GetRunId(), row.Request.Request.GetRunId()) || !bytes.Equal(body.GetApprovalId(), approvalId.Bytes()) ||
			!bytes.Equal(body.GetClientRef(), clientRef) || body.GetBodyBytes() != uint64(len(message.Raw)) ||
			body.GetProduct() != sidecar.SupportProductUrnetwork || body.GetEntry() != message.Entry ||
			body.GetDisclosureVersion() != 1 || body.GetText() != message.Body.Text || len(body.GetFiles()) != 0 || body.GetBundle() != nil {
			t.Fatalf("the vault's entry does not bind the one approved message and its bytes: %+v", body)
		}
		written = entry
	}
	if written == nil {
		t.Fatal("Sam's vault holds no signed entry of the message the workspace was sent")
	}
	header := &bridge.Signed{}
	if err := proto.Unmarshal(written.SignedBytes, header); err != nil {
		t.Fatalf("open the entry's signed header: %v", err)
	}
	place := written.Copies[0]
	repo := self.phone.app.Core().EvsClient().Repo(self.vaultId)
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		info, err := repo.ReadHead(window, &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: place.Path, Fresh: true}, &content)
		return info, content.Bytes(), err
	}
	signed := func() (*sidecar.EvsFileInfo, []byte) {
		t.Helper()
		info, content, err := read()
		if err != nil || info == nil || info.Path != place.Path || info.CommitVersion != place.Version || info.SignerSidecarId != writerId {
			t.Fatalf("Sam's phone does not verify the entry's commit: %+v, %v", info, err)
		}
		entry := &protocol.RecordEntry{}
		if err := proto.Unmarshal(content, entry); err != nil || !proto.Equal(entry.GetHeader(), header) {
			t.Fatalf("the hosted file does not hold the entry's signature: %v", err)
		}
		return info, content
	}
	beforeInfo, before := signed()
	run.passThrough(t, 0, func() {
		block := self.world.Block(WorldBlockEvs)
		runCount := block.RunCount()
		if err := self.world.Stop(WorldBlockEvs); err != nil {
			t.Fatalf("stop evs: %v", err)
		}
		info, content, err := read()
		refusal, refused := sidecar.EvsErrorOf(err)
		if info != nil || len(content) != 0 || !refused || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
			t.Fatalf("with evs stopped Sam's phone reads %d bytes: %v", len(content), err)
		}
		if err := self.world.Start(WorldBlockEvs); err != nil {
			t.Fatalf("start evs again: %v", err)
		}
		if block.RunCount() != runCount+1 {
			t.Fatalf("evs ran %d times before its outage and %d after", runCount, block.RunCount())
		}
		afterInfo, after := signed()
		if beforeInfo.RefId != afterInfo.RefId || beforeInfo.Version != afterInfo.Version || beforeInfo.PushId != afterInfo.PushId || !bytes.Equal(before, after) {
			t.Fatal("Sam's phone reads another entry after evs came back")
		}
	})
}
