//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-5's treasury: the shipped hourly balance check, operator top-up, payment records, wallet watch and daily
// reconciliation over the world's ledger (DESIGN-COMPUTE §10.4, §10.7, §10.9; QD-1636, QD-1637, QD-1776). The spec's
// weekly transfer with daily mints and spends was replaced by one operator sitting when the check pages, so that is
// what the week runs. The venue, the chain and the gamma providers' accounts are computetest.FakeGammaChain, and the
// operator's steps follow `sidecarctl compute treasury topup` and `sidecarctl compute payout record`, which this
// binary cannot link.

package sidecare2e

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/core"
)

const (
	userPay5Operator    = "treasury-rota"
	userPay5DeskHour    = 9
	userPay5UsageHour   = 12
	userPay5BalancePage = "compute-provider-balance-low"
	// What the venue's fee and spread, the chain's fee and the pool may take of a top-up, in basis points.
	userPay5TopupLoss = 30
	// How long past the hour the recorded price of a TAO steps.
	userPay5PriceStep = 10 * time.Minute
	// The runtime the chain moves to on the sixth day.
	userPay5NextRuntime = 494
)

// What the outside world does on one day of the recording. TAO's price moves by the hour under it.
type userPay5MarketDay struct {
	venueClosed bool
	// The chain runs a release whose calls nobody reviewed yet.
	shapeChanged bool
	// What a provider bills past its metered usage.
	overbilledNanoUsd map[computeservice.ComputeProviderId]int64
	// Providers that take a payment and do not credit it.
	uncredited map[computeservice.ComputeProviderId]bool
}

// The recorded week. SayGM's account runs low on the fourth day: the venue is closed on the fifth, the chain's call
// changes shape on the sixth and the sitting completes on the seventh. Lium's manual account is paid twice as its
// forecast grows, and it does not credit the second payment.
func userPay5Market() [userPay5DayCount]userPay5MarketDay {
	return [userPay5DayCount]userPay5MarketDay{
		{},
		{},
		{overbilledNanoUsd: map[computeservice.ComputeProviderId]int64{computeservice.ComputeProviderIdSaygm: userPay5SaygmOverbill}},
		{},
		{venueClosed: true},
		{shapeChanged: true},
		{uncredited: map[computeservice.ComputeProviderId]bool{computeservice.ComputeProviderIdLium: true}},
	}
}

// URnetwork's account at one provider. A gamma provider's is the one its service on the chain keeps for the API key's
// hotkey, and the manual provider's is its own.
type userPay5Account struct {
	computeservice.ComputeProviderBase
	payment        computeservice.ComputeProviderPayment
	service        *computetest.FakeGammaService
	hotkey         computeservice.GammaAccountId
	manualNanoUsd  int64
	billedNanoUsds map[time.Time]int64
}

// How the account is paid.
func (self *userPay5Account) Payment() computeservice.ComputeProviderPayment { return self.payment }

// What the account holds, by its service or by the case's own count.
func (self *userPay5Account) held() int64 {
	if self.service != nil {
		return self.service.Balance(self.hotkey)
	}
	return self.manualNanoUsd
}

// What the account holds, as the provider's API says it.
func (self *userPay5Account) Balance(ctx context.Context) (operator.NanoCents, error) {
	return operator.NanoCents(self.held()), ctx.Err()
}

// Lium's billing API. The gamma providers export no bill, so reconciliation reads the fall of their balance.
func (self *userPay5Account) BilledUsage(ctx context.Context, day time.Time) (int64, error) {
	return self.billedNanoUsds[day], ctx.Err()
}

// Takes a bill from the account.
func (self *userPay5Account) charge(nanoUsd int64) error {
	if self.service != nil {
		return self.service.Charge(self.hotkey, nanoUsd)
	}
	if self.manualNanoUsd < nanoUsd {
		return fmt.Errorf("the account holds %d of a %d nano-USD bill", self.manualNanoUsd, nanoUsd)
	}
	self.manualNanoUsd -= nanoUsd
	return nil
}

