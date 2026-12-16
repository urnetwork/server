package controller

// What a network's subscription holds, as the reconcile tests read it under the
// per-cycle Pro grants (PRO-GRANT-CYCLE.md; owner, 2026-11-11). A credit writes
// two Pro balances where it wrote one: the paid period's own balance, which has
// the period's window and revenue and no data, and the cycle's grant, which has
// the full pro.data once per network per cycle. The number of balances that hold
// data therefore says neither that a subscription was credited nor that it was
// kept or ended: a period whose cycle is over, or never came due, holds none and
// is still Pro. These read all of it, so a reconcile test states what a credit
// wrote, that a run left it whole, and what an end took back.

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
)

// The Pro data the reconcile tests run with: pro.yml's amount, whatever this
// environment's file says.
const reconcileTestProByteCount = 10 * model.Tib

// A network's supporter renewals, transfer balances and Pro cycles. Two reads
// are deeply equal exactly when nothing was credited, granted, repaired,
// extended, cut or ended between them.
type reconcileTestEntitlement struct {
	renewals []reconcileTestRenewal
	balances []reconcileTestBalance
	cycles   []reconcileTestCycle
}

type reconcileTestRenewal struct {
	market        model.SubscriptionMarket
	transactionId string
	purchaseToken string
	startTime     time.Time
	endTime       time.Time
	// nil on a row written before paid periods were recorded
	paidEndTime *time.Time
	netRevenue  model.NanoCents
}

func (self reconcileTestRenewal) String() string {
	return fmt.Sprintf(
		"{%s %s%s [%s, %s) paid to %s for %d}",
		self.market, self.transactionId, self.purchaseToken,
		reconcileTestTime(&self.startTime), reconcileTestTime(&self.endTime), reconcileTestTime(self.paidEndTime),
		self.netRevenue,
	)
}

type reconcileTestBalance struct {
	balanceId         server.Id
	startTime         time.Time
	endTime           time.Time
	startByteCount    model.ByteCount
	byteCount         model.ByteCount
	netRevenue        model.NanoCents
	subsidyNetRevenue model.NanoCents
	purchaseToken     string
	pro               bool
	grantKind         model.GrantKind
	// whether a Pro cycle granted it; any other Pro balance is a paid period's
	// own, or a repair's marker
	cycleGrant bool
}

func (self reconcileTestBalance) String() string {
	return fmt.Sprintf(
		"{%s%s [%s, %s) %d of %d bytes, revenue %d and %d, pro %t, kind %q, cycle grant %t}",
		self.balanceId, self.purchaseToken,
		reconcileTestTime(&self.startTime), reconcileTestTime(&self.endTime),
		self.byteCount, self.startByteCount,
		self.netRevenue, self.subsidyNetRevenue,
		self.pro, self.grantKind, self.cycleGrant,
	)
}

type reconcileTestCycle struct {
	startTime time.Time
	endTime   time.Time
	// set when the cycle ended early, with its subscription
	endedTime *time.Time
	balanceId *server.Id
}

func (self reconcileTestCycle) String() string {
	balance := "no balance"
	if self.balanceId != nil {
		balance = self.balanceId.String()
	}
	return fmt.Sprintf(
		"{[%s, %s) ended %s, %s}",
		reconcileTestTime(&self.startTime), reconcileTestTime(&self.endTime), reconcileTestTime(self.endedTime),
		balance,
	)
}

func reconcileTestTime(t *time.Time) string {
	if t == nil {
		return "none"
	}
	return t.Format(time.RFC3339Nano)
}

