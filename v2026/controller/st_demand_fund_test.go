package controller

// demand-fund and demand-transfer-stake (st_demand_fund.go): what each asks of the
// funder and of the durable sender, what they never do, and everything they refuse.
// All but the last test need no database; chain reads are fakes or a local fixture.

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient"
	"github.com/urfoundation/sn/v2026/demand"
	"github.com/urfoundation/sn/v2026/demand/bridge"
	"github.com/urfoundation/sn/v2026/ss58"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// Public mainnet identities read on 2026-11-30: the operator's alpha wallet and its
// EVM mirror coldkey, its deposit hotkey, and settlement vault2 with its selfColdkey().
var (
	stDemandMainnetAlpha         = common.HexToAddress("0x672b0DD503c5066ab2e3fB41b84fc818e646C21B")
	stDemandMainnetAlphaMirror   = "4893b57d3d02b79fd8bf3e8d13884a7de0615a281ee26f5e3cdd0af27a8990ae"
	stDemandMainnetHotkey        = "c04a955735900f4b981952f5a985ad765892b58bd399717a337d8800fb1da907"
	stDemandMainnetVault2        = common.HexToAddress("0xe4865eb1bebdf5c6a10c9d37f3ccdd59aee8f20c")
	stDemandMainnetVault2Coldkey = "656918b9cd3624156def4a61b421eefe633242ac185d45b28ecb7ca1eb6c6e51"
)

// The staking precompile's selectors, written out rather than computed.
var (
	stDemandTransferStakeSelector = hexutil.MustDecode("0x17ce5f62")
	stDemandGetStakeSelector      = hexutil.MustDecode("0xe3b598fa")
)

func stDemandKey32(t testing.TB, text string) [32]byte {
	t.Helper()
	raw, err := hex.DecodeString(text)
	if err != nil || len(raw) != 32 {
		t.Fatalf("%q: %v", text, err)
	}
	return [32]byte(raw)
}

func stDemandWord(value uint64) []byte {
	return common.LeftPadBytes(new(big.Int).SetUint64(value).Bytes(), 32)
}

// stDemandPackTransfer packs transferStake by hand, so a test can name any of its
// five arguments.
func stDemandPackTransfer(destination, hotkey [32]byte, origin, target, amount uint64) []byte {
	data := append([]byte{}, stDemandTransferStakeSelector...)
	data = append(data, destination[:]...)
	data = append(data, hotkey[:]...)
	data = append(data, stDemandWord(origin)...)
	data = append(data, stDemandWord(target)...)
	return append(data, stDemandWord(amount)...)
}

// --- demand-fund ---------------------------------------------------------------

type stDemandFundStep struct {
	result *demand.Result
	err    error
}

// stDemandFakeFunding is the funder as demand-fund sees it. Each Ensure answers the
// next step of its script, the last one repeating, and is recorded with its context.
type stDemandFakeFunding struct {
	t        testing.TB
	script   []stDemandFundStep
	requests []demand.Request
	contexts []context.Context
	// during runs inside each Ensure, as the time it takes.
	during   func()
	noEnsure bool
	status   *demand.WalletStatus
	statuses int
}

func (self *stDemandFakeFunding) Ensure(ctx context.Context, request demand.Request) (*demand.Result, error) {
	if self.noEnsure {
		self.t.Error("Ensure ran")
	}
	self.requests = append(self.requests, demand.Request{Epoch: request.Epoch, NeedRao: new(big.Int).Set(request.NeedRao)})
	self.contexts = append(self.contexts, ctx)
	if self.during != nil {
		self.during()
	}
	step := self.script[min(len(self.requests), len(self.script))-1]
	return step.result, step.err
}

func (self *stDemandFakeFunding) Status(context.Context) (*demand.WalletStatus, error) {
	self.statuses++
	return self.status, nil
}

// stDemandFakeClock passes time only when the run sleeps, or a step says it does.
type stDemandFakeClock struct {
	at     time.Time
	sleeps []time.Duration
}

func (self *stDemandFakeClock) now() time.Time { return self.at }

func (self *stDemandFakeClock) sleep(ctx context.Context, d time.Duration) error {
	self.sleeps = append(self.sleeps, d)
	self.at = self.at.Add(d)
	return ctx.Err()
}

// stDemandTestFundRun is a run at epoch 7 with no sweep hold and a 100 USDC budget.
func stDemandTestFundRun(funding stDemandFunding, out io.Writer) (*stDemandFundRun, *stDemandFakeClock) {
	clock := &stDemandFakeClock{at: time.Now()}
	return &stDemandFundRun{
		funding:     funding,
		epoch:       func(context.Context) (uint64, error) { return 7, nil },
		hold:        func(context.Context) (string, error) { return "", nil },
		budgetMicro: 100_000_000,
		now:         clock.now,
		sleep:       clock.sleep,
		out:         out,
	}, clock
}

func stDemandWaiting(alpha int64, waiting string) stDemandFundStep {
	return stDemandFundStep{result: &demand.Result{AlphaRao: big.NewInt(alpha), Waiting: waiting}}
}

func stDemandFunded(alpha int64) stDemandFundStep {
	return stDemandFundStep{result: &demand.Result{Funded: true, AlphaRao: big.NewInt(alpha)}}
}

// demand-fund asks the funder for exactly the target at the chain's current epoch, as
// the deposit path asks it, and asks again a minute later while a conversion is under
// way. Each Ensure runs under the run's deadline, and its sends under a context
// without it, as fundDemandDeposit's do.
func TestStDemandFundAsksTheFunderForTheTarget(t *testing.T) {
	var out bytes.Buffer
	funding := &stDemandFakeFunding{t: t, script: []stDemandFundStep{stDemandWaiting(10, "swap landing"), stDemandWaiting(10, "LayerZero delivery"), stDemandFunded(1_500)}}
	run, clock := stDemandTestFundRun(funding, &out)
	start := clock.at
	if err := run.fund(context.Background(), big.NewInt(1_234), stDemandFundDeadline); err != nil {
		t.Fatal(err)
	}
	if len(funding.requests) != 3 {
		t.Fatalf("%d requests", len(funding.requests))
	}
	for index, request := range funding.requests {
		if request.Epoch != 7 || request.NeedRao.Cmp(big.NewInt(1_234)) != 0 {
			t.Fatalf("request %d: %+v", index, request)
		}
		deadline, bounded := funding.contexts[index].Deadline()
		if !bounded || !deadline.Equal(start.Add(stDemandFundDeadline)) {
			t.Fatalf("request %d ran until %s (bounded %t)", index, deadline, bounded)
		}
		sendCtx, ok := funding.contexts[index].Value(stDemandSendContextKey{}).(context.Context)
		if !ok {
			t.Fatalf("request %d has no send context", index)
		}
		if _, bounded := sendCtx.Deadline(); bounded {
			t.Fatalf("request %d: its sends would stop at the run's deadline", index)
		}
	}
	if len(clock.sleeps) != 2 || clock.sleeps[0] != time.Minute || clock.sleeps[1] != time.Minute {
		t.Fatalf("waited %v", clock.sleeps)
	}
	for _, line := range []string{"waiting on swap landing", "waiting on LayerZero delivery", "funded: the alpha wallet holds 1500 rao on its deposit hotkey (target 1234 rao)"} {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("no %q in\n%s", line, out.String())
		}
	}
}

