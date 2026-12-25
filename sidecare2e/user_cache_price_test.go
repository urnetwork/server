//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// CACHE-20. A month's TEE charges and the seller's bill meet in compute_provider_prices, the job the taskworker runs
// (D-CACHE-25), and a person reads what it leaves: the products page's public feed, the app's Compute().Tiers() and
// `ur compute plan --prices`. The ledger, the catalog's store, the job, its registry, the follower of the signed policy
// and the API are the real ones, installed as the api and the taskworker install them. ur.io's serving path, the
// seller's list and its bill are stand-ins, and the month's close is the job's clock.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

// The seller's two models: each lists cached input at a tenth of its input, and its bill keeps to that for the first
// alone.
const (
	cache20TenthId = "fixture-lab/Aster-27B-TEE"
	cache20HalfId  = "fixture-lab/Birch-9B-TEE"
	// The public surface beside Dana's laptop, and what it shows.
	cache20Page = "the products page"
	cache20List = "the price list"
	// What the app on her laptop shows.
	cache20Plans = "the app's plan sheet"
)

// One model's figures, before the network's markup, in nano-USD a million tokens.
type cache20Model struct {
	id     string
	part   string
	input  int64
	listed int64
	billed int64
	output int64
}

// A figure of the list, per its 10 million tokens at the 1.20 markup every price here divides evenly.
func cache20Listed(nanoUsdPerMillion int64) int64 {
	return nanoUsdPerMillion * 6 / 5 * 10
}

// The blended input of a list row at 90% projected cache use.
func cache20Blend(input int64, cached int64) int64 {
	return (cache20Listed(input) + 9*cache20Listed(cached)) / 10
}

// The TEE seller as the registry holds it: it answers its public list and counts every other question.
type cache20Seller struct {
	computeservice.ComputeProviderBase
	models    []*cache20Model
	listReads atomic.Int64
	asked     atomic.Int64
}

// The seller's model list, in dollars as its public list is priced.
func (self *cache20Seller) Catalog(ctx context.Context) (*computeservice.ComputeProviderCatalog, error) {
	self.listReads.Add(1)
	catalog := &computeservice.ComputeProviderCatalog{Provider: self.ProviderId, GammaNanoUsd: 1_000_000_000}
	for _, listed := range self.models {
		catalog.Models = append(catalog.Models, &computeservice.ComputeProviderModel{
			ModelId: listed.id, Label: sidecar.ComputeLabelAp, ServingCodeUnmeasured: true, Efforts: []sidecar.InferEffort{sidecar.InferEffortOff},
			ContextWindow: 128 * 1024, MaxOutput: 8 * 1024, Tools: true, Modalities: []sidecar.InferModality{sidecar.InferModalityText},
			InputNanoGammaPerMillion: listed.input, CachedInputNanoGammaPerMillion: listed.listed, OutputNanoGammaPerMillion: listed.output,
		})
	}
	return catalog, nil
}

// A question past the list and the bill, which the check has no reason to ask.
func (self *cache20Seller) question() error {
	self.asked.Add(1)
	return errors.New("the fixture seller answers its list alone")
}

func (self *cache20Seller) InstanceKeys(ctx context.Context, modelId string) ([]*computeservice.ComputeInstanceKey, error) {
	return nil, self.question()
}

func (self *cache20Seller) Invoke(ctx context.Context, call *computeservice.ComputeInvoke) (*computeservice.ComputeInvokeStream, error) {
	return nil, self.question()
}

func (self *cache20Seller) Usage(ctx context.Context, requestId string) (*computeservice.ComputeUsage, error) {
	return nil, self.question()
}

func (self *cache20Seller) Balance(ctx context.Context) (operator.NanoCents, error) {
	return 0, self.question()
}

// One reading of the price list on each surface, which must show the same rows.
type cache20Reading struct {
	list *computemodel.ComputePriceList
	// the rows of `ur compute plan --prices` by model, its columns in the order they print
	rows map[string][]string
}

