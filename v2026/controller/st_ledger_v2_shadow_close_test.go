package controller

// st_ledger_v2_shadow_close_test.go — the settlement v2 shadow close
// (st_ledger_v2_shadow_close.go) over the real database, the server's own
// builder and the builder tests' fixture: epoch e spans blocks [100e, 100e+100),
// the pool's first epoch is 1 with no root yet, epoch 1 is funded and closed,
// and epoch 2 runs, its finalized head at block 250, half way to its end.
//
// The defect a shadow close answers (2026-12-11): epoch 9's root failed every
// build in its commit window on one binding row, "binding boundary row 34 has
// divergent active records", because a revocation 4.1 days before the window
// had shortened the binding's validity between the epoch's two boundary reads,
// and the merge of the two answers required them equal. Nothing read the
// boundaries before the window opened, so nobody saw it until the window had
// four hours left, and the fix landed four minutes after it closed.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/holiman/uint256"

	"github.com/urfoundation/sn/v2026/ledger"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The v1 chain of the builder's fixture while epoch 2 runs, with the bindingAt
// answers the validators' head oracle reads, and the boundary binding read a
// test chooses.
type shadowBuildChain struct {
	*ledgerV2BuildChain
	// answers BindingsAt in place of the fixture's when set
	bindings func(clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error)
	// answers BindingAnswersAt in place of the fixture's bound clients when set
	answers func(clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error)
}

func (self *shadowBuildChain) BindingsAt(ctx context.Context, clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
	if self.bindings != nil {
		return self.bindings(clientIds, epoch, startBlock, closeBlock)
	}
	return self.ledgerV2BuildChain.BindingsAt(ctx, clientIds, epoch, startBlock, closeBlock)
}

func (self *shadowBuildChain) BindingAnswersAt(ctx context.Context, clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error) {
	if self.answers != nil {
		return self.answers(clientIds, epoch, block)
	}
	answers := make([]*StFleetBindingState, len(clientIds))
	for index, clientId := range clientIds {
		answers[index] = &StFleetBindingState{Active: self.bound[clientId], Generation: 1}
	}
	return answers, nil
}

// vault2 for the shadow: pool 1 registered from epoch 1 with no root, epoch 1
// funded with 1,000,000 rao, epoch e ending at block 100e+100 with a 12-block
// window. It is the driver tests' fake underneath, which logs every send.
type shadowLedgerV2Vault struct {
	*fakeLedgerV2Chain
	state  StLedgerV2State
	funded map[uint64]uint256.Int
}

func (self *shadowLedgerV2Vault) LedgerV2State(ctx context.Context, noId uint64) (*StLedgerV2State, error) {
	state := self.state
	return &state, nil
}

func (self *shadowLedgerV2Vault) LedgerV2EpochWindow(ctx context.Context, epoch uint64) (uint64, uint64, error) {
	return 100*epoch + 100, 12, nil
}

func (self *shadowLedgerV2Vault) LedgerV2FundedThrough(ctx context.Context, noId uint64, epoch uint64) (uint256.Int, error) {
	return self.funded[epoch], nil
}

// The fixture of a shadow close mid epoch 2: providers with usage in epoch 1
// and epoch 2, one of them head bound, epoch 2 read to block 250.
type shadowCloseFixture struct {
	*ledgerV2BuildFixture
	chain *shadowBuildChain
	vault *shadowLedgerV2Vault
	// the sends any v2 write would log
	sends []string
	store string
	p     *ledgerV2BuildProviders
}

