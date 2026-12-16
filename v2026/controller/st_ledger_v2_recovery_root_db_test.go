package controller

// st_ledger_v2_recovery_root_db_test.go — a root over the epoch that receives
// the v1 sweep's surplus carries the scheduled recovery (VERSION2-FINAL.md §16
// step 6, sn ledger/recovery.go), and the validator's own audit approves it.
//
// The defect (2026-11-30): the builder had no recovery component. Any
// SurplusAssigned for mainnet's pool 1 at an epoch through 8 makes the
// validators' audit call for epoch 3's recovery (ledger.PlanRecovery over
// vault2's SurplusAssigned events), and the root the builder built omitted
// it: the audit refuses the root (check 10, ledger.ErrRecoveryMissing), no
// root finalizes, and the funding waits. This test uses only what the server
// had before recovery support, so it runs against that code too.

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/urfoundation/sn/v2026/ledger"
	"github.com/urfoundation/sn/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// mainnet's STSettlementVault2 (sn ledger/recovery_mainnet.go)
var ledgerV2MainnetVault2 = common.HexToAddress("0xe4865eb1bebdf5c6a10c9d37f3ccdd59aee8f20c")

// mainnet pool 1's scheduled recovery: epoch 3's 4,132.715621039 α
const ledgerV2RecoveryAmount = 4_132_715_621_039

// The swept surplus and the make-good, which the owner assigns to epoch 8.
const ledgerV2RecoverySurplus = 16_000_000_000_000

// The builder fixture as mainnet's vault2 and pool 1, whose recovery schedule
// recovers epoch 3 through epoch 8, with usage in epochs 3, 7 and 8.
type ledgerV2RecoveryFixture struct {
	*ledgerV2BuildFixture
	p        *ledgerV2BuildProviders
	schedule *ledger.RecoverySchedule
}

func newLedgerV2RecoveryFixture(t testing.TB) *ledgerV2RecoveryFixture {
	t.Helper()
	f := newLedgerV2BuildFixture(t)
	f.cfg.VaultV2 = ledgerV2MainnetVault2
	schedule := ledger.ScheduledRecovery([20]byte(ledgerV2MainnetVault2), f.cfg.NoId)
	if schedule == nil || len(schedule.Sources) != 1 || schedule.Sources[0] != (ledger.Recovery{Epoch: 3, Amount: ledgerV2RecoveryAmount}) || schedule.ThroughEpoch != 8 {
		t.Fatalf("mainnet pool 1's recovery schedule is %+v", schedule)
	}
	p := f.providers()
	three, seven, eight := ledgerV2BuildAuthority(3), ledgerV2BuildAuthority(7), ledgerV2BuildAuthority(8)
	f.contract(three.StartTime, ledgerV2BuildUsage{p.own, p.networks[0], 100}, ledgerV2BuildUsage{p.network, p.networks[1], 300}, ledgerV2BuildUsage{p.head, p.networks[4], 50})
	f.contract(three.StartTime.Add(time.Minute), ledgerV2BuildUsage{p.delegated, p.networks[2], 600}, ledgerV2BuildUsage{p.unmapped, p.networks[3], 40})
	f.contract(seven.StartTime, ledgerV2BuildUsage{p.own, p.networks[0], 10}, ledgerV2BuildUsage{p.network, p.networks[1], 30})
	f.contract(eight.StartTime, ledgerV2BuildUsage{p.own, p.networks[0], 5}, ledgerV2BuildUsage{p.delegated, p.networks[2], 15})
	return &ledgerV2RecoveryFixture{ledgerV2BuildFixture: f, p: p, schedule: schedule}
}

// assign mirrors vault2's SurplusAssigned(noId, epoch, amount) at block, as
// the event sync does.
func (self *ledgerV2RecoveryFixture) assign(noId uint64, epoch uint64, amount uint64, block uint64, logIndex int) {
	self.t.Helper()
	model.UpsertStEvents(self.ctx, self.cfg.DeploymentKey(), []*model.StChainEvent{{
		BlockNumber: block, BlockHash: fmt.Sprintf("0x%064x", block), LogIndex: logIndex,
		TxHash: fmt.Sprintf("0x%064x", block*1000+uint64(logIndex)), Kind: "V2SurplusAssigned",
		DataJson: fmt.Sprintf(`{"no_id":"%d","e":"%d","amount":"%d"}`, noId, epoch, amount),
	}})
}