// The accounts a worker's registry reaches.
type userPay5Accounts map[computeservice.ComputeProviderId]*userPay5Account

// The provider of every account.
func (self userPay5Accounts) EnabledProviders(ctx context.Context) ([]computeservice.ComputeProvider, error) {
	providers := []computeservice.ComputeProvider{}
	for _, account := range self {
		providers = append(providers, account)
	}
	return providers, ctx.Err()
}

// The provider's account, or that the provider is disabled.
func (self userPay5Accounts) Reachable(ctx context.Context, id computeservice.ComputeProviderId) (computeservice.ComputeProvider, error) {
	if account := self[id]; account != nil {
		return account, ctx.Err()
	}
	return nil, computeservice.ErrComputeProviderDisabled
}

// One payment as the desk made it: what the provider's account held before it, and the sitting that carried it.
type userPay5Payment struct {
	*computemodel.ComputePayment
	heldBefore int64
	sitting    *computetest.FakeGammaSitting
}

// The operator's desk, the worker's jobs and what they left, over one private ledger.
type userPay5Treasury struct {
	t        testing.TB
	ledger   *computeLedgerWorld
	env      operator.Env
	metrics  *sidecartest.FakeMetrics
	settings *computeservice.GammaTreasurySettings
	config   *computeservice.GammaTreasuryConfig
	stop     *computeservice.ComputeChainStop
	accounts userPay5Accounts
	chain    *computetest.FakeGammaChain
	market   [userPay5DayCount]userPay5MarketDay
	today    userPay5MarketDay
	start    time.Time
	// The week's prices, which play from its first hour.
	recording *computetest.FakeGammaPriceRecording

	alarms map[string]int
	// The hours of the week each provider's balance paged in, and the operator's refused sittings by day.
	pagedHours map[computeservice.ComputeProviderId][]int
	refused    map[int]*computetest.FakeGammaSitting
	paid       map[computeservice.ComputeProviderId][]*userPay5Payment
	costs      map[computeservice.ComputeProviderId]map[time.Time]int64
	// The next hour of the week the worker runs.
	hour int
}

