//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEEP-11: Chutes joins once its gate passes, paid in gamma with no agreement. The broker holds a spending hotkey and
// no API key, its account is the one Chutes' service on the chain keeps for that hotkey, and the treasury's operator
// tops it up through the venue, the mint and the spend. The deployment's authority answers the gate's checks: the
// account's stands failed until a finalized spend credits the hotkey.
//
// The spec's mint and spend jobs were never built, by decision (QD-1636, QD-1637, QD-1776, QD-1920, QD-2020): the
// broker reads the balance as it starts and each hour, pages under three days of forecast, and an operator raises it to
// seven. The hour runs on the machine's own time, so a restart stands for the next hour's read here.
package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"

	"github.com/urnetwork/server/core"
)

const (
	// The forecast's floor at Chutes, in dollars a day: the test spend is under the page's three days of it, and the
	// operator's target is seven.
	userTeepGammaFloor = 2
	// The gate's test spend.
	userTeepTestSpend = 5 * userTeepDollar
	// What the venue, the chain's fee and the pool may take of a top-up, in basis points.
	userTeepTopupLoss = 30
	// How Chutes' own refusal of an account that is empty reads on her device: the broker tells a status about
	// URnetwork's account there as a 502, since she can do nothing about it and every machine there charges that account.
	userTeepUnpaid = "the provider is at capacity: 502"
	// How her device says that the evidence endpoint answers no more reads for now.
	userTeepEvidenceRate = "the device's TEE evidence reads are past their rate"
	// How her device refuses a model that no catalog of hers lists.
	userTeepUnlisted = "the model does not resolve in the catalog"
	// What ur infer says of the same model, which asks the catalog for it by name.
	userTeepUnlistedInfer = "no such model in the catalog"
)

// Chutes' account paid in gamma: the configuration the broker runs under, the operator's venue and chain, and Chutes'
// service there, whose accounts its balance endpoint and its 402 read.
type userTeepTreasury struct {
	world *userTeeWorld
	// The chain's and the operator's, which passes the days a bill takes to close.
	clock     *directFixtureClock
	payer     *computetest.FakeBtauthSigner
	settings  *computeservice.GammaTreasurySettings
	config    *computeservice.GammaTreasuryConfig
	triple    *computeservice.GammaProviderTriple
	chain     *computetest.FakeGammaChain
	service   *computetest.FakeGammaService
	stop      *computeservice.ComputeChainStop
	authority *computetest.FakeTeeAuthority
	// The authority of the dollar account; nil while the configuration pays in gamma.
	usdc *computetest.FakeTeeAuthority
	// How far behind the broker's clock the chain and the operator's payments run, so an old payment is there at once.
	behind time.Duration
}

// A laptop that is awake renews its claim on a run every few seconds, and these cases pass minutes in one step.
func userTeepLongClaim(settings *sidecar.HarnessSettings) {
	settings.SessionClaimDuration, settings.SessionClaimMaxDuration = time.Hour, time.Hour
}

// A world whose broker pays Chutes in gamma, and whose gate has not passed.
func (self *userTeepTreasury) args(t testing.TB, says ...string) *userTeeWorldArgs {
	t.Helper()
	origin, err := url.Parse(sidecar.DefaultAttestSettings().ChutesEvidenceUrl)
	if err != nil {
		t.Fatal(err)
	}
	args := userTeepRotaArgs(t, &userTeeWorldArgs{
		Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true, Ungated: true, GammaHost: origin.Hostname(),
	}, says...)
	args.Deps, args.Harness = self.install, userTeepLongClaim
	return args
}

// Opens the hotkey's account, the chain and the service, once a world runs.
func (self *userTeepTreasury) open(world *userTeeWorld) error {
	self.world, self.clock, self.settings = world, &directFixtureClock{}, computeservice.DefaultGammaTreasurySettings()
	self.clock.Advance(-self.behind)
	provider := world.seller.provider
	self.payer = computetest.NewFakeBtauthSigner(userTeeSeed, "chutes spending hotkey")
	provider.Trust(self.payer)
	var err error
	if self.config, err = computeservice.ParseGammaTreasuryConfig(fmt.Appendf(nil, `mint_coldkey: %s
providers:
  chutes:
    method: gamma
    netuid: 64
    service_hotkey: %s
    api_key_hotkey: %s
    floor_usd: %d
`, computetest.NewFakeBtauthSigner(userTeeSeed, "mint coldkey").Hotkey(), provider.ReceiverHotkey(), self.payer.Hotkey(), userTeepGammaFloor), self.settings); err != nil {
		return err
	}
	if self.triple, err = self.config.Triple(computeservice.ComputeProviderIdChutes); err != nil {
		return err
	}
	chainSettings := computetest.DefaultFakeGammaChainSettings()
	// The case's account holds dollars where a deployment's holds thousands, so the chain's flat fee is a hundredth of its
	// own.
	chainSettings.FeeRao /= 100
	if self.chain, err = computetest.NewFakeGammaChain(chainSettings, self.clock); err != nil {
		return err
	}
	if err := self.chain.Configure(self.config); err != nil {
		return err
	}
	self.service = self.chain.Service(self.triple.Netuid, self.triple.ServiceHotkey)
	self.service.Mirror(provider)
	if self.authority, err = computetest.NewFakeTeeAuthority(&computetest.FakeTeeAuthorityArgs{
		Service: world.seller.service, AccountId: self.payer.Hotkey(), UnitId: computeservice.ComputeChutesGammaUnit,
	}); err != nil {
		return err
	}
	self.authority.SetAccountPassed(false)
	self.service.OnCredited(func(credit *computetest.FakeGammaCredit) {
		if credit.Hotkey == self.triple.ApiKeyHotkey {
			self.authority.SetAccountPassed(true)
		}
	})
	db, err := world.env.Db()
	if err != nil {
		return err
	}
	self.stop = computeservice.NewComputeChainStop(db)
	return nil
}