// The model's row of the list, nil where there is none.
func (self *cache20Reading) model(id string) *computemodel.ComputePriceListModel {
	index := slices.IndexFunc(self.list.Models, func(row *computemodel.ComputePriceListModel) bool { return row.ProviderModelId == id })
	if index < 0 {
		return nil
	}
	return self.list.Models[index]
}

// Reads the list as the products page, the app and the terminal do, and holds the three to one another.
func readCache20(ctx context.Context, t testing.TB, world *computeLedgerWorld, desk *cacheDesk) *cache20Reading {
	t.Helper()
	status, page, err := world.T3().Api().Call(ctx, http.MethodGet, "/compute/tiers", "", nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("the products page's feed answered HTTP %d, %v", status, err)
	}
	app, err := desk.app.Compute().Tiers()
	if err != nil {
		t.Fatalf("the app's plan sheet: %v", err)
	}
	encoded, err := desk.cli.command(ctx, desk.cli.executable, "compute", "plan", "--prices", "--json").Output()
	if err != nil {
		t.Fatalf("ur compute plan --prices --json: %v", err)
	}
	printed, err := desk.cli.command(ctx, desk.cli.executable, "compute", "plan", "--prices").Output()
	if err != nil {
		t.Fatalf("ur compute plan --prices: %v", err)
	}
	lists := []*computemodel.ComputePriceList{}
	for _, surface := range []struct{ name, text string }{{name: "products page", text: string(page)}, {name: "app", text: app}, {name: "terminal", text: string(encoded)}} {
		tiers := &sidecar.ComputeTiers{}
		list := &computemodel.ComputePriceList{}
		if err := json.Unmarshal([]byte(surface.text), tiers); err != nil || len(tiers.Plans) != 6 || json.Unmarshal(tiers.PriceList, list) != nil {
			t.Fatalf("the %s's list does not read: %v", surface.name, err)
		}
		lists = append(lists, list)
	}
	for _, text := range []string{string(page), app, string(encoded), string(printed)} {
		for _, claim := range []string{"tenth", "one-tenth", "1/10", "10% of input", "90% off", "90% less"} {
			if strings.Contains(strings.ToLower(text), claim) {
				t.Fatalf("a surface claims cached input costs a fixed share of input: %q", claim)
			}
		}
	}
	for _, list := range lists[1:] {
		if list.CatalogVersion != lists[0].CatalogVersion || len(list.Models) != len(lists[0].Models) {
			t.Fatalf("the surfaces read catalog versions %d and %d with %d and %d models", lists[0].CatalogVersion, list.CatalogVersion, len(lists[0].Models), len(list.Models))
		}
		for i, row := range list.Models {
			if *row != *lists[0].Models[i] {
				t.Fatalf("the surfaces show %+v and %+v", *lists[0].Models[i], *row)
			}
		}
	}
	screens := caseCloseRunning.Load().Screens()
	screens.Showed(cache20Page, cache20List, string(page))
	screens.Showed(cache21DeskLaptop, cache20Plans, app)
	screens.Showed(cache21DeskLaptop, cacheRunTerminal, string(printed))
	reading := &cache20Reading{list: lists[0], rows: map[string][]string{}}
	order := []string{}
	for _, line := range strings.Split(string(printed), "\n") {
		if fields := strings.Fields(line); 0 < len(fields) && strings.HasPrefix(fields[0], string(computeservice.ComputeProviderIdChutes)+"/") {
			name := strings.TrimPrefix(fields[0], string(computeservice.ComputeProviderIdChutes)+"/")
			reading.rows[name] = fields[1:]
			order = append(order, name)
		}
	}
	for i, row := range reading.list.Models {
		if len(order) != len(reading.list.Models) || order[i] != row.Model {
			t.Fatalf("the terminal lists %v, want the list's order", order)
		}
	}
	return reading
}

