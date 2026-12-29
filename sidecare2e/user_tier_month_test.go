//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// TIER-9 and TIER-10: an enclave's month set aside at its start. What it pays
// for, what it gives back when the enclave stops, is lost or is removed, and
// what a mail enclave's month does when its machine goes or no credit is left
// to renew it.
package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	// What the terminal says before it asks, with a month and without.
	tierMonthReserved   = "Reserve $4.32 for 30 days. Stopping returns the unused balance."
	tierMonthUnreserved = "No month reserved. Charges draw from the available balance."
	// What the phone's card says.
	tierMonthReservedCard   = "and reserves $4.32 for 30 days"
	tierMonthUnreservedCard = "with no month reserved"
)

// The arguments that create an enclave of the case's shape.
func (self *tierMonth) create(name string, further ...string) []string {
	return append([]string{"create", name, "--shape=" + tierMonthShape, "--provider=" + sidecar.EnclaveProviderCathedral}, further...)
}

// The enclave's one open month, with left still to pay for its time.
func (self *tierMonth) requireMonth(label string, enclaveId sidecar.Id, left int64) *sidecar.ComputeReserve {
	t := self.world.t
	t.Helper()
	month := self.month(enclaveId)
	if month == nil || month.AmountNanoUsd != tierMonthNanoUsd || month.LeftNanoUsd != left || month.DrawnNanoUsd != tierMonthNanoUsd-left ||
		month.PeriodEndMs-month.PeriodStartMs != (30*24*time.Hour).Milliseconds() {
		t.Fatalf("%s: the enclave's month is %+v, want %d of %d left", label, month, left, tierMonthNanoUsd)
	}
	return month
}

// The statement of the month it was reserved in lists an ended month, what its
// enclave's time drew and what went back to the balance. name is empty once
// the sponsor's settings no longer hold it.
func (self *tierMonth) requireStatement(ctx context.Context, month *sidecar.ComputeReserve, name string, drawn int64) {
	t := self.world.t
	t.Helper()
	day := func(millis int64) string { return time.UnixMilli(millis).UTC().Format(time.DateOnly) }
	option := "--month=" + time.UnixMilli(month.PeriodStartMs).UTC().Format("2006-01")
	word, err := self.laptop.ur(ctx, "compute", "statement", option, "--json")
	statement := tierDeskDecode[struct {
		Reserves []struct {
			Reserve sidecar.ComputeReserve `json:"reserve"`
		} `json:"reserves"`
	}](t, "ur compute statement", word, err)
	count := 0
	for _, row := range statement.Reserves {
		if row.Reserve.ReserveId != month.ReserveId {
			continue
		}
		count++
		if row.Reserve.Open || row.Reserve.AmountNanoUsd != tierMonthNanoUsd || row.Reserve.DrawnNanoUsd != drawn ||
			row.Reserve.ReturnedNanoUsd != tierMonthNanoUsd-drawn || row.Reserve.LeftNanoUsd != 0 {
			t.Fatalf("the statement's month is %+v, want %d drawn and the rest returned", row.Reserve, drawn)
		}
	}
	if count != 1 {
		t.Fatalf("the statement lists the month %d times, want once: %s", count, word)
	}
	text, err := self.laptop.ur(ctx, "compute", "statement", option)
	if err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("month reserved %s to %s  enclave ", day(month.PeriodStartMs), day(month.PeriodEndMs))
	paid := fmt.Sprintf(", $4.32, %s used", sidecar.ComputeMoneyText(drawn))
	if drawn < tierMonthNanoUsd {
		paid += fmt.Sprintf(", %s returned", sidecar.ComputeMoneyText(tierMonthNanoUsd-drawn))
	}
	if !slices.ContainsFunc(strings.Split(text, "\n"), func(row string) bool {
		return strings.HasPrefix(row, line+name) && strings.HasSuffix(row, paid)
	}) {
		t.Fatalf("ur compute statement printed no %q ending %q:\n%s", line+name, paid, text)
	}
}

// The spend view charges the enclave for the time it ran and nothing else, in
// one charge an interval.
func (self *tierMonth) requireRan(ctx context.Context, enclaveId sidecar.Id, name string, amount int64, count int64) {
	t := self.world.t
	t.Helper()
	word, err := self.laptop.compute.Spend(`{"by":"enclave"}`)
	view := tierDeskDecode[sidecar.ComputeSpendView](t, "the app's spend by enclave", word, err)
	found := false
	for _, line := range view.Lines {
		for _, row := range line.Rows {
			if row.Row.EnclaveId == nil || *row.Row.EnclaveId != enclaveId {
				continue
			}
			if found || line.Kind != sidecar.ComputeChargeKindEnclaveRun || row.Row.Total == nil ||
				row.Row.Total.AmountNanoUsd != amount || row.Row.Total.Count != count || row.Row.Total.RefundedNanoUsd != 0 {
				t.Fatalf("the spend view's %s line for %s is %+v, want %d in %d charges", line.Kind, name, row.Row.Total, amount, count)
			}
			found = true
		}
	}
	if !found {
		t.Fatalf("the spend view has no line for %s: %s", name, word)
	}
	text, err := self.laptop.ur(ctx, "compute", "spend", "--by=enclave")
	if want := "  " + name + "  " + sidecar.ComputeMoneyText(amount) + " in all"; err != nil || !strings.Contains(text, want) {
		t.Fatalf("ur compute spend printed no %q: %v\n%s", want, err, text)
	}
}

