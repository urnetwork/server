package controller

// st_epoch_close_autonomy_db_test.go — P2 of sn EPOCH-CLOSE-AUTONOMY.md §5: twelve
// consecutive SN25 epochs close on the server with nothing changed between them.
// Owner 2026-12-15: "we need each epoch to be able to close itself without
// requiring a deploy or any config/vault update", and "I want each epoch to close
// on time automatically as part of the normal operation".
//
// One deployment runs the real deposit chain (StDepositForEpoch, under the one
// signed price entry and the one signed cap safe harbor line, amendment v5) and the
// real v2 epoch step (stLedgerV2RunEpoch, over the driver's fake vault2 and ledger
// builder) through epochs 5 to 17, with the sync turn's missed-window check after
// each window. The epochs hold a root committed late in its window (7), a missed
// root (8), a zero-demand epoch whose root is skipped (10), two misses in a row (11,
// 12), an epoch whose usage prices far over the cap (14), and a quarantined row
// (15). Every deposit goes out at the boundary as exactly the cap and is never
// blocked; every epoch's close, commit, skip or miss concludes with no retries
// piling up; each committed root gets its statement; each epoch with no root is
// alerted as a missed window, once. Between epochs nothing changes: the same
// StConfig instance with the same fields, the same price sheet bytes held, the
// same amendments file held, the same builder and clients (no deploy, no
// configuration or vault change, no signature).
//
// The scheduled shadow close catching an injected defect days ahead is pinned on
// the real builder by TestStLedgerV2ScheduledShadowCloseCatchesTheEpoch9DefectDaysAhead,
// and the quarantined root passing the validators' audit by
// TestStLedgerV2QuarantinedRootPassesTheValidatorsAudit.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/urfoundation/sn/v2026/ledger"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// What happens to one epoch's root in the proof.
type stAutonomyRoot int

const (
	stAutonomyCommitted stAutonomyRoot = iota
	stAutonomyLate
	stAutonomyMissed
	stAutonomyZeroDemand
	stAutonomyOverCap
	stAutonomyQuarantined
)

// A ledger builder for the proof: the driver's fake, which fails every build of a
// missed epoch's root with a defect no quarantine covers (a build past its bound),
// and a quarantined epoch's root with a row-level invariant unless the build is
// quarantined.
type stAutonomyBuilder struct {
	*fakeLedgerBuilder
	missed      map[uint64]bool
	quarantined map[uint64]bool
}

func (self *stAutonomyBuilder) Build(ctx context.Context, input *StLedgerV2BuildInput) (*StLedgerV2Build, error) {
	if self.missed[input.Epoch] {
		return nil, errors.New("the build ran past its bound")
	}
	if self.quarantined[input.Epoch] && input.Epochs[len(input.Epochs)-1].Rows == nil {
		quarantine := stLedgerV2QuarantineOf(ctx)
		if quarantine == nil {
			return nil, fmt.Errorf("bindingAt batch: %w", &stBindingRowError{index: 0, message: "binding boundary row 0 has divergent active records"})
		}
		quarantine.add(&StLedgerV2QuarantinedRow{Epoch: input.Epoch, ClientId: "a client", Reason: "binding boundary row 0 has divergent active records", StartActive: true, CloseActive: true, HeadExcluded: true})
	}
	return self.fakeLedgerBuilder.Build(ctx, input)
}

