//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"google.golang.org/protobuf/proto"
)

type userHelpStockRun struct {
	seed        string
	chaos       bool
	verified    bool
	completed   bool
	cuts        int
	storeFaults atomic.Int64
}

func readUserHelpStock(t testing.TB) *userHelpStockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	mode, modeSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !modeSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || os.Getenv("SIDECAR_E2E_VARIANT") != "default" ||
		(mode != "0" && mode != "1") || err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("HELP-1 scheduling requires the default stack variant, a canonical decimal seed, and an explicit chaos mode")
	}
	return &userHelpStockRun{seed: seedText, chaos: mode == "1"}
}

func (stock *userHelpStockRun) report(t testing.TB) {
	t.Helper()
	if t.Failed() || t.Skipped() {
		return
	}
	wantCuts := 0
	if stock.chaos {
		wantCuts = 1
	}
	if storeFaults := stock.storeFaults.Load(); !stock.completed || !stock.verified || stock.cuts != wantCuts || storeFaults != 0 {
		t.Fatalf("HELP-1 completed=%t, verified report=%t, observed %d EVS outages (want %d) and %d store fault plans",
			stock.completed, stock.verified, stock.cuts, wantCuts, storeFaults)
	}
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"HELP-1","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		stock.seed, stock.chaos, stock.cuts)
}

// The admitted phone opens the report's device-signed record in its member
// vault. That record binds the real approval and the body captured over TLS.
func (stock *userHelpStockRun) checkApprovedReport(ctx context.Context, t testing.TB, world *World, laptop, phone *sidecart3.T3Device,
	writer *sidecar.SidecarRecord, reader *sidecar.RecordReader, vault, approval, run sidecar.Id, post *userHelpPost) {
	t.Helper()
	if err := writer.Flush(ctx); err != nil {
		t.Fatalf("flush the laptop's support report record: %v", err)
	}
	if err := reader.Sync(ctx, vault); err != nil {
		t.Fatalf("sync the approved report on Sam's phone: %v", err)
	}
	digest := sha256.Sum256(post.Raw)
	clientRef, err := hex.DecodeString(post.Body.ClientRef)
	if err != nil || len(clientRef) != 16 {
		t.Fatal("the mock support service did not receive a valid client ref")
	}
	writerId := laptop.Sidecar().Identity().SidecarId
	entries, _ := reader.EntriesOfKinds(vault, 0, sidecar.RecordKindSupportMessage)
	var written *sidecar.RecordReadEntry
	for _, entry := range entries {
		body := &protocol.SupportMessageBody{}
		if proto.Unmarshal(entry.Body, body) != nil || !bytes.Equal(body.GetBodySha256(), digest[:]) {
			continue
		}
		if written != nil || entry.BodyInvalid || entry.State != sidecar.RecordEntryLive ||
			entry.Header == nil || entry.Header.Header == nil || len(entry.SignedBytes) == 0 || len(entry.Copies) != 1 ||
			entry.Copies[0].StreamSidecarId != writerId || !bytes.Equal(entry.Header.Header.GetWriterSidecarId(), writerId.Bytes()) ||
			!bytes.Equal(entry.Header.Header.GetRunId(), run.Bytes()) || !bytes.Equal(body.GetApprovalId(), approval.Bytes()) ||
			!bytes.Equal(body.GetClientRef(), clientRef) || body.GetBodyBytes() != uint64(len(post.Raw)) ||
			body.GetProduct() != sidecar.SupportProductUrnetwork || body.GetEntry() != userHelpEntry ||
			body.GetDisclosureVersion() != 1 || body.GetText() != userHelpMcpText || len(body.GetFiles()) != 0 || body.GetBundle() != nil {
			t.Fatal("the phone's signed support entry did not bind the one approved text report and its posted body")
		}
		written = entry
	}
	if written == nil {
		t.Fatal("the phone's verified vault did not contain the posted report's signed body commitment")
	}
	copy := written.Copies[0]
	header := &bridge.Signed{}
	if err := proto.Unmarshal(written.SignedBytes, header); err != nil {
		t.Fatalf("open the support report's verified signed header: %v", err)
	}
	repo := phone.Sidecar().EvsClient().Repo(vault)
	args := &sidecar.EvsReadArgs{RefName: sidecar.RecordStreamRefName(writerId), Path: copy.Path, Fresh: true}
	read := func() (*sidecar.EvsFileInfo, []byte, error) {
		window, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		var content bytes.Buffer
		info, err := repo.ReadHead(window, args, &content)
		return info, content.Bytes(), err
	}
	checkSigned := func(info *sidecar.EvsFileInfo, content []byte, err error) {
		t.Helper()
		if err != nil || info == nil || info.Path != copy.Path || info.CommitVersion != copy.Version ||
			info.RefId == (sidecar.Id{}) || info.PushId == (sidecar.Id{}) || info.SignerSidecarId != writerId {
			t.Fatalf("Sam's phone could not verify the original support report commit: %v", err)
		}
		entry := &protocol.RecordEntry{}
		if err := proto.Unmarshal(content, entry); err != nil || !proto.Equal(entry.GetHeader(), header) {
			t.Fatalf("the hosted file did not hold the verified support report signature: %v", err)
		}
	}
	beforeInfo, before, err := read()
	checkSigned(beforeInfo, before, err)
	stock.verified = true
	t.Log("HELP-1 Sam's phone verified the signed approved support report and exact posted body digest")
	if !stock.chaos {
		return
	}

	block := world.Block(WorldBlockEvs)
	runs := block.RunCount()
	if err := world.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop the report's hosted EVS block: %v", err)
	}
	info, content, err := read()
	refusal, ok := sidecar.EvsErrorOf(err)
	if info != nil || len(content) != 0 || !ok || refusal.Status != http.StatusServiceUnavailable || !refusal.RefusesNothing() {
		t.Fatalf("Sam's phone did not get a retryable EVS 503 with zero report bytes: %v", err)
	}
	if _, available := block.Status(); available || block.RunCount() != runs {
		t.Fatal("EVS did not stay stopped through the phone's report read")
	}
	t.Log("HELP-1 Sam's phone observed retryable EVS 503 with zero report bytes")
	if err := world.Start(WorldBlockEvs); err != nil {
		t.Fatalf("restart the report's hosted EVS block: %v", err)
	}
	if block.RunCount() != runs+1 {
		t.Fatal("the hosted EVS block did not restart exactly once")
	}
	afterInfo, after, err := read()
	checkSigned(afterInfo, after, err)
	if beforeInfo.RefId != afterInfo.RefId || beforeInfo.Version != afterInfo.Version || beforeInfo.PushId != afterInfo.PushId || !bytes.Equal(before, after) {
		t.Fatal("Sam's phone read a changed signed support report after EVS recovered")
	}
	stock.cuts++
	t.Log("HELP-1 Sam's phone recovered the exact signed support report after EVS restarted")
}
