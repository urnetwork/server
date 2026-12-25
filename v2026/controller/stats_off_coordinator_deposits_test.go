package controller

import (
	"context"
	"fmt"
	"math/big"
	"regexp"
	"testing"

	"github.com/urnetwork/server/v2026/model"
)

// One coordinator deposit in a test mirror.
type testStatsCoordinatorDeposit struct {
	block     uint64
	txHash    string
	amountRao int64
}

// A mirror of coordinator deposits in memory, which counts its reads of their
// transactions. Emissions and claims are zero.
type testStatsDepositMirror struct {
	coordinatorDeposits []testStatsCoordinatorDeposit
	txHashReads         int
}

func (self *testStatsDepositMirror) source(offCoordinatorDeposits map[model.StDeploymentKey][]statsOffCoordinatorDeposit) statsEpochSource {
	return statsEpochSource{
		depositsRao: func(_ context.Context, _ model.StDeploymentKey, minBlock uint64, maxBlock uint64) *big.Int {
			totalRao := big.NewInt(0)
			for _, coordinatorDeposit := range self.coordinatorDeposits {
				if minBlock <= coordinatorDeposit.block && coordinatorDeposit.block < maxBlock {
					totalRao.Add(totalRao, big.NewInt(coordinatorDeposit.amountRao))
				}
			}
			return totalRao
		},
		depositTxHashes: func(context.Context, model.StDeploymentKey) map[string]bool {
			self.txHashReads += 1
			txHashes := map[string]bool{}
			for _, coordinatorDeposit := range self.coordinatorDeposits {
				txHashes[coordinatorDeposit.txHash] = true
			}
			return txHashes
		},
		offCoordinatorDeposits: offCoordinatorDeposits,
		emissionsRao: func(context.Context, model.StDeploymentKey, uint64, uint64) *big.Int {
			return big.NewInt(0)
		},
		claims: func(context.Context, model.StDeploymentKey, uint64, uint64) (*big.Int, int64) {
			return big.NewInt(0), 0
		},
	}
}

// Publishes the epoch gauges of window and reads the demand deposits of its
// epoch and of the epoch before.
func testStatsDemandDepositsAlpha(t *testing.T, deploymentKey model.StDeploymentKey, window statsEpochWindow, source statsEpochSource) (depositsAlpha float64, prevDepositsAlpha float64) {
	t.Helper()
	statsPublishEpochAlpha(context.Background(), deploymentKey, window, source)
	return testStatsEpochGaugeValue(t, statsEpochDemandDepositsAlphaGauge), testStatsEpochGaugeValue(t, statsPrevEpochDemandDepositsAlphaGauge)
}

// The mainnet mirror's one coordinator deposit, epoch 9's, 40 blocks into the
// epoch. The coordinator took none for epochs 7 and 8.
func testStatsMainnetDepositMirror() *testStatsDepositMirror {
	return &testStatsDepositMirror{
		coordinatorDeposits: []testStatsCoordinatorDeposit{
			{block: testStatsMainnetEpochStartBlock(9) + 40, txHash: testStatsTxHash(9), amountRao: 3_000_000_000_000},
		},
	}
}

// In epoch 9 the feed's previous epoch is epoch 8, whose 3,000 α the operator
// paid outside the coordinator. Until 2026-12-05 it read 0.
func TestStatsEpoch8DemandDepositIsTheOneMadeOutsideTheCoordinator(t *testing.T) {
	_, prevDepositsAlpha := testStatsDemandDepositsAlpha(t, testStatsMainnetDeploymentKey, testStatsMainnetEpochWindow(t, 9), testStatsMainnetDepositMirror().source(statsOffCoordinatorDeposits))
	if prevDepositsAlpha != 3_000 {
		t.Fatalf("epoch 8's demand deposits = %f α, want 3,000", prevDepositsAlpha)
	}
}

// Epoch 9's deposit went through the coordinator. It reads 3,000 α while epoch 9
// runs and as the previous epoch in epoch 10: the deposits listed for epochs 7
// and 8 add nothing to it.
func TestStatsEpoch9DemandDepositStaysTheCoordinators(t *testing.T) {
	mirror := testStatsMainnetDepositMirror()
	depositsAlpha, _ := testStatsDemandDepositsAlpha(t, testStatsMainnetDeploymentKey, testStatsMainnetEpochWindow(t, 9), mirror.source(statsOffCoordinatorDeposits))
	if depositsAlpha != 3_000 {
		t.Fatalf("epoch 9's demand deposits = %f α, want 3,000", depositsAlpha)
	}
	depositsAlpha, prevDepositsAlpha := testStatsDemandDepositsAlpha(t, testStatsMainnetDeploymentKey, testStatsMainnetEpochWindow(t, 10), mirror.source(statsOffCoordinatorDeposits))
	if prevDepositsAlpha != 3_000 || depositsAlpha != 0 {
		t.Fatalf("in epoch 10, epoch 9's demand deposits = %f α and epoch 10's %f α, want 3,000 and 0", prevDepositsAlpha, depositsAlpha)
	}
}

