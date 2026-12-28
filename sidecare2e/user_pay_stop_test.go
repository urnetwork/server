//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-7: an operator stops every chain payment (DESIGN-COMPUTE §10.4). The treasury's wallets are
// computetest.FakeGammaChain's, the stop and its two approvals are the primary's, and the wallet watch is the worker's
// registered job. Dana reads and refunds her credit through the desktop sdk and the `ur` CLI while the stop stands.
// The model call, the search payer and the loss of Redis have tests of their own beside this one.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	userPay7ChildResult = "SIDECAR_E2E_PAY7_CHILD_RESULT "
	userPay7CliEnv      = "UR_START3_CLI"
	// The treasury's top-up of engy, at the floor of its account.
	userPay7Topup = 200 * computeLedgerCredit
)

// A sitting's four signatures, in order.
var userPay7Steps = []computemodel.ComputeGammaOpKind{
	computemodel.ComputeGammaOpBuy, computemodel.ComputeGammaOpWithdrawal, computemodel.ComputeGammaOpMint, computemodel.ComputeGammaOpSpend,
}

// Interrupt paid work using the durable operator stop and the worker's wallet watch.
func TestE2eUserPay7(t *testing.T) {
	requireLoopbackOnly(t, "the PAY-7 payment stop")
	executable := os.Getenv(userPay7CliEnv)
	if executable == "" {
		t.Skip("PAY-7 reads and refunds Dana's credit with the `ur` CLI: set " + userPay7CliEnv + " to a built one")
	}
	stock := readUserPay7StockRun(t)
	closing := newTierClose(t, "PAY-7", true)
	newWorld := func(t testing.TB) *computeLedgerWorld { return newTierLedgerWorld(t, closing) }
	output, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		runUserPayChainStop(ctx, world, stock, executable, closing)
		closing.finish(ctx, world.t)
	})
	stock.report(t, output, ranChild)
}

