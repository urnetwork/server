//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// SCOPE-11 (QD-1636, QD-1637, QD-1638, QD-1678; DESIGN-COMPUTE §10.4): the treasury spends when its operator tops an
// account up, and at no other time. Chutes' account runs dry under Dana's calls, which end at capacity and page the
// operator. Lium is paid by hand, by one recorded payment, and its bill is held to its charges in dollars. Engy refuses
// a call it is not paid for, and one it serves past its reservation is Dana's to pay whole.
//
// The broker, the ledger, the device's sealed and direct paths, `ur` and the worker's jobs are the product's. The
// providers, the TAO venue and the gamma chain are computetest's, and the operator's steps are those of `sidecarctl
// compute treasury topup` and `sidecarctl compute payout record`, which this binary cannot link.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/core"
)

const (
	// Chutes' account holds a cent, under the $0.018 that one sealed call reserves.
	userScope11OpeningMicroUsd = 10_000
	// Lium's account lasts four days of its floor, under the five that page an account paid by hand.
	userScope11LiumFloor   = 3 * computeLedgerCredit
	userScope11LiumOpening = 4 * userScope11LiumFloor
	// A sealed call of 1000 tokens in at $1 a million, 200 cached at $0.10 and 90 out at $2.
	userScope11SealedCharge = 1_200_000
	// What Engy bills for one call: 2,000,000 tokens at $1 a million, where the call reserved $0.003.
	userScope11OverrunCharge = 2 * computeLedgerCredit
	// Lium's day at cost, what Dana pays for it, and what Lium bills past it.
	userScope11LiumCost     = 3 * computeLedgerCredit
	userScope11LiumRetail   = userScope11LiumCost * 6 / 5
	userScope11LiumOverbill = userScope11LiumCost * 3 / 100
)

// The broker's metrics, with each decision about Chutes' page in the order the broker made it.
type userScope11Metrics struct {
	*sidecartest.FakeMetrics
	stateLock sync.Mutex
	pages     []float64
}

// The gauge that says whether a provider's balance pages, which also notes each decision about Chutes.
type userScope11PageGauge struct {
	sidecar.MetricsGauge
	metrics *userScope11Metrics
}

// See sidecar.Metrics.
func (self *userScope11Metrics) Gauge(name string, help string, labelNames ...string) sidecar.MetricsGauge {
	gauge := self.FakeMetrics.Gauge(name, help, labelNames...)
	if name != computeservice.ComputeProviderBalancePageMetric {
		return gauge
	}
	return &userScope11PageGauge{MetricsGauge: gauge, metrics: self}
}

// See sidecar.MetricsGauge.
func (self *userScope11PageGauge) Set(value float64, labelValues ...string) {
	self.MetricsGauge.Set(value, labelValues...)
	if !slices.Equal(labelValues, []string{string(computeservice.ComputeProviderIdChutes)}) {
		return
	}
	self.metrics.stateLock.Lock()
	defer self.metrics.stateLock.Unlock()
	self.metrics.pages = append(self.metrics.pages, value)
}

// The decisions made since the first since of them.
func (self *userScope11Metrics) pagesSince(since int) []float64 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.pages[since:])
}