func newShadowCloseFixture(t testing.TB) *shadowCloseFixture {
	t.Helper()
	f := &shadowCloseFixture{ledgerV2BuildFixture: newLedgerV2BuildFixture(t)}
	f.cfg.DepositEpochCapRao = 3_000_000_000_000
	f.ledgerV2BuildFixture.chain.state.Epoch, f.ledgerV2BuildFixture.chain.state.EpochStartBlock, f.ledgerV2BuildFixture.chain.state.TEpochBlocks = 2, 200, 100
	f.ledgerV2BuildFixture.chain.state.HeadBlock, f.ledgerV2BuildFixture.chain.state.HeadBlockTime = 250, ledgerV2BuildTime(250)
	f.chain = &shadowBuildChain{ledgerV2BuildChain: f.ledgerV2BuildFixture.chain}
	SetStClient(f.chain)
	f.vault = &shadowLedgerV2Vault{
		fakeLedgerV2Chain: newFakeLedgerV2Chain(&f.sends),
		state:             StLedgerV2State{HeadBlock: 250, Registered: true, FirstEpoch: 1, LastFundedEpoch: 1, Quorum: 1, ChallengeBlocks: stLedgerV2ChallengeBlocks},
		funded:            map[uint64]uint256.Int{1: *uint256.NewInt(1_000_000)},
	}
	SetStLedgerV2Client(f.vault)
	// the ledger object store as the command installs it: every write refused
	f.store = t.TempDir()
	SetStLedgerV2ObjectStore(stLedgerV2ReadOnlyStore{BlobStore: server.NewLocalBlobStore(f.store, "test")})
	resetLedgerV2Caches()
	t.Cleanup(func() {
		SetStLedgerV2Client(nil)
		resetLedgerV2Caches()
	})
	f.p = f.providers()
	one, two := ledgerV2BuildAuthority(1), ledgerV2BuildAuthority(2)
	f.contract(one.StartTime.Add(time.Minute), ledgerV2BuildUsage{f.p.own, f.p.networks[0], 60}, ledgerV2BuildUsage{f.p.network, f.p.networks[1], 200},
		ledgerV2BuildUsage{f.p.head, f.p.networks[4], 500})
	// epoch 2 to its finalized head at block 250, and one contract after it
	f.contract(two.StartTime.Add(time.Minute), ledgerV2BuildUsage{f.p.own, f.p.networks[0], 7}, ledgerV2BuildUsage{f.p.head, f.p.networks[4], 70})
	f.contract(ledgerV2BuildTime(260), ledgerV2BuildUsage{f.p.delegated, f.p.networks[2], 900})
	return f
}

// Runs the shadow with PostgreSQL refusing every write of the process, as the
// command runs it.
func (self *shadowCloseFixture) shadow(t testing.TB, options *StLedgerV2ShadowCloseOptions) *StLedgerV2ShadowCloseReport {
	t.Helper()
	server.RequirePgReadOnly()
	defer server.Testing_ReleasePgReadOnly()
	report, err := StLedgerV2ShadowClose(self.ctx, options)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

// Nothing the shadow read was written: no wallet resolution retained, no
// FleetBound log mirrored nor its scan moved, no epoch rows recorded, no
// object stored, and no send.
func (self *shadowCloseFixture) requireNothingWritten(t testing.TB) {
	t.Helper()
	key := self.cfg.DeploymentKey()
	for _, epoch := range []uint64{1, 2} {
		if resolutions := model.GetStPayoutWalletResolutions(self.ctx, key, epoch, self.cfg.NoId); len(resolutions) != 0 {
			t.Fatalf("the shadow retained %d wallet resolutions of epoch %d", len(resolutions), epoch)
		}
		if bound, err := model.GetStFleetBoundClientIds(self.ctx, key, epoch, 1_000); err != nil || len(bound) != 0 {
			t.Fatalf("the shadow mirrored FleetBound logs of epoch %d: %v %v", epoch, bound, err)
		}
	}
	if next := model.GetStFleetBoundNextBlock(self.ctx, key); next != 0 {
		t.Fatalf("the shadow moved the FleetBound scan to block %d", next)
	}
	if records := model.GetStLedgerV2EpochRows(self.ctx, key, self.cfg.NoId, 1, 2); len(records) != 0 {
		t.Fatalf("the shadow recorded epoch rows %v", records)
	}
	if model.GetStLedgerV2ExtenderCensus(self.ctx, key, self.cfg.NoId, 2) != nil {
		t.Fatal("the shadow captured epoch 2's census")
	}
	stored := []string{}
	filepath.WalkDir(self.store, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			stored = append(stored, path)
		}
		return nil
	})
	if len(stored) != 0 {
		t.Fatalf("the shadow stored objects %v", stored)
	}
	if len(self.sends) != 0 {
		t.Fatalf("the shadow sent %v", self.sends)
	}
}

func shadowCheckNames(report *StLedgerV2ShadowCloseReport) []string {
	names := []string{}
	for _, check := range report.Checks {
		mark := "ok"
		if !check.Pass {
			mark = "FAIL"
		}
		names = append(names, check.Name+" "+mark)
	}
	return names
}