// Reserve all three kinds of work before interrupting the top-up. Paid
// work already accepted can finish. A fresh admission cannot reach a VM.
func runUserPayChainStop(ctx context.Context, world *computeLedgerStripeFixture, stock *userPay7StockRun, executable string, closing *caseClose) {
	t := world.t
	treasury := newUserPay7Treasury(t, world)
	defer treasury.remove()
	buyer := world.buyer(ctx, "dana-chain")
	closing.tierNote(ctx, t, buyer)
	device := buyer.Owner()
	identity := device.Sidecar().Identity()
	id := identity.NetworkId
	client := world.client(device)
	computeledger.RegisterComputeSpendableService("dana-chain", computeLedgerStripeBuyer{networkId: id})
	const paid = 10 * computeLedgerCredit
	const inference = computeLedgerCredit
	const searchAmount = 2 * computeLedgerCredit
	intent, lot := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: 10})
	surfaces := openUserPay7Surfaces(ctx, t, executable, device.Sidecar())
	// Redis stamps the holds with the real time, which the purchase may have carried past the frozen clock's next
	// interval: the boundary is the one after both.
	world.clock.AdvanceTo(time.Now().UTC())
	world.clock.AdvanceTo(world.clock.Now().Truncate(world.settings.EnclaveInterval).Add(world.settings.EnclaveInterval))
	enclaves := newPayEnclaves(world.computeLedgerWorld, device, userPayRoomHourly)
	call, err := world.prepareInference(ctx, device, inference)
	if err != nil {
		t.Fatal(err)
	}
	running := enclaves.launch(ctx, protocol.EnclaveRole_ENCLAVE_ROLE_AGENTS, false)
	search := computeservice.NewComputeSearchLedger(world.env, world.settings)
	requestId := sidecar.NewId()
	op, minute, err := computeledger.ComputeOpKeyForSearch(world.settings, id, requestId, 1, world.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	hold, err := search.Hold(ctx, &computeservice.ComputeSearchHoldRequest{
		NetworkId: id, RequestId: requestId, Attempt: 1, OpKey: op, Minute: minute,
		SidecarId: identity.SidecarId, MemberId: &device.MemberId, CatalogVersion: 3, Provider: computeservice.ComputeProviderCodeParallel, HoldNanoUsd: searchAmount,
	})
	if err != nil || hold == nil || !hold.Admitted || hold.OpKey != op {
		t.Fatalf("reserve the simulated search: %+v, %v", hold, err)
	}
	funded, err := client.Balance(ctx)
	if err != nil || funded == nil || funded.BalanceNanoUsd != paid || funded.HeldNanoUsd <= inference+searchAmount {
		t.Fatalf("missing an in-flight reservation: %+v, %v", funded, err)
	}
	surfaces.requireWallet(ctx, funded)

	incident := treasury.interrupt(ctx, stock.step())
	surfaces.requireWallet(ctx, funded)
	enclaves.refuseCreation(ctx)
	// The watch reads a chain on which everything signed was recorded: it pages the standing stop and adds none.
	treasury.watch(ctx, 1)
	treasury.refuse(ctx, incident)

	// The call ends now by the ledger's clock, which stands at the interval's boundary. The hold's own time is up to a
	// whole interval behind it, so an outcome of that time would reach the repeat past the settlement's window.
	call.Outcome.EndTime, call.Outcome.SettleTime = world.clock.Now(), world.clock.Now()
	if err := world.reportInference(ctx, call, true); err != nil {
		t.Fatal(err)
	}
	state, err := search.Settle(ctx, &computeservice.ComputeSearchSettleRequest{
		NetworkId: id, OpKey: op, Outcome: &computemodel.ComputeOpOutcome{AmountNanoUsd: searchAmount, CostNanoUsd: searchAmount / 2,
			Units: computemodel.ComputeUnits{Searches: 1}, EndTime: world.clock.Now(), SettleTime: world.clock.Now()},
	})
	if err != nil || state != computeledger.ComputeSettleSettled {
		t.Fatalf("settle the accepted search: %v, %v", state, err)
	}
	key := enclaves.closeFirstSlot(ctx, running, userPayRoomSeconds*time.Second)
	world.book(ctx, id, 3)
	world.book(ctx, id, 0)
	readUserPaySpend(ctx, t, client, map[sidecar.Id]userPayCharge{
		call.OpKey: {kind: sidecar.ComputeChargeKindInference, member: device.MemberId, amount: inference, units: sidecar.ComputeUnits{InputTokens: 100, OutputTokens: 20}},
		op:         {kind: sidecar.ComputeChargeKindWebSearch, member: device.MemberId, amount: searchAmount, units: sidecar.ComputeUnits{Searches: 1}},
		key:        {kind: sidecar.ComputeChargeKindEnclaveRun, member: device.MemberId, amount: userPayRoomDebit, units: sidecar.ComputeUnits{Seconds: userPayRoomSeconds}},
	})
	const rest = paid - inference - searchAmount - userPayRoomDebit
	checkUserPayWallet(ctx, world, client, rest, 0)

	if err := world.Stop(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	if err := world.clearLedgerProjection(ctx, buyer); err != nil {
		t.Fatal(err)
	}
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatal(err)
	}
	if _, err := computeledger.ComputeRebuild(world.env, ctx, world.settings, id, world.inferenceBudgets); err != nil {
		t.Fatal(err)
	}
	treasury.stop = computeservice.NewComputeChainStop(treasury.db)
	treasury.refuse(ctx, incident)
	enclaves.refuseCreation(ctx)
	checkUserPayWallet(ctx, world, client, rest, 0)
	stock.cutBroker(world, func() {
		surfaces.refund(ctx, lot.LotId, rest)
		deliverComputeStripeEvent(t, ctx, world.stripe, "charge.refunded")
	})
	replayed, err := client.Refund(ctx, lot.LotId)
	if err != nil || replayed == nil || replayed.LotId != lot.LotId || replayed.RefundedNanoUsd != rest ||
		world.stripe.RequestCount("POST /v1/refunds") != 1 {
		t.Fatalf("the replay changed the refund Dana made in her terminal: %+v, %v", replayed, err)
	}
	world.checkCharge(intent, paid, rest)
	checkUserPayWallet(ctx, world, client, 0, 0)

	// Advance the private billing clock only. Approval validity uses the
	// primary's independent wall clock and real signature checks.
	world.clock.Advance(24 * time.Hour)
	keys, proof := clearUserPayIncident(ctx, t, treasury.stop, incident)
	checkUserPayWallet(ctx, world, client, 0, 0)
	treasury.complete(ctx)
	treasury.watch(ctx, 0)

	treasury.steal()
	treasury.watch(ctx, 1)
	automatic, err := treasury.stop.Status(ctx)
	if err != nil || automatic == nil || automatic.Revision != incident.Revision+2 || automatic.RecordedBy != "compute_chain_stop_watch" ||
		automatic.IncidentId == incident.IncidentId {
		t.Fatalf("missing the new incident: %+v, %v", automatic, err)
	}
	if _, err := treasury.stop.Clear(ctx, keys, proof); err == nil {
		t.Fatal("a stale signature cleared a later incident")
	}
	treasury.refuse(ctx, automatic)
	checkUserPayWallet(ctx, world, client, 0, 0)
	stock.finish()
}

