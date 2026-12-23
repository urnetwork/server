package controller

// The cap safe harbor (sn settlement amendment version 5) on the operator's side. A
// priced deposit whose source epoch's v2 root is not committed waited for a statement
// that could not exist yet, and after a missed window was blocked: validators gave the
// pool no weight from the epoch's start until the root was committed, and none for the
// whole epoch once it missed its window (epochs 7 to 8 and 9 to 10). Under the signed
// entry the deposit is exactly the cap, sent at once, which validators judge compliant
// then. These tests use nothing the safe harbor added, so they run on a tree without
// it, and fail there.

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// stCapSafeHarborTestLine is the version 5 line for no 1 of chain 964 sn 25 from
// fromEpoch, written out so the test holds the server to the design's words.
func stCapSafeHarborTestLine(fromEpoch uint64) string {
	return fmt.Sprintf("UR settlement amendment v5: chain 964, sn 25, no 1, from epoch %d, cap safe harbor, deposit exactly the epoch cap, compliant while the source root is not committed or once its statement verifies, pool weight from last verified usage within 8 epochs", fromEpoch)
}

// stCapSafeHarborTestHold makes the deployment hold a verified amendments file of
// lines, each signed by key, which it pins as the deployment's amendment signer: the
// copy every settlement read stores, which the deposit reads without fetching.
func stCapSafeHarborTestHold(tb testing.TB, ctx context.Context, cfg *StConfig, key *ecdsa.PrivateKey, lines ...string) {
	tb.Helper()
	var file strings.Builder
	file.WriteString("sn: 25\n")
	if len(lines) > 0 {
		file.WriteString("signed_amendments:\n")
	}
	for _, line := range lines {
		signature, err := crypto.Sign(crypto.Keccak256(fmt.Appendf(nil, "\x19Ethereum Signed Message:\n%d%s", len(line), line)), key)
		if err != nil {
			tb.Fatal(err)
		}
		signature[crypto.RecoveryIDOffset] += 27
		fmt.Fprintf(&file, "  - line: \"%s\"\n    signature: \"0x%x\"\n", line, signature)
	}
	tb.Cleanup(Testing_SetStAmendments("http://127.0.0.1:9/amendments.yml", crypto.PubkeyToAddress(key.PublicKey), cfg.ChainId, uint16(cfg.Netuid)))
	model.SaveStAmendments(ctx, cfg.DeploymentKey(), []byte(file.String()))
}

// stCapSafeHarborTestDeposit runs epoch 7's deposit with epoch 6's root not committed,
// the finalized head past the start of epoch 7 by headPast blocks (the root window is
// 1,200), and the amendments file holding lines. The price for epoch 7 is the signed
// entry from epoch 6, with a cap of 1,000 rao.
func stCapSafeHarborTestDeposit(t *testing.T, headPast uint64, lines func(*ecdsa.PrivateKey) []string, check func(testing.TB, context.Context, *StConfig, *stDemandStubClient, *StPublishOutcome, error)) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		stDemandDbSetup(ctx)
		key := stDemandSheetKey(tb, 0x76)
		site, _ := useStDemandSheet(tb, key)
		site.serve(stDemandSheetFile(tb, key, stDemandSheetPrice{6, 100, 5, 1000}))
		cfg := stDemandAttemptConfig()
		cfg.SettlementV2, cfg.VaultV2 = common.HexToAddress(testLedgerV2Settlement), common.HexToAddress(testLedgerV2Vault)
		cfg.ArtifactKey = stDemandSheetKey(tb, 0x77)
		if err := model.RecordStLedgerV2Activation(ctx, cfg.DeploymentKey(), &model.StLedgerV2Activation{NoId: 1, FirstEpoch: 5, VaultV2Address: strings.ToLower(cfg.VaultV2.Hex()), SettlementV2Address: strings.ToLower(cfg.SettlementV2.Hex())}); err != nil {
			tb.Fatal(err)
		}
		stCapSafeHarborTestHold(tb, ctx, cfg, key, lines(key)...)
		client := useStDemandStubClient(tb, cfg, 7)
		chain := newFakeLedgerV2Chain(&[]string{})
		SetStLedgerV2Client(chain)
		stLedgerV2Windows.Clear()
		tb.Cleanup(func() {
			SetStLedgerV2Client(nil)
			stLedgerV2Windows.Clear()
		})
		start := chain.end(6)
		client.state = &StEpochState{Epoch: 7, PendingEpoch: 7, EpochStartBlock: start, TEpochBlocks: 50_400, HeadBlock: start + headPast, HeadBlockTime: server.NowUtc()}
		model.CaptureStLedgerV2EpochUsers(ctx, cfg.DeploymentKey(), 1, 6, 7)
		outcome, err := StDepositForEpoch(ctx, 7, nil)
		check(tb, ctx, cfg, client, outcome, err)
	})
}