// The merge of an epoch's two bindingAt answers as the epoch step ran it on
// 2026-12-11, before c0439b9f3: two active answers had to be the same record,
// validity's end included.
func shadowEpoch9BindingMerge(startBindings []*StFleetBindingState, closeBindings []*StFleetBindingState) ([]*StFleetBindingState, error) {
	merged := make([]*StFleetBindingState, len(startBindings))
	for index := range startBindings {
		start, close := startBindings[index], closeBindings[index]
		if start.Active && close.Active && (start.FleetId != close.FleetId || start.Hotkey != close.Hotkey || start.ClientKey != close.ClientKey ||
			start.CommitmentHash != close.CommitmentHash || start.Generation != close.Generation || start.ValidFrom != close.ValidFrom || start.ValidTo != close.ValidTo || start.Uid != close.Uid) {
			return nil, fmt.Errorf("binding boundary row %d has divergent active records", index)
		}
		selected := *close
		if start.Active {
			selected = *start
		}
		selected.Active = start.Active || close.Active
		merged[index] = &selected
	}
	return merged, nil
}

// The head-bound provider's binding: valid for epochs 1 to 20, revoked at
// block 230 from epoch 3 on, which shortens its validity to epoch 2.
func shadowRevokedBindingAt(block uint64) *StFleetBindingState {
	state := &StFleetBindingState{Active: true, FleetId: [32]byte{3}, Hotkey: [32]byte{4}, ClientKey: [32]byte{5}, CommitmentHash: [32]byte{6}, Generation: 1, ValidFrom: 1, ValidTo: 20, Uid: 7}
	if 230 <= block {
		state.ValidTo = 2
	}
	return state
}

// The root cause, 2026-12-11: a revocation landed days before epoch 9's window
// and shortened a binding's validity between the epoch's boundaries, and the
// epoch step's binding merge refused the row in every build from then on. A
// shadow close run mid epoch, here at block 250 with the epoch ending at 300,
// reads the same boundaries the close will, the epoch's start and its
// provisional end, through the same build, and reports that failure as FAIL
// with the build's own error first, its timings, and nothing written. Before
// the shadow close existed nothing read them before the window opened.
func TestStLedgerV2ShadowCloseReportsTheEpoch9BindingFailureBeforeTheWindow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		reads := []string{}
		f.chain.bindings = func(clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
			reads = append(reads, fmt.Sprintf("epoch %d blocks %d..%d", epoch, startBlock, closeBlock))
			starts, closes := make([]*StFleetBindingState, len(clientIds)), make([]*StFleetBindingState, len(clientIds))
			for index := range clientIds {
				starts[index], closes[index] = shadowRevokedBindingAt(startBlock), shadowRevokedBindingAt(closeBlock)
			}
			return shadowEpoch9BindingMerge(starts, closes)
		}
		report := f.shadow(t, &StLedgerV2ShadowCloseOptions{Budget: 80 * time.Minute})
		if report.Status != StLedgerV2ShadowFail || report.FirstFailure == nil || report.FirstFailure.Name != StLedgerV2ShadowCheckBuild ||
			!strings.Contains(report.FirstFailure.Detail, "binding boundary row 0 has divergent active records") {
			t.Fatalf("shadow %s, first failure %+v, want FAIL at build with the divergent binding row\n%s", report.Status, report.FirstFailure, StLedgerV2ShadowSummary(report))
		}
		if got, want := shadowCheckNames(report), []string{"chain_state ok", "chain_state ok", "chain_state ok", "chain_state ok", "admission ok", "input ok", "build FAIL"}; !slices.Equal(got, want) {
			t.Fatalf("checks %v, want %v", got, want)
		}
		// epoch 1 ended before the revocation; epoch 2 is read to its
		// provisional end, past it, before its window opens
		if !slices.Equal(reads, []string{"epoch 1 blocks 100..200", "epoch 2 blocks 200..250"}) {
			t.Fatalf("binding reads %v", reads)
		}
		if report.Epoch != 2 || report.ProvisionalEndBlock != 250 || report.EndBlock != 300 || report.FinalizedBlock != 250 {
			t.Fatalf("shadow of epoch %d to block %d, end %d, head %d", report.Epoch, report.ProvisionalEndBlock, report.EndBlock, report.FinalizedBlock)
		}
		phases := []string{}
		for _, phase := range report.Phases {
			phases = append(phases, phase.Name)
		}
		for _, phase := range []string{"epoch 1 usage", "epoch 1 wallets", "epoch 1 bindings", "epoch 2 usage", "epoch 2 bindings", "build"} {
			if !slices.Contains(phases, phase) {
				t.Fatalf("phases %v lack %q", phases, phase)
			}
		}
		if !strings.Contains(StLedgerV2ShadowSummary(report), "SHADOW-CLOSE FAIL epoch 2 (covers 1-2) to block 250") {
			t.Fatalf("summary:\n%s", StLedgerV2ShadowSummary(report))
		}
		f.requireNothingWritten(t)
	})
}