// demand-fund asks the funder and nothing else: on the deposit client, funded or
// planned, it reads no deposit custody, stages nothing, deposits nothing and sends
// nothing of its own. Staging and the deposit each begin with a custody read.
func TestStDemandFundNeverStagesOrDeposits(t *testing.T) {
	client, _, fixture := newStDepositCustodyFixture(t, 1)
	wallets := useStDemandWallets(t, client.cfg)
	var out bytes.Buffer
	funding := &stDemandFakeFunding{t: t, script: []stDemandFundStep{stDemandWaiting(10, "swap landing"), stDemandFunded(2_000)},
		status: &demand.WalletStatus{AlphaRao: "10", ConversionEnabled: true, State: &demand.State{}}}
	run := client.demandFundRun(funding, &out)
	if run.budgetMicro != wallets.Conversion.MaxUSDCMicroPerEpoch || run.budgetMicro == 0 {
		t.Fatalf("budget %d", run.budgetMicro)
	}
	clock := &stDemandFakeClock{at: time.Now()}
	run.now, run.sleep = clock.now, clock.sleep
	// The custody fixture serves its reads at the canonical hash only; its epoch is 7.
	run.epoch = func(context.Context) (uint64, error) { return 7, nil }
	ctx := context.Background()
	if err := run.plan(ctx, big.NewInt(1_500)); err != nil {
		t.Fatal(err)
	}
	if err := run.fund(ctx, big.NewInt(1_500), stDemandFundDeadline); err != nil {
		t.Fatal(err)
	}
	if len(funding.requests) != 2 || funding.requests[1].Epoch != 7 || funding.requests[1].NeedRao.Int64() != 1_500 {
		t.Fatalf("%+v", funding.requests)
	}
	if client.demandPayer != nil {
		t.Fatal("the deposit's payer was set")
	}
	fixture.stateLock.Lock()
	defer fixture.stateLock.Unlock()
	if len(fixture.sent) != 0 || fixture.viewCalls != 0 || fixture.staged.Sign() != 0 || fixture.deposited.Sign() != 0 ||
		fixture.source.Int64() != 10_000 || fixture.depositNonce.Int64() != 3 || fixture.accountNonce != 7 {
		t.Fatalf("%d sent, %d custody reads, staged %s, deposited %s, source %s, deposit nonce %s, account nonce %d",
			len(fixture.sent), fixture.viewCalls, fixture.staged, fixture.deposited, fixture.source, fixture.depositNonce, fixture.accountNonce)
	}
}

// stDemandStakeEvm is a chain on which the alpha wallet holds alpha on its deposit
// hotkey; the only call it answers is that position's getStake.
type stDemandStakeEvm struct {
	t      testing.TB
	getAt  []byte
	alpha  int64
	called *int
}

func (self stDemandStakeEvm) Call(_ context.Context, to common.Address, data []byte) ([]byte, error) {
	*self.called++
	if to != stStakingPrecompileAddress || !bytes.Equal(data, self.getAt) {
		self.t.Errorf("an unexpected call to %s: %x", to, data)
		return nil, errors.New("unexpected call")
	}
	return big.NewInt(self.alpha).FillBytes(make([]byte, 32)), nil
}

func (self stDemandStakeEvm) Balance(context.Context, common.Address) (*big.Int, error) {
	self.t.Error("a balance read")
	return nil, errors.New("unexpected balance read")
}

func (self stDemandStakeEvm) PendingNonce(context.Context, common.Address) (uint64, error) {
	self.t.Error("a nonce read")
	return 0, errors.New("unexpected nonce read")
}

// demand-fund in front of the funder itself. NeedRao is what the wallet is to hold at
// least on its deposit hotkey, read with getStake for its mirror coldkey: a wallet
// holding the target, or more, is funded and buys nothing, and its state is not
// touched. A short wallet whose budget the funder has moved past is refused, and the
// run ends on that refusal.
func TestStDemandFundIsTheFundersHoldAtLeast(t *testing.T) {
	client, _, _ := newStDepositCustodyFixture(t, 1)
	wallets := useStDemandWallets(t, client.cfg)
	getAt, err := stPackGetStake(client.cfg.DepositHotkey, ss58.EvmMirrorPubkey(wallets.AlphaAddress), client.cfg.Netuid)
	if err != nil {
		t.Fatal(err)
	}
	funderWith := func(alpha int64, state *demand.State) (*demand.Funder, *stDemandFakeStore, *int) {
		store, calls := &stDemandFakeStore{state: state}, new(int)
		funder, err := demand.NewFunder(wallets, uint16(client.cfg.Netuid), demand.Deps{Store: store, EVM: stDemandStakeEvm{t: t, getAt: getAt, alpha: alpha, called: calls}, Sender: stDemandSettledSender{}, Solana: stDemandNoSolana{}})
		if err != nil {
			t.Fatal(err)
		}
		return funder, store, calls
	}
	ctx := context.Background()
	for _, alpha := range []int64{1_234, 5_000} {
		funder, store, calls := funderWith(alpha, &demand.State{})
		var out bytes.Buffer
		run, clock := stDemandTestFundRun(funder, &out)
		if err := run.fund(ctx, big.NewInt(1_234), stDemandFundDeadline); err != nil {
			t.Fatalf("holding %d: %v", alpha, err)
		}
		if *calls != 1 || len(clock.sleeps) != 0 || store.state.Epoch != 0 || len(store.events) != 0 || !strings.Contains(out.String(), fmt.Sprintf("holds %d rao", alpha)) {
			t.Fatalf("holding %d: %d calls, %v, state %+v, events %+v\n%s", alpha, *calls, clock.sleeps, store.state, store.events, out.String())
		}
	}
	funder, store, _ := funderWith(1_233, &demand.State{Epoch: 8})
	var out bytes.Buffer
	run, clock := stDemandTestFundRun(funder, &out)
	err = run.fund(ctx, big.NewInt(1_234), stDemandFundDeadline)
	if !errors.Is(err, demand.ErrEpochBudget) || !strings.Contains(err.Error(), "older than") || len(clock.sleeps) != 0 || store.state.Epoch != 8 {
		t.Fatalf("%v, %v, state %+v", err, clock.sleeps, store.state)
	}
}

