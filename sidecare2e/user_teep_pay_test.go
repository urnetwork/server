//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-6: URnetwork's prepaid US-dollar account at a TEE provider. The treasury's hourly job reads it and asks for the
// transfer its band wants, an operator sends that on Base and records it, each day's charges are matched with the
// provider's usage records request by request, and a call the account cannot cover is refused.
//
// chutes plays the stand-in provider, since it is the one TEE seller the broker buys from, on its USDC fallback: the
// account's own numbers and the case's Also are one account. What a provider with an adapter of its own needs beside
// this, TestE2eUserTeep6OwnProvider names.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	// URnetwork's account at the provider and what the broker counts it in: a micro-USD, USDC's own unit.
	userTeepAccount = "test-usdc-deposit"
	userTeepUnit    = "test-micro-usd"
	// A dollar, in nano-USD, and the provider's recorded and forecast daily cost.
	userTeepDollar    = int64(1_000_000_000)
	userTeepDailyCost = 400 * userTeepDollar
	// What a call of userTeepUsage costs at the provider's price, a whole number of its micro-USD.
	userTeepCallCost = int64(14_000)
	// The rail's lead time.
	userTeepRailLead = 48 * time.Hour
	// What her device says of a call the provider's account cannot cover.
	userTeepShort = "the broker refused: capacity"
)

// The usage of a call that costs userTeepCallCost.
func userTeepUsage() *computetest.FakeInferenceUsage {
	return &computetest.FakeInferenceUsage{InputTokens: 1000, OutputTokens: 100}
}

// Scripts a plain answer that costs userTeepCallCost.
func (self *userTeeWorld) scriptPriced(texts ...string) {
	self.t.Helper()
	for _, text := range texts {
		self.scriptTurn(&computetest.FakeTeeTurn{Text: text, Usage: userTeepUsage()})
	}
}

// Prompts the agent once and requires answer from it, at userTeepCallCost.
func (self *userTeeAgent) requirePriced(ctx context.Context, text string, answer string) *userTeeTurn {
	world := self.person.world
	world.t.Helper()
	world.scriptPriced(answer)
	turn := self.prompt(ctx, text)
	if turn.failure != "" || turn.answer != answer || len(turn.attestations) == 0 {
		world.t.Fatalf("%s was not answered: %q, %q", self.agent.Name(), turn.answer, turn.failure)
	}
	return turn
}

// ur infer answers, at userTeepCallCost.
func (self *userTeePerson) requireInferPriced(ctx context.Context, answer string) {
	self.world.t.Helper()
	self.world.scriptPriced(answer)
	if output := self.ur(ctx, "infer", "--model="+userTeeModel, "Say it again."); !strings.Contains(output, answer) {
		self.world.t.Fatalf("ur infer printed %q, wanted %q", output, answer)
	}
}

// ur infer ends in capacity for the reason why, and no machine opens the sealed call: the broker had refused it, or the
// provider's door had.
func (self *userTeePerson) requireInferShort(ctx context.Context, what string, why string) {
	world := self.world
	world.t.Helper()
	calls := len(world.seller.service.Calls())
	output, err := runUserCliWithoutTty(self.cli.command(ctx, self.cli.executable, "infer", "--model="+userTeeModel, "File the harbor's lease."))
	if err == nil || !bytes.Contains(output, []byte(sidecar.InferErrorCapacity)) || !bytes.Contains(output, []byte(why)) {
		world.t.Fatalf("%s: ur infer printed %q, %v, wanted %q", what, output, err, why)
	}
	if next := len(world.seller.service.Calls()); next != calls {
		world.t.Fatalf("%s: a refused call reached a machine", what)
	}
}

// Sends text and requires a refusal for capacity that says why and when to ask again, most from now at the latest: the
// agent waits until then. Where its events begin, and how long it waits on her devices' clock.
func (self *userTeeAgent) requireWaiting(ctx context.Context, text string, why string, most time.Duration) (int, time.Duration) {
	t := self.person.world.t
	t.Helper()
	after := self.send(text)
	events := self.person.events.until(ctx, self.id, after, sidecar.HarnessEventAutoRetryStart, sidecar.HarnessEventAgentSettled)
	event := events[len(events)-1]
	if event.Type != sidecar.HarnessEventAutoRetryStart {
		t.Fatalf("%s settled where it had to wait: %q", self.agent.Name(), self.await(ctx, after).failure)
	}
	delayMs, failure := int64(0), ""
	event.Decode("delayMs", &delayMs)
	event.Decode("errorMessage", &failure)
	wait := time.Duration(delayMs) * time.Millisecond
	// the time given is counted from the refusal, of which her device's next steps take a moment
	if wait <= most/2 || most < wait || !strings.Contains(failure, string(sidecar.InferErrorCapacity)) || !strings.Contains(failure, why) {
		t.Fatalf("%s waits %s for %q, wanted at most %s for %q", self.agent.Name(), wait, failure, most, why)
	}
	return after, wait
}