func readReconcileTestEntitlement(t testing.TB, ctx context.Context, networkId server.Id) *reconcileTestEntitlement {
	t.Helper()
	var entitlement *reconcileTestEntitlement
	server.Db(ctx, func(conn server.PgConn) {
		// the callback runs again when its connection is lost
		entitlement = &reconcileTestEntitlement{}
		result, err := conn.Query(
			ctx,
			`
			SELECT
				COALESCE(market, ''),
				COALESCE(transaction_id, ''),
				COALESCE(purchase_token, ''),
				start_time,
				end_time,
				paid_end_time,
				net_revenue_nano_cents
			FROM subscription_renewal
			WHERE network_id = $1 AND subscription_type = $2
			ORDER BY start_time, end_time, market, transaction_id
			`,
			networkId,
			model.SubscriptionTypeSupporter,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				renewal := reconcileTestRenewal{}
				server.Raise(result.Scan(
					&renewal.market,
					&renewal.transactionId,
					&renewal.purchaseToken,
					&renewal.startTime,
					&renewal.endTime,
					&renewal.paidEndTime,
					&renewal.netRevenue,
				))
				entitlement.renewals = append(entitlement.renewals, renewal)
			}
		})
		result, err = conn.Query(
			ctx,
			`
			SELECT
				balance.balance_id,
				balance.start_time,
				balance.end_time,
				balance.start_balance_byte_count,
				balance.balance_byte_count,
				balance.net_revenue_nano_cents,
				balance.subsidy_net_revenue_nano_cents,
				COALESCE(balance.purchase_token, ''),
				balance.pro,
				COALESCE(balance.grant_kind, ''),
				EXISTS (
					SELECT 1
					FROM pro_grant_cycle cycle
					WHERE cycle.network_id = balance.network_id AND cycle.balance_id = balance.balance_id
				)
			FROM transfer_balance balance
			WHERE balance.network_id = $1
			ORDER BY balance.balance_id
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				balance := reconcileTestBalance{}
				server.Raise(result.Scan(
					&balance.balanceId,
					&balance.startTime,
					&balance.endTime,
					&balance.startByteCount,
					&balance.byteCount,
					&balance.netRevenue,
					&balance.subsidyNetRevenue,
					&balance.purchaseToken,
					&balance.pro,
					&balance.grantKind,
					&balance.cycleGrant,
				))
				entitlement.balances = append(entitlement.balances, balance)
			}
		})
		result, err = conn.Query(
			ctx,
			`
			SELECT cycle_start_time, cycle_end_time, ended_time, balance_id
			FROM pro_grant_cycle
			WHERE network_id = $1
			ORDER BY cycle_start_time
			`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				cycle := reconcileTestCycle{}
				server.Raise(result.Scan(
					&cycle.startTime,
					&cycle.endTime,
					&cycle.endedTime,
					&cycle.balanceId,
				))
				entitlement.cycles = append(entitlement.cycles, cycle)
			}
		})
	})
	return entitlement
}

// The paid periods' own Pro balances and any repair marker, and the cycles'
// grants, each in the order they were written.
func (self *reconcileTestEntitlement) proBalances() (periods []reconcileTestBalance, grants []reconcileTestBalance) {
	for _, balance := range self.balances {
		switch {
		case balance.cycleGrant:
			grants = append(grants, balance)
		case balance.pro:
			periods = append(periods, balance)
		}
	}
	return
}

func (self *reconcileTestEntitlement) String() string {
	return fmt.Sprintf("renewals %v, balances %v, cycles %v", self.renewals, self.balances, self.cycles)
}

// A network with nothing: no renewal, no balance, no cycle.
func (self *reconcileTestEntitlement) assertNone(t testing.TB, name string) {
	t.Helper()
	if len(self.renewals) != 0 || len(self.balances) != 0 || len(self.cycles) != 0 {
		t.Fatalf("%s: the network holds a subscription, want none: %s", name, self)
	}
}

// What one paid period's credit leaves on a network that had nothing.
type reconcileTestCredit struct {
	startTime time.Time
	// the end of the period the payment covers
	paidEndTime time.Time
	// the end of the window it keeps Pro for: the period and its grace
	endTime    time.Time
	netRevenue model.NanoCents
	// the end of the one cycle granted; zero when the period had ended by its
	// credit, so no cycle was due
	cycleEndTime time.Time
}

// The entitlement is one credited period: its renewal; its own balance, with its
// window and revenue and no data; and, when a cycle was due, one cycle with the
// full pro.data until a day after the cycle and the cycle's share of the
// revenue, counted once across the period's cycles.
func (self *reconcileTestEntitlement) assertCredit(t testing.TB, name string, want reconcileTestCredit) {
	t.Helper()
	if len(self.renewals) != 1 {
		t.Fatalf("%s: %d renewals, want the one credited period: %s", name, len(self.renewals), self)
	}
	renewal := self.renewals[0]
	if !renewal.startTime.Equal(want.startTime) || !renewal.endTime.Equal(want.endTime) || renewal.netRevenue != want.netRevenue {
		t.Fatalf("%s: renewal %v, want [%s, %s) for %d", name, renewal, want.startTime, want.endTime, want.netRevenue)
	}
	if renewal.paidEndTime == nil || !renewal.paidEndTime.Equal(want.paidEndTime) {
		t.Fatalf("%s: the renewal's paid period ends at %v, want %s", name, renewal.paidEndTime, want.paidEndTime)
	}

	periods, grants := self.proBalances()
	if len(periods) != 1 {
		t.Fatalf("%s: %d period balances, want the credited period's: %s", name, len(periods), self)
	}
	period := periods[0]
	if !period.startTime.Equal(want.startTime) || !period.endTime.Equal(want.endTime) {
		t.Fatalf("%s: the period's balance spans [%s, %s), want the window [%s, %s)", name, period.startTime, period.endTime, want.startTime, want.endTime)
	}
	if period.startByteCount != 0 || period.byteCount != 0 {
		t.Fatalf("%s: the period's balance holds %d of %d bytes, want no data", name, period.byteCount, period.startByteCount)
	}
	if period.netRevenue != 0 || period.subsidyNetRevenue != want.netRevenue {
		t.Fatalf("%s: the period's balance records %d and %d, want the period's revenue %d", name, period.netRevenue, period.subsidyNetRevenue, want.netRevenue)
	}

	if want.cycleEndTime.IsZero() {
		if len(grants) != 0 || len(self.cycles) != 0 {
			t.Fatalf("%s: a cycle of a period that had ended by its credit: %s", name, self)
		}
		return
	}
	if len(grants) != 1 || len(self.cycles) != 1 {
		t.Fatalf("%s: %d grants of %d cycles, want one of one: %s", name, len(grants), len(self.cycles), self)
	}
	cycle := self.cycles[0]
	if !cycle.startTime.Equal(want.startTime) || !cycle.endTime.Equal(want.cycleEndTime) || cycle.endedTime != nil {
		t.Fatalf("%s: cycle %v, want [%s, %s), running", name, cycle, want.startTime, want.cycleEndTime)
	}
	grant := grants[0]
	if cycle.balanceId == nil || *cycle.balanceId != grant.balanceId {
		t.Fatalf("%s: the cycle names balance %v, want its grant %s", name, cycle.balanceId, grant.balanceId)
	}
	if !grant.pro || grant.grantKind != model.GrantKindPro || grant.startByteCount != reconcileTestProByteCount || grant.byteCount != reconcileTestProByteCount {
		t.Fatalf("%s: grant %v, want a Pro grant of the full %d bytes", name, grant, reconcileTestProByteCount)
	}
	if !grant.startTime.Equal(want.startTime) || !grant.endTime.Equal(want.cycleEndTime.Add(model.ProGrantGrace)) {
		t.Fatalf("%s: the grant spans [%s, %s), want the cycle and a day: [%s, %s)", name, grant.startTime, grant.endTime, want.startTime, want.cycleEndTime.Add(model.ProGrantGrace))
	}
	cycleDuration := server.MinTime(want.cycleEndTime, want.paidEndTime).Sub(want.startTime)
	cycleRevenue := model.NanoCents(float64(want.netRevenue) * float64(cycleDuration) / float64(want.paidEndTime.Sub(want.startTime)))
	if grant.netRevenue != 0 || grant.subsidyNetRevenue != cycleRevenue {
		t.Fatalf("%s: the grant records %d and %d, want the cycle's share of the revenue %d", name, grant.netRevenue, grant.subsidyNetRevenue, cycleRevenue)
	}
}

// The network is Pro and holds exactly what it did at `before`.
func assertReconcileTestKept(t testing.TB, name string, ctx context.Context, networkId server.Id, before *reconcileTestEntitlement) {
	t.Helper()
	after := readReconcileTestEntitlement(t, ctx, networkId)
	if !reflect.DeepEqual(after, before) {
		t.Fatalf("%s: the subscription changed\nfrom %s\nto   %s", name, before, after)
	}
	if !model.IsProNetwork(ctx, networkId) {
		t.Fatalf("%s: the subscription is kept, but the network is not Pro", name)
	}
}

// Everything `before` still had running at its subscription's end was ended
// together, at one time from `from` to now and never earlier: each open renewal,
// each Pro balance and, with its cycle, the cycle's grant. No byte and no
// revenue moved, and nothing was added. The network is not Pro and has no data.
func assertReconcileTestEnded(t testing.TB, name string, ctx context.Context, networkId server.Id, before *reconcileTestEntitlement, from time.Time) {
	t.Helper()
	after := readReconcileTestEntitlement(t, ctx, networkId)
	if len(after.renewals) != len(before.renewals) || len(before.renewals) == 0 {
		t.Fatalf("%s: %d renewals, want the %d before: %s", name, len(after.renewals), len(before.renewals), after)
	}
	ended := after.renewals[0].endTime
	// the database keeps microseconds
	if ended.Before(from.Truncate(time.Microsecond)) || server.NowUtc().Before(ended) {
		t.Fatalf("%s: ended at %s, want the run's own time, from %s to now", name, ended, from)
	}

	want := &reconcileTestEntitlement{}
	for _, renewal := range before.renewals {
		renewal.endTime = server.MinTime(renewal.endTime, ended)
		want.renewals = append(want.renewals, renewal)
	}
	for _, balance := range before.balances {
		if balance.pro {
			balance.endTime = server.MinTime(balance.endTime, ended)
		}
		want.balances = append(want.balances, balance)
	}
	for _, cycle := range before.cycles {
		// a cycle over before its subscription ended keeps its own end
		cycleEnded := server.MinTime(cycle.endTime, ended)
		cycle.endedTime = &cycleEnded
		want.cycles = append(want.cycles, cycle)
	}
	if !reflect.DeepEqual(after, want) {
		t.Fatalf("%s: the subscription ended as\n     %s\nwant %s", name, after, want)
	}

	if model.IsProNetwork(ctx, networkId) {
		t.Fatalf("%s: the subscription ended, but the network is still Pro", name)
	}
	if balances := model.GetActiveTransferBalances(ctx, networkId); len(balances) != 0 {
		t.Fatalf("%s: the subscription ended, but the network still holds data: %+v", name, balances)
	}
	if active, _ := model.HasSubscriptionRenewal(ctx, networkId, model.SubscriptionTypeSupporter); active {
		t.Fatalf("%s: the subscription ended, but a supporter renewal is still open", name)
	}
}