// topUp mirrors an STSettlement2 OperatorTopUp of amount to epoch of pool
// noId at block and log index logIndex.
func (self *ledgerV2RecoveryFixture) topUp(noId uint64, epoch uint64, amount uint64, block uint64, logIndex int) {
	self.t.Helper()
	model.UpsertStEvents(self.ctx, self.cfg.DeploymentKey(), []*model.StChainEvent{{
		BlockNumber: block, BlockHash: fmt.Sprintf("0x%064x", block), LogIndex: logIndex,
		TxHash: fmt.Sprintf("0x%064x", block*1000+uint64(logIndex)), Kind: "V2OperatorTopUp",
		DataJson: fmt.Sprintf(`{"no_id":"%d","e":"%d","hotkey":"0x%064x","amount":"%d","signer":"0x00000000000000000000000000000000000000d5"}`, noId, epoch, 7, amount),
	}})
}

// snapshot mirrors epoch's funding snapshot at block.
func (self *ledgerV2RecoveryFixture) snapshot(epoch uint64, block uint64) {
	model.SetStLedgerV2Funding(self.ctx, self.cfg.DeploymentKey(), &model.StLedgerV2Funding{NoId: self.cfg.NoId, Epoch: epoch, BlockNumber: block})
}

// The first root, of epoch 8, over epochs 7 and 8 (epoch 7's window closed
// with no root), epoch 8 funded with its emission and the surplus.
func (self *ledgerV2RecoveryFixture) rootOfEpoch8() *StLedgerV2BuildInput {
	return &StLedgerV2BuildInput{NoId: 1, Epoch: 8, Epochs: []*StLedgerV2CoveredEpoch{
		ledgerV2Covered(7, 1_000_000_000_000, nil), ledgerV2Covered(8, 2_000_000_000_000+ledgerV2RecoverySurplus, nil)}}
}

// The validator's head oracle for the recovery fixture: the head-bound
// provider is bound in every epoch.
func (self *ledgerV2RecoveryFixture) heads() ledgerV2Heads {
	bound := map[[16]byte]bool{[16]byte(self.p.head): true}
	return ledgerV2Heads{3: bound, 7: bound, 8: bound}
}

// auditRecovering runs the validator's audit (ledger.Verify, as
// validator/settlement_v2_audit.go calls it) of a published root, with the
// recovery components the validator plans from the chain.
func (self *ledgerV2RecoveryFixture) auditRecovering(input *StLedgerV2BuildInput, root *StLedgerV2FinalizedRoot, recoveries map[uint64][]ledger.Recovery) *ledger.Result {
	self.t.Helper()
	in := ledger.VerifyInput{NoID: input.NoId, FirstEpoch: input.Epochs[0].Epoch, Seq: root.Index + 1, FundedThrough: map[uint64]uint256.Int{},
		Pending: ledger.Root{Epoch: root.Epoch, Root: root.Root, Total: root.Total, LeafCount: root.LeafCount, LedgerHash: root.LedgerHash},
		Fetcher: ledgerV2StoreFetcher{}, Custody: ledger.NewMemoryCustody(), Heads: self.heads(), MaxFetchBytes: ledger.DefaultMaxFetchBytes, Recoveries: recoveries}
	var funded uint256.Int
	if previous := input.Previous; previous != nil {
		in.Previous = &ledger.Root{Epoch: previous.Epoch, Root: previous.Root, Total: previous.Total, LeafCount: previous.LeafCount, LedgerHash: previous.LedgerHash}
		funded = previous.Total
	}
	for _, covered := range input.Epochs {
		funded.Add(&funded, &covered.Funding)
		in.FundedThrough[covered.Epoch] = funded
	}
	result, err := ledger.Verify(self.ctx, in)
	if err != nil {
		self.t.Fatal(err)
	}
	return result
}

// header reads a published root's header back.
func (self *ledgerV2RecoveryFixture) header(root *StLedgerV2FinalizedRoot) *ledger.Header {
	self.t.Helper()
	data, err := GetStLedgerV2Object(self.ctx, ledger.Ref(root.LedgerHash).String())
	if err != nil {
		self.t.Fatal(err)
	}
	header, err := ledger.DecodeHeader(data)
	if err != nil {
		self.t.Fatal(err)
	}
	return header
}

// chunkRows reads provider rows back from their chunks.
func (self *ledgerV2RecoveryFixture) chunkRows(refs []ledger.Ref) []protocol.LedgerUsageRow {
	self.t.Helper()
	chunks := [][]byte{}
	for _, ref := range refs {
		chunk, err := GetStLedgerV2Object(self.ctx, ref.String())
		if err != nil {
			self.t.Fatal(err)
		}
		chunks = append(chunks, chunk)
	}
	rows, err := ledger.DecodeProviderChunks(chunks)
	if err != nil {
		self.t.Fatal(err)
	}
	return rows
}