// What the funder refuses ends the run at once with the funder's own error: the
// epoch's USDC budget and the price guard as much as an empty wallet. It is not asked
// again, and the run does not wait.
func TestStDemandFundRefusalsEndTheRun(t *testing.T) {
	for name, refusal := range map[string]error{
		"the epoch's budget":       fmt.Errorf("%w: 5 USDC would pass the 4 USDC left", demand.ErrEpochBudget),
		"a budget moved on":        fmt.Errorf("%w: epoch 7 is older than epoch 8, and spends nothing", demand.ErrEpochBudget),
		"the price guard":          fmt.Errorf("%w: the order pays 5 rao with a minimum of 4, below the floor of 6", demand.ErrPriceGuard),
		"too little USDC":          fmt.Errorf("%w: it holds 1.000000 USDC of the 2.000000 USDC needed", demand.ErrInsufficientUSDC),
		"no SOL":                   demand.ErrInsufficientSOL,
		"no gas":                   demand.ErrInsufficientGas,
		"a hotkey that refuses":    demand.ErrHotkeyNotReady,
		"conversion disabled":      demand.ErrDisabled,
		"a bridge that changed":    demand.ErrBridgeChanged,
		"a keyed endpoint's error": errors.New(`Post "https://mainnet.helius-rpc.com/?api-key=SECRET": timeout`),
	} {
		var out bytes.Buffer
		funding := &stDemandFakeFunding{t: t, script: []stDemandFundStep{{err: refusal}}}
		run, clock := stDemandTestFundRun(funding, &out)
		err := run.fund(context.Background(), big.NewInt(1_234), stDemandFundDeadline)
		if !errors.Is(err, refusal) || len(funding.requests) != 1 || len(clock.sleeps) != 0 {
			t.Fatalf("%s: %v after %d requests and %v", name, err, len(funding.requests), clock.sleeps)
		}
		if strings.Contains(stDemandScrubbed(err).Error(), "SECRET") || strings.Contains(out.String(), "SECRET") {
			t.Fatalf("%s: %v", name, stDemandScrubbed(err))
		}
	}
}

// What is still under way refuses nothing: the run waits a minute and asks again, and
// may find the wallet funded.
func TestStDemandFundWaitsOutWhatIsUnderWay(t *testing.T) {
	for name, underWay := range map[string]error{
		"a lost state write":   fmt.Errorf("%w: version 3", demand.ErrStale),
		"earlier transactions": fmt.Errorf("demand: settle the wallet's earlier transactions: %w: %w", errStDemandUnsettled, errors.New("st: no rpc endpoint answered")),
		"a send's finality":    fmt.Errorf("demand: stake TAO: st: transaction 0xabc finality uncertain: %w", context.DeadlineExceeded),
	} {
		var out bytes.Buffer
		funding := &stDemandFakeFunding{t: t, script: []stDemandFundStep{{err: underWay}, stDemandFunded(1_234)}}
		run, clock := stDemandTestFundRun(funding, &out)
		if err := run.fund(context.Background(), big.NewInt(1_234), stDemandFundDeadline); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(funding.requests) != 2 || len(clock.sleeps) != 1 || clock.sleeps[0] != time.Minute || !strings.Contains(out.String(), "still under way") {
			t.Fatalf("%s: %d requests, %v\n%s", name, len(funding.requests), clock.sleeps, out.String())
		}
	}
}

// A run that has not funded the wallet by its deadline stops, says it may be run
// again and what it was waiting on, and never asks the funder after the deadline.
func TestStDemandFundStopsAtItsDeadline(t *testing.T) {
	var out bytes.Buffer
	funding := &stDemandFakeFunding{t: t, script: []stDemandFundStep{stDemandWaiting(10, "LayerZero delivery")}}
	run, clock := stDemandTestFundRun(funding, &out)
	start := clock.at
	asked := []time.Duration{}
	// Each Ensure works its whole 12 minutes.
	funding.during = func() {
		asked = append(asked, clock.at.Sub(start))
		clock.at = clock.at.Add(12 * time.Minute)
	}
	err := run.fund(context.Background(), big.NewInt(1_234), stDemandFundDeadline)
	if !errors.Is(err, errStDemandFundUnfunded) || !strings.Contains(err.Error(), "safe to run demand-fund again") || !strings.Contains(err.Error(), "LayerZero delivery") {
		t.Fatal(err)
	}
	if len(asked) != 5 || asked[4] != 52*time.Minute {
		t.Fatalf("asked at %v", asked)
	}
	for _, at := range asked {
		if stDemandFundDeadline <= at {
			t.Fatalf("asked at %v", asked)
		}
	}
	for _, request := range funding.requests {
		if request.Epoch != 7 || request.NeedRao.Int64() != 1_234 {
			t.Fatalf("%+v", request)
		}
	}
}

// Only the chain's current epoch reaches the funder, read again for every Ensure: a
// read that fails asks the funder nothing, and an epoch that rolls is the next
// request's.
func TestStDemandFundAsksForTheChainsCurrentEpoch(t *testing.T) {
	var out bytes.Buffer
	funding := &stDemandFakeFunding{t: t, script: []stDemandFundStep{stDemandWaiting(10, "swap landing"), stDemandFunded(1_234)}}
	run, clock := stDemandTestFundRun(funding, &out)
	reads := 0
	run.epoch = func(context.Context) (uint64, error) {
		reads++
		switch reads {
		case 1:
			return 0, errors.New("finalized read head: timeout")
		case 2:
			return 7, nil
		}
		return 8, nil
	}
	if err := run.fund(context.Background(), big.NewInt(1_234), stDemandFundDeadline); err != nil {
		t.Fatal(err)
	}
	if len(funding.requests) != 2 || funding.requests[0].Epoch != 7 || funding.requests[1].Epoch != 8 || len(clock.sleeps) != 2 {
		t.Fatalf("%+v, %v", funding.requests, clock.sleeps)
	}
}

// The sweep's hold on a conversion holds demand-fund as it holds the deposit's: no
// Ensure while it lasts, or while it cannot be read.
func TestStDemandFundWaitsForTheSweepHold(t *testing.T) {
	var out bytes.Buffer
	funding := &stDemandFakeFunding{t: t, script: []stDemandFundStep{stDemandFunded(1_234)}}
	run, clock := stDemandTestFundRun(funding, &out)
	reads := 0
	run.hold = func(context.Context) (string, error) {
		reads++
		switch reads {
		case 1:
			return "held for the sweep's v1 close of epoch 7, until it is confirmed or block 170", nil
		case 2:
			return "", errors.New("st: the sweep epoch's end: timeout")
		}
		return "", nil
	}
	if err := run.fund(context.Background(), big.NewInt(1_234), stDemandFundDeadline); err != nil {
		t.Fatal(err)
	}
	if len(funding.requests) != 1 || len(clock.sleeps) != 2 || !strings.Contains(out.String(), "held for the sweep") {
		t.Fatalf("%d requests, %v\n%s", len(funding.requests), clock.sleeps, out.String())
	}
}