func TestStEpochCloseAutonomyTwelveEpochsCloseWithNothingChanged(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := context.Background()
		stDemandDbSetup(ctx)

		// --- once, before epoch 5: the deployment as it stands ---
		key := stDemandSheetKey(tb, 0x91)
		site, sheetStore := useStDemandSheet(tb, key)
		const capRao = 1_000
		// one standing priced entry, from epoch 6, in force for good
		site.serve(stDemandSheetFile(tb, key, stDemandSheetPrice{6, 100, 5, capRao}))
		cfg := stDemandAttemptConfig()
		cfg.SettlementV2, cfg.VaultV2 = common.HexToAddress(testLedgerV2Settlement), common.HexToAddress(testLedgerV2Vault)
		cfg.ArtifactKey = stDemandSheetKey(tb, 0x92)
		deploymentKey := cfg.DeploymentKey()
		if err := model.RecordStLedgerV2Activation(ctx, deploymentKey, &model.StLedgerV2Activation{NoId: 1, FirstEpoch: 5, VaultV2Address: strings.ToLower(cfg.VaultV2.Hex()), SettlementV2Address: strings.ToLower(cfg.SettlementV2.Hex())}); err != nil {
			tb.Fatal(err)
		}
		// the one signed cap safe harbor line, from epoch 6
		stCapSafeHarborTestHold(tb, ctx, cfg, key, stCapSafeHarborTestLine(6))
		client := useStDemandStubClient(tb, cfg, 6)
		log := []string{}
		chain := newFakeLedgerV2Chain(&log)
		SetStLedgerV2Client(chain)
		fake := newFakeLedgerBuilder(&log)
		builder := &stAutonomyBuilder{fakeLedgerBuilder: fake, missed: map[uint64]bool{}, quarantined: map[uint64]bool{}}
		SetStLedgerBuilder(builder)
		SetStLedgerV2ObjectStore(server.NewLocalBlobStore(tb.TempDir(), "test"))
		resetLedgerV2Caches()
		alerts := captureLedgerV2Alerts(tb)
		tb.Cleanup(func() {
			SetStLedgerV2Client(nil)
			SetStLedgerBuilder(nil)
			SetStLedgerV2ObjectStore(nil)
			resetLedgerV2Caches()
		})
		for epoch := uint64(5); epoch <= 18; epoch++ {
			client.authority[epoch] = stDemandAuthority(epoch, cfg.PolicyHash)
			fake.earners[epoch] = [][32]byte{ledgerV2Coldkey(1), ledgerV2Coldkey(byte(epoch))}
		}
		// epoch 5, the pool's first v2 epoch, was funded with one cap
		chain.emission[5] = capRao

		roots := map[uint64]stAutonomyRoot{
			5: stAutonomyCommitted, 6: stAutonomyCommitted, 7: stAutonomyLate, 8: stAutonomyMissed, 9: stAutonomyCommitted,
			10: stAutonomyZeroDemand, 11: stAutonomyMissed, 12: stAutonomyMissed, 13: stAutonomyCommitted,
			14: stAutonomyOverCap, 15: stAutonomyQuarantined, 16: stAutonomyCommitted,
		}
		delete(fake.earners, 10)
		for epoch, root := range roots {
			builder.missed[epoch] = root == stAutonomyMissed
			builder.quarantined[epoch] = root == stAutonomyQuarantined
		}

		// what nothing may change between epochs
		cfgBefore := *cfg
		var sheetBefore, amendmentsBefore []byte
		unchanged := func(epoch uint64) {
			tb.Helper()
			if stConfig() != cfg || !reflect.DeepEqual(*stConfig(), cfgBefore) {
				tb.Fatalf("after epoch %d the st.yml configuration changed", epoch)
			}
			if stLedgerBuilder() != builder || stLedgerV2Client() != chain || stClient() != client {
				tb.Fatalf("after epoch %d a builder or client was replaced", epoch)
			}
			if !bytes.Equal(sheetStore.raw, sheetBefore) {
				tb.Fatalf("after epoch %d the price sheet held changed", epoch)
			}
			if !bytes.Equal(model.GetStAmendments(ctx, deploymentKey), amendmentsBefore) {
				tb.Fatalf("after epoch %d the amendments file held changed", epoch)
			}
		}
		// the step's outcome, run until it concludes at the given heads
		step := func(epoch uint64, heads ...uint64) *StPublishOutcome {
			tb.Helper()
			var outcome *StPublishOutcome
			for _, head := range heads {
				chain.head = head
				// the validators approve the pending root
				chain.approvals = chain.quorum
				var err error
				if outcome, err = StLedgerV2RunStep(ctx, &StLedgerV2Step{Kind: StLedgerV2StepEpoch, Epoch: epoch}); err != nil {
					tb.Fatalf("epoch %d step: %v", epoch, err)
				}
			}
			return outcome
		}
		// the usage statement step's record for a committed root
		statement := func(epoch uint64, totalBytes uint64) {
			tb.Helper()
			model.CaptureStLedgerV2EpochUsers(ctx, deploymentKey, 1, epoch, 7)
			chunks := []string{ledger.RefOf(fmt.Appendf(nil, "epoch %d rows", epoch)).String()}
			_, payload, envelope, err := stLedgerV2SealStatement(cfg, &stLedgerV2StatementInput{Epoch: epoch, Authority: client.authority[epoch], Chunks: chunks, TotalBytes: totalBytes, Rows: 2, Users: 7})
			if err != nil {
				tb.Fatal(err)
			}
			if err := model.RecordStLedgerV2EpochStatement(ctx, deploymentKey, 1, epoch, totalBytes, 2, envelope.ContentHash, payload); err != nil {
				tb.Fatal(err)
			}
		}
		// the deposit for epoch at head, which must be exactly the cap
		deposit := func(epoch uint64, head uint64) {
			tb.Helper()
			client.credited, client.deposited = nil, big.NewInt(0)
			client.state = &StEpochState{Epoch: epoch, PendingEpoch: epoch, EpochStartBlock: chain.end(epoch - 1), TEpochBlocks: chain.epochBlocks, HeadBlock: head, HeadBlockTime: server.NowUtc()}
			chain.head = head
			outcome, err := StDepositForEpoch(ctx, epoch, nil)
			if err != nil || outcome.Status != model.StPublishStatusConfirmed || outcome.Retry {
				tb.Fatalf("epoch %d deposit: %+v, %v", epoch, outcome, err)
			}
			if len(client.credited) != 1 || client.credited[0].Int64() != capRao {
				tb.Fatalf("epoch %d deposit credited %v, want exactly the cap, %d rao", epoch, client.credited, capRao)
			}
			for _, row := range stDemandPublishes(ctx, cfg, epoch, model.StPublishKindDeposit) {
				if row.Error != nil && strings.Contains(*row.Error, "never will") {
					tb.Fatalf("epoch %d deposit was blocked: %+v", epoch, row)
				}
			}
			if rows := len(stDemandPublishes(ctx, cfg, epoch, model.StPublishKindDeposit)); 2 < rows {
				tb.Fatalf("epoch %d deposit took %d rows", epoch, rows)
			}
			// vault2 is funded with it at the close
			chain.emission[epoch] = capRao
		}
		missedWindows := []string{}
		for epoch := uint64(6); epoch <= 17; epoch++ {
			ended := epoch - 1
			end := chain.end(ended)
			root := roots[ended]

			// the boundary: the new epoch's deposit goes out at once, before the
			// ended epoch's root, unless the proof holds it until after the root
			if root != stAutonomyOverCap {
				deposit(epoch, end+5)
			}

			// the ended epoch's close and root
			var outcome *StPublishOutcome
			switch root {
			case stAutonomyCommitted, stAutonomyOverCap:
				outcome = step(ended, end+10)
				requireLedgerV2Outcome(tb, outcome, model.StPublishStatusConfirmed, false, "")
			case stAutonomyLate:
				outcome = step(ended, end+chain.window-5)
				requireLedgerV2Outcome(tb, outcome, model.StPublishStatusConfirmed, false, "")
			case stAutonomyMissed:
				if retried := step(ended, end+10); retried.Status != model.StPublishStatusFailed || !retried.Retry {
					tb.Fatalf("epoch %d's failing build: %+v", ended, retried)
				}
				outcome = step(ended, end+chain.window+1)
				requireLedgerV2Outcome(tb, outcome, model.StPublishStatusMissed, false, "commit window closed")
				missedWindows = append(missedWindows, StLedgerV2AlertMissedCommitWindow+fmt.Sprintf(" epoch %d", ended))
			case stAutonomyZeroDemand:
				outcome = step(ended, end+10)
				requireLedgerV2Outcome(tb, outcome, model.StPublishStatusSkipped, false, ErrStLedgerV2NoRoot.Error())
				missedWindows = append(missedWindows, StLedgerV2AlertMissedCommitWindow+fmt.Sprintf(" epoch %d", ended))
			case stAutonomyQuarantined:
				if retried := step(ended, end+10); retried.Status != model.StPublishStatusFailed || !retried.Retry {
					tb.Fatalf("epoch %d's row-level failure before the midpoint: %+v", ended, retried)
				}
				outcome = step(ended, end+chain.window/2+1)
				requireLedgerV2Outcome(tb, outcome, model.StPublishStatusConfirmed, false, "")
			}
			committed := outcome.Status == model.StPublishStatusConfirmed
			if committed {
				usage := uint64(3 << 30)
				if root == stAutonomyOverCap {
					// 1,000 GiB at 100 rao a GiB owes 100,035 rao, far over the cap
					usage = 1_000 << 30
				}
				statement(ended, usage)
			}
			if root == stAutonomyOverCap {
				// the deposit held until after the root: sized from the statement,
				// and capped
				deposit(epoch, end+20)
			}
			if rows := len(stDemandPublishes(ctx, cfg, ended, model.StPublishKindV2Commit)); 3 < rows {
				tb.Fatalf("epoch %d's commit took %d rows", ended, rows)
			}

			// the window closes; the sync turn checks it
			chain.head = end + chain.window + 1
			model.SetStChainCheckpoint(ctx, deploymentKey, model.StChainCheckpoint{NextBlock: chain.head + 1})
			if _, err := StLedgerV2Sync(ctx, &StEpochState{Epoch: epoch, HeadBlock: chain.head, HeadBlockTime: server.NowUtc()}); err != nil {
				tb.Fatal(err)
			}

			if epoch == 6 {
				sheetBefore, amendmentsBefore = bytes.Clone(sheetStore.raw), bytes.Clone(model.GetStAmendments(ctx, deploymentKey))
				if len(sheetBefore) == 0 || len(amendmentsBefore) == 0 {
					tb.Fatal("no price sheet or amendments file is held")
				}
			}
			unchanged(ended)
		}

		// each epoch with no root, alerted once as a missed window; the quarantine
		// alerted once
		got := []string{}
		for _, alert := range *alerts {
			if strings.HasPrefix(alert, StLedgerV2AlertMissedCommitWindow) {
				got = append(got, alert)
			}
		}
		slices.Sort(got)
		slices.Sort(missedWindows)
		if !slices.Equal(got, missedWindows) {
			tb.Fatalf("missed-window alerts %v, want %v", got, missedWindows)
		}
		if !slices.Contains(*alerts, StLedgerV2AlertRowsQuarantined+" epoch 15") {
			tb.Fatalf("alerts %v lack the quarantine", *alerts)
		}
		// the roots committed and the statements recorded
		for epoch, root := range roots {
			record := model.GetStLedgerV2EpochUsage(ctx, deploymentKey, 1, epoch)
			hasStatement := record != nil && 0 < len(record.Statement)
			wantStatement := root != stAutonomyMissed && root != stAutonomyZeroDemand
			if hasStatement != wantStatement {
				tb.Fatalf("epoch %d statement recorded %t, want %t", epoch, hasStatement, wantStatement)
			}
		}
		if p := chain.pending; p == nil || p.Epoch != 16 {
			tb.Fatalf("pending root %+v, want epoch 16's", p)
		}
		// the last finalized root covers every epoch through 15, the misses and
		// the skip included: their funding is paid by the next root
		if len(chain.roots) == 0 {
			tb.Fatal("no root was finalized")
		}
		if latest := chain.roots[len(chain.roots)-1]; latest.Epoch != 15 {
			tb.Fatalf("latest finalized root of epoch %d, want 15", latest.Epoch)
		}
		var total uint64
		for _, account := range fake.ledgers[chain.roots[len(chain.roots)-1].LedgerHash] {
			total += account.Cumulative.Uint64()
		}
		if want := uint64(11 * capRao); total != want {
			tb.Fatalf("the root of epoch 15 pays %d rao, want every funded epoch 5-15, %d", total, want)
		}
	})
}