// Installs the worker's four treasury jobs over the ledger's stores and clock, as taskworker's process does, and fills
// the providers' accounts the day before the week starts.
func newUserPay5Treasury(ctx context.Context, t testing.TB, ledger *computeLedgerWorld, start time.Time) (*userPay5Treasury, func()) {
	t.Helper()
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
	chainSettings := computetest.DefaultFakeGammaChainSettings()
	// The week's accounts hold dollars where a provider's hold thousands, so the chain's flat fee is a hundredth of its own.
	chainSettings.FeeRao /= 100
	chain, err := computetest.NewFakeGammaChain(chainSettings, ledger.clock)
	if err != nil {
		t.Fatal(err)
	}
	key := func(name string) string { return chain.SyntheticAccount("pay-5 " + name).Ss58() }
	text := fmt.Sprintf(`mint_coldkey: %s
providers:
  engy: {method: gamma, netuid: 53, service_hotkey: %s, api_key_hotkey: %s, floor_usd: 1}
  saygm: {method: gamma, netuid: 28, service_hotkey: %s, api_key_hotkey: %s, floor_usd: 2}
  lium: {method: manual, netuid: 51, floor_usd: 1}
`, key("coldkey"), key("engy service"), key("engy api"), key("saygm service"), key("saygm api"))
	settings := computeservice.DefaultGammaTreasurySettings()
	config, err := computeservice.ParseGammaTreasuryConfig([]byte(text), settings)
	if err == nil {
		err = chain.Configure(config)
	}
	if err != nil {
		t.Fatal(err)
	}
	accounts := userPay5Accounts{}
	for _, id := range config.Providers() {
		account := &userPay5Account{
			ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: id}, payment: *config.Payments()[id],
			billedNanoUsds: map[time.Time]int64{},
		}
		if triple := config.Provider(id).Triple; triple != nil {
			account.service, account.hotkey = chain.Service(triple.Netuid, triple.ServiceHotkey), triple.ApiKeyHotkey
		} else {
			account.manualNanoUsd = userPay5LiumOpening
		}
		accounts[id] = account
	}
	self := &userPay5Treasury{
		t: t, ledger: ledger, env: env, metrics: metrics, settings: settings, config: config,
		stop: computeservice.NewComputeChainStop(db), accounts: accounts, chain: chain, market: userPay5Market(), start: start,
		alarms: map[string]int{}, pagedHours: map[computeservice.ComputeProviderId][]int{}, refused: map[int]*computetest.FakeGammaSitting{},
		paid:  map[computeservice.ComputeProviderId][]*userPay5Payment{},
		costs: map[computeservice.ComputeProviderId]map[time.Time]int64{},
	}
	for _, opening := range []struct {
		code    computeservice.ComputeProviderCode
		nanoUsd int64
	}{
		{code: computeservice.ComputeProviderCodeEngy, nanoUsd: userPay5EngyOpening},
		{code: computeservice.ComputeProviderCodeSaygm, nanoUsd: userPay5SaygmOpening},
	} {
		id, _ := computeservice.ComputeProviderIdOf(opening.code)
		payment := self.newPayment(id, opening.code)
		if err := self.topup(ctx, id, opening.nanoUsd, payment); err != nil {
			t.Fatalf("fill %s's account before the week: %v", id, err)
		}
		self.confirm(ctx, id, payment)
	}
	// The recorded price steps every hour, a mint takes a rise at 2% an hour, and the desk sits on the hour. A step ten
	// minutes past it has been taken whole by the next sitting, whatever time of the week this runs.
	if self.recording, err = computetest.NewFakeGammaPriceRecording(nil); err != nil {
		t.Fatal(err)
	}
	for _, point := range self.recording.Points {
		point.Offset += userPay5PriceStep
	}
	gauges := computeservice.NewComputeProviderBalanceGauges(metrics)
	balance := computeservice.ComputeProviderBalanceJob{
		Env: env, Config: config, Providers: accounts, Clock: ledger.clock,
		Deliver: func(ctx context.Context, observation computeservice.ComputeProviderBalanceObservation) error {
			if observation.PageClass == userPay5BalancePage {
				self.pagedHours[observation.Provider] = append(self.pagedHours[observation.Provider], self.hour)
			}
			return gauges(ctx, observation)
		},
	}
	watch, err := computeservice.NewComputeChainWatch(db, config, chain.WalletCounts, settings.ChainWatchAttempts,
		func(kind string) { self.alarms[kind]++ })
	if err != nil {
		t.Fatal(err)
	}
	reconcile, err := computeservice.NewComputeReconcileRun(&computeservice.ComputeReconcileRunArgs{
		Env: env, Config: config, Clock: ledger.clock,
		Billing: map[computeservice.ComputeProviderCode]computeservice.ComputeProviderBilling{
			computeservice.ComputeProviderCodeLium: accounts[computeservice.ComputeProviderIdLium],
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	remove := work.InstallComputeJobDeps(&work.ComputeJobDeps{
		ProviderBalanceRun: balance.Run, ChainStopWatchRun: watch.Run, ReconcileRun: userPay5Reconcile(reconcile),
	})
	return self, remove
}

// The day's reviews, then the gauges, which the worker sets again within the hour (computeservice's Watch).
func userPay5Reconcile(run *computeservice.ComputeReconcileRun) work.ComputeReconcileStep {
	return func(ctx context.Context, day time.Time) error {
		if err := run.Run(ctx, day); err != nil {
			return err
		}
		return run.Publish(ctx)
	}
}

// Runs one of the worker's registered jobs as its task would.
func (self *userPay5Treasury) run(ctx context.Context, name string) error {
	self.t.Helper()
	job := work.RegisteredJob(name)
	if job == nil {
		self.t.Fatalf("%s is not registered", name)
	}
	next, err := job.Run(ctx, nil)
	if next != nil {
		self.t.Fatalf("%s stopped partway at hour %d: %v", name, self.hour, err)
	}
	return err
}

// Runs the worker's schedule up to the given hour of the week: the balance check and the wallet watch every hour, the
// rollup at 02:00 and reconciliation at 04:00 for the day before, and the operator's desk at 09:00.
func (self *userPay5Treasury) advance(ctx context.Context, until int) {
	t := self.t
	t.Helper()
	for ; self.hour <= until; self.hour++ {
		day, hour := self.hour/24, self.hour%24
		self.ledger.clock.AdvanceTo(self.start.Add(time.Duration(self.hour) * time.Hour))
		if hour == 0 && day < userPay5DayCount {
			self.open(self.market[day])
		}
		self.chain.CatchUp()
		if self.hour == 0 {
			if err := self.chain.Play(self.recording); err != nil {
				t.Fatal(err)
			}
		}
		if err := self.run(ctx, work.ComputeJobProviderBalance); err != nil {
			t.Fatalf("hour %d balance check: %v", self.hour, err)
		}
		if err := self.run(ctx, work.ComputeJobChainStopWatch); errors.Is(err, computetest.ErrFakeGammaRuntimeChanged) != self.today.shapeChanged ||
			(err != nil) != self.today.shapeChanged {
			t.Fatalf("hour %d wallet watch with a changed call %t: %v", self.hour, self.today.shapeChanged, err)
		}
		if 0 < day && hour == 2 {
			if err := self.run(ctx, work.ComputeJobRollupDay); err != nil {
				t.Fatalf("day %d rollup: %v", day, err)
			}
		}
		if 0 < day && hour == 4 {
			if err := self.run(ctx, work.ComputeJobReconcile); err != nil {
				t.Fatalf("day %d reconciliation: %v", day, err)
			}
			self.checkReconciled(ctx, day-1)
		}
		if day < userPay5DayCount && hour == userPay5DeskHour {
			self.desk(ctx, day)
		}
		self.checkHeld(ctx)
	}
}

// Starts a day of the recording: the venue opens or closes, and the chain moves to a release or back to a reviewed one.
func (self *userPay5Treasury) open(market userPay5MarketDay) {
	self.t.Helper()
	switch {
	case market.venueClosed:
		if err := self.chain.Arm(computetest.FakeGammaFaultVenueClosed, 0); err != nil {
			self.t.Fatal(err)
		}
	case self.today.venueClosed:
		self.chain.Disarm(computetest.FakeGammaFaultVenueClosed)
	}
	if market.shapeChanged != self.today.shapeChanged {
		// The next day's binary carries the reviewed release, so the same runtime reads again.
		self.chain.UpgradeRuntime(userPay5NextRuntime, !market.shapeChanged)
	}
	self.today = market
}

// No gamma or TAO rests with URnetwork between sittings. An unreviewed runtime's state is not read.
func (self *userPay5Treasury) checkHeld(ctx context.Context) {
	t := self.t
	t.Helper()
	if _, taoRao := self.chain.Venue().Balances(); taoRao != 0 {
		t.Fatalf("hour %d left %d rao at the venue", self.hour, taoRao)
	}
	if self.today.shapeChanged {
		return
	}
	head, err := self.chain.FinalizedHead(ctx)
	if err != nil {
		t.Fatalf("hour %d finalized head: %v", self.hour, err)
	}
	coldkey, _ := self.config.MintColdkey()
	if account, err := self.chain.Account(ctx, head, coldkey); err != nil || account.FreeRao != 0 {
		t.Fatalf("hour %d left the mint coldkey %+v, %v", self.hour, account, err)
	}
	for _, id := range self.config.Providers() {
		triple := self.config.Provider(id).Triple
		if triple == nil {
			continue
		}
		if deposit, err := self.chain.Deposit(ctx, head, triple.Netuid, triple.ApiKeyHotkey); err != nil || deposit != nil && deposit.BalanceUnits != 0 {
			t.Fatalf("hour %d left %s's deposit %+v, %v", self.hour, id, deposit, err)
		}
	}
}

// A payment that answers a provider's low balance.
func (self *userPay5Treasury) newPayment(id computeservice.ComputeProviderId, code computeservice.ComputeProviderCode) *userPay5Payment {
	return &userPay5Payment{heldBefore: self.accounts[id].held(), ComputePayment: &computemodel.ComputePayment{
		PaymentId: sidecar.NewId(), Provider: int16(code), RecordedBy: userPay5Operator, Reason: userPay5BalancePage,
	}}
}

// The operator answers each standing page once a morning: gamma's sitting for a provider that takes it, a recorded
// payment for the manual one, and the credit once the provider's balance shows it.
func (self *userPay5Treasury) desk(ctx context.Context, day int) {
	t := self.t
	t.Helper()
	for _, id := range self.config.Providers() {
		if self.metrics.Value(computeservice.ComputeProviderBalancePageMetric, string(id)) == 0 {
			continue
		}
		forecasts, err := computeservice.ComputeTreasuryForecasts(self.env, ctx, self.config, nil, self.ledger.clock.Now(), self.settings)
		if err != nil {
			t.Fatal(err)
		}
		code, _ := computeservice.ComputeProviderCodeOf(id)
		balances, err := computemodel.ComputeProviderLedgerLatestBalances(self.env, ctx)
		if err != nil || balances[int16(code)] == nil {
			t.Fatalf("day %d has no recorded balance of %s: %v", day+1, id, err)
		}
		amount, err := forecasts[id].TopUpNanoUsd(balances[int16(code)].AmountNanoUsd, self.settings)
		if err != nil || amount <= 0 {
			t.Fatalf("day %d top-up of %s: %d, %v", day+1, id, amount, err)
		}
		t.Logf("PAY-5 day %d the operator tops %s up by %d nano-USD at a forecast of %d a day (%s)", day+1, id, amount,
			forecasts[id].DailyNanoUsd, forecasts[id].Basis)
		payment := self.newPayment(id, code)
		if forecasts[id].Method == computeservice.ComputeProviderPaymentGamma {
			if err := self.topup(ctx, id, amount, payment); err != nil {
				self.refused[day] = payment.sitting
				continue
			}
		} else {
			if !self.today.uncredited[id] {
				self.accounts[id].manualNanoUsd += amount
			}
			payment.Method, payment.AmountNanoUsd = computemodel.ComputePaymentMethodUsdc, amount
			payment.Reference = fmt.Sprintf("usdc-%s-day-%d", id, day+1)
			self.record(ctx, payment.ComputePayment)
		}
		self.paid[id] = append(self.paid[id], payment)
		self.confirm(ctx, id, payment)
	}
}

// Records what the provider's account shows of a payment. Money the provider did not credit stays unconfirmed.
func (self *userPay5Treasury) confirm(ctx context.Context, id computeservice.ComputeProviderId, payment *userPay5Payment) {
	t := self.t
	t.Helper()
	credited := self.accounts[id].held() - payment.heldBefore
	if credited == 0 {
		return
	}
	least := payment.AmountNanoUsd
	if payment.sitting != nil {
		least -= payment.AmountNanoUsd * userPay5TopupLoss / 10_000
	}
	if credited < least || payment.AmountNanoUsd < credited {
		t.Fatalf("hour %d %s credited %d of a %d nano-USD payment", self.hour, id, credited, payment.AmountNanoUsd)
	}
	marked, err := computemodel.ComputePaymentCredit(self.env, ctx, payment.PaymentId, credited, self.ledger.clock.Now())
	if err != nil || !marked {
		t.Fatalf("hour %d confirm %s's credit: %t, %v", self.hour, id, marked, err)
	}
}

// One sitting as `sidecarctl compute treasury topup` runs it: the venue's account is wired what the sitting still
// needs, every step is recorded as it completes, and the spend is the payment's reference.
func (self *userPay5Treasury) topup(ctx context.Context, id computeservice.ComputeProviderId, amountNanoUsd int64, payment *userPay5Payment) error {
	if held, _ := self.chain.Venue().Balances(); held < amountNanoUsd {
		if err := self.chain.Venue().Wire(amountNanoUsd - held); err != nil {
			self.t.Fatal(err)
		}
	}
	payment.Method = computemodel.ComputePaymentMethodGamma
	payment.sitting = self.chain.NewSitting(payment.PaymentId, nil)
	return computeservice.GammaOperatorTopup(ctx, self.stop, self.config, self.settings, id, amountNanoUsd, payment.sitting.Prepare,
		func(op *computemodel.ComputeGammaOp) error {
			if err := computemodel.ComputeGammaOpInsert(self.env, ctx, op, self.settings.RecordTextMaxByteCount); err != nil {
				return err
			}
			switch op.Kind {
			case computemodel.ComputeGammaOpBuy:
				payment.AmountNanoUsd = *op.AmountNanoUsd
			case computemodel.ComputeGammaOpSpend:
				payment.Reference = hex.EncodeToString(op.ExtrinsicHash)
				self.record(ctx, payment.ComputePayment)
			}
			return nil
		})
}

// Records the payment twice, of which the second must write nothing.
func (self *userPay5Treasury) record(ctx context.Context, payment *computemodel.ComputePayment) {
	self.t.Helper()
	payment.PaidTime, payment.RecordTime = self.ledger.clock.Now(), self.ledger.clock.Now()
	for _, want := range []bool{true, false} {
		wrote, err := computemodel.ComputePaymentInsert(self.env, ctx, payment, self.settings.RecordTextMaxByteCount)
		if err != nil || wrote != want {
			self.t.Fatalf("record payment %s: %t, want %t, %v", payment.Reference, wrote, want, err)
		}
	}
}

// The provider bills the day's metered cost, and more where the recording plants a mismatch.
func (self *userPay5Treasury) bill(day int, costs map[computeservice.ComputeProviderId]int64) {
	self.t.Helper()
	at := self.start.AddDate(0, 0, day)
	for id, cost := range costs {
		account := self.accounts[id]
		if self.costs[id] == nil {
			self.costs[id] = map[time.Time]int64{}
		}
		self.costs[id][at] = cost
		account.billedNanoUsds[at] = cost + self.market[day].overbilledNanoUsd[id]
		if err := account.charge(account.billedNanoUsds[at]); err != nil || account.held() <= 0 {
			self.t.Fatalf("day %d left %s's account %d: %v", day+1, id, account.held(), err)
		}
	}
}

// Each closed day's gap is the one the provider billed, the planted one past the page's 1%, with one open review.
func (self *userPay5Treasury) checkReconciled(ctx context.Context, day int) {
	t := self.t
	t.Helper()
	at := self.start.AddDate(0, 0, day)
	for id, account := range self.accounts {
		cost := self.costs[id][at]
		want := float64(account.billedNanoUsds[at]-cost) / float64(cost)
		if gap := self.metrics.Value(computeservice.ComputeReconcileGapMetric, string(id)); cost <= 0 || math.Abs(gap-want) > 1e-9 {
			t.Fatalf("day %d reconciled %s at a gap of %v, want %v of %d", day+1, id, gap, want, cost)
		}
		code, _ := computeservice.ComputeProviderCodeOf(id)
		entries, err := computemodel.ComputeProviderLedgerOf(self.env, ctx, int16(code), self.start, math.MaxInt32)
		if err != nil {
			t.Fatal(err)
		}
		open := []time.Time{}
		for _, entry := range entries {
			if entry.Kind == computemodel.ComputeProviderLedgerReview && entry.ReviewedTime == nil {
				open = append(open, *entry.Day)
			}
		}
		overbilled := self.market[day].overbilledNanoUsd[id]
		if overbilled == 0 {
			if len(open) != 0 {
				t.Fatalf("day %d left %s's reviews of %v open", day+1, id, open)
			}
			continue
		}
		if len(open) != 1 || !open[0].Equal(at) {
			t.Fatalf("the planted gap of day %d opened reviews of %v at %s", day+1, open, id)
		}
		t.Logf("PAY-5 day %d reconciliation pages %s's bill at %.4f past its charges", day+1, id, want)
		if closed, err := computemodel.ComputeProviderReviewClose(self.env, ctx, int16(code), at, "provider-credit-note",
			self.settings.RecordTextMaxByteCount, self.ledger.clock.Now()); err != nil || !closed {
			t.Fatalf("close the review: %t, %v", closed, err)
		}
	}
}

// The week's payments, steps, pages and signatures against what the recording asked for.
func (self *userPay5Treasury) checkWeek(ctx context.Context) {
	t := self.t
	t.Helper()
	engy, saygm, lium := computeservice.ComputeProviderIdEngy, computeservice.ComputeProviderIdSaygm, computeservice.ComputeProviderIdLium
	// One transfer a gamma provider, from what its account held to seven days of its forecast.
	if got := []int{len(self.paid[engy]), len(self.paid[saygm]), len(self.paid[lium])}; !slices.Equal(got, []int{1, 1, 2}) {
		t.Fatalf("the week paid engy, saygm and lium %v times", got)
	}
	for id, target := range map[computeservice.ComputeProviderId]int64{engy: 7 * computeLedgerCredit, saygm: 14 * computeLedgerCredit} {
		payment := self.paid[id][0]
		if want := target - payment.heldBefore; payment.AmountNanoUsd != want {
			t.Fatalf("%s's top-up was %d nano-USD, want %d", id, payment.AmountNanoUsd, want)
		}
	}
	// Lium's forecast is its trailing mean by then: 3 and 6 days of cost over 7.
	liumFirst := 14*(3*userPay5LiumCost/7) - (userPay5LiumOpening - 3*userPay5LiumCost)
	liumSecond := 14*(6*userPay5LiumCost/7) - (userPay5LiumOpening + liumFirst - 6*userPay5LiumCost)
	if got := []int64{self.paid[lium][0].AmountNanoUsd, self.paid[lium][1].AmountNanoUsd}; !slices.Equal(got, []int64{liumFirst, liumSecond}) {
		t.Fatalf("lium's payments were %v nano-USD, want %d and %d", got, liumFirst, liumSecond)
	}
	sitting := []computemodel.ComputeGammaOpKind{
		computemodel.ComputeGammaOpBuy, computemodel.ComputeGammaOpWithdrawal, computemodel.ComputeGammaOpMint, computemodel.ComputeGammaOpSpend,
	}
	// The closed venue refused the order, and nothing was ordered for a call nobody could read.
	closed, changed := self.refused[4], self.refused[5]
	if len(self.refused) != 2 || closed == nil || changed == nil || !slices.Equal(closed.Signed(), sitting[:1]) ||
		!slices.Equal(changed.Prepared(), sitting[:1]) || len(changed.Signed()) != 0 ||
		self.chain.Acted(computetest.FakeGammaFaultVenueClosed) != 1 || self.chain.Acted(computetest.FakeGammaFaultRuntimeChanged) == 0 {
		t.Fatalf("the closed venue and the changed call refused %v", self.refused)
	}
	// Two sittings filled the accounts before the week and two carried it. Every dollar wired to the venue left it.
	var wired, bought int64
	for _, wire := range self.chain.Venue().Wires() {
		wired += wire
	}
	for _, order := range self.chain.Venue().Orders() {
		bought += order.AmountNanoUsd
	}
	if held, taoRao := self.chain.Venue().Balances(); held != 0 || taoRao != 0 || wired != bought ||
		self.chain.CallCount("Mint") != 4 || self.chain.CallCount("Spend") != 4 || len(self.chain.Unscripted()) != 0 {
		t.Fatalf("the venue holds %d nano-USD and %d rao of %d wired and %d bought, after %d mints and %d spends", held, taoRao,
			wired, bought, self.chain.CallCount("Mint"), self.chain.CallCount("Spend"))
	}
	for _, id := range []computeservice.ComputeProviderId{engy, saygm} {
		payment := self.paid[id][0]
		ops, err := computemodel.ComputeGammaOpsOfPayment(self.env, ctx, payment.PaymentId)
		if err != nil {
			t.Fatal(err)
		}
		kinds := []computemodel.ComputeGammaOpKind{}
		for _, op := range ops {
			kinds = append(kinds, op.Kind)
		}
		slices.Sort(kinds)
		if want := slices.Sorted(slices.Values(sitting)); !slices.Equal(kinds, want) || !slices.Equal(payment.sitting.Signed(), sitting) {
			t.Fatalf("%s's sitting recorded %v and signed %v, want %v", id, kinds, payment.sitting.Signed(), want)
		}
	}
	// The store lists the payment nobody credited first, and it is the only one.
	payments, err := computemodel.ComputePaymentsSince(self.env, ctx, self.start, 10)
	if err != nil || len(payments) != 4 || payments[0].PaymentId != self.paid[lium][1].PaymentId {
		t.Fatalf("the recorded payments are %+v, %v", payments, err)
	}
	for i, payment := range payments {
		if payment.Credited() != (i != 0) || payment.RecordedBy != userPay5Operator {
			t.Fatalf("payment %d of the week is %+v", i, payment)
		}
	}
	page := func(id computeservice.ComputeProviderId) bool {
		return self.metrics.Value(computeservice.ComputeProviderBalancePageMetric, string(id)) == 1
	}
	if page(engy) || page(saygm) || !page(lium) {
		t.Fatalf("the week ends with engy paged %t, saygm %t and lium %t", page(engy), page(saygm), page(lium))
	}
	hours := func(from int, until int) (hours []int) {
		for hour := from; hour <= until; hour++ {
			hours = append(hours, hour)
		}
		return
	}
	last := self.hour - 1
	want := map[computeservice.ComputeProviderId][]int{
		// from the first check to the morning's sitting
		engy: hours(0, userPay5DeskHour),
		// from the check after the fourth day's usage, through the closed venue and the changed call
		saygm: hours(3*24+userPay5UsageHour+1, 6*24+userPay5DeskHour),
		// once as its forecast grows, then from the sixth day's usage on, the payment not credited
		lium: append(hours(3*24, 3*24+userPay5DeskHour), hours(5*24+userPay5UsageHour+1, last)...),
	}
	if !reflect.DeepEqual(self.pagedHours, want) {
		t.Fatalf("the balance check paged in the hours %v, want %v", self.pagedHours, want)
	}
	// Every signature on the chain was recorded, so the watch only ever paged the day it could not read.
	if standing, err := self.stop.Standing(ctx); err != nil || standing || len(self.alarms) != 1 ||
		self.alarms[computeservice.ComputeAlarmChainUnreadable] != 24 {
		t.Fatalf("the wallet watch left the stop standing %t with alarms %v, %v", standing, self.alarms, err)
	}
	self.checkMargin()
	if violations := self.metrics.Violations(); len(violations) != 0 {
		t.Fatalf("the treasury's metrics broke a rule: %v", violations)
	}
}

// The margin gauge holds the replayed week, a whole ISO week, by the fixture's own sums.
func (self *userPay5Treasury) checkMargin() {
	t := self.t
	t.Helper()
	for id, days := range self.costs {
		var cost, paid int64
		for _, amount := range days {
			cost += amount
		}
		for _, payment := range self.paid[id] {
			paid += payment.AmountNanoUsd
		}
		want := float64(cost-paid) / float64(cost)
		if margin := self.metrics.Value(computeservice.ComputeReconcileMarginMetric, string(id)); len(days) != userPay5DayCount ||
			math.Abs(margin-want) > 1e-9*max(1, math.Abs(want)) {
			t.Fatalf("%s's margin over %d days is %v, want %v", id, len(days), margin, want)
		}
	}
}