// The dry run prints the plan from the funder's Status, and never runs Ensure.
func TestStDemandFundDryRunConvertsNothing(t *testing.T) {
	status := func() *demand.WalletStatus {
		return &demand.WalletStatus{AlphaAddress: stDemandMainnetAlpha.Hex(), Hotkey: stDemandMainnetHotkey, AlphaRao: "1000", NativeRao: 30_000_000, GasReserveRao: 20_000_000, WTAOWei: "0",
			USDCAddress: "UsdcWallet111", USDCMicro: 25_500_000, Lamports: 50_000_000, ConversionEnabled: true, State: &demand.State{Epoch: 7, SpentUSDCMicro: 10_000_000}}
	}
	for _, test := range []struct {
		name   string
		change func(*demand.WalletStatus)
		need   int64
		lines  []string
	}{
		{"short", func(*demand.WalletStatus) {}, 1_234, []string{
			"epoch:              7, the coordinator's current epoch",
			"alpha wallet:       " + stDemandMainnetAlpha.Hex(),
			"deposit hotkey:     0x" + stDemandMainnetHotkey,
			"alpha on hotkey:    1000 rao",
			"target:             1234 rao",
			"shortfall:          234 rao",
			"TAO for gas:        30000000 rao (reserve 20000000 rao)",
			"USDC:               25.500000",
			"SOL:                50000000 lamports",
			"conversion enabled: true",
			"USDC budget:        100.000000 per epoch; 10.000000 spent in epoch 7, 90.000000 left",
			"under way:          nothing",
			"a run:              a run converts USDC for the shortfall",
		}},
		{"funded", func(*demand.WalletStatus) {}, 1_000, []string{"shortfall:          0 rao", "a run converts nothing"}},
		{"disabled", func(status *demand.WalletStatus) { status.ConversionEnabled = false }, 1_234, []string{"conversion enabled: false", "a run refuses: USDC conversion is disabled"}},
		{"a budget moved on", func(status *demand.WalletStatus) { status.State.Epoch = 8 }, 1_234, []string{"moved on to epoch 8", "a run refuses: the funder's budget has moved on"}},
		{"a new epoch", func(status *demand.WalletStatus) { status.State.Epoch = 6 }, 1_234, []string{"100.000000 per epoch, all of it for epoch 7 (epoch 6 spent 10.000000)"}},
		{"a swap under way", func(status *demand.WalletStatus) {
			status.State.Swap = &demand.SwapRecord{AmountMicro: 3_000_000, SignedAt: time.Date(2026, 11, 30, 1, 2, 3, 0, time.UTC)}
		}, 1_234, []string{"under way:          a swap of 3.000000 USDC, signed 2026-11-30T01:02:03Z"}},
		{"a hotkey that refuses", func(status *demand.WalletStatus) {
			status.HotkeyError = `Post "https://rpc.example/?api-key=SECRET": execution reverted`
		}, 1_234, []string{"hotkey:             cannot take stake", "a run refuses: the deposit hotkey cannot take stake"}},
	} {
		var out bytes.Buffer
		current := status()
		test.change(current)
		funding := &stDemandFakeFunding{t: t, noEnsure: true, status: current}
		run, clock := stDemandTestFundRun(funding, &out)
		if err := run.plan(context.Background(), big.NewInt(test.need)); err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if funding.statuses != 1 || len(funding.requests) != 0 || len(clock.sleeps) != 0 || strings.Contains(out.String(), "SECRET") {
			t.Fatalf("%s: %d statuses, %d requests\n%s", test.name, funding.statuses, len(funding.requests), out.String())
		}
		for _, line := range test.lines {
			if !strings.Contains(out.String(), line) {
				t.Fatalf("%s: no %q in\n%s", test.name, line, out.String())
			}
		}
	}
}

// A target that is not a positive amount of rao below 2^64 asks nothing of anything,
// at either command's entry point, before any configuration is read.
func TestStDemandCommandsRefuseABadAmount(t *testing.T) {
	for _, amount := range []*big.Int{nil, big.NewInt(0), big.NewInt(-1), new(big.Int).Lsh(big.NewInt(1), 64)} {
		var out bytes.Buffer
		funding := &stDemandFakeFunding{t: t, noEnsure: true, status: &demand.WalletStatus{AlphaRao: "0"}}
		run, _ := stDemandTestFundRun(funding, &out)
		if run.fund(context.Background(), amount, stDemandFundDeadline) == nil || run.plan(context.Background(), amount) == nil || funding.statuses != 0 {
			t.Fatalf("%v was asked for", amount)
		}
		for _, command := range []func(context.Context, *big.Int, bool, io.Writer) error{StDemandFund, StDemandTransferStake} {
			for _, dryRun := range []bool{false, true} {
				if err := command(context.Background(), amount, dryRun, &out); err == nil || !strings.Contains(err.Error(), "--alpha_rao") {
					t.Fatalf("%v: %v", amount, err)
				}
			}
		}
	}
}

// --- demand-transfer-stake -----------------------------------------------------

// stDemandTransferChain is the chain as the transfer reads it: vault2's selfColdkey(),
// each coldkey's stake on the deposit hotkey, and the eth_call of the transfer. It
// answers nothing else.
type stDemandTransferChain struct {
	t            testing.TB
	cfg          *StConfig
	selfColdkey  [32]byte
	coldkeyErr   error
	stakes       map[[32]byte]*big.Int
	revert       error
	coldkeyReads int
	stakeReads   [][32]byte
	simulated    [][]byte
}

func (self *stDemandTransferChain) SelfColdkey(context.Context) ([32]byte, error) {
	self.coldkeyReads++
	return self.selfColdkey, self.coldkeyErr
}

func (self *stDemandTransferChain) Call(_ context.Context, to common.Address, data []byte) ([]byte, error) {
	if to != stStakingPrecompileAddress {
		self.t.Errorf("a call to %s", to)
		return nil, errors.New("unexpected call")
	}
	hotkey := self.cfg.DepositHotkey
	netuid := stDemandWord(self.cfg.Netuid)
	switch {
	case len(data) == 100 && bytes.Equal(data[:4], stDemandGetStakeSelector) && bytes.Equal(data[4:36], hotkey[:]) && bytes.Equal(data[68:100], netuid):
		coldkey := [32]byte(data[36:68])
		self.stakeReads = append(self.stakeReads, coldkey)
		stake := self.stakes[coldkey]
		if stake == nil {
			stake = new(big.Int)
		}
		return stake.FillBytes(make([]byte, 32)), nil
	case len(data) == 164 && bytes.Equal(data[:4], stDemandTransferStakeSelector):
		self.simulated = append(self.simulated, append([]byte{}, data...))
		if self.revert != nil {
			return nil, self.revert
		}
		return []byte{}, nil
	}
	self.t.Errorf("an unexpected call %x", data)
	return nil, errors.New("unexpected call")
}

func (self *stDemandTransferChain) Balance(context.Context, common.Address) (*big.Int, error) {
	self.t.Error("the transfer read a balance")
	return nil, errors.New("unexpected balance read")
}

func (self *stDemandTransferChain) PendingNonce(context.Context, common.Address) (uint64, error) {
	self.t.Error("the transfer read a nonce")
	return 0, errors.New("unexpected nonce read")
}

// stDemandRecordingSender is the durable sender as the transfer uses it: it runs
// prepare once, after before, and records what prepare named.
type stDemandRecordingSender struct {
	hash       string
	calls      int
	before     func()
	operations []string
	targets    []common.Address
	calldata   [][]byte
}

func (self *stDemandRecordingSender) SendPrepared(ctx context.Context, prepare demand.Prepare) (string, error) {
	self.calls++
	if self.before != nil {
		self.before()
	}
	operation, to, data, err := prepare(ctx)
	if err != nil || operation == "" {
		return "", err
	}
	self.operations = append(self.operations, operation)
	self.targets = append(self.targets, to)
	self.calldata = append(self.calldata, data)
	return self.hash, nil
}