// What the configuration gives the broker at each of its starts: the gamma account and its hotkey with no API key to
// fall back on, or the dollar account with the key.
func (self *userTeepTreasury) install(world *userTeeWorld, deps *computeservice.ComputeEngineDeps) {
	if self.world == nil {
		if err := self.open(world); err != nil {
			world.t.Errorf("open the treasury: %v", err)
			return
		}
	}
	chutes := world.settings.Providers.Chutes
	if self.usdc != nil {
		chutes.Gamma, chutes.UsdcFallback = nil, true
		deps.Tee.Account.AccountId, deps.Tee.Account.UnitId, deps.Tee.Authority = userTeepAccount, userTeepUnit, self.usdc
		return
	}
	chutes.Gamma, chutes.UsdcFallback = self.config, false
	deps.Tee.Account.AccountId, deps.Tee.Account.UnitId = self.payer.Hotkey(), computeservice.ComputeChutesGammaUnit
	deps.Tee.Authority = self.authority
	hotkeys, err := newTeeWorldHotkeys(deps, self.payer, self.config, world.clock)
	if err != nil {
		world.t.Errorf("the block's signer of Chutes' hotkey: %v", err)
		return
	}
	deps.HotkeySigner = hotkeys
	// the charges and the providers' ledger, which the hourly read of the balance needs
	deps.GroupLinked = func(group computeservice.ComputeMigrationGroup) bool {
		return group == computeservice.ComputeMigrationGroupC1 || group == computeservice.ComputeMigrationGroupC2
	}
	file := deps.SecretFile
	deps.SecretFile = func(name string) ([]byte, error) {
		contents, err := file(name)
		if name == computeservice.ComputeProvidersSecretFileName {
			contents, _, _ = bytes.Cut(contents, []byte("chutes:\n"))
		}
		return contents, err
	}
}

// Lets the one-use nonces of every admission fetched ahead lapse, before the configuration moves the account. The broker
// holds an admission to the account it was prepared under and answers one of another account with nothing, which a
// device cannot tell from an answer that does not open: a call within the nonces' life of the move ends tee_unverified.
func (self *userTeepTreasury) passNonces() {
	self.pass(self.world.seller.service.Settings().NonceLifetime)
}

// Passes duration for the broker, the provider and her devices alike: a provider paid in gamma takes a request the broker
// signed for ten seconds. The broker's clock goes first, so whoever the time wakes finds it moved.
func (self *userTeepTreasury) pass(duration time.Duration) {
	self.world.clock.Advance(duration)
	self.world.seller.clock.Advance(duration)
}

// Starts the broker again under what install gives it now, which is no fault of the case's chaos.
func (self *userTeepTreasury) restart(ctx context.Context, people ...*userTeePerson) {
	self.world.t.Helper()
	self.world.cut(ctx, people...)
	self.world.faults -= 1
}

// restart, then waits until the broker has read what Chutes' balance endpoint answers now and pages for it, or not.
func (self *userTeepTreasury) restartAndRead(ctx context.Context, paged bool, people ...*userTeePerson) {
	t := self.world.t
	t.Helper()
	// the store keeps microseconds
	from := self.world.clock.Now().Truncate(time.Microsecond)
	self.restart(ctx, people...)
	units, page := self.world.seller.provider.Balance(self.payer.Hotkey())*1000, 0.0
	if paged {
		page = 1
	}
	awaitPassiveVaultT3(t, ctx, fmt.Sprintf("the broker's read of %d nano-gamma at Chutes, paging %t", units, paged), func(ctx context.Context) (bool, error) {
		read, readTime, err := self.observed(ctx)
		if err != nil || readTime.Before(from) || read != units {
			return false, err
		}
		standing, err := userTeepGauge(computeservice.ComputeProviderBalancePageMetric, userTeeSlug)
		return standing == page, err
	})
	reads := self.world.seller.service.GammaReads()
	index := slices.IndexFunc(reads, func(read *computetest.FakeTeeGammaRead) bool {
		return read.Hotkey == self.payer.Hotkey() && read.Err == nil && read.BalanceMicroUsd*1000 == units
	})
	if index < 0 {
		t.Fatalf("Chutes' balance endpoint never answered %d nano-gamma to the hotkey", units)
	}
}

// The account as the broker last observed it: its units, and when it read them, the zero time for never.
func (self *userTeepTreasury) observed(ctx context.Context) (int64, time.Time, error) {
	units, readTime := int64(0), time.Time{}
	db, err := self.world.env.Db()
	if err != nil {
		return 0, readTime, err
	}
	err = db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `
			SELECT coalesce(balance_units, 0), balance_read_time
			FROM compute_usdc_account WHERE account_id = $1 AND unit_id = $2`, self.payer.Hotkey(), computeservice.ComputeChutesGammaUnit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var read *time.Time
			if err := rows.Scan(&units, &read); err != nil {
				return err
			}
			if read != nil {
				readTime = *read
			}
		}
		return rows.Err()
	})
	return units, readTime, err
}

// What the gauge name of this process stands at for provider, -1 where nothing set it.
func userTeepGauge(name string, provider string) (float64, error) {
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		return 0, err
	}
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "provider" && label.GetValue() == provider {
					return metric.GetGauge().GetValue(), nil
				}
			}
		}
	}
	return -1, nil
}