// The treasury's wallets, its stop and the worker's watch of them, over the ledger's stores and clock.
type userPay7Treasury struct {
	t        testing.TB
	world    *computeLedgerStripeFixture
	db       operator.Db
	chain    *computetest.FakeGammaChain
	config   *computeservice.GammaTreasuryConfig
	settings *computeservice.GammaTreasurySettings
	stop     *computeservice.ComputeChainStop
	pages    []string
	remove   func()
}

// The treasury over a stand-in chain, with the watch that stops it and the pages the watch sends.
func newUserPay7Treasury(t testing.TB, world *computeLedgerStripeFixture) *userPay7Treasury {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	self := &userPay7Treasury{
		t: t, world: world, db: db, config: userPayGammaConfig(t), settings: computeservice.DefaultGammaTreasurySettings(),
		stop: computeservice.NewComputeChainStop(db),
	}
	if self.chain, err = computetest.NewFakeGammaChain(nil, world.clock); err != nil {
		t.Fatal(err)
	}
	if err := self.chain.Configure(self.config); err != nil {
		t.Fatal(err)
	}
	watch, err := computeservice.NewComputeChainWatch(db, self.config, self.chain.WalletCounts, self.settings.ChainWatchAttempts,
		func(kind string) { self.pages = append(self.pages, kind) })
	if err != nil {
		t.Fatal(err)
	}
	self.remove = work.InstallComputeJobDeps(&work.ComputeJobDeps{ChainStopWatchRun: watch.Run})
	return self
}

// One sitting as `sidecarctl compute treasury topup` runs it, each step recorded as it completes.
func (self *userPay7Treasury) topup(ctx context.Context, sitting *computetest.FakeGammaSitting) error {
	return computeservice.GammaOperatorTopup(ctx, self.stop, self.config, self.settings, computeservice.ComputeProviderIdEngy, userPay7Topup,
		sitting.Prepare, func(op *computemodel.ComputeGammaOp) error {
			return computemodel.ComputeGammaOpInsert(self.world.env, ctx, op, self.settings.RecordTextMaxByteCount)
		})
}

// The operator sets the stop once a step's signature is out. That step completes and is recorded, and the sitting
// prepares nothing after it.
func (self *userPay7Treasury) interrupt(ctx context.Context, step computemodel.ComputeGammaOpKind) *computemodel.ComputeChainStopState {
	t := self.t
	t.Helper()
	before, err := self.stop.Status(ctx)
	if err != nil || before == nil || before.Revision%2 != 0 {
		t.Fatalf("private payment stop: %+v, %v", before, err)
	}
	if err := self.chain.Venue().Wire(userPay7Topup); err != nil {
		t.Fatal(err)
	}
	paymentId := sidecar.NewId()
	sitting := self.chain.NewSitting(paymentId, nil)
	var incident *computemodel.ComputeChainStopState
	var stopErr error
	sitting.OnSigned(func(kind computemodel.ComputeGammaOpKind) {
		if kind == step {
			incident, stopErr = self.stop.Set(ctx, "operator-one", "private chain alarm")
		}
	})
	err = self.topup(ctx, sitting)
	signed := userPay7Steps[:slices.Index(userPay7Steps, step)+1]
	if !errors.Is(err, computeservice.ErrGammaPaymentPaused) || !slices.Equal(sitting.Prepared(), signed) || !slices.Equal(sitting.Signed(), signed) {
		t.Fatalf("a stop at the %s prepared %v and signed %v, want %v: %v", step, sitting.Prepared(), sitting.Signed(), signed, err)
	}
	if stopErr != nil || incident == nil || incident.SetTime == nil || incident.Revision != before.Revision+1 {
		t.Fatalf("the manual incident did not advance exactly once: %+v, %v", incident, stopErr)
	}
	self.requireRecorded(ctx, paymentId, signed)
	t.Logf("PAY-7 the operator's stop raced the signed %s of a top-up, which was recorded, and nothing was signed after it", step)
	return incident
}