// stDemandMainnetTransfer is the transfer on mainnet's subnet, deposit hotkey and
// vault2, whose selfColdkey() reads back its mirror. Its alpha wallet is a test key,
// as the wallet must be the deposit signer; the mainnet wallet's own mirror is checked
// apart. The wallet holds 5000 alpha, vault2's coldkey 7 rao.
func stDemandMainnetTransfer(t *testing.T) (*stDemandTransfer, *stDemandTransferChain, *stDemandRecordingSender, *bytes.Buffer) {
	t.Helper()
	key, err := crypto.HexToECDSA(strings.Repeat("7", 64))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &StConfig{Profile: "mainnet", Enabled: true, ChainId: 964, GenesisHash: [32]byte{1}, DeploymentId: "make-good-fixture", ContractAddress: common.Address{2},
		Netuid: 25, NoId: 1, DepositHotkey: stDemandKey32(t, stDemandMainnetHotkey), DepositKey: key, VaultV2: stDemandMainnetVault2}
	wallets := useStDemandWallets(t, cfg)
	vault2 := stDemandKey32(t, stDemandMainnetVault2Coldkey)
	chain := &stDemandTransferChain{t: t, cfg: cfg, selfColdkey: vault2, stakes: map[[32]byte]*big.Int{
		ss58.EvmMirrorPubkey(wallets.AlphaAddress): big.NewInt(5_000_000_000_000),
		vault2: big.NewInt(7),
	}}
	sender := &stDemandRecordingSender{hash: "0xabc"}
	var out bytes.Buffer
	transfer := &stDemandTransfer{cfg: cfg, wallets: wallets, evm: chain, vault2Coldkey: chain.SelfColdkey, sender: sender,
		prior: func(context.Context, string) (*model.StTransactionIntent, error) { return nil, nil }, out: &out}
	return transfer, chain, sender, &out
}

// The mirrors the transfer reads and pays, from mainnet's public addresses: the alpha
// wallet's coldkey, whose stake getStake reads with exactly these bytes, and vault2's.
func TestStDemandTransferMirrorsOfMainnet(t *testing.T) {
	mirror := ss58.EvmMirrorPubkey(stDemandMainnetAlpha)
	if hex.EncodeToString(mirror[:]) != stDemandMainnetAlphaMirror {
		t.Fatalf("alpha mirror %x", mirror)
	}
	destination, ok := stDemandTransferColdkey(&StConfig{VaultV2: stDemandMainnetVault2})
	if !ok || hex.EncodeToString(destination[:]) != stDemandMainnetVault2Coldkey {
		t.Fatalf("vault2 coldkey %x %t", destination, ok)
	}
	if _, ok := stDemandTransferColdkey(&StConfig{}); ok {
		t.Fatal("an unconfigured vault2 has a coldkey")
	}
	read, err := stPackGetStake(stDemandKey32(t, stDemandMainnetHotkey), mirror, 25)
	want := "e3b598fa" + stDemandMainnetHotkey + stDemandMainnetAlphaMirror + "0000000000000000000000000000000000000000000000000000000000000019"
	if err != nil || hex.EncodeToString(read) != want {
		t.Fatalf("getStake %x, %v", read, err)
	}
}

// The transfer's calldata, byte for byte: transferStake(vault2's coldkey, the deposit
// hotkey, 25, 25, amount) to the staking precompile, under the operation named by its
// hash. The eth_call checks exactly these bytes, before the send and again in it.
func TestStDemandTransferCalldataIsByteExact(t *testing.T) {
	transfer, chain, sender, _ := stDemandMainnetTransfer(t)
	want := hexutil.MustDecode("0x17ce5f62" +
		"656918b9cd3624156def4a61b421eefe633242ac185d45b28ecb7ca1eb6c6e51" +
		"c04a955735900f4b981952f5a985ad765892b58bd399717a337d8800fb1da907" +
		"0000000000000000000000000000000000000000000000000000000000000019" +
		"0000000000000000000000000000000000000000000000000000000000000019" +
		"000000000000000000000000000000000000000000000000000000e8d4a51000")
	if !bytes.Equal(stTransferStakeSelector, stDemandTransferStakeSelector) {
		t.Fatalf("selector %x", stTransferStakeSelector)
	}
	if err := transfer.run(context.Background(), big.NewInt(1_000_000_000_000), false); err != nil {
		t.Fatal(err)
	}
	operation := "demand:transfer-stake:" + hex.EncodeToString(crypto.Keccak256(want))
	if sender.calls != 1 || len(sender.calldata) != 1 || !bytes.Equal(sender.calldata[0], want) || sender.targets[0] != common.HexToAddress("0x0000000000000000000000000000000000000805") || sender.operations[0] != operation {
		t.Fatalf("%d sends: %s %s %x", sender.calls, sender.operations, sender.targets, sender.calldata)
	}
	if len(operation) > 96 {
		t.Fatalf("operation of %d bytes", len(operation))
	}
	if len(chain.simulated) != 2 || !bytes.Equal(chain.simulated[0], want) || !bytes.Equal(chain.simulated[1], want) {
		t.Fatalf("simulated %x", chain.simulated)
	}
	// Another amount is another operation.
	other := stDemandPackTransfer(stDemandKey32(t, stDemandMainnetVault2Coldkey), stDemandKey32(t, stDemandMainnetHotkey), 25, 25, 1_000_000_000_001)
	if stDemandTransferOperation(other) == operation {
		t.Fatal("two amounts share an operation")
	}
}

// The destination is what vault2's selfColdkey() reads back, and must be vault2's own
// mirror. Anything else is refused before any stake is read, and nothing is sent.
func TestStDemandTransferGoesToVault2sSelfColdkey(t *testing.T) {
	transfer, chain, sender, _ := stDemandMainnetTransfer(t)
	if err := transfer.run(context.Background(), big.NewInt(1_000), false); err != nil {
		t.Fatal(err)
	}
	if chain.coldkeyReads != 2 || len(sender.calldata) != 1 || !bytes.Equal(sender.calldata[0][4:36], chain.selfColdkey[:]) {
		t.Fatalf("%d reads, %x", chain.coldkeyReads, sender.calldata)
	}
	transfer, chain, sender, _ = stDemandMainnetTransfer(t)
	chain.selfColdkey[31] ^= 1
	if err := transfer.run(context.Background(), big.NewInt(1_000), false); err == nil || !strings.Contains(err.Error(), "not its own mirror") || sender.calls != 0 || len(chain.stakeReads) != 0 || len(chain.simulated) != 0 {
		t.Fatalf("%v, %d sends", err, sender.calls)
	}
}