// The pages a job raised, as its log words them.
type userTeepPages struct {
	sidecar.Logger
	stateLock sync.Mutex
	lines     []string
}

// See sidecar.Logger.
func (self *userTeepPages) Errorf(format string, args ...any) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.lines = append(self.lines, fmt.Sprintf(format, args...))
}

// Every page so far.
func (self *userTeepPages) all() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.lines)
}

// The treasury's desk: its jobs on a clock of their own, which passes days while a person's calls take seconds, the
// operator's USDC on Base and the provider's account it lands in.
type userTeepDesk struct {
	world     *userTeeWorld
	clock     *directFixtureClock
	authority *computetest.FakeTeeAuthority
	settings  *computeservice.ComputeDirectUsdSettings
	config    *computeservice.GammaTreasuryConfig
	account   *computetest.FakeProviderAccount
	base      *computetest.FakeBase
	treasury  computetest.FakeEvmAddress
	deposit   computetest.FakeEvmAddress
	stop      *computeservice.ComputeChainStop
	metrics   *sidecartest.FakeMetrics
	pages     *userTeepPages
	// The operation of each call the provider has billed, by the provider's own id of it.
	billedOpKeys map[string]sidecar.Id
	// The calls paid another way, which this account is never billed for, by the same id.
	elsewhere map[string]bool
}

// The path's settings: the account at the provider, over a rail that takes two days.
func userTeepDirectSettings() *computeservice.ComputeDirectUsdSettings {
	settings := computeservice.DefaultComputeDirectUsdSettings()
	settings.Provider, settings.AccountId, settings.RailLead = computeservice.ComputeProviderIdChutes, userTeepAccount, userTeepRailLead
	return settings
}

// A desk whose clock stands ahead of the world's, behind it for a negative one, the provider's account opening with
// openingNanoUsd, and compute_direct_topup installed as the taskworker installs it.
func newUserTeepDesk(t testing.TB, world *userTeeWorld, authority *computetest.FakeTeeAuthority, ahead time.Duration, openingNanoUsd int64) *userTeepDesk {
	t.Helper()
	db, err := world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	self := &userTeepDesk{
		world: world, clock: &directFixtureClock{}, authority: authority, settings: userTeepDirectSettings(),
		treasury: computetest.NewFakeEvmKey(userTeeSeed, "treasury").Address(),
		deposit:  computetest.NewFakeEvmKey(userTeeSeed, "the provider's deposit address").Address(),
		stop:     computeservice.NewComputeChainStop(db), metrics: sidecartest.NewFakeMetrics(nil),
		pages: &userTeepPages{Logger: sidecar.NewNoopLogger()}, billedOpKeys: map[string]sidecar.Id{},
	}
	self.clock.Advance(ahead)
	if self.config, err = computeservice.ParseGammaTreasuryConfig(fmt.Appendf(nil,
		"providers:\n  chutes:\n    method: manual\n    netuid: 64\n    floor_usd: %d\n", userTeepDailyCost/userTeepDollar), nil); err != nil {
		t.Fatal(err)
	}
	if self.account, err = computetest.NewFakeProviderAccount(&computetest.FakeProviderAccountArgs{
		Clock: self.clock, ProviderId: computeservice.ComputeProviderIdChutes, BalanceNanoUsd: openingNanoUsd,
	}); err != nil {
		t.Fatal(err)
	}
	if self.base, err = computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: self.clock, Seed: userTeeSeed}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(self.base.Close)
	// ten thousand dollars of USDC
	self.base.Fund(self.treasury, big.NewInt(10_000*userTeepDollar/1000))

	direct, err := computeservice.NewComputeDirectUsdTopUpJob(&computeservice.ComputeDirectUsdTopUpJobArgs{
		Env: world.env, Provider: self.account.Provider(), Payment: computeservice.ComputeProviderPayment{Method: computeservice.ComputeProviderPaymentApiKey},
		Forecast: self.forecast, Settings: self.settings, Clock: self.clock, Metrics: self.metrics, Log: self.pages,
	})
	if err != nil {
		t.Fatal(err)
	}
	usdc := computeservice.DefaultComputeChutesUsdcSettings()
	usdc.AccountId, usdc.UnitId = userTeepAccount, userTeepUnit
	fallback := &computeservice.ComputeChutesUsdcTopUpJob{
		Env: world.env, Clock: world.clock, Chutes: world.settings.Providers.Chutes, Config: self.config, Read: self.read,
		Installation: &computeservice.ComputeTeeInstallation{Account: usdc, Authority: authority},
		Deliver:      computeservice.NewComputeProviderBalanceGauges(self.metrics),
	}
	t.Cleanup(work.InstallComputeJobDeps(&work.ComputeJobDeps{DirectTopUpRun: func(ctx context.Context) error {
		return errors.Join(direct.Run(ctx), fallback.Run(ctx))
	}}))
	return self
}