// The same revocation read by the real bindingAt client over JSON-RPC and its
// merge as it stands since c0439b9f3: a validity shortened between the
// boundaries is the same binding, the row is head excluded, the validators'
// head oracle (both answers ORed) agrees, and the shadow passes. A validity
// that grows between them is still contradictory evidence, and the shadow
// fails at the build.
func TestStLedgerV2ShadowCloseReadsBoundariesThroughTheBindingClient(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		closeTo uint64
		pass    bool
	}{
		{name: "revocation shortens", closeTo: 2, pass: true},
		{name: "validity grows", closeTo: 30, pass: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			subtest := t
			server.DefaultTestEnv().Run(t, func(t testing.TB) {
				f := newShadowCloseFixture(t)
				clients := map[uint64]*CoreStClient{}
				for _, epoch := range []uint64{1, 2} {
					start, close := 100*epoch, min(100*epoch+100, 250)
					fixture := &stBindingBatchRPC{t: subtest, address: common.HexToAddress("0x2000000000000000000000000000000000000002"), finalized: 250, epoch: epoch, startBlock: start, closeBlock: close}
					fixture.stateAt = func(clientId [16]byte, block uint64) *StFleetBindingState {
						state := stBindingFixtureState(clientId)
						state.Active, state.Generation, state.ValidFrom, state.ValidTo = server.Id(clientId) == f.p.head, 1, 1, 20
						if epoch == 2 && block == close {
							state.ValidTo = testCase.closeTo
						}
						return state
					}
					clients[epoch] = newStBindingBatchClient(t, fixture)
				}
				f.chain.bindings = func(clientIds [][16]byte, epoch uint64, startBlock uint64, closeBlock uint64) ([]*StFleetBindingState, error) {
					return clients[epoch].BindingsAt(context.Background(), clientIds, epoch, startBlock, closeBlock)
				}
				f.chain.answers = func(clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error) {
					return clients[epoch].BindingAnswersAt(context.Background(), clientIds, epoch, block)
				}
				report := f.shadow(t, &StLedgerV2ShadowCloseOptions{Budget: 80 * time.Minute})
				if testCase.pass {
					if report.Status != StLedgerV2ShadowPass || report.AuditAction != "approve" {
						t.Fatalf("shadow %s, audit %q\n%s", report.Status, report.AuditAction, StLedgerV2ShadowSummary(report))
					}
					if got := report.Epochs[1]; got.Epoch != 2 || got.HeadExcluded != 1 || got.Rows != 2 {
						t.Fatalf("epoch 2 read as %+v, want 2 rows, the bound one head excluded", got)
					}
				} else if report.Status != StLedgerV2ShadowFail || report.FirstFailure.Name != StLedgerV2ShadowCheckBuild || !strings.Contains(report.FirstFailure.Detail, "divergent active records") {
					t.Fatalf("shadow %s, first failure %+v\n%s", report.Status, report.FirstFailure, StLedgerV2ShadowSummary(report))
				}
				f.requireNothingWritten(t)
			})
		})
	}
}