// Every refusal: nothing is sent, and the transfer is not even simulated unless the
// simulation is what refuses it.
func TestStDemandTransferRefusals(t *testing.T) {
	amount := big.NewInt(1_000_000_000_000)
	for _, test := range []struct {
		name      string
		change    func(*stDemandTransfer, *stDemandTransferChain)
		refusal   string
		simulated int
	}{
		{"vault2 is not configured", func(transfer *stDemandTransfer, _ *stDemandTransferChain) { transfer.cfg.VaultV2 = common.Address{} }, "vault2 is not configured", 0},
		{"vault2's coldkey cannot be read", func(_ *stDemandTransfer, chain *stDemandTransferChain) { chain.coldkeyErr = errors.New("timeout") }, "selfColdkey", 0},
		{"vault2's coldkey is the wallet's own", func(transfer *stDemandTransfer, chain *stDemandTransferChain) {
			transfer.cfg.VaultV2 = transfer.wallets.AlphaAddress
			chain.selfColdkey = ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress)
		}, "the alpha wallet's own", 0},
		{"the wallet's stake is short", func(transfer *stDemandTransfer, chain *stDemandTransferChain) {
			chain.stakes[ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress)] = new(big.Int).Sub(amount, big.NewInt(1))
		}, "below the 1000000000000 rao", 0},
		{"the wallet holds nothing", func(transfer *stDemandTransfer, chain *stDemandTransferChain) {
			delete(chain.stakes, ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress))
		}, "holds 0 rao", 0},
		{"the eth_call reverts", func(_ *stDemandTransfer, chain *stDemandTransferChain) {
			chain.revert = errors.New("execution reverted")
		}, "eth_call", 1},
		{"the wallet is not the deposit signer", func(transfer *stDemandTransfer, _ *stDemandTransferChain) {
			other := *transfer.wallets
			other.AlphaAddress = common.Address{9}
			transfer.wallets = &other
		}, "not the deposit signer", 0},
		{"an earlier transfer of this amount was cancelled", func(transfer *stDemandTransfer, _ *stDemandTransferChain) {
			transfer.prior = func(context.Context, string) (*model.StTransactionIntent, error) {
				return &model.StTransactionIntent{Status: model.StTxCanceled}, nil
			}
		}, "ended canceled", 0},
		{"the intent cannot be read", func(transfer *stDemandTransfer, _ *stDemandTransferChain) {
			transfer.prior = func(context.Context, string) (*model.StTransactionIntent, error) {
				return nil, errors.New("st: transaction intent read: connection refused")
			}
		}, "connection refused", 0},
	} {
		for _, dryRun := range []bool{false, true} {
			transfer, chain, sender, _ := stDemandMainnetTransfer(t)
			test.change(transfer, chain)
			err := transfer.run(context.Background(), amount, dryRun)
			if err == nil || !strings.Contains(err.Error(), test.refusal) || sender.calls != 0 || len(chain.simulated) != test.simulated {
				t.Fatalf("%s (dry run %t): %v, %d sends, %d simulated", test.name, dryRun, err, sender.calls, len(chain.simulated))
			}
		}
	}
	for _, bad := range []*big.Int{nil, big.NewInt(0), big.NewInt(-5), new(big.Int).Lsh(big.NewInt(1), 64)} {
		transfer, chain, sender, _ := stDemandMainnetTransfer(t)
		if err := transfer.run(context.Background(), bad, false); err == nil || sender.calls != 0 || chain.coldkeyReads != 0 {
			t.Fatalf("%v: %v", bad, err)
		}
	}
}

// The dry run prints the plan, its eth_call's answer included, and sends nothing.
func TestStDemandTransferDryRunSendsNothing(t *testing.T) {
	transfer, chain, sender, out := stDemandMainnetTransfer(t)
	if err := transfer.run(context.Background(), big.NewInt(1_000_000_000_000), true); err != nil {
		t.Fatal(err)
	}
	if sender.calls != 0 || len(chain.simulated) != 1 {
		t.Fatalf("%d sends, %d simulated", sender.calls, len(chain.simulated))
	}
	mirror := ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress)
	for _, line := range []string{
		"dry run: nothing is sent",
		"alpha wallet:        " + transfer.wallets.AlphaAddress.Hex(),
		fmt.Sprintf("its mirror coldkey:  0x%x (%s)", mirror, stDemandSs58(mirror)),
		"deposit hotkey:      0x" + stDemandMainnetHotkey,
		"subnet:              25 to 25",
		"vault2:              " + stDemandMainnetVault2.Hex(),
		fmt.Sprintf("destination coldkey: 0x%s (%s), vault2's selfColdkey()", stDemandMainnetVault2Coldkey, stDemandSs58(stDemandKey32(t, stDemandMainnetVault2Coldkey))),
		"amount:              1000000000000 rao",
		"wallet's stake:      5000000000000 rao on the hotkey",
		"vault2's stake:      7 rao on the hotkey",
		"calldata:            0x17ce5f62656918b9",
		"eth_call from wallet: succeeds (returned 0x)",
	} {
		if !strings.Contains(out.String(), line) {
			t.Fatalf("no %q in\n%s", line, out.String())
		}
	}
	if strings.Contains(out.String(), "sent: tx") {
		t.Fatal(out.String())
	}
}

// The sender settles the wallet's earlier transactions before its prepare runs. The
// prepare checks the transfer again: stake that left the wallet in between stops it,
// and nothing is sent.
func TestStDemandTransferIsCheckedAgainWhenSent(t *testing.T) {
	transfer, chain, sender, out := stDemandMainnetTransfer(t)
	amount := big.NewInt(1_000_000_000_000)
	sender.before = func() {
		chain.stakes[ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress)] = big.NewInt(1)
	}
	err := transfer.run(context.Background(), amount, false)
	if err == nil || !strings.Contains(err.Error(), "holds 1 rao") || sender.calls != 1 || len(sender.operations) != 0 || len(chain.simulated) != 1 {
		t.Fatalf("%v, %d calls, %s", err, sender.calls, sender.operations)
	}
	if strings.Contains(out.String(), "sent: tx") {
		t.Fatal(out.String())
	}
}

// This exact transfer is never sent twice. One already sent is reported and nothing is
// asked of the sender, however the stake stands now. One still under way is handed to
// the sender as it is, which finishes it. One that reverted moved nothing, and is
// checked and sent like a new one.
func TestStDemandTransferIsNotSentTwice(t *testing.T) {
	amount := big.NewInt(1_000_000_000_000)
	hash := "0xold"
	prior := func(status string) func(context.Context, string) (*model.StTransactionIntent, error) {
		return func(context.Context, string) (*model.StTransactionIntent, error) {
			return &model.StTransactionIntent{Status: status, CurrentTxHash: &hash}, nil
		}
	}
	transfer, chain, sender, out := stDemandMainnetTransfer(t)
	transfer.prior = prior(model.StTxFinalized)
	delete(chain.stakes, ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress))
	if err := transfer.run(context.Background(), amount, false); err != nil || sender.calls != 0 || len(chain.simulated) != 0 || !strings.Contains(out.String(), "already sent: tx 0xold") {
		t.Fatalf("%v, %d sends\n%s", err, sender.calls, out.String())
	}
	transfer, chain, sender, _ = stDemandMainnetTransfer(t)
	transfer.prior = prior(model.StTxBroadcast)
	delete(chain.stakes, ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress))
	if err := transfer.run(context.Background(), amount, false); err != nil || sender.calls != 1 || len(sender.operations) != 1 || len(chain.simulated) != 0 {
		t.Fatalf("under way: %v, %d sends, %d simulated", err, sender.calls, len(chain.simulated))
	}
	transfer, chain, sender, _ = stDemandMainnetTransfer(t)
	transfer.prior = prior(model.StTxReverted)
	delete(chain.stakes, ss58.EvmMirrorPubkey(transfer.wallets.AlphaAddress))
	if err := transfer.run(context.Background(), amount, false); err == nil || !strings.Contains(err.Error(), "holds 0 rao") || sender.calls != 0 {
		t.Fatalf("reverted: %v, %d sends", err, sender.calls)
	}
}