// One sitting of the operator's, as `sidecarctl compute treasury topup` runs it, which this binary cannot link: the
// venue is wired what it lacks, each step is recorded as it completes, and the spend is the payment's reference.
func (self *userTeepTreasury) topup(ctx context.Context, nanoUsd int64) (*computemodel.ComputePayment, error) {
	if err := computeservice.GammaCheckPayment(ctx, self.stop); err != nil {
		return nil, err
	}
	if held, _ := self.chain.Venue().Balances(); held < nanoUsd {
		if err := self.chain.Venue().Wire(nanoUsd - held); err != nil {
			return nil, err
		}
	}
	self.chain.CatchUp()
	payment := &computemodel.ComputePayment{
		PaymentId: operator.Id(sidecar.NewId()), Provider: int16(computeservice.ComputeProviderCodeChutes), Method: computemodel.ComputePaymentMethodGamma,
		RecordedBy: "operator-one", Reason: "the account's balance page",
	}
	sitting := self.chain.NewSitting(sidecar.Id(payment.PaymentId), nil)
	err := computeservice.GammaOperatorTopup(ctx, self.stop, self.config, self.settings, computeservice.ComputeProviderIdChutes, nanoUsd, sitting.Prepare,
		func(op *computemodel.ComputeGammaOp) error {
			if err := computemodel.ComputeGammaOpInsert(self.world.env, ctx, op, self.settings.RecordTextMaxByteCount); err != nil {
				return err
			}
			switch op.Kind {
			case computemodel.ComputeGammaOpBuy:
				payment.AmountNanoUsd = *op.AmountNanoUsd
			case computemodel.ComputeGammaOpSpend:
				payment.Reference = hex.EncodeToString(op.ExtrinsicHash)
				payment.PaidTime = self.clock.Now()
				payment.RecordTime = payment.PaidTime
				wrote, err := computemodel.ComputePaymentInsert(self.world.env, ctx, payment, self.settings.RecordTextMaxByteCount)
				if err != nil || !wrote {
					return fmt.Errorf("record the payment: %t, %w", wrote, err)
				}
			}
			return nil
		})
	return payment, err
}

// topup, which Chutes credits to the hotkey, less what the venue and the chain take, and the operator marks credited.
func (self *userTeepTreasury) requireTopup(ctx context.Context, nanoUsd int64) *computemodel.ComputePayment {
	t := self.world.t
	t.Helper()
	before := self.service.Balance(self.triple.ApiKeyHotkey)
	payment, err := self.topup(ctx, nanoUsd)
	if err != nil {
		t.Fatalf("the operator's top-up: %v", err)
	}
	credited := self.service.Balance(self.triple.ApiKeyHotkey) - before
	if credited < payment.AmountNanoUsd-payment.AmountNanoUsd*userTeepTopupLoss/10_000 || payment.AmountNanoUsd < credited {
		t.Fatalf("Chutes credited %d of a %d nano-USD top-up", credited, payment.AmountNanoUsd)
	}
	if marked, err := computemodel.ComputePaymentCredit(self.world.env, ctx, payment.PaymentId, credited, self.clock.Now()); err != nil || !marked {
		t.Fatalf("mark the top-up credited: %t, %v", marked, err)
	}
	return payment
}

// The operator's answer to the page: what raises the balance to the target's days of forecast.
func (self *userTeepTreasury) raise(ctx context.Context) {
	t := self.world.t
	t.Helper()
	forecasts, err := computeservice.ComputeTreasuryForecasts(self.world.env, ctx, self.config, nil, self.clock.Now(), self.settings)
	if err != nil || forecasts[computeservice.ComputeProviderIdChutes] == nil {
		t.Fatalf("the forecast at Chutes: %v", err)
	}
	forecast := forecasts[computeservice.ComputeProviderIdChutes]
	amount, err := forecast.TopUpNanoUsd(self.service.Balance(self.triple.ApiKeyHotkey), self.settings)
	if err != nil || amount <= 0 {
		t.Fatalf("the top-up the forecast asks for: %d, %v", amount, err)
	}
	self.requireTopup(ctx, amount)
	held := self.service.Balance(self.triple.ApiKeyHotkey)
	if lasts := forecast.Lasts(held); lasts < self.settings.GammaPageUnder || self.settings.GammaTopUpTo < lasts {
		t.Fatalf("the top-up left %s of forecast at Chutes", lasts)
	}
}

// The rest of URnetwork's customers use up what the account holds.
func (self *userTeepTreasury) drain() {
	self.world.t.Helper()
	hotkey := self.triple.ApiKeyHotkey
	if err := self.service.Charge(hotkey, self.service.Balance(hotkey)); err != nil {
		self.world.t.Fatal(err)
	}
	self.world.seller.provider.SetBalance(self.payer.Hotkey(), 0)
}

// Every spend on the chain reached the account, which holds them less what Chutes billed, and every recorded payment
// to a provider was made in gamma.
func (self *userTeepTreasury) requireSpent(ctx context.Context) {
	t := self.world.t
	t.Helper()
	credited, charged := int64(0), int64(0)
	for _, credit := range self.service.Credits() {
		credited += int64(credit.Units)
	}
	for _, charge := range self.service.Charges() {
		charged += charge.NanoUsd
	}
	head, err := self.chain.FinalizedHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	spent, err := self.chain.Spent(ctx, head, self.triple.Netuid, self.triple.ServiceHotkey, self.triple.ApiKeyHotkey)
	if held := self.service.Balance(self.triple.ApiKeyHotkey); err != nil || int64(spent) != credited || held != credited-charged {
		t.Fatalf("the chain holds %d spent, and Chutes %d credited, %d billed and %d left: %v", spent, credited, charged, held, err)
	}
	self.requireGammaAlone(ctx)
}