// Holds that the ledger has exactly these operations of a payment.
func (self *userPay7Treasury) requireRecorded(ctx context.Context, paymentId sidecar.Id, want []computemodel.ComputeGammaOpKind) {
	t := self.t
	t.Helper()
	ops, err := computemodel.ComputeGammaOpsOfPayment(self.world.env, ctx, paymentId)
	if err != nil {
		t.Fatal(err)
	}
	kinds := []computemodel.ComputeGammaOpKind{}
	for _, op := range ops {
		kinds = append(kinds, op.Kind)
	}
	slices.Sort(kinds)
	if want := slices.Sorted(slices.Values(want)); !slices.Equal(kinds, want) {
		t.Fatalf("the sitting recorded %v, want %v", kinds, want)
	}
}

// What the venue and the chain were asked to sign for, by any caller.
func (self *userPay7Treasury) writes() [5]int {
	return [5]int{len(self.chain.Venue().Orders()), len(self.chain.Venue().Withdrawals()),
		self.chain.CallCount("Mint"), self.chain.CallCount("Spend"), self.chain.CallCount("SetCap")}
}

// A retry of the operator's top-up while incident stands reaches neither the venue nor the chain.
func (self *userPay7Treasury) refuse(ctx context.Context, incident *computemodel.ComputeChainStopState) {
	t := self.t
	t.Helper()
	requireUserPayStopped(ctx, t, self.stop, self.config, incident)
	before := self.writes()
	sitting := self.chain.NewSitting(sidecar.NewId(), nil)
	if err := self.topup(ctx, sitting); !errors.Is(err, computeservice.ErrGammaPaymentPaused) || len(sitting.Prepared()) != 0 || self.writes() != before {
		t.Fatalf("a top-up under the stop prepared %v and moved the writes from %v to %v: %v", sitting.Prepared(), before, self.writes(), err)
	}
}

// The worker's watch over the finalized wallets, which must page the stop pages times and nothing else.
func (self *userPay7Treasury) watch(ctx context.Context, pages int) {
	t := self.t
	t.Helper()
	self.chain.CatchUp()
	self.pages = nil
	job := work.RegisteredJob(work.ComputeJobChainStopWatch)
	if job == nil {
		t.Fatal("the wallet watch is not registered")
	}
	if next, err := job.Run(ctx, nil); err != nil || next != nil {
		t.Fatalf("the wallet watch stopped partway: %v, %v", next, err)
	}
	if want := slices.Repeat([]string{computeservice.ComputeAlarmChainStopped}, pages); !slices.Equal(self.pages, want) {
		t.Fatalf("the wallet watch paged %v, want %v", self.pages, want)
	}
}

// After both approvals a new sitting signs all four steps and engy credits the account.
func (self *userPay7Treasury) complete(ctx context.Context) {
	t := self.t
	t.Helper()
	self.chain.CatchUp()
	if err := self.chain.Venue().Wire(userPay7Topup); err != nil {
		t.Fatal(err)
	}
	triple := self.config.Provider(computeservice.ComputeProviderIdEngy).Triple
	account := self.chain.Service(triple.Netuid, triple.ServiceHotkey)
	before := account.Balance(triple.ApiKeyHotkey)
	paymentId := sidecar.NewId()
	sitting := self.chain.NewSitting(paymentId, nil)
	if err := self.topup(ctx, sitting); err != nil || !slices.Equal(sitting.Signed(), userPay7Steps) {
		t.Fatalf("the top-up after the clear signed %v: %v", sitting.Signed(), err)
	}
	self.requireRecorded(ctx, paymentId, userPay7Steps)
	if credited := account.Balance(triple.ApiKeyHotkey) - before; credited <= 0 || userPay7Topup < credited {
		t.Fatalf("engy credited %d of a %d nano-USD top-up", credited, int64(userPay7Topup))
	}
}

// A thief of the mint coldkey sends its TAO to a stranger, which no job of URnetwork's did.
func (self *userPay7Treasury) steal() {
	t := self.t
	t.Helper()
	coldkey, _ := self.config.MintColdkey()
	self.chain.Endow(coldkey, 3*computeservice.GammaRaoPerTao)
	if _, err := self.chain.StrangeTransfer(coldkey, self.chain.SyntheticAccount("pay-7 stranger"), computeservice.GammaRaoPerTao); err != nil {
		t.Fatal(err)
	}
	self.chain.Advance(1 + self.chain.Settings().FinalityLagBlocks)
}