// The room is still the machine it started as.
func (self *tierMonth) requireRunning(ctx context.Context, label string, room *computeservice.EnclaveRecord) {
	t := self.world.t
	t.Helper()
	row, err := self.host.rooms.store.Read(ctx, room.Ref)
	if err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_RUNNING || row.VmGone || row.VmId != room.VmId || !row.StateTime.Equal(room.StateTime) {
		t.Fatalf("%s: the enclave is %+v, want it running since %s, %v", label, row, room.StateTime, err)
	}
	vm, err := self.host.rooms.provider.Vm(room.VmId)
	if err != nil || vm.State != computeservice.ComputeVmRunning {
		t.Fatalf("%s: the enclave's machine is %+v, %v", label, vm, err)
	}
}

// The provider loses the room's machine and says so. With unanswered, it first
// fails to answer at all, which is no loss.
func (self *tierMonth) lose(ctx context.Context, room *computeservice.EnclaveRecord, unanswered bool) {
	t := self.world.t
	t.Helper()
	rooms := self.host.rooms
	if unanswered {
		rooms.provider.FailNext("status", errors.New("the provider did not answer"))
		if _, err := rooms.rooms.Reconcile(ctx, room.Ref); err == nil {
			t.Fatal("the broker read a provider that did not answer")
		}
		self.requireRunning(ctx, "after a silent provider", room)
		card, err := self.host.lifecycle.Keeper.Housekeep(ctx, room.Ref.EnclaveId)
		if err != nil || !card.Running || card.RevokeLost || card.ReleaseMonth || card.Restart || self.month(room.Ref.EnclaveId) == nil {
			t.Fatalf("a silent provider moved the enclave or its month: %+v, %v", card, err)
		}
		self.world.qualification.faults++
	}
	if err := rooms.provider.Lose(room.VmId); err != nil {
		t.Fatal(err)
	}
	row, err := rooms.rooms.Reconcile(ctx, room.Ref)
	if err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_FAILED || row.StateCause != computeservice.EnclaveCauseProviderLost || !row.VmGone {
		t.Fatalf("the broker did not learn of the loss: %+v, %v", row, err)
	}
}

// Reviews and starts an agents' enclave in the desktop app.
func (self *tierMonth) launchApp(ctx context.Context, name string) *computeservice.EnclaveRecord {
	t := self.world.t
	t.Helper()
	plan, _ := self.planApp(name, nil)
	word, err := self.laptop.app.Enclaves().Create(plan)
	tierDeskDecode[struct {
		EnclaveId sidecar.Id `json:"enclave_id"`
	}](t, "the app's enclave start", word, err)
	return self.boot(ctx, name)
}

// The app's review sheet for a new agents' enclave, which starts nothing.
func (self *tierMonth) planApp(name string, reserve *bool) (string, *sidecar.EnclaveLaunchReview) {
	t := self.world.t
	t.Helper()
	spec, err := json.Marshal(&sidecar.EnclaveLaunchSpec{
		Name: name, Shape: tierMonthShape, Provider: sidecar.EnclaveProviderCathedral, ReserveMonth: reserve,
	})
	if err != nil {
		t.Fatal(err)
	}
	word, err := self.laptop.app.Enclaves().LaunchPlan(string(spec))
	plan := tierDeskDecode[struct {
		Review *sidecar.EnclaveLaunchReview `json:"review"`
	}](t, "the app's enclave review", word, err)
	want := uint64(0)
	if reserve != nil && *reserve {
		want = uint64(tierMonthNanoUsd)
	}
	if plan.Review == nil || plan.Review.Role != "agents" || plan.Review.ReserveMonth != (want != 0) || plan.Review.ReserveNanoUsd != want {
		t.Fatalf("the app's review of an agents' enclave reserves %+v, want %d", plan.Review, want)
	}
	return word, plan.Review
}