// Holds one model's row to its figures, on the list and as the terminal prints it.
func requireCache20Row(t testing.TB, phase string, reading *cache20Reading, listed *cache20Model, cached int64, billedMonth time.Time) {
	t.Helper()
	row := reading.model(listed.id)
	if row == nil {
		t.Fatalf("%s: the list has no row for %s", phase, listed.id)
	}
	billedMs := int64(0)
	if !billedMonth.IsZero() {
		billedMs = billedMonth.UnixMilli()
	}
	if row.InputNanoUsd != cache20Listed(listed.input) || row.CachedNanoUsd != cache20Listed(cached) || row.OutputNanoUsd != cache20Listed(listed.output) ||
		row.BlendedInputNanoUsd != cache20Blend(listed.input, cached) || row.CacheUseBasisPoints != 9_000 || row.CacheUseMeasured ||
		row.CachedBilled != !billedMonth.IsZero() || row.CachedBilledMonthMs != billedMs {
		t.Fatalf("%s: %s's row reads %+v", phase, listed.id, *row)
	}
	credits := func(nanoUsd int64) string {
		return strings.TrimSuffix(strings.TrimRight(strconv.FormatFloat(float64(nanoUsd)/1e9, 'f', 3, 64), "0"), ".")
	}
	want := []string{"128K", "8K", credits(row.BlendedInputNanoUsd), credits(row.OutputNanoUsd), credits(row.InputNanoUsd), credits(row.CachedNanoUsd), "90.00%", "projected"}
	if printed := reading.rows[listed.part]; !slices.Equal(printed, want) {
		t.Fatalf("%s: ur prints %s as %v, want %v", phase, listed.part, printed, want)
	}
}

// Books TEE calls of the seller's models through the ledger, each its own hold, settlement and charge.
func (self *computeLedgerWorld) bookCache20Calls(ctx context.Context, device *sidecart3.T3Device, listed *cache20Model, cachedTokens ...int64) []time.Time {
	self.t.Helper()
	identity := device.Sidecar().Identity()
	catalogId := string(computeservice.ComputeProviderIdChutes) + "-" + listed.part
	starts := []time.Time{}
	for _, cached := range cachedTokens {
		units := computemodel.ComputeUnits{InputTokens: cached / 9, CachedTokens: cached, OutputTokens: 200}
		// The charge a call of these units makes at the listed prices.
		amount := (units.InputTokens*cache20Listed(listed.input) + units.CachedTokens*cache20Listed(listed.listed) + units.OutputTokens*cache20Listed(listed.output)) / 10_000_000
		lines, err := self.inferenceBudgets(ctx, &computeledger.ComputeBudgetSubjects{SidecarId: identity.SidecarId})
		if err != nil {
			self.t.Fatal(err)
		}
		hold, err := computeledger.ComputeHold(self.env, ctx, self.settings, &computeledger.ComputeHoldRequest{
			NetworkId: identity.NetworkId, Kind: computemodel.ComputeChargeKindInference, Path: computemodel.ComputeHoldPathTee,
			SubjectRef: sidecar.NewId(), SidecarId: identity.SidecarId, MemberId: &device.MemberId, CatalogId: &catalogId,
			Provider: int16(computeservice.ComputeProviderCodeChutes), HoldNanoUsd: amount, ReserveNanoUsd: amount, Lines: lines, Budgets: self.inferenceBudgets,
		})
		if err != nil || !hold.Admitted {
			self.t.Fatalf("hold a TEE call: %+v, %v", hold, err)
		}
		// Redis stamps the hold even while the ledger's clock is frozen.
		self.clock.AdvanceTo(hold.StartTime)
		if err := self.reportInference(ctx, &computeledger.ComputeSettleRequest{
			NetworkId: identity.NetworkId, OpKey: hold.OpKey, Path: computemodel.ComputeHoldPathTee, Budgets: self.inferenceBudgets,
			Outcome: &computeledger.ComputeOutcome{Units: units, AmountNanoUsd: amount, CostNanoUsd: amount * 5 / 6, EndTime: hold.StartTime, SettleTime: hold.StartTime},
		}, true); err != nil {
			self.t.Fatal(err)
		}
		starts = append(starts, hold.StartTime)
	}
	self.book(ctx, identity.NetworkId, len(cachedTokens))
	return starts
}