// Dana's desktop app and her terminal, on one daemon over her enrolled device.
type userPay7Surfaces struct {
	t   testing.TB
	app *sdk.Sidecar
	cli *userGatewayCli
}

// Dana's terminal, her app and her MCP client on one device.
func openUserPay7Surfaces(ctx context.Context, t testing.TB, executable string, running *sidecar.Sidecar) *userPay7Surfaces {
	t.Helper()
	cli := newUserPay2Cli(t, ctx, executable, running)
	settings := sdk.DefaultSidecarSettings()
	settings.Instance = cli.instance
	// The app looks for the terminal's daemon where the terminal does.
	t.Setenv("XDG_RUNTIME_DIR", filepath.Dir(cli.home))
	app, err := sdk.NewSidecarRemote(nil, settings)
	if err != nil {
		t.Fatalf("open Dana's desktop app: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := app.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close Dana's desktop app: %v", err)
		}
	})
	sidecarId := running.Identity().SidecarId.String()
	userRecoveryWait(ctx, t, "the desktop app's enrolled device", func() (bool, error) {
		id := app.GetSidecarId()
		return id != nil && id.String() == sidecarId, nil
	})
	return &userPay7Surfaces{t: t, app: app, cli: cli}
}

// The app and `ur compute status` show the wallet the API answered, to the nano-dollar in the app.
func (self *userPay7Surfaces) requireWallet(ctx context.Context, want *sidecar.ComputeBalance) {
	t := self.t
	t.Helper()
	body, err := self.app.Compute().Balance()
	view := &sidecar.ComputeBalance{}
	if err != nil || json.Unmarshal([]byte(body), view) != nil {
		t.Fatalf("read the balance in the desktop app: %q, %v", body, err)
	}
	if view.BalanceNanoUsd != want.BalanceNanoUsd || view.AvailableNanoUsd != want.AvailableNanoUsd || view.HeldNanoUsd != want.HeldNanoUsd ||
		view.Version != want.Version || view.State != want.State {
		t.Fatalf("the desktop app shows the wallet %+v, want %+v", view, want)
	}
	output, err := self.cli.command(ctx, self.cli.executable, "compute", "status").CombinedOutput()
	line := fmt.Sprintf("balance    %s, holds left out (%s held, %s available)\n", sidecar.ComputeMoneyText(want.BalanceNanoUsd),
		sidecar.ComputeMoneyText(want.HeldNanoUsd), sidecar.ComputeMoneyText(want.AvailableNanoUsd))
	if err != nil || !strings.Contains(string(output), line) {
		t.Fatalf("ur compute status printed %q, want the line %q: %v", output, line, err)
	}
}

// Dana confirms the refund of what the lot has left at her terminal's prompt.
func (self *userPay7Surfaces) refund(ctx context.Context, lotId sidecar.Id, nanoUsd int64) {
	t := self.t
	t.Helper()
	question := fmt.Sprintf("Refund what is unspent of lot %s to its card?", lotId)
	output, err := answerUserCliPrompt(t, self.cli.command(ctx, self.cli.executable, "compute", "refund", lotId.String()), question, "[y/N] ", "y", nil)
	line := fmt.Sprintf("refunded   %s of lot %s to its card\n", sidecar.ComputeMoneyText(nanoUsd), lotId)
	if err != nil || !strings.Contains(string(output), line) {
		t.Fatalf("ur compute refund printed %q, want the line %q: %v", output, line, err)
	}
}

// The scheduled run: its seed picks the signature the stop races, and chaos takes the broker down while Dana refunds.
type userPay7StockRun struct {
	seed      string
	chaos     bool
	checked   userPay7Evidence
	completed bool
}

// What the Stripe child's process tells its parent.
type userPay7Evidence struct {
	Seed   string `json:"seed"`
	Step   string `json:"step"`
	Faults int    `json:"faults"`
}