// TIER-9. Dana's agents' enclave has its month set aside: it outlives the
// balance its agents spend to zero, and stopping it gives back what its time
// did not use, as credits. With no month, the same agents stop it.
func TestE2eUserTier9(t *testing.T) {
	runTierDesk(t, "TIER-9", nil, func(ctx context.Context, world *tierDesk) {
		t := world.t
		home := openTierMonth(ctx, world, "acme-research")
		const topUp = 20 * computeLedgerCredit
		payment, _ := home.buy(ctx, 20)
		home.requireAvailable("after the top-up", topUp)

		// The month moves out of the balance at the start, as the card she
		// approves says.
		const name = "research-room"
		room := home.launch(ctx, tierMonthReserved, home.create(name, "--reserve-month")...)
		if card := home.host.card(t, 1); !strings.Contains(card, tierMonthReservedCard) {
			t.Fatalf("the approval card reserves no month:\n%s", card)
		}
		enclaveId := room.Ref.EnclaveId
		month := home.requireMonth("at the start", enclaveId, tierMonthNanoUsd)
		rest := home.requireAvailable("with the month set aside", topUp-tierMonthNanoUsd).AvailableNanoUsd

		// Her agents spend the rest, the last of it in a real model call.
		direct := home.direct
		if err := home.caller.acknowledge(ctx); err != nil {
			t.Fatal(err)
		}
		home.spend(ctx, rest-directFixtureHold)
		direct.provider.Script(&computetest.FakeInferenceTurn{
			Deltas: []string{directFixtureAnswer}, Usage: &computetest.FakeInferenceUsage{InputTokens: 1000, OutputTokens: 500},
		})
		if answer := callDirect(ctx, home.caller, directFixtureRequest()); answer.err != nil || answer.text != directFixtureAnswer {
			t.Fatalf("the agents' last paid call answered %q, %v", answer.text, answer.err)
		}
		direct.settleReceipt(ctx, direct.keptDirectCall(home.caller, 1))
		home.book(ctx)
		home.requireAvailable("with the rest spent", 0)
		refused := callDirect(ctx, home.caller, directFixtureRequest())
		requireDirectInferError(t, refused.err, sidecar.InferErrorInsufficientQuota, sidecar.InferQuotaReasonBalance)
		if calls := len(direct.provider.Calls()); calls != 1 {
			t.Fatalf("the seller saw %d model calls, want the paid one alone", calls)
		}

		// The enclave runs on its month, and only on it.
		running := 5 * 24 * time.Hour
		home.run(ctx, room.StateTime.Add(running))
		home.requireRunning(ctx, "five days in at a zero balance", room)
		home.requireMonth("five days in", enclaveId, tierMonthNanoUsd-tierMonthPrice(running, world.settings.EnclaveInterval))
		home.requireAvailable("five days in", 0)
		home.host.rooms.requirePaidRefusal(ctx)

		// Day 10, 6 hours, 15 minutes and 7 seconds in, she stops it.
		running = 10*24*time.Hour + 6*time.Hour + 15*time.Minute + 7*time.Second
		home.run(ctx, room.StateTime.Add(running))
		home.requireRunning(ctx, "on day ten", room)
		if world.qualification.chaos {
			// The machine goes, but the provider's answer never arrives.
			home.host.rooms.provider.LoseNextAnswer("delete")
		}
		output, err := home.confirm(ctx, "retain its settings for a later start? [y/N] ", "Stop "+name+" (", "enclave", "stop", name)
		if world.qualification.chaos {
			if err == nil {
				t.Fatalf("a stop with no answer from the provider ended well:\n%s", output)
			}
			if row, err := home.host.rooms.rooms.Reconcile(ctx, room.Ref); err != nil || row.State != protocol.EnclaveState_ENCLAVE_STATE_STOPPED || !row.VmGone {
				t.Fatalf("the broker's own pass did not finish the stop: %+v, %v", row, err)
			}
		} else if err != nil || !strings.Contains(output, "stop requested for enclave "+enclaveId.String()) {
			t.Fatalf("ur enclave stop: %v\n%s", err, output)
		}
		home.settle(ctx)
		drawn := tierMonthPrice(running, world.settings.EnclaveInterval)
		returned := tierMonthNanoUsd - drawn
		if home.month(enclaveId) != nil {
			t.Fatal("a stopped enclave still holds its month")
		}
		home.requireAvailable("with the month's rest back", returned)
		home.requireStatement(ctx, month, name, drawn)
		home.requireRan(ctx, enclaveId, name, drawn, int64(running/world.settings.EnclaveInterval)+1)
		world.checkCharge(payment, topUp, 0)
		if world.qualification.chaos {
			world.qualification.faults++
		}

		// Started again with no month, the same agents spend its money too, and
		// it stops at the floor.
		room = home.launch(ctx, tierMonthUnreserved, "start", name, "--no-reserve-month")
		if card := home.host.card(t, 2); !strings.Contains(card, tierMonthUnreservedCard) {
			t.Fatalf("the approval card does not say that no month is reserved:\n%s", card)
		}
		if room.Ref.EnclaveId != enclaveId || room.Ref.Incarnation != 2 || home.month(enclaveId) != nil {
			t.Fatalf("the enclave started again as %+v with month %+v", room.Ref, home.month(enclaveId))
		}
		home.spend(ctx, home.balance().AvailableNanoUsd)
		home.requireAvailable("with the returned credits spent", 0)
		spent := world.clock.Now()
		for home.host.running(ctx, t, room) {
			if latest := spent.Add(world.settings.GraceMaxAge + 2*world.settings.EnclaveInterval); latest.Before(world.clock.Now()) {
				t.Fatalf("the enclave still runs at %s with nothing to pay for it since %s", world.clock.Now(), spent)
			}
			home.run(ctx, world.clock.Now().Add(world.settings.EnclaveInterval))
		}
		home.settle(ctx)
		floor := home.balance()
		if floor.State != sidecar.ComputeAccountStateSuspended || 0 < floor.BalanceNanoUsd || floor.BalanceNanoUsd < -tierMonthHourNanoUsd {
			t.Fatalf("the enclave stopped at %+v, want within an hour of its own rate below zero", floor)
		}
		text, err := home.laptop.ur(ctx, "enclave", "show", name)
		if want := "incarnation 2, stopped, reason balance"; err != nil || !strings.Contains(text, want) {
			t.Fatalf("ur enclave show printed no %q: %v\n%s", want, err, text)
		}
		world.showed("laptop", "ur enclave show", text, name, "stopped, reason balance")
		world.checkCharge(payment, topUp, 0)
		checkUserPayPrivacy(t, world.World, direct.serviceLog, name, directFixturePrompt, directFixtureAnswer)
		home.expect()
	})
}