// The seller lists both models' cached input at a tenth of their input. Its bill for the month prices one of them
// there and the other at half. After the month closes, the hourly job reads the bill once against what the charges
// served: the second model's cached price and blended input move to the bill at the next read of every surface, the
// first keeps its price, both now marked with the month, and nobody asks the seller anything.
func TestE2eUserCache20(t *testing.T) {
	runUserCache20(t, computetest.NewFakeSellerBill())
}

// The same month with the bill as an operator files it, in compute_seller_bills.yml, and the job as the taskworker
// installs it: the prices move at the first hourly run that finds the month in the file.
func TestE2eUserCache20Filed(t *testing.T) {
	bill := &cache20FiledBill{seller: computeservice.ComputeProviderIdChutes, months: map[string][]string{}}
	defer bill.remove()
	runUserCache20(t, bill)
}

// CACHE-20 over bill.
func runUserCache20(t *testing.T, bill cache20Bill) {
	qualification := cacheQualificationFor(t, "CACHE-20")
	closing := qualification.close(t, &cacheRunChecks{
		once:   "the case holds the job's runs to the bills it read, the charges it summed and the lists it asked for, one for one",
		money:  "the case books each month's charges itself and holds both networks' statements to the same rows after the check",
		record: "the case has no run and signs nothing: the ledger, the bill and the price list are the network's own rows",
	})
	closing.leaveOut("nobody writes or reads anything of their own here; the case holds the job's log to naming neither network nor device", sidecartest.CaseCheckPrivacy)
	executable := cache21DeskUr(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		dana := world.addNetwork(ctx, "dana-price-list", 1, nil)
		sam := world.addNetwork(ctx, "sam-price-list", 1, nil)
		desk := newCacheDesk(t, ctx, executable, dana.Owner().Sidecar(), sidecar.DaemonComputeMethods(nil)...)

		seller := &cache20Seller{
			ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: computeservice.ComputeProviderIdChutes},
			models: []*cache20Model{
				{id: cache20TenthId, input: 1_250_000_000, listed: 125_000_000, billed: 125_000_000, output: 5_000_000_000},
				{id: cache20HalfId, input: 500_000_000, listed: 50_000_000, billed: 250_000_000, output: 2_000_000_000},
			},
		}
		tenth, half := seller.models[0], seller.models[1]
		named, err := sidecar.InferNormalizeModelId(string(seller.ProviderId), []*sidecar.InferProviderModel{
			{Id: tenth.id, Label: sidecar.ComputeLabelAp}, {Id: half.id, Label: sidecar.ComputeLabelAp},
		}, sidecar.DefaultInferSettings())
		if err != nil {
			t.Fatal(err)
		}
		for i, listed := range seller.models {
			if listed.part = named[i].Model; listed.part == "" {
				t.Fatalf("%s names no model: %+v", listed.id, named[i])
			}
		}

		// The month closes on the jobs' clock. The deployment is the production one (controller.InstallComputePolicy,
		// controller.NewComputeProviderPricesRun) over three stand-ins: ur.io's serving path, the seller and its bill.
		jobClock := sidecartest.NewFakeClock(time.Now().UTC().Truncate(time.Millisecond))
		deployment := newCache20Deployment(t, jobClock, seller)
		standIn, _ := bill.(*computetest.FakeSellerBill)
		log := sidecartest.NewPrivacyCapture()
		log.Forbid("Dana's network", []byte(dana.NetworkId.String()))
		log.Forbid("Sam's network", []byte(sam.NetworkId.String()))
		log.Forbid("Dana's device", []byte(dana.Owner().Sidecar().Identity().SidecarId.String()))
		servedReads := []time.Time{}
		db, err := world.env.Db()
		if err != nil {
			t.Fatal(err)
		}
		providerGate, _ := computeservice.ComputeProviderGateOf(seller.ProviderId)
		if _, err := computeservice.NewComputeProviderStore(db, computeservice.DefaultComputeProviderSettings()).RecordGate(ctx, seller.ProviderId,
			&computeservice.ComputeProviderGateResult{Gate: providerGate, Passed: true, By: "fixture operator"}, jobClock.Now()); err != nil {
			t.Fatal(err)
		}
		defer controller.Testing_UseComputeTierProviders(t, seller.ProviderId)()
		// What a taskworker process does as it starts: its job is bound, and waits until the process has confirmed the policy.
		start := func() func() {
			t.Helper()
			args := &controller.ComputeProviderPricesArgs{
				Env: world.env, Clock: jobClock, Log: log.Logger("compute_provider_prices"),
				Registry: func(args *computeservice.ComputeProviderRegistryArgs) error {
					return computeservice.SetComputeProviderRegistryTestAdapters(args, map[computeservice.ComputeProviderId]computeservice.ComputeProviderConstructor{
						seller.ProviderId: func(*computeservice.ComputeProviderArgs) (computeservice.ComputeProvider, error) { return seller, nil },
					})
				},
			}
			if standIn != nil {
				args.CachedPriceCheck = &computeservice.ComputeCachedPriceCheckArgs{
					Bills: map[computeservice.ComputeProviderId]computeservice.ComputeSellerBill{seller.ProviderId: standIn},
					Served: func(ctx context.Context, start time.Time, end time.Time) ([]*computemodel.ComputeServedCachedTokens, error) {
						servedReads = append(servedReads, start)
						return computemodel.ComputeServedCachedTokenSums(world.env, ctx, start, end)
					},
				}
			}
			run, err := controller.NewComputeProviderPricesRun(args)
			if err != nil {
				t.Fatal(err)
			}
			removeJob := work.InstallComputeProviderPrices(run)
			if _, err := work.RegisteredJob(work.ComputeJobProviderPrices).Run(ctx, nil); !errors.Is(err, sidecar.ErrComputePolicyUnconfirmed) {
				t.Fatalf("compute_provider_prices ran before its process confirmed the policy: %v", err)
			}
			removePolicy := deployment.follow(ctx)
			return func() {
				removePolicy()
				removeJob()
			}
		}
		stop := start()
		defer func() { stop() }()
		runCount := int64(0)
		hourly := func(phase string) {
			t.Helper()
			registered := work.RegisteredJob(work.ComputeJobProviderPrices)
			if registered == nil {
				t.Fatal("the taskworker binds no compute_provider_prices")
			}
			if next, err := registered.Run(ctx, nil); err != nil || next != nil {
				t.Fatalf("%s: compute_provider_prices left %q, %v", phase, next, err)
			}
			runCount++
		}

		// The first run lists both models at the seller's own prices.
		hourly("the first run")
		before := readCache20(ctx, t, world, desk)
		requireCache20Row(t, "before any bill", before, tenth, tenth.listed, time.Time{})
		requireCache20Row(t, "before any bill", before, half, half.listed, time.Time{})
		if before.list.Models[0].ProviderModelId != half.id {
			t.Fatalf("the list opens with %s, want the cheapest blended input", before.list.Models[0].ProviderModelId)
		}

		// The month's calls, on two networks.
		calls := []struct {
			device *sidecart3.T3Device
			listed *cache20Model
			cached []int64
		}{
			{device: dana.Owner(), listed: tenth, cached: []int64{900_000, 450_000}},
			{device: sam.Owner(), listed: tenth, cached: []int64{150_300}},
			{device: dana.Owner(), listed: half, cached: []int64{270_000}},
			{device: sam.Owner(), listed: half, cached: []int64{630_000, 99_000}},
		}
		served := map[string]int64{}
		starts := []time.Time{}
		for _, network := range []*WorldNetwork{dana, sam} {
			world.paidLot(ctx, sidecar.Id(network.NetworkId), 25*computeLedgerCredit)
		}
		for _, call := range calls {
			starts = append(starts, world.bookCache20Calls(ctx, call.device, call.listed, call.cached...)...)
			for _, cached := range call.cached {
				served[call.listed.id] += cached
			}
		}
		month := computemodel.ComputeUtcMonth(starts[0])
		if last := computemodel.ComputeUtcMonth(starts[len(starts)-1]); !last.Equal(month) {
			t.Fatalf("the calls fell in %s and %s", month.Format("2006-01"), last.Format("2006-01"))
		}
		readStatements := func() map[string]*sidecar.ComputeStatementView {
			t.Helper()
			read := map[string]*sidecar.ComputeStatementView{}
			for name, network := range map[string]*WorldNetwork{"Dana": dana, "Sam": sam} {
				statement, err := world.client(network.Owner()).Statement(ctx, month.Format("2006-01"))
				if err != nil {
					t.Fatalf("%s's statement: %v", name, err)
				}
				read[name] = statement
			}
			return read
		}
		statements := readStatements()

		// While the month is open the job reads the month before it, which billed nothing.
		bill.Close(month.AddDate(0, -1, 0))
		jobClock.Advance(time.Hour)
		hourly("the open month")
		requireCache20Row(t, "the open month", readCache20(ctx, t, world, desk), half, half.listed, time.Time{})

		// The month closes and the seller sends its bill, in lines of its own.
		wantReads := []time.Time{month.AddDate(0, -1, 0), month}
		// the charges are summed for each bill that read
		wantSums := slices.Clone(wantReads)
		// Nobody counts how often the job opens a file.
		requireReads := func(phase string, want []time.Time) {
			t.Helper()
			if standIn != nil && !slices.Equal(standIn.Reads(), want) {
				t.Fatalf("%s: the seller's bill was read for %v, want %v", phase, standIn.Reads(), want)
			}
		}
		for _, listed := range seller.models {
			for _, tokens := range []int64{served[listed.id] / 3, served[listed.id] - served[listed.id]/3} {
				if err := bill.Bill(month, listed.id, tokens, listed.billed); err != nil {
					t.Fatal(err)
				}
			}
		}
		closed := month.AddDate(0, 1, 0)
		jobClock.AdvanceTo(closed.Add(47 * time.Hour))
		requireReads("the month just closed", wantReads[:1])
		hourly("inside the closing delay")
		requireReads("before the month's last calls could be booked", wantReads[:1])
		requireCache20Row(t, "inside the closing delay", readCache20(ctx, t, world, desk), half, half.listed, time.Time{})
		jobClock.AdvanceTo(closed.Add(48 * time.Hour))
		switch qualification.fault(2) {
		case 0:
			// The seller's export fails at its first read. No price moves, and the next hour reads it again.
			bill.SetFailing(month, true)
			hourly("the failing export")
			requireCache20Row(t, "the failing export", readCache20(ctx, t, world, desk), half, half.listed, time.Time{})
			bill.SetFailing(month, false)
			jobClock.Advance(time.Hour)
			wantReads = append(wantReads, month)
			qualification.recovered()
		}
		hourly("the closed month")
		requireReads("the closed month", wantReads)
		after := readCache20(ctx, t, world, desk)
		requireCache20Row(t, "the bill's price", after, half, half.billed, month)
		requireCache20Row(t, "the bill's price", after, tenth, tenth.listed, month)
		if after.list.CatalogVersion <= before.list.CatalogVersion || after.list.Models[0].ProviderModelId != tenth.id {
			t.Fatalf("version %d opens with %s after version %d; the dearer blend must fall behind", after.list.CatalogVersion, after.list.Models[0].ProviderModelId, before.list.CatalogVersion)
		}
		if half.billed*2 != half.input || tenth.billed*10 != tenth.input {
			t.Fatal("the fixture's bill does not price a tenth and a half")
		}

		// Later hours, a new taskworker process among them, change nothing and read no bill twice in one process.
		if qualification.fault(2) == 1 {
			stop()
			stop = start()
			requireCache20Row(t, "a new process", readCache20(ctx, t, world, desk), half, half.billed, month)
			wantReads, wantSums = append(wantReads, month), append(wantSums, month)
			qualification.recovered()
		}
		for range 2 {
			jobClock.Advance(25 * time.Hour)
			hourly("a later day")
			later := readCache20(ctx, t, world, desk)
			requireCache20Row(t, "a later day", later, half, half.billed, month)
			requireCache20Row(t, "a later day", later, tenth, tenth.listed, month)
		}
		requireReads("the later days", wantReads)
		if standIn != nil && !slices.Equal(servedReads, wantSums) {
			t.Fatalf("the charges were summed for %v, want %v", servedReads, wantSums)
		}
		if seller.asked.Load() != 0 || seller.listReads.Load() != runCount {
			t.Fatalf("the seller answered %d questions and %d list reads over %d hourly runs", seller.asked.Load(), seller.listReads.Load(), runCount)
		}

		// The check moves a price for what follows. What each network already paid stands, and no log names either one.
		for name, statement := range readStatements() {
			was, now := cache20Charges(t, statements[name]), cache20Charges(t, statement)
			if len(statement.Rows) == 0 || was != now {
				t.Fatalf("%s's charges read %s, then %s", name, was, now)
			}
		}
		if log.ItemCount(sidecartest.PrivacyClassLog) == 0 {
			t.Fatal("the job logged neither confirmation")
		}
		if findings := log.Scan(); len(findings) != 0 {
			t.Fatalf("the job's log names a network or device: %v", findings)
		}
		for _, listed := range seller.models {
			closing.Screens().Says(cache20Page, cache20List, listed.id)
			closing.Screens().Says(cache21DeskLaptop, cache20Plans, listed.id)
			closing.Screens().Says(cache21DeskLaptop, cacheRunTerminal, listed.part)
		}
		t.Logf("%s's bill moved %s's cached price from %d to %d nano-USD a million on every surface", month.Format("2006-01"), half.part, half.listed*6/5, half.billed*6/5)
		closing.finish(ctx, t)
	})
}