// No payment to a provider was made any way but in gamma.
func (self *userTeepTreasury) requireGammaAlone(ctx context.Context) {
	t := self.world.t
	t.Helper()
	payments, err := computemodel.ComputePaymentsSince(self.world.env, ctx, time.Unix(0, 0), 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, payment := range payments {
		if payment.Method != computemodel.ComputePaymentMethodGamma {
			t.Fatalf("a payment to a provider was made by method %d", payment.Method)
		}
	}
}

// compute_reconcile over the days her count calls ran on, once each has closed: what Chutes billed is what the calls
// were charged at cost, to the nano-USD, and no day opens a review.
func (self *userTeepTreasury) requireReconciled(ctx context.Context, dana *userTeePerson, count int) {
	world := self.world
	t := world.t
	t.Helper()
	world.requireLedger(ctx, directFixtureFunding, dana)
	if booked := world.bookNetworks(ctx, dana.device.Sidecar().Identity().NetworkId); booked != count {
		t.Fatalf("her %d calls were booked as %d charges", count, booked)
	}
	first, last := computemodel.ComputeUtcDay(world.started), computemodel.ComputeUtcDay(world.clock.Now())
	self.clock.Advance(49 * time.Hour)
	redis, err := world.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	metrics := sidecartest.NewFakeMetrics(nil)
	env, err := core.NewEnv(&sidecar.ServiceHost{Redis: redis, Clock: self.clock, Metrics: metrics}, &core.Grants{Db: true})
	if err != nil {
		t.Fatal(err)
	}
	billed := int64(0)
	for day := first; !last.Before(day); day = day.AddDate(0, 0, 1) {
		// at the time the day is due, whose gap the gauge then says
		settings := computeservice.DefaultGammaReconcileSettings()
		job, err := computeservice.NewComputeReconcileRun(&computeservice.ComputeReconcileRunArgs{
			Env: env, Config: self.config, Settings: settings,
			Clock:   sidecartest.NewFakeClock(day.AddDate(0, 0, 1).Add(settings.TimeOfDay)),
			Billing: map[computeservice.ComputeProviderCode]computeservice.ComputeProviderBilling{computeservice.ComputeProviderCodeChutes: self.service},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := errors.Join(job.Run(ctx, day), job.Publish(ctx)); err != nil {
			t.Fatalf("reconcile %s: %v", day.Format(time.DateOnly), err)
		}
		if gap := metrics.Value(computeservice.ComputeReconcileGapMetric, userTeeSlug); gap != 0 {
			t.Fatalf("%s reconciled at a gap of %v", day.Format(time.DateOnly), gap)
		}
		bill, err := self.service.BilledUsage(ctx, day)
		if err != nil {
			t.Fatal(err)
		}
		billed += bill
	}
	charged := int64(0)
	days, err := computemodel.ComputeProviderCostDays(world.env, ctx, first, last.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	for _, day := range days {
		if day.Provider != int16(computeservice.ComputeProviderCodeChutes) {
			t.Fatalf("a call was charged at provider %d", day.Provider)
		}
		charged += day.CostNanoUsd
	}
	if want := int64(count) * userTeepCallCost; charged != want || billed != want {
		t.Fatalf("her %d calls cost %d nano-USD, and Chutes billed %d of the %d they are priced at", count, charged, billed, want)
	}
	entries, err := computemodel.ComputeProviderLedgerOf(world.env, ctx, int16(computeservice.ComputeProviderCodeChutes), time.Unix(0, 0), 1000)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(entries, func(entry *computemodel.ComputeProviderLedgerEntry) bool {
		return entry.Kind == computemodel.ComputeProviderLedgerReview
	}) {
		t.Fatal("a day of matching charges opened a review")
	}
}

// Whether a model can be picked.
func userTeepOffered(entry *sidecar.InferModelsEntry) bool {
	return entry != nil && entry.Unavailable == ""
}

// Neither her app nor ur lists a model of Chutes, and both offer the other seller's.
func (self *userTeePerson) requireOtherAlone(ctx context.Context) {
	t := self.world.t
	t.Helper()
	for surface, listing := range map[string]*sidecar.InferModelsListing{"the app": self.listing(), "ur": self.urListing(ctx)} {
		if !userTeepOffered(userTeepEntry(listing, userTeepOtherModel)) {
			t.Fatalf("%s does not offer %s", surface, userTeepOtherModel)
		}
		for _, entry := range listing.Entries {
			if strings.HasPrefix(entry.Name, userTeeSlug+"-") {
				t.Fatalf("%s lists %s", surface, entry.Name)
			}
		}
	}
}

// See INTEGRATION.md, TEEP-11.
func runUserTeep11(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	treasury := &userTeepTreasury{}
	runUserTeeCaseOf(t, "TEEP-11", treasury.args(t, answer, "The lease waited.", "It ends as it would."), func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		service, own := world.seller.service, userTeeSlug+"-"+userTeeModelPart
		text := userTeepPublishedText(t)
		ptest := world.addBeside(text)
		line := world.verified.Load().Provider(userTeeSlug)
		rota := newUserTeepRota(world)
		leaving := &sidecar.ComputePolicyChangeSet{Remove: &sidecar.ComputePolicyRemovals{Providers: []string{userTeeSlug}, Disclosures: []string{userTeeDisclosure}}}
		rota.publish(ctx, leaving)
		dana := world.addPerson(ctx, "user-teep-11-dana")
		if err := dana.app.Models().SetSettings(`{"tee_only":true}`); err != nil {
			t.Fatal(err)
		}
		// each hour lists a TEE seller only while its gate stands: Chutes' own, and the operator's word for the other
		world.gateUntil = func(ctx context.Context, policy *sidecar.ComputePolicy, provider *sidecar.ComputePolicyProvider) time.Time {
			if provider.Id == userTeeSlug {
				return world.engine.ChutesUsdcGateUntil(ctx, policy, provider)
			}
			return policy.NotAfter()
		}
		clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Millisecond))
		world.installPrices(clock, map[string]string{userTeeModelId: userTeeRegion})
		// Lists Chutes' model as a build would, then runs the hour: whether it is still listed.
		hour := func() bool {
			world.relistAsBuilt(ctx)
			clock.Advance(time.Hour)
			return slices.Contains(world.hourlyPrices(ctx), own)
		}
		gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdChutes)
		record := func(gate string, passed bool, evidence string) computeservice.ComputeProviderStatus {
			return rota.record(ctx, &computeservice.ComputeProviderGateResult{Gate: gate, Passed: passed, Evidence: evidence}).Status
		}

		// Step 1: every technical check passes on the development account, and the gate fails on the account's alone, with
		// nothing spent at Chutes' service. The policy that would name Chutes has no gate to stand on.
		joining := &sidecar.ComputePolicyChangeSet{
			Providers: []*sidecar.ComputePolicyProvider{line}, Disclosures: []*sidecar.ComputePolicyDisclosureChange{rota.fact(userTeeDisclosure, text)},
		}
		candidate, err := rota.sign(joining)
		if err != nil {
			t.Fatalf("the pipeline refused the policy that names Chutes: %v", err)
		}
		until := func() time.Time {
			return world.engine.ChutesUsdcGateUntil(ctx, candidate.Policy, candidate.Policy.Provider(userTeeSlug))
		}
		if _, err := treasury.authority.CheckTechnical(ctx, candidate.Policy.Provider(userTeeSlug), world.clock.Now()); err != nil {
			t.Fatalf("the technical checks: %v", err)
		}
		if _, err := treasury.authority.CheckAccount(ctx, world.clock.Now()); !errors.Is(err, computetest.ErrFakeTeeGate) || !until().IsZero() {
			t.Fatalf("the gate passes with nothing spent: %v, until %s", err, until())
		}
		if spends := len(treasury.service.Credits()); spends != 0 {
			t.Fatalf("Chutes' service was credited %d spends before the test one", spends)
		}
		if status := record(gate, false, "E5: no gamma spent at the service has credited the hotkey"); status != computeservice.ComputeProviderStatusListed {
			t.Fatalf("the failed gate left Chutes at status %v", status)
		}
		if hour() {
			t.Fatal("the hour lists Chutes' model before its gate passed")
		}

		// Step 2: Dana's list holds the other seller's model, and a call that names Chutes' is refused.
		dana.awaitEntry(ctx, userTeepOtherModel, "offered", userTeepOffered)
		dana.requireOtherAlone(ctx)
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorModelRefused, userTeepUnlistedInfer)
		world.reached("the refusal before the gate")

		// Step 3: the test spend is credited, so the gate passes with no agreement. A policy and a catalog admit Chutes, the
		// broker's process and her device's the same as before.
		runs := world.Block(worldBlockComputeLedger).RunCount()
		spend := treasury.requireTopup(ctx, userTeepTestSpend)
		if until().IsZero() {
			t.Fatal("the gate does not pass once Chutes credited the hotkey")
		}
		if status := record(gate, true, "E5: spend "+spend.Reference+" was credited; public terms, no agreement"); status != computeservice.ComputeProviderStatusGated {
			t.Fatalf("the passed gate left Chutes at status %v", status)
		}
		if hour() {
			t.Fatal("the hour lists Chutes' model under a policy that does not name it")
		}
		world.publishSigned(candidate)
		dana.fetchPolicy(ctx)
		if !hour() {
			t.Fatal("the hour does not list Chutes' model once its gate passed and the policy names it")
		}
		dana.awaitEntry(ctx, userTeeModel, "offered", userTeepOffered)
		if !userTeepOffered(userTeepEntry(dana.listing(), userTeeModel)) {
			t.Fatalf("the app does not offer %s", userTeeModel)
		}
		if next := world.Block(worldBlockComputeLedger).RunCount(); next != runs {
			t.Fatalf("joining took %d starts of the broker", next-runs)
		}
		// Also: the audit is still pending. It holds neither seller's model, and both disclosures say so.
		encoded, err := dana.app.Disclosures()
		views := userTeepNotices(t, encoded, err)
		for _, id := range []string{userTeeDisclosure, userTeepOtherDisclosure} {
			if view := views[id]; view == nil || !slices.Contains(view.Exposed, sidecar.ComputePolicyExternalAuditLine) {
				t.Fatalf("the disclosure %s does not say the audit is pending: %+v", id, view)
			}
		}
		if !userTeepOffered(userTeepEntry(dana.listing(), userTeepOtherModel)) {
			t.Fatalf("the app does not offer %s beside Chutes' model", userTeepOtherModel)
		}
		world.reached("the joined seller")

		// Step 4: the test spend is under three days of forecast, so the hour's read pages, and the operator raises it to
		// seven. Her calls answer attested, paid by the hotkey, and the day's charges are Chutes' bill.
		treasury.restartAndRead(ctx, true, dana)
		treasury.raise(ctx)
		treasury.restartAndRead(ctx, false, dana)
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requirePriced(ctx, prompt, answer)
		dana.requireInferPriced(ctx, "At nine.")
		treasury.requireReconciled(ctx, dana, 2)
		treasury.requireSpent(ctx)
		world.reached("the reconciled day")
		world.cutAt(ctx, 0, 2, dana)

		// The account runs out between two reads: Chutes refuses the next call, and from the next read on the broker does,
		// with the time to ask again. The operator is paged at once, and the call that waited is answered.
		treasury.drain()
		unpaid := world.refusalCount(http.StatusPaymentRequired)
		dana.requireInferShort(ctx, "with the account empty and the broker's read an hour old", userTeepUnpaid)
		if count := world.refusalCount(http.StatusPaymentRequired) - unpaid; count != 1 {
			t.Fatalf("Chutes refused the call %d times for its empty account, wanted once and no other machine asked", count)
		}
		treasury.restartAndRead(ctx, true, dana)
		dana.requireInferShort(ctx, "with the account read empty", userTeepShort)
		waiting := dana.newAgent("lease", userTeeModel, sidecar.HarnessHedgeOff)
		after, wait := waiting.requireWaiting(ctx, "File the harbor's lease.", userTeepShort, 30*time.Second)
		treasury.raise(ctx)
		treasury.restartAndRead(ctx, false, dana)
		world.scriptPriced("The lease waited.")
		treasury.pass(wait)
		if turn := waiting.await(ctx, after); turn.failure != "" || turn.answer != "The lease waited." {
			t.Fatalf("the waiting agent ended with %q, %q", turn.answer, turn.failure)
		}
		treasury.requireSpent(ctx)
		world.reached("the raised account")
		world.cutAt(ctx, 1, 2, dana)

		// Also: Chutes objects to the reading of its terms. A policy takes its line out at once; the call under way ends as
		// it would, and nothing new is sent.
		stall := computetest.NewScriptedStall(0)
		defer stall.Release()
		world.scriptTurn(&computetest.FakeTeeTurn{Text: "It ends as it would.", Usage: userTeepUsage(), Stall: stall})
		running := agent.send("Read the lease to me.")
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("no machine opened the running call: %v", ctx.Err())
		}
		rota.publish(ctx, leaving, dana)
		if status := record(gate, false, "Chutes objects to the reading of its terms"); status != computeservice.ComputeProviderStatusOut {
			t.Fatalf("the objection left Chutes at status %v", status)
		}
		dana.awaitEntry(ctx, userTeeModel, "gone", func(entry *sidecar.InferModelsEntry) bool { return entry == nil })
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorModelRefused, userTeepUnlistedInfer)
		stall.Release()
		if turn := agent.await(ctx, running); turn.failure != "" || turn.answer != "It ends as it would." {
			t.Fatalf("the running call ended with %q, %q", turn.answer, turn.failure)
		}
		agent.requireRefused(ctx, "And the next page?", sidecar.InferErrorModelRefused, userTeepUnlisted)
		if hour() {
			t.Fatal("the hour lists Chutes' model after its line left the policy")
		}
		dana.requireOtherAlone(ctx)
		// Only its own gate, run again under agreed terms, readmits it, and then a policy must name it again.
		if status := record(computeservice.ComputeProviderGateAny, true, "the recheck"); status != computeservice.ComputeProviderStatusOut {
			t.Fatalf("a recheck readmitted Chutes: status %v", status)
		}
		if status := record(gate, true, "terms agreed in writing"); status != computeservice.ComputeProviderStatusGated {
			t.Fatalf("the gate under agreed terms left Chutes at status %v", status)
		}
		if hour() {
			t.Fatal("the hour lists Chutes' model with no line in the policy")
		}
		world.reached("the objection")

		world.requireUntaken(ptest)
		if calls, plain := world.provider.Calls(), service.PlainRequests(); len(calls) != 0 || len(plain) != 0 {
			t.Fatalf("providers with no TEE were sent %d calls and Chutes' plain route %d", len(calls), len(plain))
		}
		if remaining := service.Remaining(); remaining != 0 {
			t.Fatalf("%d scripted answers were never asked for", remaining)
		}
		world.requireAccountAlone(treasury.payer.Hotkey(), dana)
		// the broker's recovery comes round to the calls that were refused
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-11 prompt": "Juniper canary", "TEEP-11 answer": "Maple canary"})
	})
}