// The owner assigns the swept surplus and the make-good to epoch 8. The
// validators then call for epoch 3's recovery in epoch 8's root, as the
// schedule fixes it, and audit the root with exactly that. The root lists
// the component with epoch 3's rows, built from v1's inputs over epoch 3's
// own window, wallets and head flags; the validator's audit approves it, and
// every rao of the funding is paid: the recovery by epoch 3's rows and the
// rest by epochs 7 and 8.
func TestStLedgerV2RootCarriesTheScheduledRecovery(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newLedgerV2RecoveryFixture(t)
		f.assign(1, 8, ledgerV2RecoverySurplus, 9_640_000, 0)
		f.snapshot(8, 9_650_500)
		input := f.rootOfEpoch8()
		build, err := stLedgerV2Builder{}.Build(f.ctx, input)
		if err != nil {
			t.Fatal(err)
		}
		root := f.publish(input, build, 0)

		// the validator's plan (validator/settlement_v2_audit_chain.go)
		recoveries := ledger.PlanRecovery(f.schedule, map[uint64]uint256.Int{8: *uint256.NewInt(ledgerV2RecoverySurplus)}, 7, 6, 8)
		if want := map[uint64][]ledger.Recovery{8: {{Epoch: 3, Amount: ledgerV2RecoveryAmount}}}; !reflect.DeepEqual(recoveries, want) {
			t.Fatalf("the validator plans %+v, want %+v", recoveries, want)
		}
		if result := f.auditRecovering(input, root, recoveries); result.Check != ledger.CheckNone || result.Action() != ledger.ActionApprove {
			t.Fatalf("the validator's audit refuses the root: check %s: %v", result.Check, result.Err)
		}

		header := f.header(root)
		if len(header.Epochs) != 2 || len(header.Epochs[0].Recovery) != 0 || len(header.Epochs[1].Recovery) != 1 {
			t.Fatalf("header epochs %+v", header.Epochs)
		}
		component := header.Epochs[1].Recovery[0]
		if component.Epoch != 3 || component.Amount != ledgerV2RecoveryAmount || component.Null || len(component.Providers) == 0 {
			t.Fatalf("epoch 8's recovery component %+v", component)
		}
		want := ledgerV2SortedRows(ledgerV2Row(f.p.own, f.p.ownKey, 100, false), ledgerV2Row(f.p.network, f.p.networkKey, 300, false),
			ledgerV2Row(f.p.head, f.p.headKey, 50, true), ledgerV2Row(f.p.delegated, f.p.hotkeyColdkey, 600, false), ledgerV2Row(f.p.unmapped, [32]byte{}, 40, false))
		if rows := f.chunkRows(component.Providers); !reflect.DeepEqual(rows, want) {
			t.Fatalf("epoch 3's rows %+v, want %+v", rows, want)
		}

		// every rao is paid, each covered epoch's in its own amounts
		var total uint256.Int
		for _, account := range build.Accounts {
			total.Add(&total, &account.Cumulative)
		}
		if want := uint256.NewInt(3_000_000_000_000 + ledgerV2RecoverySurplus); !total.Eq(want) || !root.Total.Eq(want) {
			t.Fatalf("the root pays %s of %s", total.Dec(), want.Dec())
		}
		epochTotals := map[uint64]*uint256.Int{7: new(uint256.Int), 8: new(uint256.Int)}
		for _, amount := range build.Amounts {
			epochTotals[amount.Epoch].Add(epochTotals[amount.Epoch], &amount.Amount)
		}
		if epochTotals[7].Uint64() != 1_000_000_000_000 || epochTotals[8].Uint64() != 2_000_000_000_000+ledgerV2RecoverySurplus {
			t.Fatalf("epoch amounts %s and %s", epochTotals[7].Dec(), epochTotals[8].Dec())
		}
		// the recovery goes by epoch 3's eligible usage, 1,000 bytes: the
		// delegated provider's 600 earn it 60% of the recovery, and nothing of
		// epoch 7 or 8's own funding beyond its 15 of epoch 8's 20 bytes
		delegated := uint256.NewInt(0)
		for _, amount := range build.Amounts {
			if amount.Coldkey == f.p.hotkeyColdkey {
				delegated.Add(delegated, &amount.Amount)
			}
		}
		recovered := uint64(ledgerV2RecoveryAmount * 6 / 10)
		ordinary := uint64((2_000_000_000_000 + ledgerV2RecoverySurplus - ledgerV2RecoveryAmount) * 15 / 20)
		if got := delegated.Uint64(); got < recovered+ordinary-2 || recovered+ordinary+2 < got {
			t.Fatalf("the delegated provider's coldkey is paid %d, want about %d", got, recovered+ordinary)
		}
	})
}