// The seller's bill as the case scripts it, in the seller's stand-in or in the file an operator copies it into.
type cache20Bill interface {
	Close(month time.Time)
	Bill(month time.Time, modelId string, cachedTokens int64, nanoUsdPerMillion int64) error
	SetFailing(month time.Time, failing bool)
}

// compute_seller_bills.yml in this process's config, written anew at each change.
type cache20FiledBill struct {
	seller computeservice.ComputeProviderId
	months map[string][]string
	// whether an amount is still a word, which the file does not read with
	failing bool
	taken   func()
}

// See cache20Bill: a month with no line billed nothing.
func (self *cache20FiledBill) Close(month time.Time) {
	key := month.Format("2006-01")
	self.months[key] = append([]string{}, self.months[key]...)
	self.write()
}

// See cache20Bill: the line's dollars to the nano, rounded up as the seller rounds them.
func (self *cache20FiledBill) Bill(month time.Time, modelId string, cachedTokens int64, nanoUsdPerMillion int64) error {
	nanoUsd := (cachedTokens*nanoUsdPerMillion + 999_999) / 1_000_000
	key := month.Format("2006-01")
	self.months[key] = append(self.months[key], fmt.Sprintf("{model: %q, cached_tokens: %d, cached_usd: \"%d.%09d\"}",
		modelId, cachedTokens, nanoUsd/1_000_000_000, nanoUsd%1_000_000_000))
	self.write()
	return nil
}