// TEEP-11's step 5, but for the beacon's evidence: Chutes' evidence endpoint answers so many reads and no more. A run
// goes on with the admission it holds; a call with none fails for capacity with the time to ask again, and neither is
// sent to a machine nobody checked.
func TestE2eUserTeep11Evidence(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	const window = 10 * time.Minute
	args := userTeepArgs(&userTeeWorldArgs{Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true},
		answer, "It shuts at nine.", "The lease waited.")
	args.Harness = userTeepLongClaim
	runUserTeeCaseOf(t, "TEEP-11", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		service := world.seller.service
		settings := service.Settings()
		settings.EvidenceReadMaxCount, settings.EvidenceReadWindow, settings.EvidenceRetryAfterSent = 2, window, true
		awaitReads := func(count int) {
			t.Helper()
			awaitPassiveVaultT3(t, ctx, fmt.Sprintf("%d reads of the evidence", count), func(context.Context) (bool, error) {
				return count <= len(service.EvidenceReads()), nil
			})
		}
		dana := world.addPerson(ctx, "user-teep-11-evidence-dana")

		// Her agent's first call reads the evidence, and its device reads it once more ahead of the next one, which goes on
		// that. The read ahead of a third is over the rate.
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requireServed(ctx, prompt, answer, userTeeRegion)
		awaitReads(2)
		agent.requireServed(ctx, "And when does it shut?", "It shuts at nine.", userTeeRegion)
		awaitReads(3)
		if reads := service.EvidenceReads(); len(reads) != 3 || reads[0].Err != nil || reads[1].Err != nil || !errors.Is(reads[2].Err, computetest.ErrFakeTeeRate) {
			t.Fatalf("the endpoint answered %d reads, wanted two and a refusal", len(reads))
		}
		world.cutAt(ctx, 0, 1, dana)

		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorCapacity, userTeepEvidenceRate)
		calls, requests := world.sentCounts()
		waiting := dana.newAgent("lease", userTeeModel, sidecar.HarnessHedgeOff)
		after, wait := waiting.requireWaiting(ctx, "File the harbor's lease.", userTeepEvidenceRate, window)
		if nextCalls, nextRequests := world.sentCounts(); nextCalls != calls || nextRequests != requests {
			t.Fatalf("a call with no checked machine sent %d sealed requests", nextRequests-requests)
		}
		world.script("The lease waited.")
		world.seller.clock.Advance(wait)
		if turn := waiting.await(ctx, after); turn.failure != "" || turn.answer != "The lease waited." || len(turn.attestations) == 0 {
			t.Fatalf("the waiting agent ended with %q, %q and %d attestations", turn.answer, turn.failure, len(turn.attestations))
		}

		if calls := world.provider.Calls(); len(calls) != 0 {
			t.Fatalf("a provider with no TEE was sent %d calls", len(calls))
		}
		world.requireScriptSpent(0)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-11 prompt": "Juniper canary", "TEEP-11 answer": "Maple canary"})
	})
}

