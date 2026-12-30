package controller

import (
	"fmt"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// the coordinator deployment of SN25 mainnet, whose epoch schedule the stats
// clock has built in
const testStatsMainnetDeploymentKey model.StDeploymentKey = "964:0xc18925925e2b7bb9059b7d696b8c92762ae86406"

// the first block of an epoch from 1 on, on the built-in mainnet schedule
func testStatsMainnetEpochStartBlock(epoch uint64) uint64 {
	return testStatsEpoch1StartBlock + (epoch-1)*50_400
}

// the stats window an hour into an epoch from 1 on, on the built-in clock
func testStatsMainnetEpochWindow(t testing.TB, epoch uint64) statsEpochWindow {
	t.Helper()
	window := newStatsEpochClock().window(testStatsEpoch1Start.Add(time.Duration(epoch-1)*testStatsEpochWeek + time.Hour))
	if window.Epoch != epoch || window.StartBlock != testStatsMainnetEpochStartBlock(epoch) || !window.HasPrev {
		t.Fatalf("window = %+v, want epoch %d from block %d", window, epoch, testStatsMainnetEpochStartBlock(epoch))
	}
	return window
}

// a test-only transaction hash
func testStatsTxHash(n uint64) string {
	return fmt.Sprintf("0x%064x", n)
}

// The epoch deposit gauges on the real mirror reads, over a mirror shaped like
// mainnet's: one coordinator deposit, epoch 9's, and the escrow of the deposits
// for epochs 7 and 8 that the operator paid outside the coordinator, which
// emits no Deposited event and landed in epoch 8's blocks. Each epoch shows its
// own 3,000 α. Until 2026-12-05 epochs 7 and 8 showed none, so in epoch 9 the
// feed's previous epoch read 0.
func TestStatsEpochDemandDepositsOfEpochs7To9OnTheMirror(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()

		model.UpsertStEvents(ctx, testStatsMainnetDeploymentKey, []*model.StChainEvent{
			{
				BlockNumber: testStatsMainnetEpochStartBlock(8) + 22_430,
				LogIndex:    0,
				TxHash:      testStatsTxHash(8),
				Kind:        "V2StakeAbsorbed",
				DataJson:    `{"hotkey":"0x0000000000000000000000000000000000000000000000000000000000000008","observed":"6000000000000","amount":"6000000000000","caller":"0x0000000000000000000000000000000000000008"}`,
			},
			{
				BlockNumber: testStatsMainnetEpochStartBlock(9) + 40,
				LogIndex:    1,
				TxHash:      testStatsTxHash(9),
				Kind:        "Deposited",
				DataJson:    `{"e":"9","no_id":"1","from":"0x0000000000000000000000000000000000000009","amount":"3000000000000","policy_hash":"0x0000000000000000000000000000000000000000000000000000000000000009","nonce":"0"}`,
			},
		})

		for _, c := range []struct {
			epoch             uint64
			depositsAlpha     float64
			prevDepositsAlpha float64
		}{
			// epoch 8's deposit and epoch 7's, both paid in epoch 8's blocks
			{epoch: 8, depositsAlpha: 3_000, prevDepositsAlpha: 3_000},
			// the coordinator's deposit, and epoch 8's
			{epoch: 9, depositsAlpha: 3_000, prevDepositsAlpha: 3_000},
			{epoch: 10, depositsAlpha: 0, prevDepositsAlpha: 3_000},
		} {
			// every epoch's figure is reported, not only the first one wrong
			statsPublishEpochAlpha(ctx, testStatsMainnetDeploymentKey, testStatsMainnetEpochWindow(t, c.epoch), statsEpochModelSource)
			if value := testStatsGaugeValue(t, statsEpochDemandDepositsAlphaGauge.epoch); value != c.depositsAlpha {
				t.Errorf("in epoch %d, epoch %d's demand deposits = %f α, want %f", c.epoch, c.epoch, value, c.depositsAlpha)
			}
			if value := testStatsGaugeValue(t, statsPrevEpochDemandDepositsAlphaGauge.epoch); value != c.prevDepositsAlpha {
				t.Errorf("in epoch %d, epoch %d's demand deposits = %f α, want %f", c.epoch, c.epoch-1, value, c.prevDepositsAlpha)
			}
		}
	})
}

// On the real mirror read, a listed deposit whose transaction the mirror holds
// as a coordinator Deposited event counts once, by the mirror, and a listed
// deposit the mirror holds only as the vault's escrow counts by the ledger.
func TestStatsListedCoordinatorDepositCountsOnceOnTheMirror(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		deploymentKey := model.StDeploymentKey("945:0x5000000000000000000000000000000000000005")
		startBlock := testStatsMainnetEpochStartBlock(5)

		model.UpsertStEvents(ctx, deploymentKey, []*model.StChainEvent{
			{
				BlockNumber: startBlock + 10,
				LogIndex:    0,
				TxHash:      testStatsTxHash(1),
				Kind:        "Deposited",
				DataJson:    `{"e":"5","no_id":"1","from":"0x0000000000000000000000000000000000000001","amount":"1000000000000","policy_hash":"0x0000000000000000000000000000000000000000000000000000000000000001","nonce":"0"}`,
			},
			{
				BlockNumber: startBlock + 20,
				LogIndex:    0,
				TxHash:      testStatsTxHash(2),
				Kind:        "V2StakeAbsorbed",
				DataJson:    `{"hotkey":"0x0000000000000000000000000000000000000000000000000000000000000002","observed":"2000000000000","amount":"2000000000000","caller":"0x0000000000000000000000000000000000000002"}`,
			},
		})
		source := statsEpochModelSource
		source.offCoordinatorDeposits = map[model.StDeploymentKey][]statsOffCoordinatorDeposit{
			deploymentKey: {
				// the coordinator's own deposit, listed by mistake
				{TxHash: testStatsTxHash(1), Block: startBlock + 10, Epoch: 5, AmountRao: 1_000_000_000_000},
				{TxHash: testStatsTxHash(2), Block: startBlock + 20, Epoch: 5, AmountRao: 2_000_000_000_000},
			},
		}

		statsPublishEpochAlpha(ctx, deploymentKey, testStatsMainnetEpochWindow(t, 5), source)
		if value := testStatsGaugeValue(t, statsEpochDemandDepositsAlphaGauge.epoch); value != 3_000 {
			t.Fatalf("epoch 5's demand deposits = %f α, want 3,000: the coordinator's 1,000 once and the listed 2,000", value)
		}
	})
}