// See cache20Bill: the operator's slip in a line of the month.
func (self *cache20FiledBill) SetFailing(_ time.Time, failing bool) {
	self.failing = failing
	self.write()
}

// Puts the file as it now reads in the config.
func (self *cache20FiledBill) write() {
	text := "providers:\n  " + string(self.seller) + ":\n"
	for month, lines := range self.months {
		text += fmt.Sprintf("    %q: [%s]\n", month, strings.Join(lines, ", "))
	}
	if self.failing {
		text = strings.Replace(text, "cached_usd: \"", "cached_usd: \"about ", 1)
	}
	self.remove()
	self.taken = server.Config.PushSimpleResource(computeservice.ComputeSellerBillFileName, []byte(text))
}

// Takes the file away.
func (self *cache20FiledBill) remove() {
	if self.taken != nil {
		self.taken()
		self.taken = nil
	}
}

// A statement's rows by value, to compare two readings of them.
func cache20Charges(t testing.TB, statement *sidecar.ComputeStatementView) string {
	t.Helper()
	rows, err := json.Marshal(statement.Rows)
	if err != nil {
		t.Fatal(err)
	}
	return string(rows)
}

// The signed policy as the deployment publishes it, on a stand-in for ur.io's serving path, which each process follows.
type cache20Deployment struct {
	t        testing.TB
	clock    *sidecartest.FakeClock
	fake     *computetest.FakeComputePolicy
	host     *computetest.FakeTicketHost
	settings *sidecar.AttestSettings
}