// Epoch 7's deposit and epoch 8's were paid in one transaction in epoch 8's
// blocks. In epoch 8 each epoch reads its own 3,000 α, not 0 for epoch 7 and
// 6,000 α for epoch 8.
func TestStatsEpoch7DemandDepositIsTheOneMadeOutsideTheCoordinator(t *testing.T) {
	depositsAlpha, prevDepositsAlpha := testStatsDemandDepositsAlpha(t, testStatsMainnetDeploymentKey, testStatsMainnetEpochWindow(t, 8), testStatsMainnetDepositMirror().source(statsOffCoordinatorDeposits))
	if prevDepositsAlpha != 3_000 {
		t.Fatalf("epoch 7's demand deposits = %f α, want 3,000", prevDepositsAlpha)
	}
	if depositsAlpha != 3_000 {
		t.Fatalf("epoch 8's demand deposits = %f α, want 3,000", depositsAlpha)
	}
}

// A listed deposit counts in the epoch it was for, whatever block it was paid
// in: one transaction in epoch 5's blocks pays epoch 4's, epoch 5's and, early,
// epoch 6's.
func TestStatsOffCoordinatorDepositsCountInTheEpochTheyWereFor(t *testing.T) {
	deploymentKey := model.StDeploymentKey("945:0x5000000000000000000000000000000000000005")
	block := testStatsMainnetEpochStartBlock(5) + 100
	offCoordinatorDeposits := map[model.StDeploymentKey][]statsOffCoordinatorDeposit{
		deploymentKey: {
			{TxHash: testStatsTxHash(1), Block: block, Epoch: 4, AmountRao: 2_000_000_000_000},
			{TxHash: testStatsTxHash(1), Block: block, Epoch: 5, AmountRao: 1_000_000_000_000},
			{TxHash: testStatsTxHash(1), Block: block, Epoch: 6, AmountRao: 500_000_000_000},
		},
	}
	mirror := &testStatsDepositMirror{}

	depositsAlpha, prevDepositsAlpha := testStatsDemandDepositsAlpha(t, deploymentKey, testStatsMainnetEpochWindow(t, 5), mirror.source(offCoordinatorDeposits))
	if depositsAlpha != 1_000 || prevDepositsAlpha != 2_000 {
		t.Fatalf("in epoch 5, epoch 5's demand deposits = %f α and epoch 4's %f α, want 1,000 and 2,000", depositsAlpha, prevDepositsAlpha)
	}
	depositsAlpha, prevDepositsAlpha = testStatsDemandDepositsAlpha(t, deploymentKey, testStatsMainnetEpochWindow(t, 6), mirror.source(offCoordinatorDeposits))
	if depositsAlpha != 500 || prevDepositsAlpha != 1_000 {
		t.Fatalf("in epoch 6, epoch 6's demand deposits = %f α and epoch 5's %f α, want 500 and 1,000", depositsAlpha, prevDepositsAlpha)
	}
}

// A listed transaction that the mirror holds as a coordinator deposit counts
// once, in the epoch of its block as the coordinator credited it: whether it is
// listed for that epoch or, by mistake, for the epoch before.
func TestStatsListedCoordinatorDepositCountsOnce(t *testing.T) {
	deploymentKey := model.StDeploymentKey("945:0x5000000000000000000000000000000000000005")
	mirror := &testStatsDepositMirror{
		coordinatorDeposits: []testStatsCoordinatorDeposit{
			{block: testStatsMainnetEpochStartBlock(5) + 10, txHash: testStatsTxHash(1), amountRao: 1_000_000_000_000},
			{block: testStatsMainnetEpochStartBlock(6) + 10, txHash: testStatsTxHash(2), amountRao: 700_000_000_000},
		},
	}
	offCoordinatorDeposits := map[model.StDeploymentKey][]statsOffCoordinatorDeposit{
		deploymentKey: {
			{TxHash: testStatsTxHash(1), Block: testStatsMainnetEpochStartBlock(5) + 10, Epoch: 5, AmountRao: 1_000_000_000_000},
			{TxHash: testStatsTxHash(2), Block: testStatsMainnetEpochStartBlock(6) + 10, Epoch: 5, AmountRao: 700_000_000_000},
		},
	}

	depositsAlpha, prevDepositsAlpha := testStatsDemandDepositsAlpha(t, deploymentKey, testStatsMainnetEpochWindow(t, 6), mirror.source(offCoordinatorDeposits))
	if depositsAlpha != 700 || prevDepositsAlpha != 1_000 {
		t.Fatalf("in epoch 6, epoch 6's demand deposits = %f α and epoch 5's %f α, want 700 and 1,000", depositsAlpha, prevDepositsAlpha)
	}
}

