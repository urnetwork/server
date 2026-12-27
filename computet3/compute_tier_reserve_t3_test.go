//go:build sidecar_pending

// A compute tier's period and the mail enclave's month on the private stack (DESIGN-COMPUTE §48.5, §48.13's "On a
// tier"; D-TIER-12, D-TIER-15; TIER-11's ledger part): the period's grant and its month commit together, the month
// takes the tier's own period, what is spent comes from the rest, and a network with no mail enclave keeps the whole
// grant as credit.
package computet3

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
)

// cpu-1's hour at the test catalog's cheapest seller, $0.006.
const computeT3TierHourNanoUsd = int64(6_000_000)

// One network on Compute Mini through Stripe, with a clock the test moves.
type computeT3TierMonths struct {
	*computeT3Clocked
	networkId server.Id
	enclaveId server.Id
}

// A network whose running mail enclave has the month its person reserved at the start, now on cpu-1's price.
func newComputeT3TierMonths(t3 *computeT3, now time.Time) *computeT3TierMonths {
	t3.t.Helper()
	return newComputeT3TierMonthsFrom(t3, now, true, false)
}

// As newComputeT3TierMonths, the person's choice of a month at the start given, and its mail enclave stopped and
// started again since where restarted.
func newComputeT3TierMonthsFrom(t3 *computeT3, now time.Time, reserve bool, restarted bool) *computeT3TierMonths {
	t3.t.Helper()
	computeT3RenewRegister()
	fixture := newComputeT3Enclave(t3, 100_000_000)
	ref := fixture.launchWalletRoom(true, reserve)
	if restarted {
		ref = fixture.restartWalletRoom(ref)
	}
	t3.mustExec(`UPDATE compute_enclave SET price_per_hour_nano_usd = $2 WHERE enclave_id = $1`, ref.EnclaveId, computeT3TierHourNanoUsd)
	return &computeT3TierMonths{computeT3Clocked: newComputeT3Clocked(t3, now), networkId: fixture.networkId, enclaveId: ref.EnclaveId}
}

func (self *computeT3TierMonths) subscriptionId() string {
	return "sub_t3_tier_month_" + self.networkId.String()
}

// Records the plan, as its checkout's completion does.
func (self *computeT3TierMonths) subscribe() {
	self.t3.t.Helper()
	payerId := server.NewId()
	if err := controller.ComputeMonthlySubscribed(self.env, self.t3.ctx, self.settings, &controller.ComputeMonthlySubscription{
		NetworkId: self.networkId, PayerMemberId: payerId, Tier: sidecar.ComputeTierMini,
		StripeCustomerId: "cus_t3_" + payerId.String(), StripeSubscriptionId: self.subscriptionId(),
	}); err != nil {
		self.t3.t.Fatal(err)
	}
}

// Credits the month from start to end, as its paid invoice does. Whether this delivery credited it.
func (self *computeT3TierMonths) grant(start time.Time, end time.Time) bool {
	self.t3.t.Helper()
	answer, grant, err := controller.ComputeMonthlyGrant(self.env, self.t3.ctx, self.settings, &controller.ComputeMonthlyGrantRequest{
		NetworkId: self.networkId, PaymentIntentId: "pi_t3_" + self.networkId.String() + start.UTC().Format(time.RFC3339),
		Tier: sidecar.ComputeTierMini, SubscriptionId: self.subscriptionId(), PeriodStart: start, PeriodEnd: end,
		EnclavePrice: computeT3TierEnclavePrice{},
	})
	if err != nil || !grant.EnclavePriced || grant.GrantNanoUsd != computeT3Usd(9.38) {
		self.t3.t.Fatalf("the month's grant: %+v, %v", grant, err)
	}
	return answer.Credited
}

// The network's months, open first and then the newest first.
func (self *computeT3TierMonths) months() []*model.ComputeReserve {
	self.t3.t.Helper()
	months, err := model.ComputeEnclaveReservesOfNetwork(self.env, self.t3.ctx, self.networkId, nil, 10)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return months
}