// TIER-9's other ends of a month: a machine lost on day 3, an enclave removed
// on day 20, and a second enclave beside it whose charges are its own.
func TestE2eUserTier9EarlyEnds(t *testing.T) {
	runTierDesk(t, "TIER-9", nil, func(ctx context.Context, world *tierDesk) {
		t := world.t
		home := openTierMonth(ctx, world, "acme-builds")
		const day = 24 * time.Hour
		const topUp = 20 * computeLedgerCredit
		price := func(running time.Duration) int64 { return tierMonthPrice(running, world.settings.EnclaveInterval) }
		payment, _ := home.buy(ctx, 20)
		credit := int64(topUp)

		// The provider loses the machine on day 3. Nobody keeps this enclave,
		// so its sponsor's laptop ends the month in its own housekeeping.
		lost := home.launch(ctx, tierMonthReserved, home.create("build-room", "--reserve-month")...)
		month := home.requireMonth("at the start", lost.Ref.EnclaveId, tierMonthNanoUsd)
		home.requireAvailable("with the month set aside", credit-tierMonthNanoUsd)
		home.run(ctx, lost.StateTime.Add(3*day))
		home.lose(ctx, lost, world.qualification.chaos)
		card, err := home.host.lifecycle.Keeper.Housekeep(ctx, lost.Ref.EnclaveId)
		if err != nil || !card.ReleaseMonth || card.Restart || !card.AskPerson || card.Stop.Cause != sidecar.EnclaveStopLoss {
			t.Fatalf("the laptop's housekeeping after the loss: %+v, %v", card, err)
		}
		home.settle(ctx)
		credit -= price(3 * day)
		if home.month(lost.Ref.EnclaveId) != nil {
			t.Fatal("a lost enclave that nobody restarts still holds its month")
		}
		home.requireAvailable("with the lost enclave's month back", credit)
		home.requireStatement(ctx, month, "build-room", price(3*day))
		// A later pass of the same housekeeping returns nothing twice.
		if _, err := home.host.lifecycle.Keeper.Housekeep(ctx, lost.Ref.EnclaveId); err != nil {
			t.Fatal(err)
		}
		home.settle(ctx)
		home.requireAvailable("after another pass", credit)

		// A second enclave, started from the app with nothing chosen, reserves
		// nothing and pays from the balance beside the first's month.
		first := home.launch(ctx, tierMonthReserved, home.create("train-room", "--reserve-month")...)
		month = home.requireMonth("beside a second enclave", first.Ref.EnclaveId, tierMonthNanoUsd)
		second := home.launchApp(ctx, "scratch-room")
		if card := home.host.card(t, 3); !strings.Contains(card, tierMonthUnreservedCard) {
			t.Fatalf("the second enclave's card does not say that no month is reserved:\n%s", card)
		}
		if home.month(second.Ref.EnclaveId) != nil {
			t.Fatal("an agents' enclave reserved a month nobody asked for")
		}
		home.run(ctx, first.StateTime.Add(5*day))
		word, err := home.laptop.app.Enclaves().ChangePlan(second.Ref.EnclaveId.String(), false)
		if err != nil {
			t.Fatalf("review the second enclave's stop in the app: %v", err)
		}
		if err := home.laptop.app.Enclaves().Stop(word); err != nil {
			t.Fatalf("stop the second enclave in the app: %v", err)
		}
		home.settle(ctx)
		credit -= price(5 * day)
		home.requireMonth("after the second enclave's five days", first.Ref.EnclaveId, tierMonthNanoUsd-price(5*day))
		home.requireAvailable("after the second enclave's five days", credit-tierMonthNanoUsd)
		home.requireRan(ctx, second.Ref.EnclaveId, "scratch-room", price(5*day), int64(5*day/world.settings.EnclaveInterval))

		// Removed on day 20, the first gives back the ten days it did not run.
		home.run(ctx, first.StateTime.Add(20*day))
		output, err := home.confirm(ctx, "retires its cards. [y/N] ", "Request approval to remove train-room (", "enclave", "rm", "train-room")
		if err != nil || !strings.Contains(output, "removed enclave "+first.Ref.EnclaveId.String()) {
			t.Fatalf("ur enclave rm: %v\n%s", err, output)
		}
		world.showed("laptop", "ur enclave rm", output, "removed enclave "+first.Ref.EnclaveId.String())
		home.settle(ctx)
		credit -= price(20 * day)
		if home.month(first.Ref.EnclaveId) != nil {
			t.Fatal("a removed enclave still holds its month")
		}
		home.requireAvailable("with the removed enclave's rest back", credit)
		home.requireStatement(ctx, month, "", price(20*day))
		if _, err := home.laptop.ur(ctx, "enclave", "show", "train-room"); err == nil {
			t.Fatal("a removed enclave still shows")
		}
		world.checkCharge(payment, topUp, 0)
		checkUserPayPrivacy(t, world.World, nil, "build-room", "train-room", "scratch-room")
		home.expect()
	})
}