// Publishes the policy that pins the seller's two models. It outlasts the case's month.
func newCache20Deployment(t testing.TB, clock *sidecartest.FakeClock, seller *cache20Seller) *cache20Deployment {
	t.Helper()
	fake, err := computetest.NewFakeComputePolicy(&computetest.FakeComputePolicyArgs{Clock: clock, Seed: t.Name()})
	if err != nil {
		t.Fatal(err)
	}
	self := &cache20Deployment{t: t, clock: clock, fake: fake, host: fake.NewTicketHost()}
	if self.settings, err = fake.FollowerSettings(false); err != nil {
		t.Fatal(err)
	}
	policy := fake.NewPolicy(1)
	provider := policy.Provider(string(seller.ProviderId))
	provider.Models = []*sidecar.ComputePolicyModel{}
	for _, listed := range seller.models {
		provider.Models = append(provider.Models, &sidecar.ComputePolicyModel{Model: listed.part, ProviderModelId: listed.id})
	}
	signed, err := fake.Sign(policy, computetest.FakePolicySignerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	self.host.Publish(signed)
	return self
}

// Follows the policy as the api and the taskworker each do, until the returned func, once a ticket the key holders sign
// now has confirmed it. The seller passes its production gate for as long as the policy stands.
func (self *cache20Deployment) follow(ctx context.Context) func() {
	t := self.t
	t.Helper()
	batch, err := self.fake.NewBatch(&computetest.FakeTicketBatchArgs{PolicyVersion: 1, Revocation: true})
	if err != nil {
		t.Fatal(err)
	}
	self.host.Sit(batch)
	// an earlier process's last wait stays on the clock
	waits := len(self.clock.PendingTimers())
	remove := controller.InstallComputePolicy(ctx, &controller.ComputePolicyArgs{
		Settings: self.settings, Sources: []sidecar.ComputePolicySource{self.host}, Clock: self.clock,
		Open: func(context.Context) bool { return true },
		TeeEligibility: func(_ context.Context, policy *sidecar.ComputePolicy, _ *sidecar.ComputePolicyProvider) time.Time {
			return policy.NotAfter()
		},
	})
	// The follower waits on the clock only once its pass is done.
	if err := self.clock.AwaitTimers(ctx, waits+1); err != nil {
		t.Fatalf("the process does not follow the policy: %v", err)
	}
	if policy := controller.InstalledComputePolicy(); policy == nil || policy.Version != 1 {
		t.Fatalf("the process follows the policy %+v, want version 1", policy)
	}
	return remove
}