// The open month, which must run from start to end at cpu-1's price from source.
func (self *computeT3TierMonths) checkOpen(start time.Time, end time.Time, source model.ComputeReserveSource) *model.ComputeReserve {
	self.t3.t.Helper()
	months := self.months()
	if len(months) == 0 || months[0].EndTime != nil || months[0].PeriodEnd == nil {
		self.t3.t.Fatalf("no open month: %+v", months)
	}
	open := months[0]
	amount := int64(end.Sub(start)/time.Second) * computeT3TierHourNanoUsd / 3600
	if !open.PeriodStart.Equal(start) || !open.PeriodEnd.Equal(end) || open.AmountNanoUsd != amount || open.Source != source || !open.Renew {
		self.t3.t.Fatalf("the open month %+v, want %s to %s at %d from %s", open, start, end, amount, source)
	}
	for _, month := range months[1:] {
		if month.EndTime == nil {
			self.t3.t.Fatalf("a second open month: %+v", month)
		}
	}
	return open
}

// What the balance route shows as available.
func (self *computeT3TierMonths) available() int64 {
	self.t3.t.Helper()
	balance, err := controller.ComputeBalanceOf(self.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	return balance.AvailableNanoUsd
}

// Spends amount on a model call, settled and booked.
func (self *computeT3TierMonths) spend(amount int64) {
	self.t3.t.Helper()
	(&computeT3Renewing{computeT3Clocked: self.computeT3Clocked, networkId: self.networkId}).spend(amount)
}

// The start of the enclave interval at falls in.
func (self *computeT3TierMonths) interval(at time.Time) time.Time {
	return at.UTC().Truncate(self.settings.EnclaveInterval)
}

// Each renewal reserves the mail enclave's month for the tier's own period before the rest is credit. A replay reserves
// nothing, and what one month leaves counts after the next.
func TestTierRenewalReservesTheMailEnclavesMonth(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
		network := newComputeT3TierMonths(t3, start.Add(time.Second))
		t3.mustExec(model.ComputeChargePartitionStatement(start))
		network.subscribe()
		first := start.AddDate(0, 0, 31)
		if !network.grant(start, first) {
			t.Fatal("the first month credited nothing")
		}
		network.checkOpen(start, first, model.ComputeReserveSourceTierRenewal)
		afterFirst := network.available()

		// one invoice delivered again reserves nothing more
		if network.grant(start, first) || network.available() != afterFirst || len(network.months()) != 2 {
			t.Fatalf("the replay moved the month: %d available, %+v", network.available(), network.months())
		}

		// $2 of what the month left is spent, and the rest carries over
		network.spend(computeT3Usd(2))
		if network.available() != afterFirst-computeT3Usd(2) {
			t.Fatalf("%d available after $2, want %d", network.available(), afterFirst-computeT3Usd(2))
		}
		network.clock.AdvanceTo(first.Add(20 * time.Minute))
		second := first.AddDate(0, 0, 31)
		if !network.grant(first, second) {
			t.Fatal("the second month credited nothing")
		}
		month := network.checkOpen(first, second, model.ComputeReserveSourceTierRenewal)
		// 744 hours at the enclave's $0.006
		if month.AmountNanoUsd != 4_464_000_000 {
			t.Fatalf("31 days reserve %d, want $4.464", month.AmountNanoUsd)
		}
		// nothing ran on the first month in this ledger, so its whole price returned before the second was set aside
		returned := 744 * computeT3TierHourNanoUsd
		if want := afterFirst - computeT3Usd(2) + returned + computeT3Usd(9.38) - month.AmountNanoUsd; network.available() != want {
			t.Fatalf("%d available after the second renewal, want %d", network.available(), want)
		}
	})
}

// Without a mail enclave the whole grant is credit, and one whose person turned its month off keeps it off.
func TestTierRenewalWithNoMonthToReserveIsAllCredit(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
		computeT3RenewRegister()
		without := &computeT3TierMonths{computeT3Clocked: newComputeT3Clocked(t3, start), networkId: server.NewId()}
		without.subscribe()
		if !without.grant(start, start.AddDate(0, 0, 31)) || len(without.months()) != 0 || without.available() != computeT3Usd(9.38) {
			t.Fatalf("no mail enclave: %d available, %+v", without.available(), without.months())
		}

		off := newComputeT3TierMonths(t3, start)
		if _, err := controller.ComputeEnclaveReserveOff(off.env, t3.ctx, off.settings, off.networkId, off.enclaveId); err != nil {
			t.Fatal(err)
		}
		before := off.available()
		off.subscribe()
		if !off.grant(start, start.AddDate(0, 0, 31)) {
			t.Fatal("the month credited nothing")
		}
		if months := off.months(); len(months) != 1 || months[0].EndTime == nil || off.available() != before+computeT3Usd(9.38) {
			t.Fatalf("a month turned off came back: %d available, want %d, %+v", off.available(), before+computeT3Usd(9.38), months)
		}
	})
}