// The run the schedule's environment names, nil for one no schedule started.
func readUserPay7StockRun(t testing.TB) *userPay7StockRun {
	t.Helper()
	leg, legSet := os.LookupEnv("SIDECAR_E2E_LEG")
	variant, variantSet := os.LookupEnv("SIDECAR_E2E_VARIANT")
	chaos, chaosSet := os.LookupEnv("SIDECAR_E2E_CHAOS")
	if !legSet && !variantSet && !chaosSet {
		return nil
	}
	seedText := os.Getenv(worldBurstSeedEnv)
	seed, err := strconv.ParseUint(seedText, 10, 64)
	if leg != "stack" || variant != "default" || (chaos != "0" && chaos != "1") ||
		err != nil || strconv.FormatUint(seed, 10) != seedText {
		t.Fatal("PAY-7 requires the default stack variant, a canonical decimal seed and an explicit chaos mode")
	}
	return &userPay7StockRun{seed: seedText, chaos: chaos == "1"}
}

// The signature the stop races: the mint, the withdrawal or the buy.
func (self *userPay7StockRun) step() computemodel.ComputeGammaOpKind {
	step := computemodel.ComputeGammaOpMint
	if self != nil {
		seed, _ := strconv.ParseUint(self.seed, 10, 64)
		step = [...]computemodel.ComputeGammaOpKind{
			computemodel.ComputeGammaOpMint, computemodel.ComputeGammaOpWithdrawal, computemodel.ComputeGammaOpBuy,
		}[seed%3]
		self.checked = userPay7Evidence{Seed: self.seed, Step: fmt.Sprint(step)}
	}
	return step
}

// Runs act with the private broker down under chaos, since a refund is the API's and the ledger's alone.
func (self *userPay7StockRun) cutBroker(world *computeLedgerStripeFixture, act func()) {
	if self == nil || !self.chaos {
		act()
		return
	}
	t := world.t
	t.Helper()
	broker := world.Block(worldBlockComputeLedger)
	runs := broker.RunCount()
	if err := world.Stop(worldBlockComputeLedger); err != nil {
		t.Fatalf("stop the private PAY-7 broker: %v", err)
	}
	act()
	if _, up := broker.Status(); up {
		t.Fatal("the private PAY-7 broker came back during the refund")
	}
	if err := world.Start(worldBlockComputeLedger); err != nil {
		t.Fatalf("restart the private PAY-7 broker: %v", err)
	}
	if broker.RunCount() != runs+1 {
		t.Fatal("the private PAY-7 broker did not start exactly one replacement")
	}
	self.checked.Faults++
}

// Marks the run as complete. A run by itself has nothing to mark.
func (self *userPay7StockRun) finish() {
	if self != nil {
		self.completed = true
	}
}

// The Stripe child reports only after its real routes and fixture checks succeed. Only the parent emits the stock
// runner's marker.
func (self *userPay7StockRun) report(t *testing.T, childOutput []byte, ranChild bool) {
	t.Helper()
	if self == nil || t.Failed() || t.Skipped() {
		return
	}
	want := 0
	if self.chaos {
		want = 1
	}
	if !ranChild {
		if !self.completed || self.checked.Faults != want {
			t.Fatalf("the PAY-7 Stripe child completed=%t with %d private broker outages, want %d", self.completed, self.checked.Faults, want)
		}
		payload, err := json.Marshal(self.checked)
		if err != nil {
			t.Fatal(err)
		}
		// The Stripe helper's child suppresses successful testing logs.
		fmt.Printf("%s%s\n", userPay7ChildResult, payload)
		return
	}
	found := []userPay7Evidence{}
	for line := range strings.SplitSeq(string(childOutput), "\n") {
		payload, ok := strings.CutPrefix(line, userPay7ChildResult)
		if !ok {
			continue
		}
		evidence := userPay7Evidence{}
		if err := json.Unmarshal([]byte(payload), &evidence); err != nil {
			t.Fatalf("read the PAY-7 Stripe child's record: %v", err)
		}
		found = append(found, evidence)
	}
	if len(found) != 1 || found[0].Seed != self.seed || found[0].Faults != want || found[0].Step == "" {
		t.Fatalf("the PAY-7 Stripe child returned the completion records %+v", found)
	}
	t.Logf("PAY-7 the stop raced the %s and held through a retry, a restart and Dana's refund", found[0].Step)
	t.Logf(`SIDECAR_E2E_QUALIFICATION {"case":"PAY-7","leg":"stack","variant":"default","seed":%q,"chaos":%t,"faults":%d}`,
		self.seed, self.chaos, found[0].Faults)
}