// The operator's desk over the world's ledger and clock: Chutes is paid in gamma at the account the broker signs for,
// and Lium by hand. The worker's hourly jobs run with it.
func newUserScope11Treasury(t testing.TB, world *teeComputeWorld) (*userPay5Treasury, func()) {
	t.Helper()
	ledger := world.ledgerWorld
	redis, err := ledger.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	metrics := sidecartest.NewFakeMetrics(nil)
	env, err := core.NewEnv(&sidecar.ServiceHost{Redis: redis, Clock: ledger.clock, Metrics: metrics}, &core.Grants{Db: true})
	if err != nil {
		t.Fatal(err)
	}
	db, err := env.Db()
	if err != nil {
		t.Fatal(err)
	}
	chain, err := computetest.NewFakeGammaChain(nil, ledger.clock)
	if err != nil {
		t.Fatal(err)
	}
	settings := computeservice.DefaultGammaTreasurySettings()
	triple := world.treasury.Provider(computeservice.ComputeProviderIdChutes).Triple
	coldkey, _ := world.treasury.MintColdkey()
	lium := fmt.Sprintf("  lium: {method: manual, netuid: 51, floor_usd: %d}\n", userScope11LiumFloor/computeLedgerCredit)
	parse := func(text string) *computeservice.GammaTreasuryConfig {
		config, err := computeservice.ParseGammaTreasuryConfig([]byte(text), settings)
		if err != nil {
			t.Fatal(err)
		}
		return config
	}
	config := parse(fmt.Sprintf("mint_coldkey: %s\nproviders:\n  chutes: {method: gamma, netuid: %d, service_hotkey: %s, api_key_hotkey: %s, floor_usd: 200}\n%s",
		coldkey.Ss58(), triple.Netuid, triple.ServiceHotkey.Ss58(), triple.ApiKeyHotkey.Ss58(), lium))
	// Chutes' hourly read is the broker's, which holds the key that signs it.
	workerConfig := parse("providers:\n" + lium)
	if err := chain.Configure(config); err != nil {
		t.Fatal(err)
	}
	service := chain.Service(triple.Netuid, triple.ServiceHotkey)
	service.Mirror(world.seller)
	accounts := userPay5Accounts{
		computeservice.ComputeProviderIdChutes: {
			ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: computeservice.ComputeProviderIdChutes},
			payment:             *config.Payments()[computeservice.ComputeProviderIdChutes], service: service, hotkey: triple.ApiKeyHotkey,
			billedNanoUsds: map[time.Time]int64{},
		},
		computeservice.ComputeProviderIdLium: {
			ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: computeservice.ComputeProviderIdLium},
			payment:             *config.Payments()[computeservice.ComputeProviderIdLium], manualNanoUsd: userScope11LiumOpening,
			billedNanoUsds: map[time.Time]int64{},
		},
	}
	self := &userPay5Treasury{
		t: t, ledger: ledger, env: env, metrics: metrics, settings: settings, config: config,
		stop: computeservice.NewComputeChainStop(db), accounts: accounts, chain: chain,
		alarms: map[string]int{}, costs: map[computeservice.ComputeProviderId]map[time.Time]int64{},
	}
	self.market[0].overbilledNanoUsd = map[computeservice.ComputeProviderId]int64{computeservice.ComputeProviderIdLium: userScope11LiumOverbill}
	byHand := userPay5Accounts{computeservice.ComputeProviderIdLium: accounts[computeservice.ComputeProviderIdLium]}
	balance := computeservice.ComputeProviderBalanceJob{
		Env: env, Config: workerConfig, Providers: byHand, Clock: ledger.clock, Deliver: computeservice.NewComputeProviderBalanceGauges(metrics),
	}
	watch, err := computeservice.NewComputeChainWatch(db, config, chain.WalletCounts, settings.ChainWatchAttempts, func(kind string) { self.alarms[kind]++ })
	if err != nil {
		t.Fatal(err)
	}
	reconcile, err := computeservice.NewComputeReconcileRun(&computeservice.ComputeReconcileRunArgs{
		Env: env, Config: workerConfig, Clock: ledger.clock,
		Billing: map[computeservice.ComputeProviderCode]computeservice.ComputeProviderBilling{
			computeservice.ComputeProviderCodeLium: accounts[computeservice.ComputeProviderIdLium],
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return self, work.InstallComputeJobDeps(&work.ComputeJobDeps{
		ProviderBalanceRun: balance.Run, ChainStopWatchRun: watch.Run, ReconcileRun: userPay5Reconcile(reconcile),
	})
}

// Runs the worker's hourly balance check and wallet watch for hours of the clock.
func (self *userPay5Treasury) runScope11Hours(ctx context.Context, hours int) {
	self.t.Helper()
	for range hours {
		self.ledger.clock.Advance(time.Hour)
		self.chain.CatchUp()
		for _, name := range []string{work.ComputeJobProviderBalance, work.ComputeJobChainStopWatch} {
			if err := self.run(ctx, name); err != nil {
				self.t.Fatalf("%s: %v", name, err)
			}
		}
	}
}

// How many orders, withdrawals, mints, spends and caps anyone asked the venue and the chain for.
func (self *userPay5Treasury) scope11Writes() [5]int {
	return [5]int{len(self.chain.Venue().Orders()), len(self.chain.Venue().Withdrawals()),
		self.chain.CallCount("Mint"), self.chain.CallCount("Spend"), self.chain.CallCount("SetCap")}
}

// What the operator pays into an account by the rule of its page: up to the target from the balance last read.
func (self *userPay5Treasury) scope11TopUp(ctx context.Context, id computeservice.ComputeProviderId) int64 {
	t := self.t
	t.Helper()
	forecasts, err := computeservice.ComputeTreasuryForecasts(self.env, ctx, self.config, nil, self.ledger.clock.Now(), self.settings)
	if err != nil {
		t.Fatal(err)
	}
	balances, err := computemodel.ComputeProviderLedgerLatestBalances(self.env, ctx)
	code, _ := computeservice.ComputeProviderCodeOf(id)
	if err != nil || balances[int16(code)] == nil {
		t.Fatalf("no recorded balance of %s: %v", id, err)
	}
	amount, err := forecasts[id].TopUpNanoUsd(balances[int16(code)].AmountNanoUsd, self.settings)
	if err != nil || amount <= 0 {
		t.Fatalf("%s's top-up is %d nano-USD: %v", id, amount, err)
	}
	return amount
}

// SCOPE-11.
func TestE2eUserScope11(t *testing.T) {
	requireLoopbackOnly(t, "SCOPE-11's treasury")
	executable := os.Getenv(userPay7CliEnv)
	if executable == "" {
		t.Skip("SCOPE-11 reads Dana's wallet and charges with the `ur` CLI: set " + userPay7CliEnv + " to a built one")
	}
	qualification := qualifyUserReview(t, "SCOPE-11", 1)
	closing := newTierClose(t, "SCOPE-11", false)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ledger := newTierLedgerWorld(t, closing)
		defer ledger.Close()
		ctx, cancel := ledger.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		closing.tierNote(ctx, t, ledger.addNetwork(ctx, "dana-note", 1, nil))
		settings := defaultTeeComputeWorldSettings()
		settings.Gamma, settings.AccountMicroUsd = true, userScope11OpeningMicroUsd
		settings.Clock = &directFixtureClock{schedule: ledger.clock, scheduleStart: ledger.clock.Now()}
		world := newTeeComputeWorld(t, ctx, ledger, settings)
		defer func() {
			if t.Failed() {
				world.logCalls()
			}
		}()
		caller := world.addTeeCallers(ctx, "dana-treasury", 1)[0]
		networkId := caller.device.Sidecar().Identity().NetworkId
		treasury, remove := newUserScope11Treasury(t, world)
		defer remove()
		metrics := &userScope11Metrics{FakeMetrics: sidecartest.NewFakeMetrics(nil)}
		world.edits = append(world.edits, func(host *sidecar.ServiceHost, _ *computeservice.ComputeEngineDeps, _ *computeservice.ComputeEngineTestDeps) {
			host.Metrics = metrics
		})
		// The broker reads Chutes' account as it starts, and its page follows the read.
		readPage := func(what string, want float64) {
			t.Helper()
			since := len(metrics.pagesSince(0))
			world.restartAndRead(ctx, caller)
			awaitUserHelp(t, ctx, what, func() bool { return 0 < len(metrics.pagesSince(since)) })
			if page := metrics.Value(computeservice.ComputeProviderBalancePageMetric, string(computeservice.ComputeProviderIdChutes)); page != want {
				t.Fatalf("%s pages %v, want %v", what, page, want)
			}
		}
		readPage("the read of Chutes' last cent", 1)

		// 1. Dana's sealed call cannot be covered by what Chutes holds. It ends at capacity with a time to try again, the
		// operator is paged, and nothing is bought however long nobody answers.
		answered := 0
		refuse := func(what string) {
			t.Helper()
			since := len(metrics.pagesSince(0))
			answer := callDirect(ctx, caller, teeWorldRequest(directFixturePrompt))
			if refusal := requireDirectInferError(t, answer.err, sidecar.InferErrorCapacity, ""); refusal.RetryAtMs == 0 {
				t.Errorf("%s: the refusal says no time to try again: %v", what, refusal)
			}
			world.recoverCharges(ctx)
			world.heldDirect(ctx, caller, 0)
			if answer.shown != "" || len(world.chutes.Calls()) != answered || len(world.chutes.PlainRequests()) != 0 ||
				len(world.second.Calls()) != 0 || len(world.provider.Calls()) != 0 {
				t.Fatalf("%s: showed %q after %d calls at Chutes, %d outside its TEE and %d at Engy", what, answer.shown, len(world.chutes.Calls()),
					len(world.chutes.PlainRequests()), len(world.provider.Calls()))
			}
			if pages := metrics.pagesSince(since); len(pages) == 0 || slices.Contains(pages, 0) {
				t.Fatalf("%s: the refused hold paged %v", what, pages)
			}
		}
		refuse("Chutes' account is short")
		treasury.runScope11Hours(ctx, 3)
		refuse("three hours later")
		if writes := treasury.scope11Writes(); writes != [5]int{} {
			t.Fatalf("the venue and the chain were asked for %v with no operator at the desk", writes)
		}
		if standing, err := treasury.stop.Standing(ctx); err != nil || standing {
			t.Fatalf("a low balance set the wallet stop: %t, %v", standing, err)
		}

		// The operator answers the page. A price nobody renewed is refused before the first signature.
		amount := treasury.scope11TopUp(ctx, computeservice.ComputeProviderIdChutes)
		attempt := func() (*userPay5Payment, error) {
			payment := treasury.newPayment(computeservice.ComputeProviderIdChutes, computeservice.ComputeProviderCodeChutes)
			return payment, treasury.topup(ctx, computeservice.ComputeProviderIdChutes, amount, payment)
		}
		if err := treasury.chain.Arm(computetest.FakeGammaFaultFeedStopped, 0); err != nil {
			t.Fatal(err)
		}
		treasury.chain.Advance(2 * treasury.settings.PriceFeedMaxAgeBlocks)
		stale, err := attempt()
		if err == nil || !strings.Contains(err.Error(), "stale TAO price") || len(stale.sitting.Signed()) != 0 || treasury.scope11Writes() != [5]int{} {
			t.Fatalf("a stale price signed %v and asked for %v: %v", stale.sitting.Signed(), treasury.scope11Writes(), err)
		}
		treasury.chain.Disarm(computetest.FakeGammaFaultFeedStopped)
		treasury.chain.Advance(treasury.chain.Settings().FeedIntervalBlocks + treasury.chain.Settings().FinalityLagBlocks)

		// The wallet stop stands apart from the page: while it is set the page does not open the wallet, and it takes two
		// operators to clear.
		incident, err := treasury.stop.Set(ctx, "operator-one", "private chain alarm")
		if err != nil || incident == nil {
			t.Fatalf("set the wallet stop: %v", err)
		}
		stopped, err := attempt()
		if !errors.Is(err, computeservice.ErrGammaPaymentPaused) || len(stopped.sitting.Prepared()) != 0 || treasury.scope11Writes() != [5]int{} {
			t.Fatalf("the stopped wallet prepared %v and asked for %v: %v", stopped.sitting.Prepared(), treasury.scope11Writes(), err)
		}
		clearUserPayIncident(ctx, t, treasury.stop, incident)

		// The permitted top-up signs its four steps, and leaves nothing at the venue, the coldkey or the deposit.
		paid, err := attempt()
		if err != nil || !slices.Equal(paid.sitting.Signed(), userPay7Steps) {
			t.Fatalf("the top-up signed %v: %v", paid.sitting.Signed(), err)
		}
		treasury.confirm(ctx, computeservice.ComputeProviderIdChutes, paid)
		once := [5]int{1, 1, 1, 1, 0}
		requireSpent := func(when string) {
			t.Helper()
			treasury.checkHeld(ctx)
			if held, _ := treasury.chain.Venue().Balances(); held != 0 || treasury.scope11Writes() != once {
				t.Fatalf("%s the venue holds %d nano-USD after %v", when, held, treasury.scope11Writes())
			}
		}
		requireSpent("after the top-up")
		readPage("the read of the top-up", 0)
		if err := world.chutes.Script(&computetest.FakeTeeTurn{Text: directFixtureAnswer, Usage: &computetest.FakeInferenceUsage{InputTokens: 1200, OutputTokens: 90, CachedInputTokens: 200}}); err != nil {
			t.Fatal(err)
		}
		before := world.seller.Balance(world.payer.Hotkey())
		if answer := callDirect(ctx, caller, teeWorldRequest(directFixturePrompt)); answer.err != nil || answer.text != directFixtureAnswer {
			t.Fatalf("Dana's call after the top-up: %v", answer)
		}
		answered++
		if after := world.seller.Balance(world.payer.Hotkey()); 1000*(before-after) != userScope11SealedCharge {
			t.Fatalf("Chutes took %d micro-USD for the call", before-after)
		}

		// 2. Engy refuses a call that URnetwork's balance there does not cover. Dana sees capacity and pays nothing.
		direct := world.attachSettledCaller(ctx, caller)
		world.confirmDirect(ctx, direct.directComputeCaller)
		hotkey := world.signer.key.Hotkey()
		world.provider.SetBalance(hotkey, 0)
		unpaid := callDirect(ctx, direct.directComputeCaller, directFixtureRequest())
		requireDirectInferError(t, unpaid.err, sidecar.InferErrorCapacity, "")
		refusals := world.provider.Refusals()
		if unpaid.shown != "" || len(world.provider.Calls()) != 0 || len(refusals) == 0 || refusals[len(refusals)-1].Status != http.StatusPaymentRequired {
			t.Fatalf("Engy answered an unpaid call %q, %d calls and the refusals %+v", unpaid.shown, len(world.provider.Calls()), refusals)
		}
		behind := world.clock.Now().Sub(ledger.clock.Now())
		if err := world.settleJobAhead(behind + world.settings.Broker.DirectProviderWindow + world.settings.Broker.DirectUnknownGrace + time.Second).Run(ctx); err != nil {
			t.Fatalf("release the call Engy refused: %v", err)
		}
		world.heldDirect(ctx, caller, 0)

		// Engy serves the next one and bills $2.00 for it, all of it Dana's, and asks her about the rest.
		world.provider.SetBalance(hotkey, 100_000_000)
		long := directFixtureTurn()
		long.Usage = &computetest.FakeInferenceUsage{InputTokens: 1_000, OutputTokens: 1_999_000}
		world.provider.Script(long)
		// the broker settled the call and its answer is lost: the device settles it again, and it is charged once
		settled := qualification.disturb(t, world.World, userLostBrokerAnswer(1, "/v1/infer/settle"))
		served := callDirect(ctx, direct.directComputeCaller, directFixtureRequest())
		if served.err != nil || served.usage == nil || served.usage.ChargeNanoUsd != uint64(userScope11OverrunCharge) {
			t.Fatalf("Dana was shown %v, want the whole %d", served, int64(userScope11OverrunCharge))
		}
		settled()
		_, status := world.directQuestion(ctx, direct)
		requireDirectQuestion(t, status, "in_use", true, 1, userScope11OverrunCharge-directFixtureReserve)
		world.book(ctx, networkId, 2)
		amounts := []int64{}
		for _, charge := range world.chargesByOperation(ctx, caller.device) {
			if charge.AbsorbedNanoUsd != 0 {
				t.Errorf("URnetwork absorbed %d of %+v", charge.AbsorbedNanoUsd, charge)
			}
			amounts = append(amounts, charge.AmountNanoUsd)
		}
		slices.Sort(amounts)
		if !slices.Equal(amounts, []int64{userScope11SealedCharge, userScope11OverrunCharge}) {
			t.Fatalf("Dana was charged %v", amounts)
		}
		surfaces := openUserPay7Surfaces(ctx, t, executable, caller.device.Sidecar())
		wallet := func(spent int64) {
			t.Helper()
			balance, err := world.client(caller.device).Balance(ctx)
			if err != nil || balance.BalanceNanoUsd != settings.FundingNanoUsd-spent || balance.HeldNanoUsd != 0 {
				t.Fatalf("Dana's wallet reads %+v, %v after %d spent", balance, err, spent)
			}
			surfaces.requireWallet(ctx, balance)
		}
		wallet(userScope11SealedCharge + userScope11OverrunCharge)
		if output, err := surfaces.cli.command(ctx, executable, "compute", "charges").CombinedOutput(); err != nil || !strings.Contains(string(output), "Engy charged $2.00: ") {
			t.Fatalf("ur compute charges printed %q: %v", output, err)
		}

		// The hourly check pages Lium's account, paid by hand. Recording a payment is not the money arriving: the page
		// stands until Lium's own balance shows it, once.
		lium := treasury.accounts[computeservice.ComputeProviderIdLium]
		pages := func(when string, want float64) {
			t.Helper()
			treasury.runScope11Hours(ctx, 1)
			if page := treasury.metrics.Value(computeservice.ComputeProviderBalancePageMetric, string(computeservice.ComputeProviderIdLium)); page != want {
				t.Fatalf("%s Lium's account pages %v, want %v", when, page, want)
			}
		}
		pages("before the payment", 1)
		since := ledger.clock.Now()
		payment := treasury.newPayment(computeservice.ComputeProviderIdLium, computeservice.ComputeProviderCodeLium)
		payment.Method, payment.AmountNanoUsd = computemodel.ComputePaymentMethodUsdc, treasury.scope11TopUp(ctx, computeservice.ComputeProviderIdLium)
		payment.Reference = "usdc-lium-scope-11"
		if want := int64(14*userScope11LiumFloor - userScope11LiumOpening); payment.AmountNanoUsd != want {
			t.Fatalf("the page asks for %d nano-USD, want %d", payment.AmountNanoUsd, want)
		}
		treasury.record(ctx, payment.ComputePayment)
		again := *payment.ComputePayment
		again.PaymentId, again.AmountNanoUsd = sidecar.NewId(), 2*payment.AmountNanoUsd
		if wrote, err := computemodel.ComputePaymentInsert(treasury.env, ctx, &again, treasury.settings.RecordTextMaxByteCount); err != nil || wrote {
			t.Fatalf("one transfer was recorded twice: %t, %v", wrote, err)
		}
		pages("with the payment on its way", 1)
		lium.manualNanoUsd += payment.AmountNanoUsd
		treasury.confirm(ctx, computeservice.ComputeProviderIdLium, payment)
		if marked, err := computemodel.ComputePaymentCredit(treasury.env, ctx, payment.PaymentId, 2*payment.AmountNanoUsd, ledger.clock.Now()); err != nil || marked {
			t.Fatalf("one payment was credited twice: %t, %v", marked, err)
		}
		pages("once credited", 0)
		payments, err := computemodel.ComputePaymentsSince(treasury.env, ctx, since, 10)
		if err != nil || len(payments) != 1 || !payments[0].Credited() || payments[0].AmountNanoUsd != payment.AmountNanoUsd {
			t.Fatalf("the recorded payments are %+v, %v", payments, err)
		}

		// Lium's day is held to Dana's charges in dollars: three cents on the dollar too much opens one review.
		day := computemodel.ComputeUtcDay(ledger.clock.Now()).AddDate(0, 0, 1)
		ledger.clock.AdvanceTo(day.Add(13 * time.Hour))
		treasury.start, treasury.accounts = day, userPay5Accounts{computeservice.ComputeProviderIdLium: lium}
		writeUserPay5Usage(ctx, ledger, caller.device, day, computeservice.ComputeProviderCodeLium, &computeledger.ComputeOutcome{
			Units: computemodel.ComputeUnits{EgressBytes: 1024 * 1024}, AmountNanoUsd: userScope11LiumRetail, CostNanoUsd: userScope11LiumCost,
		})
		world.book(ctx, networkId, 1)
		treasury.bill(0, map[computeservice.ComputeProviderId]int64{computeservice.ComputeProviderIdLium: userScope11LiumCost})
		ledger.clock.AdvanceTo(day.Add(28 * time.Hour))
		for _, name := range []string{work.ComputeJobRollupDay, work.ComputeJobReconcile} {
			if err := treasury.run(ctx, name); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		treasury.checkReconciled(ctx, 0)
		entries, err := computemodel.ComputeProviderLedgerOf(treasury.env, ctx, int16(computeservice.ComputeProviderCodeLium), day, math.MaxInt32)
		if err != nil {
			t.Fatal(err)
		}
		notes := []string{}
		for _, entry := range entries {
			if entry.Kind == computemodel.ComputeProviderLedgerReview {
				notes = append(notes, *entry.Note)
			}
		}
		if want := day.Format(time.DateOnly) + ": billed $3.09 (billing_export) against $3.00 charged at cost"; !slices.Equal(notes, []string{want}) {
			t.Fatalf("the reviews of Lium's day say %q, want %q", notes, want)
		}
		wallet(userScope11SealedCharge + userScope11OverrunCharge + userScope11LiumRetail)
		requireSpent("a day later")
		// every signature the operator made is on record, so the watch never paged or stopped the wallet
		treasury.runScope11Hours(ctx, 1)
		if standing, err := treasury.stop.Standing(ctx); err != nil || standing || len(treasury.alarms) != 0 {
			t.Fatalf("the wallet watch left the stop standing %t with the alarms %v: %v", standing, treasury.alarms, err)
		}
		if violations := slices.Concat(metrics.Violations(), treasury.metrics.Violations()); len(violations) != 0 {
			t.Errorf("the treasury's metrics broke a rule: %v", violations)
		}
		checkUserPayPrivacy(t, world.World, world.serviceLog, directFixturePrompt, directFixtureAnswer)
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