// A stop ends the mail enclave's month and leaves its person's choice, so once it runs again the tier's next period
// reserves its month (§48.13's "Defaults").
func TestTierRenewalReservesARestartedMailEnclavesMonth(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
		network := newComputeT3TierMonthsFrom(t3, start, true, true)
		if months := network.months(); len(months) != 1 || months[0].EndTime == nil {
			t.Fatalf("the stop left the month %+v", months)
		}
		network.subscribe()
		end := start.AddDate(0, 0, 31)
		if !network.grant(start, end) {
			t.Fatal("the month credited nothing")
		}
		network.checkOpen(start, end, model.ComputeReserveSourceTierRenewal)
	})
}

// An off stands with no month open to end: chosen at the start, across a restart nobody signs, or while the enclave runs
// with none. The person's on ends it, and the next period reserves the month again.
func TestTierRenewalKeepsAMonthOffWithNoneOpen(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
		end := start.AddDate(0, 0, 31)
		// the period's whole grant is credit, and no month beyond those there were
		checkOff := func(network *computeT3TierMonths, why string) {
			t.Helper()
			before, count := network.available(), len(network.months())
			network.subscribe()
			if !network.grant(start, end) {
				t.Fatalf("%s: the month credited nothing", why)
			}
			if months := network.months(); len(months) != count || (0 < count && months[0].EndTime == nil) || network.available() != before+computeT3Usd(9.38) {
				t.Fatalf("%s: %d available, want %d, %+v", why, network.available(), before+computeT3Usd(9.38), months)
			}
		}
		running := newComputeT3TierMonthsFrom(t3, start, true, true)
		if ended, err := controller.ComputeEnclaveReserveOff(running.env, t3.ctx, running.settings, running.networkId, running.enclaveId); err != nil || ended.Reserve != nil {
			t.Fatalf("the off with no month open: %+v, %v", ended, err)
		}
		checkOff(running, "off with no month open")
		network := newComputeT3TierMonthsFrom(t3, start, false, true)
		checkOff(network, "off at the start")

		on, err := controller.ComputeEnclaveReserveMonth(network.env, t3.ctx, network.settings, &controller.ComputeEnclaveReserveRequest{
			NetworkId: network.networkId, EnclaveId: network.enclaveId, PricePerHourNanoUsd: computeT3TierHourNanoUsd,
			Source: model.ComputeReserveSourcePerson, Renew: true,
		})
		if err != nil || !on.Made {
			t.Fatalf("the person's on: %+v, %v", on, err)
		}
		network.clock.AdvanceTo(end.Add(20 * time.Minute))
		next := end.AddDate(0, 0, 31)
		if !network.grant(end, next) {
			t.Fatal("the second month credited nothing")
		}
		network.checkOpen(end, next, model.ComputeReserveSourceTierRenewal)
	})
}