// What one of the sponsor's devices raises when an enclave's next month can't
// be reserved.
type tierMonthNeeds struct {
	label string
	count atomic.Int64
	heard chan struct{}
}

// Counts each event that says an enclave needs credit, and wakes who waits for one.
func (self *tierMonthNeeds) receive(kind string, outcome string) {
	if kind != string(sidecar.SidecarEventComputeNeeded) || outcome != sidecar.ComputeActionEnclave {
		return
	}
	self.count.Add(1)
	select {
	case self.heard <- struct{}{}:
	default:
	}
}

// Waits for the next such event, and answers whether it came.
func (self *tierMonthNeeds) await(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, tierDeskEventTimeMax)
	defer cancel()
	select {
	case <-self.heard:
		return true
	case <-ctx.Done():
		return false
	}
}

// Requires that each of her devices says that enclaveId's next month needs
// credit. One that does not is reported with what it was told and what it can
// read of the enclave.
func (self *tierMonth) requireNeeds(ctx context.Context, enclaveId sidecar.Id, watches []*tierMonthNeeds) {
	t := self.world.t
	t.Helper()
	for _, watch := range watches {
		if watch.await(ctx) {
			continue
		}
		for index, device := range []*sidecart3.T3Device{self.device, self.phone} {
			label := []string{"the laptop", "the phone"}[index]
			balance, err := self.world.client(device).Balance(ctx)
			if err != nil {
				t.Errorf("%s reads no balance: %v", label, err)
				continue
			}
			store, err := device.Sidecar().EnclaveSettingsStore()
			if err != nil {
				t.Errorf("%s has no enclave settings: %v", label, err)
				continue
			}
			read, err := store.Read(ctx, enclaveId)
			t.Errorf("%s is told that %d months are due, and reads the enclave's settings as %+v, %v", label, len(balance.MonthsDue), read, err)
		}
		for _, other := range watches {
			t.Errorf("%s said it %d times", other.label, other.count.Load())
		}
		t.Fatalf("%s never said that the next month needs credit", watch.label)
	}
}

// Listens on her phone, on her laptop and in the laptop's desktop app.
func (self *tierMonth) watchNeeds() []*tierMonthNeeds {
	t := self.world.t
	watch := func(label string) *tierMonthNeeds {
		return &tierMonthNeeds{label: label, heard: make(chan struct{}, 1)}
	}
	watches := []*tierMonthNeeds{watch("the desktop app"), watch("the laptop"), watch("the phone")}
	sub := self.laptop.app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		watches[0].receive(event.Kind, event.Outcome)
	}))
	t.Cleanup(sub.Close)
	for index, device := range []*sidecart3.T3Device{self.device, self.phone} {
		watched := watches[index+1]
		t.Cleanup(device.Sidecar().AddEventCallback(func(event sidecar.SidecarEvent) {
			watched.receive(string(event.Kind), event.Outcome)
		}))
	}
	return watches
}

// How many compute hints each of her devices has been sent.
func (self *tierMonth) hints(ctx context.Context) []int {
	t := self.world.t
	t.Helper()
	redis := model.NewSidecarPushRedis(nil)
	counts := []int{}
	for _, device := range []*sidecart3.T3Device{self.device, self.phone} {
		entries, err := redis.StreamRange(ctx, pushservice.HintStreamKey(connect.Id(device.Sidecar().Identity().ClientId)), "", 4096)
		if err != nil {
			t.Fatalf("read a device's hints: %v", err)
		}
		counts = append(counts, len(entries))
	}
	return counts
}