// The provider's forecast, from the recorded charges and compute_gamma.yml's floor.
func (self *userTeepDesk) forecast(ctx context.Context, now time.Time) (*computeservice.ComputeTreasuryForecast, error) {
	forecasts, err := computeservice.ComputeTreasuryForecasts(self.world.env, ctx, self.config, nil, now, nil)
	return forecasts[computeservice.ComputeProviderIdChutes], err
}

// What the provider's API answers the fallback's hourly read: the same account, with the calls its balance shows.
func (self *userTeepDesk) read(ctx context.Context) (*computeservice.ComputeChutesUsdcReading, error) {
	balance, err := self.account.Balance(ctx)
	if err != nil {
		return nil, err
	}
	reading := &computeservice.ComputeChutesUsdcReading{
		AccountId: userTeepAccount, UnitId: userTeepUnit, At: self.world.clock.Now(), Units: int64(balance) / 1000, NanoUsdPerUnit: 1000,
	}
	for _, opKey := range self.billedOpKeys {
		reading.Reflected = append(reading.Reflected, operator.Id(opKey))
	}
	return reading, nil
}

// Records a week of charges at the provider that ended before the desk's day, userTeepDailyCost a day.
func (self *userTeepDesk) recordWeek(ctx context.Context) {
	t := self.world.t
	t.Helper()
	today := computemodel.ComputeUtcDay(self.clock.Now())
	days := []time.Time{}
	for back := range 7 {
		days = append(days, today.AddDate(0, 0, -1-back))
	}
	if err := computemodel.ComputeChargePartitionsEnsure(self.world.env, ctx, days); err != nil {
		t.Fatal(err)
	}
	db, err := self.world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(ctx, func(tx operator.DbTx) error {
		for _, day := range days {
			at := day.Add(12 * time.Hour)
			if _, err := tx.Exec(ctx, `
				INSERT INTO compute_charge (charge_id, network_id, kind, subject_ref, sidecar_id, provider, units,
					amount_nano_usd, cost_nano_usd, absorbed_nano_usd, start_time, end_time, settle_time)
				VALUES ($1, $2, $3, $4, $5, $6, '{}', $7, $7, 0, $8, $8, $8)
			`, operator.Id(sidecar.NewId()), operator.Id(sidecar.NewId()), int16(computemodel.ComputeChargeKindInference), operator.Id(sidecar.NewId()),
				operator.Id(sidecar.NewId()), int16(computeservice.ComputeProviderCodeChutes), userTeepDailyCost, at); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("record the week before: %v", err)
	}
	forecast, err := self.forecast(ctx, self.clock.Now())
	if err != nil || forecast == nil || forecast.DailyNanoUsd != userTeepDailyCost || forecast.TrailingDailyNanoUsd != userTeepDailyCost {
		t.Fatalf("the recorded week forecasts %+v, %v", forecast, err)
	}
}

// Bills the provider's account for the calls its machines served since the last time, each under the request id
// URnetwork gave the call.
func (self *userTeepDesk) bill(ctx context.Context) {
	t := self.world.t
	t.Helper()
	db, err := self.world.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	bound := self.authority.Bound()
	for _, record := range self.world.seller.service.Records().All() {
		if _, ok := self.billedOpKeys[record.ProviderRequestId]; ok || self.elsewhere[record.ProviderRequestId] {
			continue
		}
		index := slices.IndexFunc(bound, func(lookup computeservice.ComputeTeeLookup) bool {
			return bytes.Equal(lookup.NonceDigest[:], record.NonceDigest)
		})
		if index < 0 {
			t.Fatalf("the provider billed %s, which the broker never sent", record.ProviderRequestId)
		}
		opKey := bound[index].OpKey
		requestIds := []operator.Id{}
		if err := db.Db(ctx, func(conn operator.DbConn) error {
			requestIds = requestIds[:0]
			// booking moves an operation's row to the charge of the same id
			rows, err := conn.Query(ctx, `
				SELECT subject_ref FROM compute_op WHERE op_key = $1
				UNION SELECT subject_ref FROM compute_charge WHERE charge_id = $1`, operator.Id(opKey))
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var requestId operator.Id
				if err := rows.Scan(&requestId); err != nil {
					return err
				}
				requestIds = append(requestIds, requestId)
			}
			return rows.Err()
		}); err != nil || len(requestIds) != 1 {
			t.Fatalf("the ledger holds %d requests of operation %s: %v", len(requestIds), opKey, err)
		}
		billed := *record
		billed.RequestId = requestIds[0][:]
		self.account.Records().Add(&billed)
		self.billedOpKeys[record.ProviderRequestId] = opKey
	}
}

// Bills the account nanoUsd, whole micro-USD, for what the rest of URnetwork's customers used, days before the days the
// case reconciles.
func (self *userTeepDesk) spend(id string, nanoUsd int64) {
	requestId := sidecar.NewId()
	self.account.Records().Add(&computetest.FakeUsageRecord{
		ProviderRequestId: id, RequestId: requestId[:], ModelId: userTeeModelId, ChargeMicroUsd: nanoUsd / 1000,
		Started: self.world.clock.Now().Add(-6 * 24 * time.Hour),
	})
}

// What the account holds.
func (self *userTeepDesk) balance(ctx context.Context) int64 {
	self.world.t.Helper()
	balance, err := self.account.Balance(ctx)
	if err != nil {
		self.world.t.Fatal(err)
	}
	return int64(balance)
}

// One hour's compute_direct_topup, as the taskworker runs it: the pages it raised.
func (self *userTeepDesk) hour(ctx context.Context) []string {
	t := self.world.t
	t.Helper()
	self.bill(ctx)
	registered := work.RegisteredJob(work.ComputeJobDirectTopUp)
	if registered == nil {
		t.Fatal("the taskworker binds no compute_direct_topup")
	}
	before := len(self.pages.all())
	if next, err := registered.Run(ctx, nil); err != nil || next != nil {
		t.Fatalf("compute_direct_topup left %q, %v", next, err)
	}
	return self.pages.all()[before:]
}

// One hour that pages nothing.
func (self *userTeepDesk) requireQuiet(ctx context.Context, what string) {
	self.world.t.Helper()
	if pages := self.hour(ctx); len(pages) != 0 {
		self.world.t.Fatalf("%s, the hour paged %q", what, pages)
	}
}

// One hour that raises one page, of kind, which says each of texts.
func (self *userTeepDesk) requirePaged(ctx context.Context, what string, kind string, texts ...string) {
	self.world.t.Helper()
	before := self.raised(kind)
	self.requirePage(what, kind, before, self.hour(ctx), texts...)
}

// Holds that operations were paged once, by kind and with texts.
func (self *userTeepDesk) requirePage(what string, kind string, before float64, pages []string, texts ...string) {
	self.world.t.Helper()
	if len(pages) != 1 || self.raised(kind) != before+1 {
		self.world.t.Fatalf("%s paged %q, wanted one page of %s", what, pages, kind)
	}
	for _, text := range texts {
		if !strings.Contains(pages[0], text) {
			self.world.t.Fatalf("%s paged %q, wanted it to say %q", what, pages[0], text)
		}
	}
}

// How often an alarm of kind was raised.
func (self *userTeepDesk) raised(kind string) float64 {
	return self.metrics.Value("urnetwork_compute_alarms_total", kind)
}

// The operator sends nanoUsd of USDC from the treasury's account to the provider's deposit address and records it. The
// chain stop is asked first, as for every payment.
func (self *userTeepDesk) send(ctx context.Context, nanoUsd int64) (*computemodel.ComputePayment, error) {
	if err := computeservice.GammaCheckPayment(ctx, self.stop); err != nil {
		return nil, err
	}
	receipt, err := self.base.Transfer(self.treasury, self.deposit, big.NewInt(nanoUsd/1000))
	if err != nil || !receipt.Status {
		return nil, fmt.Errorf("the transfer on Base: %+v, %w", receipt, err)
	}
	now := self.clock.Now()
	payment := &computemodel.ComputePayment{
		PaymentId: operator.Id(sidecar.NewId()), Provider: int16(computeservice.ComputeProviderCodeChutes), Method: computemodel.ComputePaymentMethodUsdc,
		AmountNanoUsd: nanoUsd, Reference: hex.EncodeToString(receipt.TxHash[:]), RecordedBy: "operator-one", Reason: "the account's top-up page",
		PaidTime: now, RecordTime: now,
	}
	if _, err := self.account.Send(payment.Reference, nanoUsd); err != nil {
		return nil, err
	}
	if wrote, err := computemodel.ComputePaymentInsert(self.world.env, ctx, payment, self.settings.RecordTextMaxByteCount); err != nil || !wrote {
		return nil, fmt.Errorf("record the transfer: %t, %w", wrote, err)
	}
	return payment, nil
}

// send, which must pass, with the USDC moved to the deposit address alone.
func (self *userTeepDesk) requireSent(ctx context.Context, nanoUsd int64) *computemodel.ComputePayment {
	t := self.world.t
	t.Helper()
	from, to := self.base.UsdcBalance(self.treasury).Int64(), self.base.UsdcBalance(self.deposit).Int64()
	payment, err := self.send(ctx, nanoUsd)
	if err != nil {
		t.Fatal(err)
	}
	nextFrom, nextTo := self.base.UsdcBalance(self.treasury).Int64(), self.base.UsdcBalance(self.deposit).Int64()
	if from-nextFrom != nanoUsd/1000 || nextTo-to != nanoUsd/1000 {
		t.Fatalf("the transfer moved the treasury from %d to %d and the deposit from %d to %d micro-USD", from, nextFrom, to, nextTo)
	}
	return payment
}

// The operator marks payment credited, once the provider's account shows the whole of it.
func (self *userTeepDesk) requireCredited(ctx context.Context, payment *computemodel.ComputePayment) {
	t := self.world.t
	t.Helper()
	credited, err := self.account.Credited(payment.Reference)
	if err != nil || credited != payment.AmountNanoUsd {
		t.Fatalf("the account credited %d of %d nano-USD: %v", credited, payment.AmountNanoUsd, err)
	}
	if marked, err := computemodel.ComputePaymentCredit(self.world.env, ctx, payment.PaymentId, credited, self.clock.Now()); err != nil || !marked {
		t.Fatalf("mark the transfer credited: %t, %v", marked, err)
	}
}

// compute_reconcile's direct step for each UTC day the case's calls ran on, over the provider's own bill: what the days
// came to together, and the pages raised.
func (self *userTeepDesk) reconcile(ctx context.Context) (*computeservice.ComputeDirectUsdReconcileResult, []string) {
	t := self.world.t
	t.Helper()
	job, err := computeservice.NewComputeDirectUsdReconcileDay(&computeservice.ComputeDirectUsdReconcileArgs{
		Env: self.world.env, Usage: self.account, Settings: self.settings, Clock: self.clock, Metrics: self.metrics, Log: self.pages,
	})
	if err != nil {
		t.Fatal(err)
	}
	before := len(self.pages.all())
	total := &computeservice.ComputeDirectUsdReconcileResult{Balanced: true}
	last := computemodel.ComputeUtcDay(self.world.clock.Now())
	for day := computemodel.ComputeUtcDay(self.world.started); !last.Before(day); day = day.AddDate(0, 0, 1) {
		result, err := job.Run(ctx, day)
		if err != nil || !result.Configured {
			t.Fatalf("reconcile %s: %+v, %v", day.Format(time.DateOnly), result, err)
		}
		total.ChargeCount += result.ChargeCount
		total.ChargedCostNanoUsd += result.ChargedCostNanoUsd
		total.BilledNanoUsd += result.BilledNanoUsd
		total.MatchedCount += result.MatchedCount
		total.MismatchedRequestIds = append(total.MismatchedRequestIds, result.MismatchedRequestIds...)
		total.DuplicateRequestIds = append(total.DuplicateRequestIds, result.DuplicateRequestIds...)
		total.MissingRequestIds = append(total.MissingRequestIds, result.MissingRequestIds...)
		total.UnchargedRequestIds = append(total.UnchargedRequestIds, result.UnchargedRequestIds...)
		total.Balanced = total.Balanced && result.Balanced
		total.Review, total.ReviewOpened = total.Review || result.Review, total.ReviewOpened || result.ReviewOpened
	}
	return total, self.pages.all()[before:]
}

// No gamma was bought, minted or spent for the provider, and no payment to it was made in gamma.
func (self *userTeepDesk) requireNoGamma(ctx context.Context) {
	t := self.world.t
	t.Helper()
	ops, err := computemodel.ComputeGammaOpsSince(self.world.env, ctx, time.Unix(0, 0), 10)
	if err != nil || len(ops) != 0 {
		t.Fatalf("the treasury recorded %d gamma operations: %v", len(ops), err)
	}
	payments, err := computemodel.ComputePaymentsSince(self.world.env, ctx, time.Unix(0, 0), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, payment := range payments {
		if payment.Method != computemodel.ComputePaymentMethodUsdc {
			t.Fatalf("the treasury recorded a payment by method %d", payment.Method)
		}
	}
}

// The provider was sent URnetwork's own account with every call, hotkey's or its API key's for none, and nothing beside
// the sealed request that names the person: her words may, and only the TEE reads them.
func (self *userTeeWorld) requireAccountAlone(hotkey string, people ...*userTeePerson) {
	self.t.Helper()
	calls := self.seller.service.Calls()
	if len(calls) == 0 {
		self.t.Fatal("the provider was sent no call")
	}
	for _, call := range calls {
		if call.Hotkey != hotkey {
			self.t.Fatalf("the provider saw %q pay for a call, wanted URnetwork's account %q", call.Hotkey, hotkey)
		}
		request := map[string]json.RawMessage{}
		if err := json.Unmarshal(call.Body, &request); err != nil {
			self.t.Fatal(err)
		}
		for _, field := range []string{"user", "metadata", "safety_identifier"} {
			if value, ok := request[field]; ok {
				self.t.Fatalf("a call names its caller to the provider as %s %s", field, value)
			}
		}
		sent := append([]byte{}, call.Envelope...)
		for name, values := range call.Header() {
			sent = append(sent, name+": "+strings.Join(values, ", ")+"\n"...)
		}
		for _, person := range people {
			identity := person.device.Sidecar().Identity()
			for what, needle := range map[string]string{
				"name": person.name, "network": identity.NetworkId.String(), "device": identity.SidecarId.String(),
			} {
				if bytes.Contains(sent, []byte(needle)) {
					self.t.Fatalf("a call names the person's %s to the provider", what)
				}
			}
		}
	}
}

// See INTEGRATION.md, TEEP-6.
func runUserTeep6(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	args := userTeepArgs(&userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true},
		answer, "It is long.", "The lease waited.", "After the stop.")
	broker := args.Broker
	args.Broker = func(settings *computeservice.ComputeEngineSettings) {
		broker(settings)
		settings.Providers.Payments[computeservice.ComputeProviderIdChutes] = &computeservice.ComputeProviderPayment{Method: computeservice.ComputeProviderPaymentApiKey}
	}
	var authority *computetest.FakeTeeAuthority
	args.Deps = func(world *userTeeWorld, deps *computeservice.ComputeEngineDeps) {
		if authority == nil {
			var err error
			if authority, err = computetest.NewFakeTeeAuthority(&computetest.FakeTeeAuthorityArgs{
				Service: world.seller.service, AccountId: userTeepAccount, UnitId: userTeepUnit,
			}); err != nil {
				world.t.Error(err)
				return
			}
		}
		deps.Tee.Account.AccountId, deps.Tee.Account.UnitId, deps.Tee.Authority = userTeepAccount, userTeepUnit, authority
		deps.DirectUsd = &computeservice.ComputeDirectUsdInstallation{Settings: userTeepDirectSettings()}
	}
	runUserTeeCaseOf(t, "TEEP-6", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		service := world.seller.service
		dana := world.addPerson(ctx, "user-teep-6-dana")
		// her call to the other seller leaves by an exit of her network and reaches its host before it asks the broker
		exit := &directFixtureEgress{provider: world.provider, exitId: sidecar.NewId()}
		if err := dana.running.InstallServiceEgressForTest(exit, world.provider.RootCAs()); err != nil {
			t.Fatal(err)
		}
		quote, err := authority.Quote(ctx, userTeeModelId, 0)
		if err != nil {
			t.Fatal(err)
		}
		hold := quote.ReserveUnits * quote.NanoUsdPerUnit

		// Step 1: two days and six hours ago the account stood at the band's floor. A cent under it, the hour asks for the
		// transfer that raises it to the target; once the operator recorded it, no hour asks again, and it lands.
		desk := newUserTeepDesk(t, world, authority, -54*time.Hour, 1400*userTeepDollar)
		desk.recordWeek(ctx)
		desk.requireQuiet(ctx, "with the account at $1,400")
		desk.spend("the-others-first-cent", userTeepDollar/100)
		desk.requirePaged(ctx, "with the account a cent under $1,400", computeservice.ComputeAlarmDirectUsdTopUp,
			"holds $1,399.99, under its alert floor of $1,400.00", "send $600.01 by the rail", "raising it to $2,000.00")
		payment := desk.requireSent(ctx, 600*userTeepDollar+userTeepDollar/100)
		desk.requireQuiet(ctx, "with the transfer on its way")
		desk.clock.Advance(userTeepRailLead)
		desk.requireCredited(ctx, payment)
		if balance := desk.balance(ctx); balance != 2000*userTeepDollar {
			t.Fatalf("the transfer raised the account to %d nano-USD", balance)
		}
		desk.clock.Advance(54*time.Hour - userTeepRailLead)
		desk.requireQuiet(ctx, "with the account at $2,000")
		world.reached("the first transfer")

		// Step 2: her calls, each under one of the provider's records, and the day within 1%.
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requirePriced(ctx, prompt, answer)
		dana.requireInferPriced(ctx, "At nine.")
		world.requireLedger(ctx, directFixtureFunding, dana)
		if booked := world.bookNetworks(ctx, dana.device.Sidecar().Identity().NetworkId); booked != 2 {
			t.Fatalf("her two calls were booked as %d charges", booked)
		}
		desk.bill(ctx)
		desk.clock.Advance(49 * time.Hour)
		day, pages := desk.reconcile(ctx)
		if day.ChargeCount != 2 || day.MatchedCount != 2 || !day.Balanced || day.Review || len(pages) != 0 ||
			day.ChargedCostNanoUsd != 2*userTeepCallCost || day.BilledNanoUsd != 2*userTeepCallCost {
			t.Fatalf("her two calls reconciled as %+v and paged %q", day, pages)
		}
		desk.requireNoGamma(ctx)
		world.reached("the reconciled day")
		world.cutAt(ctx, 0, 2, dana)

		// Step 3: a request the provider bills that nobody was charged for opens one review of its day, and a charged call
		// it has no record of pages.
		served := desk.account.Records().All()
		stray := *served[len(served)-1]
		strayId := sidecar.NewId()
		stray.ProviderRequestId, stray.RequestId = "never-charged", strayId[:]
		desk.account.Records().Add(&stray)
		before := desk.raised(computeservice.ComputeAlarmDirectUsdReview)
		day, pages = desk.reconcile(ctx)
		if !day.ReviewOpened || day.MatchedCount != 2 || !slices.Equal(day.UnchargedRequestIds, []operator.Id{operator.Id(strayId)}) {
			t.Fatalf("a request never charged reconciled as %+v", day)
		}
		desk.requirePage("a request never charged", computeservice.ComputeAlarmDirectUsdReview, before, pages, "1 billed never charged")
		if day, pages = desk.reconcile(ctx); !day.Review || day.ReviewOpened || len(pages) != 0 {
			t.Fatalf("the day's second read opened another review: %+v, %q", day, pages)
		}
		desk.account.Records().Drop(stray.ProviderRequestId)
		lost := served[len(served)-1]
		desk.account.Records().Drop(lost.ProviderRequestId)
		before = desk.raised(computeservice.ComputeAlarmDirectUsdUsageMissing)
		day, pages = desk.reconcile(ctx)
		if day.MatchedCount != 1 || len(day.MissingRequestIds) != 1 || !bytes.Equal(day.MissingRequestIds[0][:], lost.RequestId) {
			t.Fatalf("a charge with no usage record reconciled as %+v", day)
		}
		desk.requirePage("a charge with no usage record", computeservice.ComputeAlarmDirectUsdUsageMissing, before, pages, "1 charged requests of")
		desk.account.Records().Add(lost)
		world.reached("the mismatches")

		// Step 4: the week's use drains the account to one call's hold, and the transfer is a day late. The call that took
		// the hold finishes; a new one is refused, and her other agent waits until the time the broker gave it.
		desk.spend("the-others-week", desk.balance(ctx)-hold-5_000)
		desk.requirePaged(ctx, "with the account drained", computeservice.ComputeAlarmDirectUsdTopUp, "send $1,999.99 by the rail")
		payment = desk.requireSent(ctx, 2000*userTeepDollar)
		if err := desk.account.Delay(payment.Reference, 24*time.Hour); err != nil {
			t.Fatal(err)
		}
		desk.clock.Advance(userTeepRailLead)
		desk.requireQuiet(ctx, "with the transfer late")
		stall := computetest.NewScriptedStall(0)
		defer stall.Release()
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "It is long.", Usage: userTeepUsage(), Stall: stall})
		running := agent.send("Read the lease to me.")
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("no machine opened the running call: %v", ctx.Err())
		}
		dana.requireInferShort(ctx, "with one call's hold on the account", userTeepShort)
		stall.Release()
		if turn := agent.await(ctx, running); turn.failure != "" || turn.answer != "It is long." {
			t.Fatalf("the running call ended with %q, %q", turn.answer, turn.failure)
		}
		dana.requireInferShort(ctx, "with less than a hold on the account", userTeepShort)
		waiting := dana.newAgent("lease", userTeeModel, sidecar.HarnessHedgeOff)
		after, wait := waiting.requireWaiting(ctx, "File the harbor's lease.", userTeepShort, 30*time.Second)
		desk.clock.Advance(24 * time.Hour)
		desk.requireCredited(ctx, payment)
		desk.requireQuiet(ctx, "with the late transfer credited")
		world.scriptPriced("The lease waited.")
		world.seller.clock.Advance(wait)
		if turn := waiting.await(ctx, after); turn.failure != "" || turn.answer != "The lease waited." {
			t.Fatalf("the waiting agent ended with %q, %q", turn.answer, turn.failure)
		}
		dana.requireInferPriced(ctx, "Served again.")
		world.reached("the late transfer")
		world.cutAt(ctx, 1, 2, dana)

		// Step 5: the chain stop pauses this provider's calls as every paid model's, and the operator's transfers with
		// them, until two operators clear it.
		// the app shows her what the other seller sees before it takes her word
		if shown, err := dana.app.Disclosures(); err != nil || !strings.Contains(shown, strconv.Quote(directFixtureDisclosure)) {
			t.Fatalf("the app's disclosures do not hold %s: %v", directFixtureDisclosure, err)
		}
		if err := dana.app.AckDisclosure(directFixtureDisclosure); err != nil {
			t.Fatal(err)
		}
		incident, err := desk.stop.Set(ctx, "operator-one", "a synthetic incident")
		if err != nil || incident == nil {
			t.Fatalf("raise the chain stop: %+v, %v", incident, err)
		}
		for _, model := range []string{userTeeModel, directFixtureModel} {
			dana.requireInferRefused(ctx, model, sidecar.InferErrorPaused, "Paid models are paused")
		}
		held := desk.base.UsdcBalance(desk.treasury)
		if _, err := desk.send(ctx, userTeepDollar); !errors.Is(err, computeservice.ErrGammaPaymentPaused) || desk.base.UsdcBalance(desk.treasury).Cmp(held) != 0 {
			t.Fatalf("a transfer went out under the stop: %v", err)
		}
		clearUserPayIncident(ctx, t, desk.stop, incident)
		agent.requirePriced(ctx, "Is it open again?", "After the stop.")
		world.reached("the cleared stop")

		// Also: a transfer two days past the rail's time pauses the account and raises the agreement's notice clause.
		world.requireLedger(ctx, directFixtureFunding, dana)
		desk.bill(ctx)
		desk.spend("the-others-later-week", desk.balance(ctx)-1300*userTeepDollar)
		desk.requirePaged(ctx, "with the account at $1,300", computeservice.ComputeAlarmDirectUsdTopUp, "send $700.00 by the rail")
		payment = desk.requireSent(ctx, 700*userTeepDollar)
		if err := desk.account.Withhold(payment.Reference); err != nil {
			t.Fatal(err)
		}
		desk.clock.Advance(userTeepRailLead + 47*time.Hour)
		desk.requireQuiet(ctx, "an hour before the wait ends")
		desk.clock.Advance(time.Hour)
		desk.requirePaged(ctx, "two days past the rail's time", computeservice.ComputeAlarmDirectUsdUncredited,
			"its calls are paused: raise the agreement's notice clause", sidecar.Id(payment.PaymentId).String())
		account, err := world.engine.DirectUsdAccount()
		if err != nil {
			t.Fatal(err)
		}
		if refusal := account.Admit(ctx, operator.Id(sidecar.NewId()), hold); refusal == nil || refusal.Code != computeservice.ComputeRefusalCapacity ||
			refusal.Reason != computeservice.ComputeDirectUsdCapacityPaused || refusal.RetryAfter != desk.settings.PausedRetryAfter {
			t.Fatalf("the paused account admitted a call: %+v", refusal)
		}

		desk.requireNoGamma(ctx)
		if remaining := service.Remaining(); remaining != 0 {
			t.Fatalf("%d scripted answers were never asked for", remaining)
		}
		world.requireAccountAlone("", dana)
		status := userReviewJson[sidecar.ComputeBalance](t, dana.ur(ctx, "compute", "status", "--json"), nil)
		if spent := directFixtureFunding - status.BalanceNanoUsd; spent != int64(len(desk.billedOpKeys))*userTeepCallCost {
			t.Fatalf("ur compute status shows %d nano-USD spent on %d calls", spent, len(desk.billedOpKeys))
		}
		// the broker's recovery comes round to the calls it refused
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-6 prompt": "Juniper canary", "TEEP-6 answer": "Maple canary"})
	})
}

// What a provider that is paid directly and is not Chutes still lacks, which keeps an unpaid account's pause from a
// person's calls too.
const userTeepOwnProviderWait = "not run: no TEE provider but Chutes can be bought from. Partner P's adapter is deferred (QD-1836) and its " +
	"agreement names no rail, account or usage lookup yet (K-108), so the relay admits Chutes' account alone " +
	"(computeservice/broker_tee_routes.go), no path of a call asks ComputeEngine.DirectUsdAccount, compute_reconcile runs no " +
	"ComputeDirectUsdReconcileDay step and no host installs a usage source. TestE2eUserTeep6 drives the job, the reconciliation " +
	"and the account's own refusal over Chutes' account"

// TEEP-6 at a provider of its own: a pause for an uncredited top-up reaching the person's calls.
func TestE2eUserTeep6OwnProvider(t *testing.T) {
	t.Skip(userTeepOwnProviderWait)
}