// stDemandRpcCall is one eth_call the transfer made.
type stDemandRpcCall struct {
	from, to common.Address
	data     []byte
	block    string
}

// stDemandTransferRpc serves the transfer's reads over JSON-RPC and records each
// eth_call with its sender, target and block.
type stDemandTransferRpc struct {
	t      testing.TB
	lock   sync.Mutex
	calls  []stDemandRpcCall
	answer func(stDemandRpcCall) ([]byte, error)
}

func (self *stDemandTransferRpc) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	var call stEpochRPCRequest
	if err := json.NewDecoder(request.Body).Decode(&call); err != nil {
		self.t.Errorf("decode RPC request: %v", err)
		return
	}
	response := map[string]any{"jsonrpc": "2.0", "id": call.ID}
	switch call.Method {
	case "eth_chainId":
		response["result"] = hexutil.EncodeUint64(945)
	case "eth_getBlockByNumber":
		response["result"] = stTransactionReconcileBlock(100)
	case "eth_call":
		var message struct {
			From  common.Address `json:"from"`
			To    common.Address `json:"to"`
			Data  hexutil.Bytes  `json:"data"`
			Input hexutil.Bytes  `json:"input"`
		}
		var block string
		if len(call.Params) != 2 || json.Unmarshal(call.Params[0], &message) != nil || json.Unmarshal(call.Params[1], &block) != nil {
			self.t.Errorf("an eth_call of %s", call.Params)
			return
		}
		data := message.Input
		if len(data) == 0 {
			data = message.Data
		}
		made := stDemandRpcCall{from: message.From, to: message.To, data: data, block: block}
		self.lock.Lock()
		self.calls = append(self.calls, made)
		self.lock.Unlock()
		if result, err := self.answer(made); err != nil {
			response["error"] = map[string]any{"code": 3, "message": err.Error()}
		} else {
			response["result"] = hexutil.Encode(result)
		}
	default:
		self.t.Errorf("unexpected RPC method %s", call.Method)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	json.NewEncoder(writer).Encode(response)
}

// The transfer as the server wires it: vault2's selfColdkey() is read from st.yml's
// vault2 at the finalized head, and every stake and the transfer's eth_call are read
// as the alpha wallet at the latest block. A dry run, so nothing reaches the sender.
func TestStDemandTransferReadsVault2sColdkeyFromChain(t *testing.T) {
	key, err := crypto.HexToECDSA(strings.Repeat("7", 64))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &StConfig{Profile: "testnet", Enabled: true, ChainId: 945, GenesisHash: [32]byte{1}, DeploymentId: "make-good-fixture", ContractAddress: common.Address{2},
		Netuid: 25, NoId: 1, DepositHotkey: stDemandKey32(t, stDemandMainnetHotkey), DepositKey: key, VaultV2: stDemandMainnetVault2}
	wallets := useStDemandWallets(t, cfg)
	mirror := ss58.EvmMirrorPubkey(wallets.AlphaAddress)
	destination := stDemandKey32(t, stDemandMainnetVault2Coldkey)
	selfColdkeyAnswer := destination
	fixture := &stDemandTransferRpc{t: t, answer: func(call stDemandRpcCall) ([]byte, error) {
		switch {
		case call.to == stDemandMainnetVault2 && bytes.Equal(call.data, hexutil.MustDecode("0x877e4394")):
			return selfColdkeyAnswer[:], nil
		case call.to == stStakingPrecompileAddress && bytes.HasPrefix(call.data, stDemandGetStakeSelector) && bytes.Equal(call.data[36:68], mirror[:]):
			return stDemandWord(5_000), nil
		case call.to == stStakingPrecompileAddress && bytes.HasPrefix(call.data, stDemandGetStakeSelector) && bytes.Equal(call.data[36:68], destination[:]):
			return stDemandWord(7), nil
		case call.to == stStakingPrecompileAddress && bytes.HasPrefix(call.data, stDemandTransferStakeSelector):
			return []byte{}, nil
		}
		return nil, errors.New("unknown call")
	}}
	listener := httptest.NewServer(fixture)
	rpcClient, err := ethclient.Dial(listener.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rpcClient.Close(); listener.Close() })
	cfg.RpcUrls = []string{listener.URL}
	client := &CoreStClient{cfg: cfg, clients: map[string]*ethclient.Client{listener.URL: rpcClient}}
	var out bytes.Buffer
	transfer, err := client.demandTransfer(&out)
	if err != nil {
		t.Fatal(err)
	}
	transfer.prior = func(context.Context, string) (*model.StTransactionIntent, error) { return nil, nil }
	if err := transfer.run(context.Background(), big.NewInt(1_000), true); err != nil {
		t.Fatal(err)
	}
	fixture.lock.Lock()
	calls := append([]stDemandRpcCall{}, fixture.calls...)
	fixture.lock.Unlock()
	if len(calls) != 4 {
		t.Fatalf("%d calls: %+v", len(calls), calls)
	}
	if calls[0].to != stDemandMainnetVault2 || calls[0].block != hexutil.EncodeUint64(100) {
		t.Fatalf("selfColdkey read %+v", calls[0])
	}
	for _, call := range calls[1:] {
		if call.from != wallets.AlphaAddress || call.to != stStakingPrecompileAddress || call.block != "latest" {
			t.Fatalf("%+v", call)
		}
	}
	if want := stDemandPackTransfer(destination, cfg.DepositHotkey, 25, 25, 1_000); !bytes.Equal(calls[3].data, want) {
		t.Fatalf("simulated %x, want %x", calls[3].data, want)
	}
	// A vault2 whose selfColdkey() is not its own mirror is refused before any other read.
	selfColdkeyAnswer = mirror
	fixture.lock.Lock()
	fixture.calls = nil
	fixture.lock.Unlock()
	if err := transfer.run(context.Background(), big.NewInt(1_000), true); err == nil || !strings.Contains(err.Error(), "not its own mirror") {
		t.Fatal(err)
	}
	if len(fixture.calls) != 1 {
		t.Fatalf("%+v", fixture.calls)
	}
}