// A shadow mid epoch 2 builds the root the epoch step will build at block 300:
// epoch 1 whole, and epoch 2 to its provisional end at block 250, so the
// contract closed after it is not counted; epoch 2's funding, which vault2
// snapshots only at its close, is estimated as epoch 1's. The build passes
// the driver's commitment checks, the validators' ledger audit approves it,
// and its draft statement for epoch 2 is compliant under the validators'
// deposit audit. Nothing is written, with PostgreSQL refusing any write of
// the process. A budget shorter than the build fails the shadow at the end;
// a root already committed is skipped.
func TestStLedgerV2ShadowClosePassesAndWritesNothing(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		f := newShadowCloseFixture(t)
		report := f.shadow(t, &StLedgerV2ShadowCloseOptions{Budget: 80 * time.Minute})
		summary := StLedgerV2ShadowSummary(report)
		if report.Status != StLedgerV2ShadowPass || report.FirstFailure != nil {
			t.Fatalf("shadow %s\n%s", report.Status, summary)
		}
		t.Logf("%s", summary)
		if got, want := shadowCheckNames(report), []string{"chain_state ok", "chain_state ok", "chain_state ok", "chain_state ok", "admission ok", "input ok", "build ok", "commitment ok", "commitment ok",
			"validator_ledger_audit ok", "validator_usage_statement ok", "time_budget ok"}; !slices.Equal(got, want) {
			t.Fatalf("checks %v, want %v\n%s", got, want, summary)
		}
		if len(report.Epochs) != 2 {
			t.Fatalf("epochs %+v", report.Epochs)
		}
		one, two := report.Epochs[0], report.Epochs[1]
		if one.Epoch != 1 || one.Provisional || one.FundingEstimate || one.FundingRao != "1000000" || one.Rows != 3 || one.UsageBytes != 760 || one.HeadExcluded != 1 {
			t.Fatalf("epoch 1 %+v", one)
		}
		// the contract closed at block 260 is past the provisional end
		if two.Epoch != 2 || !two.Provisional || !two.FundingEstimate || two.FundingRao != "1000000" || two.Rows != 2 || two.UsageBytes != 77 || two.HeadExcluded != 1 {
			t.Fatalf("epoch 2 %+v", two)
		}
		if report.TotalRao != "2000000" || report.AuditAction != "approve" || report.Root == "" || report.LedgerHash == "" {
			t.Fatalf("root %s total %s audit %s", report.Root, report.TotalRao, report.AuditAction)
		}
		statement := report.Statement
		if statement == nil || statement.Epoch != 2 || statement.Rows != 2 || statement.TotalBytes != 77 || statement.DepositEpoch != 3 || statement.AuditStatus != "compliant" || statement.AuditError != "" {
			t.Fatalf("statement %+v", statement)
		}
		f.requireNothingWritten(t)

		resetLedgerV2Caches()
		slow := f.shadow(t, &StLedgerV2ShadowCloseOptions{Budget: time.Nanosecond})
		if slow.Status != StLedgerV2ShadowFail || slow.FirstFailure == nil || slow.FirstFailure.Name != StLedgerV2ShadowCheckTime {
			t.Fatalf("a build past its budget: %s %+v", slow.Status, slow.FirstFailure)
		}

		resetLedgerV2Caches()
		f.vault.state.Latest = &StLedgerV2FinalizedRoot{Epoch: 2, Total: *uint256.NewInt(2_000_000), LeafCount: 1}
		if skipped := f.shadow(t, nil); skipped.Status != StLedgerV2ShadowSkip {
			t.Fatalf("a committed root: %s", StLedgerV2ShadowSummary(skipped))
		}
		f.requireNothingWritten(t)
	})
}