// The name the server knows her network by, which its mail gives.
func (self *tierMonth) serverName(ctx context.Context) string {
	var name string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT network_name FROM network WHERE network_id = $1`, self.network.NetworkId).Scan(&name))
	})
	return name
}

// Delivers the billing contacts' mail that is owed, which the server's own
// task does, and answers what it sent.
func (self *tierMonth) deliverMail(ctx context.Context) []pay3BillingMail {
	t := self.world.t
	t.Helper()
	mailbox := &pay3BillingMailbox{}
	previous := controller.GetAWSMessageSender()
	controller.SetMessageSender(mailbox)
	defer controller.SetMessageSender(previous)
	clientSession := session.Testing_CreateClientSession(ctx, nil)
	defer clientSession.Cancel()
	for {
		result, err := controller.DeliverAccountMessages(&controller.DeliverAccountMessagesArgs{}, clientSession)
		if err != nil || result.RetryCount != 0 || result.AbandonCount != 0 {
			t.Fatalf("deliver the billing mail: %+v, %v", result, err)
		}
		if result.SentCount == 0 && !result.More {
			return mailbox.messages
		}
	}
}

// TIER-10. A network's mail enclave has its month set aside at setup, and a
// keeper. A new machine draws the same month. When the balance can't cover the
// next one, everybody who can add credit hears of it once, three days before.
// With no credit it runs on what is left, then on its grace, and a top-up
// reserves the month again. A keeper whose computer ur is taken off says so
// first and stops being one.
func TestE2eUserTier10(t *testing.T) {
	runTierDesk(t, "TIER-10", nil, func(ctx context.Context, world *tierDesk) {
		t := world.t
		home := openTierMonth(ctx, world, "acme-mail")
		turnWorldMailOn(ctx, t, home.device.Sidecar().Identity().NetworkId)
		const day = 24 * time.Hour
		const name = "mail-indexer"
		// Credits sell in steps of $5, so her $6 are what is left of $10.
		home.buy(ctx, 10)
		home.spend(ctx, 4*computeLedgerCredit)
		home.requireAvailable("before the setup", 6*computeLedgerCredit)

		// Setup reserves the month with nothing chosen, and she lets her
		// always-on laptop keep the enclave.
		room := home.launch(ctx, tierMonthReserved, home.create(name, "--role=indexer")...)
		if card := home.host.card(t, 1); !strings.Contains(card, tierMonthReservedCard) {
			t.Fatalf("the setup's card reserves no month:\n%s", card)
		}
		enclaveId := room.Ref.EnclaveId
		month := home.requireMonth("at setup", enclaveId, tierMonthNanoUsd)
		if !month.Renew {
			t.Fatalf("a mail enclave's month does not renew: %+v", month)
		}
		home.requireAvailable("at setup", 6*computeLedgerCredit-tierMonthNanoUsd)
		laptop, phone := home.device.Sidecar().Identity().SidecarId.String(), home.phone.Sidecar().Identity().SidecarId.String()
		// Her phone isn't known to be always on, so it is refused before she is asked, with what would make it the keeper.
		if text, err := home.laptop.ur(ctx, "enclave", "keeper", name, phone); err == nil || strings.Contains(text, "Save this keeper setting?") ||
			!strings.Contains(err.Error(), "that device can't keep the enclave. Nothing here shows that the device is always on.") {
			t.Fatalf("ur enclave keeper took the phone: %v\n%s", err, text)
		}
		output, err := home.confirm(ctx, " Save this keeper setting? [y/N] ",
			"A month costs $4.32. Existing commitment $4.32, unchanged. Next start defaults to reserve 30 days. No machine starts now.",
			"enclave", "keeper", name, laptop)
		if err != nil || !strings.Contains(output, "keeper setting saved for enclave "+enclaveId.String()) {
			t.Fatalf("ur enclave keeper: %v\n%s", err, output)
		}

		// Day 5, four minutes in: the provider loses the machine. Ten minutes
		// later the keeper has a new one elsewhere, on the same month.
		const down = 10 * time.Minute
		home.run(ctx, room.StateTime.Add(5*day+4*time.Minute))
		home.lose(ctx, room, false)
		home.settle(ctx)
		world.advance(down)
		machine, err := home.host.rooms.provider.Vm(room.VmId)
		if err != nil {
			t.Fatal(err)
		}
		elsewhere := "machine-2"
		if machine.Machine == elsewhere {
			elsewhere = "machine-3"
		}
		home.host.rooms.provider.PlaceNext(elsewhere)
		if card, err := home.host.lifecycle.Keeper.Housekeep(ctx, enclaveId); err != nil || !card.Restart || card.ReleaseMonth {
			t.Fatalf("the keeper's pass after the loss: %+v, %v", card, err)
		}
		room = home.boot(ctx, name)
		moved, err := home.host.rooms.provider.Vm(room.VmId)
		if err != nil || room.Ref.EnclaveId != enclaveId || room.Ref.Incarnation != 2 || moved.Machine != elsewhere {
			t.Fatalf("the keeper started %+v on %+v, want incarnation 2 on %s, %v", room.Ref, moved, elsewhere, err)
		}
		if same := home.month(enclaveId); same == nil || same.ReserveId != month.ReserveId || !same.Renew {
			t.Fatalf("the new machine's month is %+v, want %s", same, month.ReserveId)
		}
		home.requireAvailable("on the new machine", 6*computeLedgerCredit-tierMonthNanoUsd)

		// By day 27 her agents have left $3 of what she had and $5 more.
		began := time.UnixMilli(month.PeriodStartMs)
		home.run(ctx, began.Add(10*day))
		home.buy(ctx, 5)
		home.spend(ctx, home.balance().AvailableNanoUsd-3*computeLedgerCredit)
		watches := home.watchNeeds()
		home.run(ctx, began.Add(27*day-time.Hour))
		home.job(ctx, work.ComputeJobAutoRenew)
		if due := home.requireAvailable("on day 26", 3*computeLedgerCredit).MonthsDue; len(due) != 0 {
			t.Fatalf("the next month is due before its last three days: %+v", due)
		}
		home.deliverMail(ctx)
		home.run(ctx, began.Add(27*day))
		home.requireMonth("on day 27", enclaveId, tierMonthPrice(3*day+down, world.settings.EnclaveInterval))
		due := home.requireAvailable("on day 27", 3*computeLedgerCredit).MonthsDue
		if len(due) != 1 || due[0].EnclaveId != enclaveId || due[0].NeedNanoUsd != tierMonthNanoUsd || due[0].PeriodEndMs != month.PeriodEndMs {
			t.Fatalf("on day 27 the balance names %+v, want the mail enclave's next month", due)
		}

		// The server tells the billing contacts by mail and wakes her devices,
		// which name the enclave from her own settings. Its name never left them.
		before := home.hints(ctx)
		home.job(ctx, work.ComputeJobAutoRenew)
		for index, count := range home.hints(ctx) {
			if count != before[index]+1 {
				t.Fatalf("device %d was sent %d hints for the month, want one", index, count-before[index])
			}
		}
		// Which enclave it is, a contact reads from what it is for.
		mail := home.deliverMail(ctx)
		if len(mail) != 1 || mail[0].kind != computeledger.ComputeNoticeMonthReserveDue {
			t.Fatalf("the billing contacts' mail on day 27: %+v", mail)
		}
		serverName, body := home.serverName(ctx), strings.Join(strings.Fields(mail[0].body), " ")
		if !strings.Contains(mail[0].subject, "Add credit to renew an enclave reserve on your URnetwork network "+serverName) ||
			!strings.Contains(body, "The mail indexer enclave of your URnetwork network "+serverName+" needs $4.32 to reserve its next month") ||
			!strings.Contains(body, "You have $3.00 available") || strings.Contains(mail[0].subject+body, name) {
			t.Fatalf("the billing contacts' mail on day 27: %+v", mail)
		}
		// Nothing asks the devices to look. Each hears of it by the hint alone.
		home.requireNeeds(ctx, enclaveId, watches)
		text, err := home.laptop.ur(ctx, "compute", "status")
		if want := name + "'s next month needs $4.32."; err != nil || !strings.Contains(text, want) {
			t.Fatalf("ur compute status printed no %q: %v\n%s", want, err, text)
		}
		world.showed("laptop", "ur compute status", text, name+"'s next month needs $4.32.")
		word, err := home.laptop.compute.Upsell(`{"action":"enclave","reason":"balance","can_buy_credits":true}`)
		if sheet := tierDeskDecode[sidecar.ComputeUpsell](t, "the app's sheet behind it", word, err); sheet.Sheet == "" || sheet.Plan == "" {
			t.Fatalf("the prompt has no sheet behind it: %+v", sheet)
		}

		// Two more days of the same pass tell nobody again.
		for _, at := range []time.Duration{28 * day, 29 * day} {
			home.run(ctx, began.Add(at))
			home.job(ctx, work.ComputeJobAutoRenew)
			for _, device := range []*sidecart3.T3Device{home.device, home.phone} {
				world.client(device).Refresh()
			}
			for _, message := range home.deliverMail(ctx) {
				if message.kind == computeledger.ComputeNoticeMonthReserveDue {
					t.Fatalf("the billing contacts were told again on day %d", at/day)
				}
			}
		}

		// Day 30 passes with no top-up. The month ends paid for to the second,
		// less the ten minutes with no machine, and the enclave runs on.
		home.run(ctx, began.Add(30*day))
		home.job(ctx, work.ComputeJobAutoRenew)
		drawn := tierMonthNanoUsd - tierMonthPrice(down, world.settings.EnclaveInterval)
		if home.month(enclaveId) != nil {
			t.Fatal("a month nobody could pay for was reserved")
		}
		home.requireStatement(ctx, month, name, drawn)
		home.requireRunning(ctx, "after day 30", room)
		left := 3*computeLedgerCredit + tierMonthNanoUsd - drawn
		if balance := home.balance(); balance.BalanceNanoUsd != left {
			t.Fatalf("after day 30 the balance is %d, want %d", balance.BalanceNanoUsd, left)
		}
		home.run(ctx, began.Add(31*day))
		left -= tierMonthPrice(day, world.settings.EnclaveInterval)
		if balance := home.balance(); balance.BalanceNanoUsd != left {
			t.Fatalf("a day on the balance left %d, want %d", balance.BalanceNanoUsd, left)
		}

		// Nothing is left to pay with, and the mail enclave still has its 72
		// hours, which no other spend shares.
		home.spend(ctx, home.balance().AvailableNanoUsd)
		empty := world.clock.Now()
		for _, at := range []time.Duration{20 * time.Hour, 40 * time.Hour, 60 * time.Hour, 70 * time.Hour} {
			home.run(ctx, empty.Add(at))
			home.requireRunning(ctx, fmt.Sprintf("%s after the last credit", at), room)
		}
		home.host.rooms.requirePaidRefusal(ctx)
		owed := -home.balance().BalanceNanoUsd
		if owed <= 0 || tierMonthPrice(72*time.Hour, world.settings.EnclaveInterval) < owed {
			t.Fatalf("70 hours of grace left %d owed, want no more than 72 hours of the enclave's price", owed)
		}

		// $10 pays what the grace came to and reserves the month again, with
		// no new machine.
		if world.qualification.chaos {
			world.dropStripeCall(ctx, "POST /v1/checkout/sessions", func() error {
				_, err := world.client(home.device).Checkout(ctx, &sidecar.ComputeCheckoutArgs{Credits: 10})
				return err
			})
		}
		world.purchaseOwing(ctx, world.client(home.device), &sidecar.ComputeCheckoutArgs{Credits: 10}, owed)
		home.job(ctx, work.ComputeJobAutoRenew)
		renewed := home.month(enclaveId)
		if renewed == nil || renewed.ReserveId == month.ReserveId || renewed.AmountNanoUsd != tierMonthNanoUsd || !renewed.Renew {
			t.Fatalf("the top-up reserved %+v, want the enclave's next month", renewed)
		}
		if balance := home.balance(); balance.BalanceNanoUsd != 10*computeLedgerCredit-owed-tierMonthNanoUsd || !balance.State.CanPay() {
			t.Fatalf("the top-up left %+v, want $10 less the month and what was owed", balance)
		}
		home.requireRunning(ctx, "after the top-up", room)
		home.job(ctx, work.ComputeJobAutoRenew)
		if again := home.month(enclaveId); again == nil || again.ReserveId != renewed.ReserveId {
			t.Fatalf("another pass moved the month from %s to %+v", renewed.ReserveId, again)
		}

		// evs rereads the networks it takes no new data from every five
		// seconds (§20.6), and hers was one while nothing was left to pay with.
		// A new evs block reads that list now, after the top-up.
		if err := world.Restart(WorldBlockEvs); err != nil {
			t.Fatal(err)
		}

		// An agents' enclave started for a task reserves nothing until the
		// person who started it says so.
		on := true
		home.planApp("task-room", &on)
		task := home.launchApp(ctx, "task-room")
		if home.month(task.Ref.EnclaveId) != nil {
			t.Fatal("an agents' enclave reserved a month nobody asked for")
		}
		output, err = home.confirm(ctx, "? [y/N] ", "Set aside the next 30 days of compute credits for", "enclave", "reserve", "task-room", "on")
		if err != nil || !strings.Contains(output, `Reserved 4.32 credits for "task-room". 4.32 remain.`) {
			t.Fatalf("ur enclave reserve on: %v\n%s", err, output)
		}
		home.requireMonth("turned on by its starter", task.Ref.EnclaveId, tierMonthNanoUsd)
		for _, watch := range watches {
			if count := watch.count.Load(); count != 1 {
				t.Fatalf("%s said %d times that a next month needs credit, want once", watch.label, count)
			}
		}

		// She takes ur off the laptop that keeps the mail enclave. The command
		// says what follows for the enclave and asks once. The enclave runs on,
		// and each device of hers says that nothing keeps it and what does.
		output, err = home.confirm(ctx, "End its keeping and remove its daemon? [y/N] ",
			"This computer keeps the enclave "+name+": once its daemon is gone nothing here watches it, so after a loss or a suspension it waits for you.\n",
			"uninstall-daemon")
		if err != nil || !strings.Contains(output, "The enclave "+name+" has no keeper now. To appoint another: ur enclave keeper "+name+" <device>\n") {
			t.Fatalf("ur uninstall-daemon on the keeper: %v\n%s", err, output)
		}
		for label, device := range map[string]*sidecart3.T3Device{"laptop": home.device, "phone": home.phone} {
			cards, err := device.Sidecar().EnclaveSummaries(ctx, name, "en")
			if err != nil || len(cards) != 1 || cards[0].Keeper != nil || !strings.Contains(cards[0].KeeperHint, "`ur enclave keeper "+name+" <device>`") {
				t.Fatalf("the mail enclave on her %s with its keeper gone: %+v, %v", label, cards, err)
			}
		}
		home.requireRunning(ctx, "with its keeper gone", room)
		// Nothing is left to end, so a second time asks nothing.
		if output, err := home.laptop.ur(ctx, "uninstall-daemon"); err != nil || strings.Contains(output, "keep") {
			t.Fatalf("ur uninstall-daemon again: %v\n%s", err, output)
		}
		checkUserPayPrivacy(t, world.World, home.direct.serviceLog, name, "task-room")
		home.expect()
	})
}