// The deposit key signs the transfer only in its exact form: the wallet's stake on the
// deposit hotkey, this subnet to this subnet, a positive amount, to vault2's own
// coldkey and no other, under the operation its bytes name, and a new one only with
// demand.yml. A retained one holds a nonce, so its form alone admits it.
func TestStDemandTransferSignerGate(t *testing.T) {
	client, rpcClient, _ := newStDepositCustodyFixture(t, 1)
	cfg := client.cfg
	cfg.VaultV2 = common.HexToAddress("0x00000000000000000000000000000000000000f2")
	destination := ss58.EvmMirrorPubkey(cfg.VaultV2)
	exact := stDemandPackTransfer(destination, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 1_000)
	intent := func(operation string, to common.Address, data []byte, retained bool) *model.StTransactionIntent {
		made, err := stDemandIntent(client, operation, to, data)
		if err != nil {
			t.Fatal(err)
		}
		if retained {
			made.IntentId = server.NewId()
		}
		return made
	}
	transfer := func(data []byte, retained bool) *model.StTransactionIntent {
		return intent(stDemandTransferOperation(data), stStakingPrecompileAddress, data, retained)
	}
	admitted := func(intent *model.StTransactionIntent) error {
		return client.validateDepositAttempt(context.Background(), rpcClient, intent, model.StTxAttemptExecution, intent.IntentId != (server.Id{}))
	}
	useStDemandWallets(t, cfg)
	for _, retained := range []bool{false, true} {
		if err := admitted(transfer(exact, retained)); err != nil {
			t.Fatalf("retained %t: %v", retained, err)
		}
	}
	deposit := crypto.PubkeyToAddress(cfg.DepositKey.PublicKey)
	coordinator := ss58.EvmMirrorPubkey(cfg.ContractAddress)
	for name, refused := range map[string]*model.StTransactionIntent{
		"to the wallet's own coldkey":   transfer(stDemandPackTransfer(ss58.EvmMirrorPubkey(deposit), cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 1_000), false),
		"to another coldkey":            transfer(stDemandPackTransfer([32]byte{0x77}, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 1_000), false),
		"to the coordinator's coldkey":  transfer(stDemandPackTransfer(coordinator, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 1_000), false),
		"from another hotkey":           transfer(stDemandPackTransfer(destination, [32]byte{1}, cfg.Netuid, cfg.Netuid, 1_000), false),
		"on another subnet":             transfer(stDemandPackTransfer(destination, cfg.DepositHotkey, cfg.Netuid+1, cfg.Netuid+1, 1_000), false),
		"across subnets":                transfer(stDemandPackTransfer(destination, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid+1, 1_000), false),
		"of nothing":                    transfer(stDemandPackTransfer(destination, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 0), false),
		"under another operation":       intent("demand:transfer-stake:other", stStakingPrecompileAddress, exact, false),
		"under a staging operation":     intent(fmt.Sprintf("deposit-fund:7:%d:3", cfg.NoId), stStakingPrecompileAddress, exact, false),
		"to another contract":           intent(stDemandTransferOperation(exact), bridge.WTAO, exact, false),
		"retained, to another coldkey":  transfer(stDemandPackTransfer([32]byte{0x77}, cfg.DepositHotkey, cfg.Netuid, cfg.Netuid, 1_000), true),
		"retained, from another hotkey": transfer(stDemandPackTransfer(destination, [32]byte{1}, cfg.Netuid, cfg.Netuid, 1_000), true),
		"retained, on another subnet":   transfer(stDemandPackTransfer(destination, cfg.DepositHotkey, cfg.Netuid+1, cfg.Netuid+1, 1_000), true),
		"retained, under another name":  intent("demand:transfer-stake:other", stStakingPrecompileAddress, exact, true),
		"retained, of another deployment": func() *model.StTransactionIntent {
			made := transfer(exact, true)
			made.DeploymentId = "another"
			return made
		}(),
	} {
		if err := admitted(refused); err == nil {
			t.Fatalf("the deposit key signed a transfer %s", name)
		}
	}
	// Without vault2 configured there is no coldkey to pay.
	cfg.VaultV2 = common.Address{}
	if err := admitted(transfer(exact, true)); err == nil {
		t.Fatal("signed without vault2")
	}
	cfg.VaultV2 = common.HexToAddress("0x00000000000000000000000000000000000000f2")
	// demand.yml gates only a new intent.
	withoutStDemandWallets(t)
	if err := admitted(transfer(exact, false)); err == nil {
		t.Fatal("a new transfer signed without demand.yml")
	}
	if err := admitted(transfer(exact, true)); err != nil {
		t.Fatalf("a retained transfer: %v", err)
	}
	// It moves stake from the wallet's coldkey, whose admission grows with its
	// StakingHotkeys list as staging's does.
	if floor := client.stakeMoveGasFloor(stStakingPrecompileAddress, exact, model.StTxAttemptExecution); floor != stV1DepositStagingGasFloor {
		t.Fatal(floor)
	}
}

// The transfer through the server's own durable sender and the deposit key's signer
// gate: one transaction with exactly the planned bytes at the account's next nonce,
// with the staging gas floor. The same amount again sends nothing more, and another
// amount is another transfer.
func TestStDemandTransferSendsThroughTheDurableSender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		client, _, fixture := newStDepositCustodyFixture(t, 1)
		client.cfg.VaultV2 = stDemandMainnetVault2
		wallets := useStDemandWallets(t, client.cfg)
		destination := ss58.EvmMirrorPubkey(stDemandMainnetVault2)
		chain := &stDemandTransferChain{t: t, cfg: client.cfg, selfColdkey: destination, stakes: map[[32]byte]*big.Int{ss58.EvmMirrorPubkey(wallets.AlphaAddress): big.NewInt(5_000)}}
		var out bytes.Buffer
		transfer := &stDemandTransfer{cfg: client.cfg, wallets: wallets, evm: chain, vault2Coldkey: chain.SelfColdkey,
			sender: &stDemandSender{core: client, key: wallets.AlphaKey()}, prior: stDemandPriorIntent, out: &out}
		ctx := context.Background()
		if err := transfer.run(ctx, big.NewInt(1_000), false); err != nil {
			t.Fatal(err)
		}
		if err := transfer.run(ctx, big.NewInt(1_000), false); err != nil || !strings.Contains(out.String(), "already sent: tx 0x") {
			t.Fatalf("%v\n%s", err, out.String())
		}
		if err := transfer.run(ctx, big.NewInt(1_001), false); err != nil {
			t.Fatal(err)
		}
		fixture.stateLock.Lock()
		defer fixture.stateLock.Unlock()
		if len(fixture.sent) != 2 {
			t.Fatalf("%d transactions sent", len(fixture.sent))
		}
		for index, amount := range []uint64{1_000, 1_001} {
			tx := fixture.sent[index]
			want := stDemandPackTransfer(destination, client.cfg.DepositHotkey, client.cfg.Netuid, client.cfg.Netuid, amount)
			if *tx.To() != stStakingPrecompileAddress || !bytes.Equal(tx.Data(), want) || tx.Nonce() != uint64(7+index) || tx.Gas() != stV1DepositStagingGasFloor || tx.Value().Sign() != 0 {
				t.Fatalf("transaction %d: to %s, data %x, nonce %d, gas %d", index, tx.To(), tx.Data(), tx.Nonce(), tx.Gas())
			}
			logicalKey, err := stTransactionLogicalKey(client.cfg, stDemandTransferOperation(want))
			if err != nil {
				t.Fatal(err)
			}
			if intent := model.GetStTransactionIntent(ctx, logicalKey); intent == nil || intent.Status != model.StTxFinalized || intent.CurrentTxHash == nil || *intent.CurrentTxHash != strings.ToLower(tx.Hash().Hex()) {
				t.Fatalf("transaction %d: intent %+v", index, intent)
			}
		}
	})
}