// The root a shadow builds by default is the one the epoch step builds next:
// the latest ended epoch's while its window is open with no root, read to its
// end; else the running epoch's, read to a provisional end at the finalized
// head, or at a block given at or below it.
func TestStLedgerV2ShadowCloseChoosesTheNextRoot(t *testing.T) {
	cfg := ledgerV2TestConfig()
	resetLedgerV2Caches()
	t.Cleanup(resetLedgerV2Caches)
	vault := &shadowLedgerV2Vault{fakeLedgerV2Chain: newFakeLedgerV2Chain(&[]string{})}
	state := &StLedgerV2State{Registered: true, FirstEpoch: 1}
	for _, testCase := range []struct {
		head    uint64
		latest  uint64
		option  uint64
		want    uint64
		wantErr string
	}{
		// epoch 2 runs; epoch 1's window [200, 212] is open with no root
		{head: 205, want: 1},
		// its window closed
		{head: 250, want: 2},
		// a root for epoch 1 is committed
		{head: 205, latest: 1, want: 2},
		{head: 250, option: 1, want: 1},
		{head: 250, option: 3, wantErr: "epoch 3 has not started"},
	} {
		state.Latest = nil
		if testCase.latest != 0 {
			state.Latest = &StLedgerV2FinalizedRoot{Epoch: testCase.latest}
		}
		epoch, err := stLedgerV2ShadowEpoch(context.Background(), cfg, vault, &StEpochState{Epoch: 2, HeadBlock: testCase.head}, state, testCase.option)
		if testCase.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
				t.Fatalf("%+v: epoch %d, error %v", testCase, epoch, err)
			}
			continue
		}
		if err != nil || epoch != testCase.want {
			t.Fatalf("%+v: epoch %d, error %v", testCase, epoch, err)
		}
	}

	chain := newStubStClient(&StEpochState{Epoch: 2, HeadBlock: 250, HeadBlockTime: ledgerV2BuildTime(250)})
	head := &StEpochState{Epoch: 2, HeadBlock: 250, HeadBlockTime: ledgerV2BuildTime(250)}
	if end, err := stLedgerV2ShadowProvisionalEnd(context.Background(), chain, head, 1, 200, 0); end != nil || err != nil {
		t.Fatalf("an ended epoch is read to its end: %+v %v", end, err)
	}
	if end, err := stLedgerV2ShadowProvisionalEnd(context.Background(), chain, head, 2, 300, 0); err != nil || end == nil || end.block != 250 || !end.time.Equal(ledgerV2BuildTime(250)) {
		t.Fatalf("a running epoch is read to the finalized head: %+v %v", end, err)
	}
	if end, err := stLedgerV2ShadowProvisionalEnd(context.Background(), chain, head, 2, 300, 240); err != nil || end == nil || end.block != 240 {
		t.Fatalf("a running epoch is read to the block given: %+v %v", end, err)
	}
	if _, err := stLedgerV2ShadowProvisionalEnd(context.Background(), chain, head, 2, 300, 251); err == nil {
		t.Fatal("a block past the finalized head was accepted")
	}
	if _, err := stLedgerV2ShadowProvisionalEnd(context.Background(), chain, head, 1, 200, 150); err == nil {
		t.Fatal("an ended epoch was cut before its end")
	}
}