// requireStCapSafeHarborDeposit requires the deposit sent at once, exactly the cap.
func requireStCapSafeHarborDeposit(tb testing.TB, ctx context.Context, cfg *StConfig, client *stDemandStubClient, outcome *StPublishOutcome, err error) {
	tb.Helper()
	if err != nil || outcome.Status != model.StPublishStatusConfirmed || outcome.Retry {
		tb.Fatalf("a cap deposit under the cap safe harbor while epoch 6's root is not committed: want it confirmed, got %+v, %v", outcome, err)
	}
	if len(client.credited) != 1 || client.credited[0].Int64() != 1000 {
		tb.Fatalf("credited %v, want the cap, 1000 rao", client.credited)
	}
	for _, row := range stDemandPublishes(ctx, cfg, 7, model.StPublishKindDeposit) {
		if row.Error != nil && strings.Contains(*row.Error, "never will") {
			tb.Fatalf("a blocked row beside the cap deposit: %+v", row)
		}
	}
}

// The root cause, inside the window: epoch 6's root is not committed yet. Without the
// safe harbor the deposit waited for epoch 6's statement, and validators gave the pool
// no weight until the root was committed.
func TestStCapSafeHarborDepositsTheCapWhileTheRootIsPending(t *testing.T) {
	stCapSafeHarborTestDeposit(t, 600, func(*ecdsa.PrivateKey) []string { return []string{stCapSafeHarborTestLine(7)} }, requireStCapSafeHarborDeposit)
}

// The root cause after the window: epoch 6's root missed it. Without the safe harbor
// the deposit was blocked, and the pool had no weight for all of epoch 7.
func TestStCapSafeHarborDepositsTheCapAfterAMissedRoot(t *testing.T) {
	stCapSafeHarborTestDeposit(t, 1_201, func(*ecdsa.PrivateKey) []string { return []string{stCapSafeHarborTestLine(7)} }, requireStCapSafeHarborDeposit)
}

// Without the entry in force, here from epoch 8, nothing changes: the deposit waits
// inside the window, and after it is blocked, sending nothing.
func TestStCapSafeHarborWithoutItsEntryNothingChanges(t *testing.T) {
	later := func(*ecdsa.PrivateKey) []string { return []string{stCapSafeHarborTestLine(8)} }
	stCapSafeHarborTestDeposit(t, 600, later, func(tb testing.TB, ctx context.Context, cfg *StConfig, client *stDemandStubClient, outcome *StPublishOutcome, err error) {
		if err != nil || outcome.Status != model.StPublishStatusFailed || !outcome.Retry || !strings.Contains(outcome.Reason, "usage statement is not recorded yet") || len(client.credited) != 0 {
			tb.Fatalf("inside the window: %+v, %v, credited %v", outcome, err, client.credited)
		}
	})
	stCapSafeHarborTestDeposit(t, 1_201, later, func(tb testing.TB, ctx context.Context, cfg *StConfig, client *stDemandStubClient, outcome *StPublishOutcome, err error) {
		if err != nil || outcome.Status != model.StPublishStatusFailed || !strings.Contains(outcome.Reason, "no root was committed for epoch 6 in its root window") || len(client.credited) != 0 {
			tb.Fatalf("past the window: %+v, %v, credited %v", outcome, err, client.credited)
		}
	})
	// A held file without the entry changes nothing either.
	stCapSafeHarborTestDeposit(t, 1_201, func(*ecdsa.PrivateKey) []string { return nil }, func(tb testing.TB, ctx context.Context, cfg *StConfig, client *stDemandStubClient, outcome *StPublishOutcome, err error) {
		if err != nil || outcome.Status != model.StPublishStatusFailed || len(client.credited) != 0 {
			tb.Fatalf("no entry: %+v, %v, credited %v", outcome, err, client.credited)
		}
	})
}