// TEEP-11's first Also: Chutes' service stops crediting spends. Without its written confirmation the calls stop and no
// USDC moves; with it (K-112) the configuration alone pays the account in USDC, and later in gamma again.
func TestE2eUserTeep11Fallback(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	treasury := &userTeepTreasury{}
	runUserTeeCaseOf(t, "TEEP-11", treasury.args(t, answer, "On the dollars.", "After the stop.", "Back on gamma."), func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		service := world.seller.service
		rota := newUserTeepRota(world)
		gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdChutes)
		spend := treasury.requireTopup(ctx, 7*userTeepGammaFloor*userTeepDollar)
		rota.record(ctx, &computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, Evidence: "E5: spend " + spend.Reference + " was credited"})
		world.relistAsBuilt(ctx)
		dana := world.addPerson(ctx, "user-teep-11-fallback-dana")
		treasury.restartAndRead(ctx, false, dana)
		dana.awaitEntry(ctx, userTeeModel, "offered", userTeepOffered)
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requirePriced(ctx, prompt, answer)

		// The next spend stays on the chain, credited to nobody, and the balance runs out.
		if err := treasury.chain.Arm(computetest.FakeGammaFaultUncredited, 0); err != nil {
			t.Fatal(err)
		}
		held := treasury.service.Balance(treasury.triple.ApiKeyHotkey)
		if _, err := treasury.topup(ctx, userTeepTestSpend); err != nil {
			t.Fatalf("the top-up Chutes did not credit: %v", err)
		}
		if missed, next := treasury.service.Missed(), treasury.service.Balance(treasury.triple.ApiKeyHotkey); len(missed) != 1 || next != held {
			t.Fatalf("Chutes missed %d spends and holds %d nano-USD, wanted one and %d", len(missed), next, held)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		treasury.drain()
		treasury.restartAndRead(ctx, true, dana)
		dana.requireInferShort(ctx, "with no spend credited and no confirmation on record", userTeepShort)
		treasury.requireGammaAlone(ctx)
		world.reached("the empty account")

		// Its confirmation is on record, and the configuration moves the account to dollars.
		rota.record(ctx, &computeservice.ComputeProviderGateResult{Gate: gate, Passed: true, Evidence: "K-112: written confirmation of the deposit address and its terms"})
		var err error
		if treasury.usdc, err = computetest.NewFakeTeeAuthority(&computetest.FakeTeeAuthorityArgs{Service: service, AccountId: userTeepAccount, UnitId: userTeepUnit}); err != nil {
			t.Fatal(err)
		}
		treasury.passNonces()
		treasury.restart(ctx, dana)
		// past the hour in which the desk would name each gamma payment again
		desk := newUserTeepDesk(t, world, treasury.usdc, 2*time.Hour, 0)
		desk.elsewhere = map[string]bool{}
		for _, record := range service.Records().All() {
			desk.elsewhere[record.ProviderRequestId] = true
		}
		desk.requirePaged(ctx, "with the dollar account empty", computeservice.ComputeAlarmDirectUsdTopUp, "send $2,000.00 by the rail")
		payment := desk.requireSent(ctx, 2000*userTeepDollar)
		desk.clock.Advance(userTeepRailLead)
		desk.requireCredited(ctx, payment)
		desk.requireQuiet(ctx, "with the transfer credited")
		agent.requirePriced(ctx, "Is it open still?", "On the dollars.")
		world.reached("the dollar account")
		world.cutAt(ctx, 0, 1, dana)

		// The chain stop halts both rails, and the calls with them.
		incident, err := treasury.stop.Set(ctx, "operator-one", "a synthetic incident")
		if err != nil || incident == nil {
			t.Fatalf("raise the chain stop: %+v, %v", incident, err)
		}
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorPaused, "Paid models are paused")
		usdc, wires := desk.base.UsdcBalance(desk.treasury), len(treasury.chain.Venue().Wires())
		if _, err := desk.send(ctx, userTeepDollar); !errors.Is(err, computeservice.ErrGammaPaymentPaused) || desk.base.UsdcBalance(desk.treasury).Cmp(usdc) != 0 {
			t.Fatalf("USDC went out under the stop: %v", err)
		}
		if _, err := treasury.topup(ctx, userTeepTestSpend); !errors.Is(err, computeservice.ErrGammaPaymentPaused) || len(treasury.chain.Venue().Wires()) != wires {
			t.Fatalf("a gamma top-up went out under the stop: %v", err)
		}
		clearUserPayIncident(ctx, t, treasury.stop, incident)
		agent.requirePriced(ctx, "Is it open again?", "After the stop.")
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.reached("the cleared stop")

		// Chutes credits spends again, and the configuration moves the account back.
		treasury.chain.Disarm(computetest.FakeGammaFaultUncredited)
		treasury.usdc = nil
		treasury.raise(ctx)
		treasury.passNonces()
		treasury.restartAndRead(ctx, false, dana)
		agent.requirePriced(ctx, "And tomorrow?", "Back on gamma.")

		hotkeys := []string{}
		for _, call := range service.Calls() {
			hotkeys = append(hotkeys, call.Hotkey)
		}
		if payer := treasury.payer.Hotkey(); !slices.Equal(hotkeys, []string{payer, "", "", payer}) {
			t.Fatalf("her calls were paid by %q", hotkeys)
		}
		if remaining := service.Remaining(); remaining != 0 {
			t.Fatalf("%d scripted answers were never asked for", remaining)
		}
		// the broker's recovery comes round to the call it refused
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-11 prompt": "Juniper canary", "TEEP-11 answer": "Maple canary"})
	})
}