// The stores a shadow writes through refuse or drop every write: the ledger
// object store refuses, a usage checkpoint is dropped and counted, an
// amendments file is never stored.
func TestStLedgerV2ShadowStoresWriteNothing(t *testing.T) {
	dir := t.TempDir()
	store := stLedgerV2ReadOnlyStore{BlobStore: server.NewLocalBlobStore(dir, "test")}
	source := filepath.Join(t.TempDir(), "object")
	if err := os.WriteFile(source, []byte("object"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(context.Background(), "test/a", source, "application/octet-stream"); !errors.Is(err, errStLedgerV2ReadOnlyStore) {
		t.Fatalf("put: %v", err)
	}
	if created, err := store.PutIfAbsent(context.Background(), "test/a", source, "application/octet-stream"); created || !errors.Is(err, errStLedgerV2ReadOnlyStore) {
		t.Fatalf("put if absent: %t %v", created, err)
	}
	if err := store.SetLifecycle(context.Background(), []server.BlobLifecycleRule{{KeyPrefix: "test/", TTL: time.Hour}}); !errors.Is(err, errStLedgerV2ReadOnlyStore) {
		t.Fatalf("set lifecycle: %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("the store holds %v (%v)", entries, err)
	}

	shadow := newStLedgerV2Shadow(nil)
	ctx := withStLedgerV2Shadow(context.Background(), shadow)
	checkpoints, ok := stLedgerV2BuildCheckpointStore(ctx).(stLedgerV2ShadowCheckpointStore)
	if !ok {
		t.Fatalf("a shadow's build reads through %T", stLedgerV2BuildCheckpointStore(ctx))
	}
	if err := checkpoints.Put(ctx, "1/key", time.Unix(1, 0), []byte("totals"), false); err != nil || shadow.skippedSaves != 1 {
		t.Fatalf("a shadow checkpoint save: %v, %d skipped", err, shadow.skippedSaves)
	}
	if _, plain := stLedgerV2BuildCheckpointStore(context.Background()).(stLedgerV2CheckpointStore); !plain {
		t.Fatal("outside a shadow the build reads the store it saves to")
	}
	saved := &shadowAmendmentStore{}
	if err := (stLedgerV2ShadowAmendmentStore{inner: saved}).Save(ctx, []byte("sn: 25\n")); err != nil || saved.saves != 0 {
		t.Fatalf("a shadow amendments save: %v, %d saves", err, saved.saves)
	}
	if stLedgerV2ShadowOf(context.Background()) != nil || stLedgerV2ShadowOf(ctx) != shadow {
		t.Fatal("the shadow is carried by its context only")
	}
}

type shadowAmendmentStore struct {
	saves int
}

func (self *shadowAmendmentStore) Load(ctx context.Context) ([]byte, error) {
	return nil, nil
}

func (self *shadowAmendmentStore) Save(ctx context.Context, raw []byte) error {
	self.saves++
	return nil
}

// The validators' head oracle reads each candidate's bindingAt at the epoch's
// two boundaries and ORs them, as the validator does, without the operator's
// merge: a binding active only at the provisional end counts.
func TestStLedgerV2ShadowHeadsOrTheBoundaryAnswers(t *testing.T) {
	cfg := ledgerV2TestConfig()
	cfg.DeployBlock = 1
	bound := [16]byte{9}
	chain := &shadowBuildChain{ledgerV2BuildChain: &ledgerV2BuildChain{stubStClient: newStubStClient(&StEpochState{Epoch: 2, HeadBlock: 250, HeadBlockTime: ledgerV2BuildTime(250)}), authorities: map[uint64]*StPayoutEpochAuthority{}, bound: map[[16]byte]bool{bound: true}}}
	blocks := []uint64{}
	chain.answers = func(clientIds [][16]byte, epoch uint64, block uint64) ([]*StFleetBindingState, error) {
		blocks = append(blocks, block)
		answers := make([]*StFleetBindingState, len(clientIds))
		for index := range clientIds {
			answers[index] = &StFleetBindingState{Active: block == 250}
		}
		return answers, nil
	}
	shadow := newStLedgerV2Shadow(&stLedgerV2ShadowEnd{epoch: 2, block: 250, hash: [32]byte{1}, time: ledgerV2BuildTime(250)})
	// the stored FleetBound rows are read from the database; none here
	shadow.fleetBound = &stLedgerV2ShadowFleetBound{nextBlock: 251}
	shadow.authorities[2] = &StPayoutEpochAuthority{Epoch: 2, Start: ledgerV2BuildAuthority(1).End, End: ledgerV2BuildAuthority(2).End}
	shadow.authorities[2].End.Block = 250
	heads := &stLedgerV2ShadowHeads{cfg: cfg, client: chain, answers: chain, shadow: shadow, block: 250}
	shadow.fleetBound.events = []*model.StChainEvent{{BlockNumber: 5, Kind: model.StFleetBoundEventKind, DataJson: fmt.Sprintf(`{"client_id":"0x%x","valid_from_epoch":"0","valid_to_epoch":"1000"}`, bound)}}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		SetStConfig(cfg)
		t.Cleanup(func() { SetStConfig(nil) })
		got, err := heads.HeadBindings(context.Background(), 2)
		if err != nil {
			t.Fatal(err)
		}
		if !got[bound] || len(got) != 1 || !slices.Equal(blocks, []uint64{200, 250}) {
			t.Fatalf("heads %v read at %v, want the bound client active from its answer at the provisional end", got, blocks)
		}
	})
}

// A shadow root's audit inputs: E_x is the first covered epoch the extender
// pool amendment covers, as the validators read it.
func TestStLedgerV2ShadowExtendersFromNeedsAFile(t *testing.T) {
	if _, err := stLedgerV2ShadowExtendersFrom(&stLedgerV2Amendments{}, 1, 9, 10); err == nil {
		t.Fatal("E_x without an amendments file was read")
	}
	if _, err := stLedgerV2ShadowExtendersFrom(nil, 1, 9, 10); err == nil {
		t.Fatal("E_x without amendments was read")
	}
}

var _ ledger.HeadOracle = (*stLedgerV2ShadowHeads)(nil)
var _ stLedgerV2BindingAnswers = (*CoreStClient)(nil)