// An off sent while a change of the enclave stands open, as one does through a provider's call, waits for it without the
// network's fence, so the network's holds and bookings go on, and stands once the change ends.
func TestComputeEnclaveMonthOffWaitsWithoutTheFence(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		network := newComputeT3TierMonths(t3, time.Now().UTC().Add(time.Hour))
		ctx, cancel := context.WithTimeout(t3.ctx, time.Minute)
		defer cancel()
		done := make(chan error, 1)
		if err := t3.db.Tx(ctx, func(change operator.DbTx) error {
			locked, err := change.Exec(ctx, `SELECT 1 FROM compute_enclave WHERE enclave_id = $1 FOR UPDATE`, network.enclaveId)
			if err != nil || locked.RowsAffected != 1 {
				return fmt.Errorf("the open change holds %d rows: %v", locked.RowsAffected, err)
			}
			go func() {
				_, err := controller.ComputeEnclaveReserveOff(network.env, ctx, network.settings, network.networkId, network.enclaveId)
				done <- err
			}()
			for waiting := false; !waiting; {
				rows, err := change.Query(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE NOT granted AND pg_backend_pid() = ANY(pg_blocking_pids(pid)))`)
				if err != nil {
					return err
				}
				if rows.Next() {
					err = rows.Scan(&waiting)
				}
				rows.Close()
				if err := errors.Join(err, rows.Err()); err != nil {
					return err
				}
				select {
				case err := <-done:
					return fmt.Errorf("the off did not wait for the open change: %v", err)
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Millisecond):
				}
			}
			// under the two seconds a statement that holds the fence would wait for the row
			return t3.db.Tx(ctx, func(tx operator.DbTx) error {
				return model.ComputeFenceInTx(network.env, ctx, tx, network.networkId)
			}, operator.DbIsolationReadCommitted, operator.DbRetryNone, operator.DbLockTimeout(time.Second))
		}, operator.DbIsolationReadCommitted, operator.DbRetryNone); err != nil {
			t.Fatalf("the network's fence while the off waits: %v", err)
		}
		if err := <-done; err != nil {
			t.Fatalf("the off after the change: %v", err)
		}
		if months := network.months(); len(months) != 1 || months[0].EndTime == nil ||
			t3.queryInt(`SELECT count(*) FROM compute_enclave WHERE enclave_id = $1 AND month_off`, network.enclaveId) != 1 {
			t.Fatalf("the off that waited left %+v", months)
		}
	})
}

// A month its person starts in the middle of the tier's period runs its own 30 days, then only to the tier's end, where
// the renewal's grant takes it over. The grant counts, so nobody is asked to add credit for it, unless the tier is set to
// cancel at its period's end.
func TestMailEnclavesMonthJoinsTheTiersPeriod(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		network := newComputeT3TierMonths(t3, time.Now().UTC().Add(time.Hour))
		person := network.months()[0]
		if person.Source != model.ComputeReserveSourcePerson || person.PeriodEnd == nil {
			t.Fatalf("the person's month: %+v", person)
		}
		// the tier's period began before the enclave and ends two days after its month
		tierStart, tierEnd := person.PeriodStart.AddDate(0, 0, -5), person.PeriodEnd.AddDate(0, 0, 2)
		if err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			return model.ComputeTierPutInTx(network.env, t3.ctx, tx, &model.ComputeTier{
				NetworkId: network.networkId, Tier: controller.ComputeTierLevelOf(sidecar.ComputeTierMini), Market: model.ComputeMarketStripe,
				MarketRef: network.subscriptionId(), PeriodStart: tierStart, PeriodEnd: tierEnd, State: model.ComputeTierStateActive,
			}, network.clock.Now())
		}); err != nil {
			t.Fatal(err)
		}
		network.subscribe()

		network.clock.AdvanceTo(person.PeriodEnd.Add(-2 * 24 * time.Hour))
		network.credit(&controller.ComputeCreditRequest{NetworkId: network.networkId, Kind: model.ComputeLotKindPurchase,
			Market: model.ComputeMarketStripe, MarketRef: "pi_t3_" + network.networkId.String(), AmountNanoUsd: 400_000_000})
		run := func() *controller.ComputeEnclaveReserveRenewResult {
			t.Helper()
			result, err := controller.ComputeEnclaveReserveRenewRun(network.env, t3.ctx, network.settings)
			if err != nil {
				t.Fatal(err)
			}
			return result
		}
		unasked := func(why string) {
			t.Helper()
			if result := run(); result.WarnedCount != 0 {
				t.Fatalf("a warning for %s: %+v", why, result)
			}
			balance, err := controller.ComputeBalanceOf(network.env, t3.ctx, network.settings, network.networkId)
			if err != nil || len(balance.MonthsDue) != 0 {
				t.Fatalf("the balance asks for %s: %+v, %v", why, balance, err)
			}
		}
		// two days cost $0.288, which the balance covers
		unasked("a month the tier shortens")
		network.clock.AdvanceTo(person.PeriodEnd.Add(time.Minute))
		if result := run(); result.RenewedCount != 1 {
			t.Fatalf("the month to the tier's end: %+v", result)
		}
		network.checkOpen(network.interval(*person.PeriodEnd), tierEnd, model.ComputeReserveSourceBalanceRenewal)
		// the next month needs $4.32 or more, which the balance lacks and the tier's grant brings
		unasked("a month the tier's grant covers")
		// set to cancel at its period's end, the tier brings no grant, so the person is told; kept after all, it does
		changed := func(state model.ComputeTierState) {
			t.Helper()
			if err := controller.ComputeMonthlyStateChanged(network.env, t3.ctx, network.settings, network.subscriptionId(), state, 0); err != nil {
				t.Fatal(err)
			}
		}
		changed(model.ComputeTierStateEnding)
		if result := run(); result.WarnedCount != 1 {
			t.Fatalf("no warning for a month no grant covers: %+v", result)
		}
		if balance, err := controller.ComputeBalanceOf(network.env, t3.ctx, network.settings, network.networkId); err != nil || len(balance.MonthsDue) != 1 {
			t.Fatalf("the balance asks for no month a cancelled tier leaves: %+v, %v", balance, err)
		}
		network.checkOpen(network.interval(*person.PeriodEnd), tierEnd, model.ComputeReserveSourceBalanceRenewal)
		changed(model.ComputeTierStateActive)
		unasked("a month the kept tier's grant covers")

		network.clock.AdvanceTo(tierEnd.Add(time.Minute))
		next := tierEnd.AddDate(0, 0, 31)
		if !network.grant(tierEnd, next) {
			t.Fatal("the renewal credited nothing")
		}
		network.checkOpen(network.interval(tierEnd), next, model.ComputeReserveSourceTierRenewal)
		if result := run(); result.EndedCount != 0 || result.RenewedCount != 0 || result.UnfundedCount != 0 {
			t.Fatalf("the job moved a tier's month: %+v", result)
		}
	})
}

// A store's grant is credited before its report names the period, and the report reserves the month once.
func TestStoreTierRenewalReservesTheMailEnclavesMonth(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := time.Now().UTC().Truncate(time.Hour).Add(time.Hour)
		network := newComputeT3TierMonths(t3, start.Add(time.Minute))
		network.credit(&controller.ComputeCreditRequest{NetworkId: network.networkId, Kind: model.ComputeLotKindSubscription,
			Market: model.ComputeMarketAppStore, MarketRef: "store_t3_" + network.networkId.String(), AmountNanoUsd: computeT3Usd(9.38)})
		end := start.AddDate(0, 0, 31)
		report := &controller.ComputeStoreSubscriptionReport{
			NetworkId: network.networkId, Market: model.ComputeMarketAppStore, StoreRef: "original_t3_" + network.networkId.String(),
			NextTier: sidecar.ComputeTierMini, Renews: true, Tier: sidecar.ComputeTierMini, PeriodStart: start, PeriodEnd: end,
		}
		for range 2 {
			if answer, err := controller.ComputeMonthlyStoreReport(network.env, t3.ctx, network.settings, report); err != nil || !answer.Recorded {
				t.Fatalf("the store's report: %+v, %v", answer, err)
			}
			network.checkOpen(start, end, model.ComputeReserveSourceTierRenewal)
			if months := network.months(); len(months) != 2 {
				t.Fatalf("the report made %d months, want the person's and the tier's", len(months))
			}
		}
	})
}

// A month ended exactly at an interval's start returns that interval's part too, since only the next month draws it.
func TestComputeEnclaveMonthEndedAtABoundaryReturnsItsRest(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		ledger := newComputeT3Ledger(t3)
		request := ledger.enclaveRequest(model.ComputeIntervalHoldRequested)
		ledger.credit(model.ComputeLotKindPurchase, 60_000_000, request.At.Add(-time.Hour), nil)
		ledger.rebuildFromLedger()
		slot := request.At.UTC().Truncate(ledger.settings.EnclaveInterval)
		month := ledger.enclaveMonth(&request)
		if !month.Made {
			t.Fatalf("the month: %+v", month)
		}
		if hold := ledger.holdEnclaveInterval(&request); !hold.Admitted {
			t.Fatalf("the interval: %+v", hold)
		}
		clocked := newComputeT3Clocked(t3, slot)
		var ended *controller.ComputeEnclaveReserveEndAnswer
		ended, err := controller.ComputeEnclaveReserveEnd(clocked.env, t3.ctx, clocked.settings, ledger.networkId, request.Source.EnclaveId)
		if err != nil || ended.PendingNanoUsd != 0 || ended.ReturnedNanoUsd != month.NeedNanoUsd {
			t.Fatalf("the month ended before its first interval: %+v, %v", ended, err)
		}
		var left int64
		if err := t3.db.Tx(t3.ctx, func(tx operator.DbTx) error {
			reserved, err := model.ComputeReservedInTx(t3.ctx, tx, ledger.networkId)
			if err == nil {
				left = reserved.BalanceNanoUsd
			}
			return err
		}); err != nil || left != 0 {
			t.Fatalf("%d still set aside by an ended month, %v", left, err)
		}
	})
}
