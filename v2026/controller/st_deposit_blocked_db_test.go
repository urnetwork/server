package controller

// A priced deposit whose source epoch can never have a usage statement (incident
// 2026-12-11). Epoch 9's root missed its commit window, so epoch 9 has no statement and
// epoch 10's deposit can never be sized. Its task retried every minute for three days
// with the reason of a statement on its way, "not recorded yet", writing no publish row
// and logging at Info, so nothing showed that the epoch could not be paid.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// While the source epoch's root window is open the attempt waits for the statement and
// writes nothing. Once the finalized head has passed the window with no root committed
// in it, the attempt is blocked: it records one failed deposit row that says why, keeps
// it as the epoch's newest row on every later attempt, sends nothing and retries in
// minutes, not every minute. A signed price that makes the epoch zero-price ends the
// chain at the next attempt.
func TestStDepositOfASourceEpochWhoseRootMissedItsWindowIsBlocked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		stDemandDbSetup(ctx)
		key := stDemandSheetKey(tb, 0x66)
		site, _ := useStDemandSheet(tb, key)
		site.serve(stDemandSheetFile(tb, key, stDemandSheetPrice{6, 100, 5, 1000}))
		cfg := stDemandAttemptConfig()
		cfg.SettlementV2, cfg.VaultV2 = common.HexToAddress(testLedgerV2Settlement), common.HexToAddress(testLedgerV2Vault)
		cfg.ArtifactKey = stDemandSheetKey(tb, 0x67)
		if err := model.RecordStLedgerV2Activation(ctx, cfg.DeploymentKey(), &model.StLedgerV2Activation{NoId: 1, FirstEpoch: 5, VaultV2Address: strings.ToLower(cfg.VaultV2.Hex()), SettlementV2Address: strings.ToLower(cfg.SettlementV2.Hex())}); err != nil {
			tb.Fatal(err)
		}
		client := useStDemandStubClient(tb, cfg, 7)
		chain := newFakeLedgerV2Chain(&[]string{})
		SetStLedgerV2Client(chain)
		stLedgerV2Windows.Clear()
		tb.Cleanup(func() {
			SetStLedgerV2Client(nil)
			stLedgerV2Windows.Clear()
		})
		// epoch 7 starts where epoch 6 ends, and epoch 6's root window is 1,200 blocks
		start := chain.end(6)
		client.state = &StEpochState{Epoch: 7, PendingEpoch: 7, EpochStartBlock: start, TEpochBlocks: 50_400, HeadBlock: start + 600, HeadBlockTime: server.NowUtc()}
		model.CaptureStLedgerV2EpochUsers(ctx, cfg.DeploymentKey(), 1, 6, 7)

		// inside the window the statement may still come: wait, write nothing
		waiting, err := StDepositForEpoch(ctx, 7, nil)
		if err != nil || waiting.Status != model.StPublishStatusFailed || !waiting.Retry || 2*time.Minute < time.Until(waiting.RetryAt) || !strings.Contains(waiting.Reason, "usage statement is not recorded yet") {
			tb.Fatalf("inside the window: %+v, %v", waiting, err)
		}
		if rows := stDemandPublishes(ctx, cfg, 7, model.StPublishKindDeposit); len(rows) != 0 {
			tb.Fatalf("a wait wrote %d deposit rows", len(rows))
		}

		// past the window with no root in it: blocked, recorded once, nothing sent
		client.state = &StEpochState{Epoch: 7, PendingEpoch: 7, EpochStartBlock: start, TEpochBlocks: 50_400, HeadBlock: start + 1_201, HeadBlockTime: server.NowUtc()}
		for attempt := 1; attempt <= 3; attempt++ {
			blocked, err := StDepositForEpoch(ctx, 7, nil)
			if err != nil || blocked.Status != model.StPublishStatusFailed || !blocked.Retry || time.Until(blocked.RetryAt) < 4*time.Minute || !strings.Contains(blocked.Reason, "no root was committed for epoch 6 in its root window") {
				tb.Fatalf("attempt %d past the window: %+v, %v", attempt, blocked, err)
			}
			rows := stDemandPublishes(ctx, cfg, 7, model.StPublishKindDeposit)
			if len(rows) != 1 || rows[0].Status != model.StPublishStatusFailed || rows[0].Error == nil || !strings.Contains(*rows[0].Error, "epoch 6 has no usage statement and never will") {
				tb.Fatalf("attempt %d past the window: rows %+v", attempt, rows)
			}
		}
		if client.depositCount != 0 || len(client.credited) != 0 {
			tb.Fatalf("a blocked deposit sent %d, credited %v", client.depositCount, client.credited)
		}

		// the operator's signed zero price for epoch 7 ends the chain
		site.serve(stDemandSheetFile(tb, key, stDemandSheetPrice{6, 100, 5, 1000}, stDemandSheetPrice{7, 0, 0, 1000}))
		concluded, err := StDepositForEpoch(ctx, 7, nil)
		if err != nil || concluded.Status != model.StPublishStatusSkipped || concluded.Retry || !strings.HasPrefix(concluded.Reason, "price is zero: ") {
			tb.Fatalf("at zero price: %+v, %v", concluded, err)
		}
		rows := stDemandPublishes(ctx, cfg, 7, model.StPublishKindDeposit)
		if len(rows) != 2 || rows[1].Status != model.StPublishStatusSkipped {
			tb.Fatalf("at zero price: rows %+v", rows)
		}
		if client.depositCount != 0 || len(client.credited) != 0 {
			tb.Fatalf("a zero-price deposit sent %d, credited %v", client.depositCount, client.credited)
		}
	})
}