// TEEP-11's step 5: the broker's beacon evidence past the endpoint's rate.
func TestE2eUserTeep11Beacon(t *testing.T) {
	runUserTeep11Beacon(t)
}

// TEEP-11's first Also without Chutes' written confirmation: a spend it never credits leaves its calls refused for
// capacity once the balance runs out, and no USDC moves. Once that has stood for 48 hours the broker's hourly check takes
// Chutes out of the catalog (DESIGN-COMPUTE 10.9), and an operator resumes it when a spend is credited again.
func TestE2eUserTeep11Unpaid(t *testing.T) {
	const prompt, answer = "Juniper canary: when does the harbor open?", "Maple canary: at seven."
	const unresolved = 48 * time.Hour
	// what is left passes in one step, within her laptop's claim on its run
	const left = 30 * time.Minute
	treasury := &userTeepTreasury{behind: unresolved - left}
	args := treasury.args(t, answer, "Credited at last.")
	closes := args.Close
	args.Close = func(closing *caseClose) {
		closes(closing)
		// the broker checks at its start, and at the turn of an hour where the last step of time crosses one
		if err := closing.Surprises().Expect("Chutes never credits a spend", sidecartest.CaseSurpriseAlarm,
			`\{kind=`+computeservice.ComputeAlarmProviderUncredited+`\} rose by [12]$`, 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	runUserTeeCaseOf(t, "TEEP-11", args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		plantUserTeepWords(prompt, answer)
		ptest := world.addBeside(userTeepPublishedText(t))
		rota := newUserTeepRota(world)
		gate, _ := computeservice.ComputeProviderGateOf(computeservice.ComputeProviderIdChutes)
		clock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Millisecond))
		world.installPrices(clock, map[string]string{userTeeModelId: userTeeRegion})
		// Lists Chutes' model as a build would, then runs the hour: whether it is still listed.
		hour := func() bool {
			world.relistAsBuilt(ctx)
			clock.Advance(time.Hour)
			return slices.Contains(world.hourlyPrices(ctx), userTeeSlug+"-"+userTeeModelPart)
		}
		spend := treasury.requireTopup(ctx, 7*userTeepGammaFloor*userTeepDollar)
		if row := rota.record(ctx, &computeservice.ComputeProviderGateResult{
			Gate: gate, Passed: true, Evidence: "E5: spend " + spend.Reference + " was credited",
		}); row.Status != computeservice.ComputeProviderStatusGated {
			t.Fatalf("the passed gate left Chutes at status %v", row.Status)
		}
		if !hour() {
			t.Fatal("the hour does not list Chutes' model once its gate passed")
		}
		dana := world.addPerson(ctx, "user-teep-11-unpaid-dana")
		treasury.restartAndRead(ctx, false, dana)
		dana.awaitEntry(ctx, userTeeModel, "offered", userTeepOffered)
		agent := dana.newAgent("harbor", userTeeModel, sidecar.HarnessHedgeOff)
		agent.requirePriced(ctx, prompt, answer)

		// The next spend is credited to nobody, and the balance runs out: the operator is paged, and a call is refused with
		// a time to ask again while the model stays listed.
		if err := treasury.chain.Arm(computetest.FakeGammaFaultUncredited, 0); err != nil {
			t.Fatal(err)
		}
		lost, err := treasury.topup(ctx, userTeepTestSpend)
		if err != nil || len(treasury.service.Missed()) != 1 {
			t.Fatalf("the top-up Chutes did not credit: %d missed, %v", len(treasury.service.Missed()), err)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		treasury.drain()
		treasury.restartAndRead(ctx, true, dana)
		dana.requireInferShort(ctx, "with no spend credited", userTeepShort)
		if !hour() {
			t.Fatal("the hour took Chutes' model out while its gate stands")
		}
		world.reached("the empty account")
		world.cutAt(ctx, 0, 1, dana)

		// The spend has stood uncredited for 48 hours: the broker's next check takes Chutes out, and names it.
		treasury.pass(left)
		payments, err := computemodel.ComputePaymentsSince(world.env, ctx, time.Unix(0, 0), 100)
		if err != nil || len(payments) != 2 || payments[0].PaymentId != lost.PaymentId || payments[0].Credited() || !payments[1].Credited() ||
			world.clock.Now().Sub(payments[0].PaidTime) < unresolved {
			t.Fatalf("the recorded payments do not open with the spend uncredited for %s: %+v, %v", unresolved, payments, err)
		}
		treasury.restartAndRead(ctx, true, dana)
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		providers := computeservice.NewComputeProviderStore(db, world.settings.Providers)
		rows, err := providers.Providers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		chutes := slices.IndexFunc(rows, func(row *computeservice.ComputeProviderRow) bool {
			return row.Id == computeservice.ComputeProviderIdChutes
		})
		if chutes < 0 || rows[chutes].Status != computeservice.ComputeProviderStatusSuspended {
			t.Fatalf("Chutes stands at %+v with its spend uncredited for %s", rows, unresolved)
		}
		if last := rows[chutes].History[len(rows[chutes].History)-1]; last.Kind != computeservice.ComputeProviderHistorySuspend || !strings.Contains(last.Note, lost.PaymentId.String()) {
			t.Fatalf("Chutes left for %+v, wanted the payment %s", last, lost.PaymentId)
		}
		if hour() {
			t.Fatal("the hour lists Chutes' model with its spend unresolved")
		}
		dana.awaitEntry(ctx, userTeeModel, "gone", func(entry *sidecar.InferModelsEntry) bool { return entry == nil })
		dana.requireOtherAlone(ctx)
		dana.requireInferRefused(ctx, userTeeModel, sidecar.InferErrorModelRefused, userTeepUnlistedInfer)
		agent.requireRefused(ctx, "Is it open still?", sidecar.InferErrorModelRefused, userTeepUnlisted)
		treasury.requireGammaAlone(ctx)
		world.reached("the models' leave")

		// Chutes credits spends again: the operator writes the lost one off, pays once more and resumes it.
		treasury.chain.Disarm(computetest.FakeGammaFaultUncredited)
		if marked, err := computemodel.ComputePaymentCredit(world.env, ctx, lost.PaymentId, 0, treasury.clock.Now()); err != nil || !marked {
			t.Fatalf("record what became of the spend: %t, %v", marked, err)
		}
		treasury.raise(ctx)
		if row, err := providers.Resume(ctx, computeservice.ComputeProviderIdChutes, &computeservice.ComputeProviderStatusChange{
			By: "operator-one", Reason: "a new spend was credited",
		}, world.clock.Now()); err != nil || row.Status != computeservice.ComputeProviderStatusGated {
			t.Fatalf("resume Chutes: %+v, %v", row, err)
		}
		if !hour() {
			t.Fatal("the hour does not list Chutes' model once it was resumed")
		}
		treasury.restartAndRead(ctx, false, dana)
		dana.awaitEntry(ctx, userTeeModel, "back", userTeepOffered)
		agent.requirePriced(ctx, "And now?", "Credited at last.")

		world.requireUntaken(ptest)
		if remaining := world.seller.service.Remaining(); remaining != 0 {
			t.Fatalf("%d scripted answers were never asked for", remaining)
		}
		world.requireAccountAlone(treasury.payer.Hotkey(), dana)
		// the broker's recovery comes round to the calls it refused
		world.clock.Advance(time.Hour)
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"TEEP-11 prompt": "Juniper canary", "TEEP-11 answer": "Maple canary"})
	})
}