// An epoch with a coordinator deposit and a different deposit made outside the
// coordinator counts both, each once.
func TestStatsCoordinatorAndOffCoordinatorDepositsOfOneEpochBothCount(t *testing.T) {
	deploymentKey := model.StDeploymentKey("945:0x5000000000000000000000000000000000000005")
	mirror := &testStatsDepositMirror{
		coordinatorDeposits: []testStatsCoordinatorDeposit{
			{block: testStatsMainnetEpochStartBlock(5) + 10, txHash: testStatsTxHash(1), amountRao: 1_000_000_000_000},
		},
	}
	offCoordinatorDeposits := map[model.StDeploymentKey][]statsOffCoordinatorDeposit{
		deploymentKey: {
			{TxHash: testStatsTxHash(2), Block: testStatsMainnetEpochStartBlock(5) + 20, Epoch: 5, AmountRao: 2_000_000_000_000},
		},
	}

	depositsAlpha, _ := testStatsDemandDepositsAlpha(t, deploymentKey, testStatsMainnetEpochWindow(t, 5), mirror.source(offCoordinatorDeposits))
	if depositsAlpha != 3_000 {
		t.Fatalf("epoch 5's demand deposits = %f α, want 3,000", depositsAlpha)
	}
}

// The mainnet ledger adds to mainnet's figures only, and an epoch without a
// listed deposit never reads the mirror's deposit transactions.
func TestStatsOffCoordinatorDepositsCountOnlyForTheirDeploymentAndEpoch(t *testing.T) {
	mirror := &testStatsDepositMirror{}
	_, prevDepositsAlpha := testStatsDemandDepositsAlpha(t, model.StDeploymentKey("945:0x5000000000000000000000000000000000000005"), testStatsMainnetEpochWindow(t, 9), mirror.source(statsOffCoordinatorDeposits))
	if prevDepositsAlpha != 0 {
		t.Fatalf("another deployment's epoch 8 demand deposits = %f α, want 0", prevDepositsAlpha)
	}
	testStatsDemandDepositsAlpha(t, testStatsMainnetDeploymentKey, testStatsMainnetEpochWindow(t, 10), mirror.source(statsOffCoordinatorDeposits))
	if mirror.txHashReads != 0 {
		t.Fatalf("read the deposit transactions %d times, want none", mirror.txHashReads)
	}
	testStatsDemandDepositsAlpha(t, testStatsMainnetDeploymentKey, testStatsMainnetEpochWindow(t, 8), mirror.source(statsOffCoordinatorDeposits))
	if mirror.txHashReads != 1 {
		t.Fatalf("read the deposit transactions %d times for epochs 7 and 8, want once", mirror.txHashReads)
	}
}

// Every listed deposit names a transaction as the mirror stores it, in a block
// of the deployment's chain, with an amount, and no transaction is listed twice
// for one epoch.
func TestStatsOffCoordinatorDepositsAreWellFormed(t *testing.T) {
	txHashPattern := regexp.MustCompile(`^0x[0-9a-f]{64}$`)
	for deploymentKey, offCoordinatorDeposits := range statsOffCoordinatorDeposits {
		listed := map[string]bool{}
		for _, offCoordinatorDeposit := range offCoordinatorDeposits {
			if !txHashPattern.MatchString(offCoordinatorDeposit.TxHash) {
				t.Fatalf("%s lists transaction %q, want 0x and 64 lower case hex digits", deploymentKey, offCoordinatorDeposit.TxHash)
			}
			if offCoordinatorDeposit.Block == 0 || offCoordinatorDeposit.AmountRao == 0 {
				t.Fatalf("%s lists %+v without a block or an amount", deploymentKey, offCoordinatorDeposit)
			}
			if deploymentKey == testStatsMainnetDeploymentKey {
				if _, ok := statsMainnetEpochSchedule.epochAt(offCoordinatorDeposit.Block); !ok {
					t.Fatalf("mainnet lists %+v before its first epoch", offCoordinatorDeposit)
				}
			}
			key := fmt.Sprintf("%s/%d", offCoordinatorDeposit.TxHash, offCoordinatorDeposit.Epoch)
			if listed[key] {
				t.Fatalf("%s lists transaction %s twice for epoch %d", deploymentKey, offCoordinatorDeposit.TxHash, offCoordinatorDeposit.Epoch)
			}
			listed[key] = true
		}
	}
}
