//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// IMP-22, over the world of user_import_room_world_test.go with the product's own rooms: what an import costs Dana, where
// she reads it, and what happens at its monthly budget. The taskworker's meter reads each row's own charge terms, which this world's stand-in
// authority keeps none of (compute_world_enclaves_test.go), so the test installs the product's meter over the broker's
// store and ledger at the world's price, and runs the job as its schedule would.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const userImportRaiseCard = "compute_budget_raise"

// The product's enclave meter over a world's rooms.
type userImportMeter struct {
	world *userImportRoomWorld
	meter *computeservice.EnclaveIntervalMeter
	store *computeservice.EnclaveStore
}

// The broker's own meter of enclaves over the world's ledger, at the price of the world's one shape.
func newUserImportMeter(t testing.TB, world *userImportRoomWorld) *userImportMeter {
	t.Helper()
	ledger := world.computeLedgerWorld
	redis, err := ledger.env.Redis()
	if err != nil {
		t.Fatal(err)
	}
	tee, err := computetest.NewFakeTeeEvidence(&computetest.FakeTeeEvidenceArgs{Clock: ledger.clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tee.Close)
	// the meter reads rooms from the store alone, so this machine host is never asked for one
	host, err := computetest.NewFakeEnclaveProvider(&computetest.FakeEnclaveProviderArgs{
		Tee: tee, Seed: t.Name(), Settings: computetest.DefaultFakeEnclaveProviderSettings(), ProviderId: computeservice.ComputeProviderIdCathedral,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(host.Close)
	first, err := computeservice.NewEnclaveFirstIntervalAccounting(ledger.env, ledger.settings, world.enclaves.authority.attribution)
	if err != nil {
		t.Fatal(err)
	}
	monthly, err := computeservice.NewEnclaveMonthReserveAccounting(ledger.env, ledger.settings)
	if err != nil {
		t.Fatal(err)
	}
	rooms, err := computeservice.NewEnclaveOrchestrator(&computeservice.EnclaveOrchestratorArgs{
		Env: ledger.env, Redis: redis, Provider: host.Provider(), Clock: ledger.clock, FirstHold: first, MonthReserve: monthly, Settings: world.enclaves.broker,
	})
	if err != nil {
		t.Fatal(err)
	}
	self := &userImportMeter{world: world, store: computeservice.NewEnclaveStore(ledger.env)}
	if self.meter, err = computeservice.NewEnclaveIntervalMeter(&computeservice.EnclaveIntervalMeterArgs{
		Rooms: rooms, Budgets: ledger.inferenceBudgets, BalanceStopTime: self.store.BalanceStopTime, ScheduleBalanceStop: self.store.ScheduleBalanceStop,
		ReconcileBalanceStops: rooms.ReconcileBalanceStops,
		PinnedRates: func(ctx context.Context, source computeledger.ComputeEnclaveChargeSource, _ time.Time) (int64, int64, error) {
			if source.CatalogId != enclaveWorldShape {
				return 0, 0, fmt.Errorf("an interval of the shape %s", source.CatalogId)
			}
			return world.enclaves.hourNanoUsd(), world.enclaves.cathedral.Templates[0].HourNanoUsd, ctx.Err()
		},
	}); err != nil {
		t.Fatal(err)
	}
	return self
}

// When the broker had an enclave's room running, by its own record.
func (self *userImportMeter) window(ctx context.Context, t testing.TB, target sidecar.EnclaveLifecycleTarget) *computeservice.EnclaveRunWindow {
	t.Helper()
	window, err := self.store.ReadRunWindow(ctx, computeservice.EnclaveIncarnation{
		NetworkId: self.world.desk.core.Identity().NetworkId, EnclaveId: target.EnclaveId, Incarnation: target.Incarnation,
	})
	if err != nil || window == nil || window.RunningFrom.IsZero() {
		t.Fatalf("the broker's running time of incarnation %d: %+v, %v", target.Incarnation, window, err)
	}
	return window
}

// Brings the broker's clock and its ledger's to at, and runs the meter's job and the booking of what it settled. An
// enclave whose lease the broker has just then is metered by the next pass, as on a deployment.
func (self *userImportMeter) run(ctx context.Context, t testing.TB, at time.Time) {
	t.Helper()
	if ahead := at.Sub(self.world.compute.clock.Now()); 0 < ahead {
		self.world.compute.clock.Advance(ahead)
	}
	self.world.computeLedgerWorld.clock.AdvanceTo(at)
	job := work.RegisteredJob(work.ComputeJobEnclaveMeter)
	if job == nil {
		t.Fatal("the enclave meter is no job of the task worker's")
	}
	defer work.InstallComputeEnclaveMeter(self.meter.Run)()
	awaitPassiveVaultT3(t, ctx, "the enclave meter's pass", func(ctx context.Context) (bool, error) {
		_, err := job.Run(ctx, nil)
		if errors.Is(err, computeservice.ErrEnclaveLease) {
			return false, nil
		}
		return err == nil, err
	})
	// a pass books at most a batch of charges, and the job runs again until none is left
	for self.world.bookNetworks(ctx, self.world.desk.core.Identity().NetworkId) != 0 {
	}
}

// The whole seconds of a window that a pass at the moment at has charged.
func userImportSeconds(window *computeservice.EnclaveRunWindow, at time.Time) int64 {
	if !window.RunningUntil.IsZero() && window.RunningUntil.Before(at) {
		at = window.RunningUntil
	}
	from := window.RunningFrom.Truncate(time.Second)
	if from.Before(window.RunningFrom) {
		from = from.Add(time.Second)
	}
	return max(0, int64(at.Truncate(time.Second).Sub(from)/time.Second))
}

// One enclave's charges as they should stand: its whole running seconds and its model calls, each charged once.
type userImportBill struct {
	enclaveId sidecar.Id
	name      string
	seconds   int64
	// How many calls its own Sidecars, one for each start, made to the direct model, all on the budget of agentId.
	calls      int64
	sidecarIds []sidecar.Id
	agentId    sidecar.Id
}

// What its machine's time came to.
func (self *userImportBill) running(world *userImportRoomWorld) int64 {
	return self.seconds * world.enclaves.hourNanoUsd() / int64(time.Hour/time.Second)
}

// What its budget has spent: its machine's time and its model.
func (self *userImportBill) amount(world *userImportRoomWorld) int64 {
	return self.running(world) + self.calls*directFixtureCharge
}

// Fails unless the network was charged for exactly these enclaves' time, at the provider's price with the price
// list's markup, for their own model calls, and for nothing else; and unless Dana's spend by enclave says the same of
// their time in her app and at her desk.
func (self *userImportMeter) requireBills(ctx context.Context, t testing.TB, bills ...*userImportBill) {
	t.Helper()
	world := self.world
	identity := world.desk.core.Identity()
	second := world.enclaves.hourNanoUsd() / int64(time.Hour/time.Second)
	seconds := map[sidecar.Id]map[int64]bool{}
	calls := map[sidecar.Id]int64{}
	for _, bill := range bills {
		seconds[bill.enclaveId] = map[int64]bool{}
	}
	for id, charge := range world.chargesByOperation(ctx, world.desk.device) {
		if charge.Kind == sidecar.ComputeChargeKindInference {
			index := slices.IndexFunc(bills, func(bill *userImportBill) bool { return slices.Contains(bill.sidecarIds, charge.SidecarId) })
			if index < 0 {
				t.Fatalf("the model call %s is of no enclave that made one: %+v", id, charge)
			}
			world.requireModelCharge(t, charge, charge.SidecarId, bills[index].agentId)
			calls[bills[index].enclaveId]++
			continue
		}
		if charge.EnclaveId == nil || seconds[*charge.EnclaveId] == nil {
			t.Fatalf("the charge %s is of nothing that ran: %+v", id, charge)
		}
		started := charge.StartTime.UnixMilli()
		if charge.Kind != sidecar.ComputeChargeKindEnclaveRun || charge.AmountNanoUsd != second || charge.Units != (sidecar.ComputeUnits{Seconds: 1}) ||
			charge.SidecarId != identity.SidecarId || charge.MemberId == nil || *charge.MemberId != world.desk.device.MemberId || charge.AgentId != nil ||
			charge.CatalogId != enclaveWorldShape || charge.Provider != int16(computeservice.ComputeProviderCodeCathedral) ||
			charge.AbsorbedNanoUsd != 0 || charge.OverrunNanoUsd != 0 || seconds[*charge.EnclaveId][started] {
			t.Fatalf("the charge %s is no second of an enclave's time: %+v", id, charge)
		}
		seconds[*charge.EnclaveId][started] = true
	}
	billed, cost := self.ledgerTotals(ctx, t)
	var total, modelTotal int64
	spend, err := world.desk.app.Compute().Spend(`{"by":"enclave"}`)
	view := decodeUserImport[sidecar.ComputeSpendView](t, "the app's spend by enclave", spend, err)
	printed := world.desk.mustRun(ctx, "compute", "spend", "--by=enclave")
	for _, bill := range bills {
		if calls[bill.enclaveId] != bill.calls {
			t.Fatalf("%s was charged for %d model calls, want %d", bill.name, calls[bill.enclaveId], bill.calls)
		}
		modelTotal += bill.calls * directFixtureCharge
		amount := bill.running(world)
		total += amount
		if int64(len(seconds[bill.enclaveId])) != bill.seconds {
			t.Fatalf("%s was charged for %d seconds, want %d", bill.name, len(seconds[bill.enclaveId]), bill.seconds)
		}
		shown := 0
		for _, line := range view.Lines {
			for _, row := range line.Rows {
				if row.Row.EnclaveId == nil || *row.Row.EnclaveId != bill.enclaveId {
					continue
				}
				if shown++; line.Kind != sidecar.ComputeChargeKindEnclaveRun || row.Name == nil || row.Name.Text != bill.name || row.Row.Total == nil ||
					row.Row.Total.AmountNanoUsd != amount || row.Row.Total.Count != bill.seconds {
					t.Fatalf("the app's %s line of %s is %+v named %+v, want %d in %d charges", line.Kind, bill.name, row.Row.Total, row.Name, amount, bill.seconds)
				}
			}
		}
		if shown != 1 {
			t.Fatalf("the app's spend by enclave shows %s %d times: %s", bill.name, shown, spend)
		}
		if want := "  " + bill.name + "  " + sidecar.ComputeMoneyText(amount) + " in all"; !strings.Contains(printed, want) {
			t.Fatalf("ur compute spend --by=enclave prints no %q:\n%s", want, printed)
		}
	}
	// each charge's cost is rounded up by itself; a model call's is the provider's price, before the markup of a fifth
	providerHour, secondsPerHour := world.enclaves.cathedral.Templates[0].HourNanoUsd, int64(time.Hour/time.Second)
	wantCost := total/second*((providerHour+secondsPerHour-1)/secondsPerHour) + modelTotal*5/6
	total += modelTotal
	if view.AllTotal == nil || view.AllTotal.AmountNanoUsd != total || billed != total || cost != wantCost {
		t.Fatalf("the view's total is %+v, and the ledger's %d for what cost %d, want %d; the enclaves' time and models are %d", view.AllTotal, billed, cost, wantCost, total)
	}
}

// What the ledger has of the network: its charges, and what they cost the operator at the provider.
func (self *userImportMeter) ledgerTotals(ctx context.Context, t testing.TB) (billed int64, cost int64) {
	t.Helper()
	db, err := self.world.computeLedgerWorld.env.Db()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Db(ctx, func(conn operator.DbConn) error {
		rows, err := conn.Query(ctx, `SELECT coalesce(sum(amount_nano_usd), 0)::bigint, coalesce(sum(cost_nano_usd), 0)::bigint FROM compute_charge WHERE network_id = $1`,
			self.world.desk.core.Identity().NetworkId)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			return rows.Err()
		}
		return rows.Scan(&billed, &cost)
	}, operator.DbReadOnly); err != nil {
		t.Fatalf("read the ledger's charges: %v", err)
	}
	return billed, cost
}

// Fails unless the import's page shows what it spent this month against limit, in the app and at the desk.
func (self *userImportRoomWorld) requireSpent(ctx context.Context, t testing.TB, name string, spent int64, limit int64) *sidecar.ProgramImportProgress {
	t.Helper()
	page := self.installed(t, name)
	if page.MonthSpentNanoUsd != uint64(spent) || page.Live == nil || page.Live.Budget == nil || page.Live.PricePerHour != uint64(self.enclaves.hourNanoUsd()) ||
		*page.Live.Budget != (sidecar.ProgramImportBudget{Period: time.Now().UTC().Format("2006-01"), LimitNanoUsd: uint64(limit), SpentNanoUsd: uint64(spent)}) {
		t.Fatalf("the page of %s shows %d spent, %+v; want %d of %d", name, page.MonthSpentNanoUsd, page.Live, spent, limit)
	}
	want := fmt.Sprintf("  $%.2f this month", float64(spent)/1e9)
	if printed := self.desk.mustRun(ctx, "import", "show", name); !strings.Contains(printed, want) {
		t.Fatalf("ur import show %s prints no %q:\n%s", name, want, printed)
	}
	return page
}

// Taps an action the import's page offers, with the amount a raise takes, and answers the page after it.
func (self *userImportRoomWorld) control(t testing.TB, name string, action string, amount int64) *sidecar.ProgramImportProgress {
	t.Helper()
	page := self.installed(t, name)
	index := slices.IndexFunc(page.Live.Actions, func(offered sidecar.ProgramImportAction) bool { return offered.Action == action })
	if index < 0 {
		t.Fatalf("the page of %s offers no %s: %+v", name, action, page.Live.Actions)
	}
	request, err := json.Marshal(&sidecar.ProgramPackControl{Input: name, Action: action, Review: page.Live.Actions[index].Review, AmountNanoUsd: uint64(amount)})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := self.desk.app.Programs().ControlPack(string(request))
	return decodeUserImport[sidecar.ProgramImportProgress](t, "the page's "+action+" of "+name, raw, err)
}

// What the provider knows of a stopped import: whose it is and what it would start from, and no agent.
func (self *userImportRoom) stoppedWithLock(period string) *sidecar.ProgramImportObservationForTest {
	return &sidecar.ProgramImportObservationForTest{
		Target: self.target, MemberId: self.claim.MemberId, BillingAgentId: self.claim.AgentId, Snapshot: self.snapshot, Seal: self.seal,
		Revision: self.revision, Period: period, HoldNanoUsds: map[sidecar.Id]uint64{},
	}
}

// The incarnation the room was made for.
func (self *userImportRoom) at() sidecar.EnclaveLifecycleTarget {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.target
}

// Waits for the raise's card on Dana's phone, and fails unless it says words, for one use.
func (self *userImportRoomWorld) awaitRaise(ctx context.Context, t testing.TB, words string) *sdk.SidecarApprovalItem {
	t.Helper()
	cardCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	card, err := self.awaitCard(cardCtx, func(item *sdk.SidecarApprovalItem) bool { return item.Action == userImportRaiseCard })
	if err != nil {
		t.Fatalf("the raise's card: %v", err)
	}
	if !strings.Contains(card.Text, words) || card.Uses != 1 || card.Channel != "device" {
		t.Fatalf("the raise's card doesn't say %q for one use on a device: %+v", words, card)
	}
	return card
}

// IMP-22: an import shows what it will cost before Dana gets it, draws on its own monthly budget by the second it runs,
// stops there, and goes on once she approves a raise.
func TestE2eUserImp22(t *testing.T) {
	stock := newUserVariantRun(t, "IMP-22", "default")
	closing := newCaseClose(t, "IMP-22", nil)
	settings := defaultUserImportRoomWorldSettings()
	settings.ConfigureWorld, settings.Product, settings.RemoteModel = closing.join, true, true
	// a cent a second, so a dollar is under two minutes of an import's time
	settings.ProviderHourNanoUsd, settings.ChargeInterval, settings.Timeout = 30_000_000_000, time.Second, 8*time.Minute
	// her desk looks after the import each minute in a release
	settings.Computer = func(device *sidecar.SidecarSettings) { device.Program.ImportKeeper.CheckInterval = 5 * time.Second }
	runUserImportRoomWorld(t, settings, func(ctx context.Context, t testing.TB, world *userImportRoomWorld) {
		const stack, plain = computetest.FakePackStack, "plain"
		const asked, askedMore, after = "What is left before the release, cinnabar?", "And after that, verdigris?", "Go on where you stopped, periwinkle."
		const last = "And the last of it, vermilion."
		const budget, raised = computeLedgerCredit, computeLedgerCredit * 3 / 2
		const price = "$1.00 input, $1.00 output"
		get := []string{"--harness", "claude", "--budget", "1"}
		world.readsNotice(t, directFixtureDisclosure)
		meter := newUserImportMeter(t, world)
		world.public.expectImportWindows(closing)
		closing.Plant(closing.currentCapture(), "import's source", "stackpack/stackpack")
		for _, typed := range []string{asked, askedMore, after} {
			closing.Plant(closing.currentCapture(), "message Dana typed", typed)
		}
		closing.Plant(closing.currentCapture(), "message the import never took", last)
		closing.settings.Privacy.UnshownKindReasons["message the import never took"] = "the import had stopped at its budget"

		// 1. the review and the card say what an hour costs and that nothing does while it is stopped, the model's
		// price, and at most a dollar a month
		review := world.desk.mustRun(ctx, append([]string{"import", "stackpack/stackpack", "--dry-run"}, get...)...)
		for _, words := range []string{"$36.00 per running hour", "Per million tokens " + price, "$1.00 a month, nothing while stopped"} {
			if !strings.Contains(review, words) {
				t.Fatalf("the review doesn't say %q:\n%s", words, review)
			}
		}
		room := world.get(ctx, t, stack, "stackpack/stackpack", get...)
		card := world.takeCards(t, userImportCreateCard)[0]
		for _, words := range []string{"at $36.00 an hour", "The import has a monthly budget of $1.00. Nothing while stopped.",
			"Its model costs " + price + " per million tokens."} {
			if !strings.Contains(card.Text, words) {
				t.Fatalf("the import's approval doesn't say %q:\n%s", words, card.Text)
			}
		}
		target := room.at()
		// an agents' enclave of Dana's own beside it is what an import's time is charged like
		other := world.launchAgents(ctx, t, plain)
		otherTarget := other.at()
		world.takeCards(t, userImportCreateCard)
		world.expectRoomEnds(closing, room, other)
		closing.Screens().Showed("laptop", "the review", review)
		closing.Screens().Says("laptop", "the review", "stackpack/stackpack", "$36.00 per running hour", "nothing while stopped")
		closing.Screens().Showed("phone", "the import's approval", card.Text)
		closing.Screens().Says("phone", "the import's approval", "$1.00")
		says := func(room *userImportRoom, text string) {
			t.Helper()
			runId := world.says(ctx, t, room, text)
			world.requireHistory(ctx, t, runId, text)
			closing.Screens().Showed("phone", "the import's history", world.historyText(ctx, t, runId))
			closing.Screens().Says("phone", "the import's history", text)
		}

		// 2. a turn on the approved model, at the broker with the enclave's own key, and the import's running time so far
		// draw on its budget, where her spend by enclave shows its time
		// A chaos run loses the broker's answer to the call's authorization, or below to the raise: each counts once.
		authorized := stock.Disturb(t, world.compute.World, 0, 2, userLostBrokerAnswer(1, "/v1/infer/authorize"))
		says(room, asked)
		authorized()
		starts := []sidecar.EnclaveLifecycleTarget{target}
		at := meter.window(ctx, t, otherTarget).RunningFrom.Truncate(time.Second).Add(10 * time.Second)
		bill := &userImportBill{enclaveId: target.EnclaveId, name: stack, calls: 1, sidecarIds: []sidecar.Id{target.SidecarId}, agentId: room.billingAgentId()}
		if bill.agentId == (sidecar.Id{}) {
			t.Fatal("the import's room charges no agent of its own")
		}
		otherBill := &userImportBill{enclaveId: otherTarget.EnclaveId, name: plain}
		charge := func(at time.Time) {
			t.Helper()
			meter.run(ctx, t, at)
			bill.seconds, otherBill.seconds = 0, userImportSeconds(meter.window(ctx, t, otherTarget), at)
			for _, start := range starts {
				bill.seconds += userImportSeconds(meter.window(ctx, t, start), at)
			}
			meter.requireBills(ctx, t, bill, otherBill)
		}
		charge(at)
		if bill.amount(world) <= 0 || budget <= bill.amount(world) {
			t.Fatalf("the import ran %d seconds before the first reading", bill.seconds)
		}
		if page := world.requireSpent(ctx, t, stack, bill.amount(world), budget); page.Phase != "ready" {
			t.Fatalf("the import is %s under its budget", page.Phase)
		}
		says(room, askedMore)
		bill.calls++

		// 3. at a dollar the import stops, with nobody asking it anything
		const second = 10_000_000
		// runs the import, from where bill has it, for as long as the rest of limit pays
		spend := func(from time.Time, limit int64) {
			t.Helper()
			charge(from.Add(time.Duration((limit-bill.amount(world)+second-1)/second) * time.Second))
			if spent := bill.amount(world); spent < limit || limit+second <= spent {
				t.Fatalf("the import has spent %d of its %d", spent, limit)
			}
		}
		spend(at, budget)
		world.sponsor.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		awaitUserImportGone(ctx, t, room)
		// what it ran past the reading is charged to the second of its stop, and nothing from then on
		stopped := meter.window(ctx, t, target).RunningUntil
		if stopped.IsZero() {
			t.Fatal("the broker has no end of the import's running time")
		}
		charge(stopped.Add(time.Second))
		spent, otherSpent := bill.seconds, otherBill.seconds
		charge(stopped.Add(6 * time.Second))
		if bill.seconds != spent || otherBill.seconds != otherSpent+5 {
			t.Fatalf("five seconds on, the stopped import has %d seconds after %d, and the running enclave %d after %d", bill.seconds, spent, otherBill.seconds, otherSpent)
		}
		// at its budget it takes no message and no Start of hers
		atBudget := func(when string, limit int64) {
			t.Helper()
			page := world.requireSpent(ctx, t, stack, bill.amount(world), limit)
			if page.Phase != "stopped" || !slices.Equal(userImportActions(page), []string{"raise"}) || page.Live.Talk {
				t.Fatalf("the page of the import at its budget, %s: %s, %+v", when, page.Phase, page.Live)
			}
		}
		atBudget("before she asks for more", budget)

		// raising the budget files kind 21, which changes nothing until Dana approves it, and then the import goes on
		if page := world.control(t, stack, "raise", raised); page.Live == nil || page.Live.RaiseOutcome != sidecar.ComputeBudgetRaisePending {
			t.Fatalf("the raise answered %+v", page.Live)
		}
		request := world.awaitRaise(ctx, t, "to $1.50 a month, from $1.00")
		atBudget("with the raise undecided", budget)
		raising := stock.Disturb(t, world.compute.World, 1, 2, userLostBrokerAnswer(1, "/v1/budget/raise"))
		world.answerCard(ctx, t, request, sdk.SidecarDecisionApprove)
		if page := world.control(t, stack, "raise", raised); page.Live == nil || page.Live.RaiseOutcome != sidecar.ComputeBudgetRaiseDone {
			t.Fatalf("the approved raise answered %+v", page.Live)
		}
		raising()
		world.requireSpent(ctx, t, stack, bill.amount(world), raised)
		// her next message starts it, with nothing more to approve, and is delivered once it is ready
		if page := world.mustPress(t, stack, "wake"); page.Phase != "ready" || page.Live == nil || !page.Live.Talk {
			t.Fatalf("her message left the import %s, %+v", page.Phase, page.Live)
		}
		next := world.newestRoom(t, target.EnclaveId.String())
		if next == room || next.billingAgentId() != bill.agentId {
			t.Fatalf("the import is in no new room on its own budget:\n%s", world.enclaves.rooms.describe())
		}
		world.expectRoomEnds(closing, next)
		starts, bill.sidecarIds = append(starts, next.at()), append(bill.sidecarIds, next.at().SidecarId)
		says(next, after)
		world.takeCards(t)
		// the raise opened the same budget further, and what the import spends in its next room goes on in it
		world.bookNetworks(ctx, world.desk.core.Identity().NetworkId)
		bill.calls++
		if page := world.requireSpent(ctx, t, stack, bill.amount(world), raised); page.Phase != "ready" || !page.Live.Talk {
			t.Fatalf("the import after its raise: %s, %+v", page.Phase, page.Live)
		}

		// at the raised budget too it stops, and a message of hers is answered no more. Her desk stops the enclave before it
		// answers the room, which may hear of the stop and not of the budget
		from := meter.window(ctx, t, next.at()).RunningFrom
		if whole := from.Truncate(time.Second); whole.Before(from) {
			from = whole.Add(time.Second)
		}
		spend(from, raised)
		asks := next.modelCalls()
		if _, err := next.turn(ctx, &userFlHarnessCall{Op: "prompt", Text: last}); err == nil || next.modelCalls() != asks {
			t.Fatalf("a turn past the budget made %d model calls: %v", next.modelCalls()-asks, err)
		}
		world.sponsor.awaitState(ctx, target.EnclaveId, protocol.EnclaveState_ENCLAVE_STATE_STOPPED)
		awaitUserImportGone(ctx, t, next)
		charge(meter.window(ctx, t, next.at()).RunningUntil.Add(time.Second))
		atBudget("the raised one", raised)
		world.finishClose(ctx, t, closing, room, other, next)
	})
	stock.Complete()
}
