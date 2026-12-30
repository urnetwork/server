//go:build sidecar_pending

package computet3

// Credit that nothing could spend lasts longer, on the private stack's PostgreSQL (DESIGN-COMPUTE §48.7, owner decision
// 1507): hourly checks keep one time for a network whose remote models, web search and enclaves are all closed, and once
// anything opens, a time of a day and more moves the account's date on by its days, once; what nobody can say counts
// for three days after the last no and starts nothing; a network's own rules keep nothing longer; nothing lapses and no
// notice is owed while a time that began before the date goes on; and the balance and the statement tell of it.

import (
	"net/url"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// One network with credit, its rule in force, and what its hourly checks find.
type computeT3CreditClosed struct {
	*computeT3Spending
	expire time.Time
	// its credit, the spending network's own purchase and one more
	creditNanoUsd int64
}

func newComputeT3CreditClosed(t3 *computeT3, start time.Time) *computeT3CreditClosed {
	t3.t.Helper()
	computeT3SpendableOnce.Do(func() {
		controller.RegisterComputeSpendableService("computet3_test_spendable", computeT3SpendableSale)
	})
	spending := newComputeT3Spending(t3, start)
	spending.termsAt(start.AddDate(-2, 0, 0))
	spending.purchase(spending.networkId, computeT3Usd(20), nil)
	return &computeT3CreditClosed{computeT3Spending: spending, expire: spending.settings.CreditExpireTimeAfter(start), creditNanoUsd: computeT3Usd(120)}
}

// Checks each hour for as long as given, every check finding answer for the network and for one that is new.
func (self *computeT3CreditClosed) hours(count int, answer controller.ComputeSpendable) {
	self.t3.t.Helper()
	self.check(count, answer, answer)
}

func (self *computeT3CreditClosed) check(count int, newOne controller.ComputeSpendable, own controller.ComputeSpendable) {
	self.t3.t.Helper()
	computeT3SpendableSale.say(controller.ComputeSalesNewNetworkId, newOne)
	computeT3SpendableSale.say(self.networkId, own)
	for range count {
		self.clock.Advance(time.Hour)
		if _, err := controller.ComputeTrackCreditClosed(self.env, self.t3.ctx, self.settings); err != nil {
			self.t3.t.Fatal(err)
		}
	}
}

// Fails unless the account's date is days past the credit's year, the page's date shownDays past it, and rows are kept.
func (self *computeT3CreditClosed) require(label string, days int, shownDays int, rows int64) {
	self.t3.t.Helper()
	if account := self.creditAccount(self.networkId); account.CreditExpireTime == nil || !account.CreditExpireTime.Equal(self.expire.AddDate(0, 0, days)) {
		self.t3.t.Errorf("%s: the date is %v, want %d days past %v", label, account.CreditExpireTime, days, self.expire)
	}
	balance, err := controller.ComputeBalanceOf(self.env, self.t3.ctx, self.settings, self.networkId)
	if err != nil {
		self.t3.t.Fatal(err)
	}
	if balance.CreditExpireTime == nil || !balance.CreditExpireTime.Equal(self.expire.AddDate(0, 0, shownDays)) {
		self.t3.t.Errorf("%s: the page says %v, want %d days past %v", label, balance.CreditExpireTime, shownDays, self.expire)
	}
	if count := self.t3.queryInt(`SELECT count(*) FROM compute_credit_closed WHERE network_id = $1`, self.networkId); count != rows {
		self.t3.t.Errorf("%s: %d times kept, want %d", label, count, rows)
	}
}

// Three days without anything to spend on are three days more, once, and one line in the statement; an hour is none,
// and neither is a time that is the network's own doing.
func TestCreditClosedMovesTheDateOnce(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		start := computeT3Midday(time.Now().UTC())
		closed := newComputeT3CreditClosed(t3, start)
		closed.hours(2, controller.ComputeSpendableYes)
		closed.require("something is open", 0, 0, 0)
		closed.check(30, controller.ComputeSpendableYes, controller.ComputeSpendableNo)
		closed.require("closed to this network alone", 0, 0, 0)
		closed.hours(5, controller.ComputeSpendableNo)
		closed.hours(1, controller.ComputeSpendableYes)
		closed.require("closed for six hours", 0, 0, 0)

		closed.hours(47, controller.ComputeSpendableNo)
		closed.require("closed for two days, still", 0, 2, 1)
		// web search opens for this network and for no new one
		closed.hours(24, controller.ComputeSpendableNo)
		closed.check(1, controller.ComputeSpendableNo, controller.ComputeSpendableYes)
		closed.require("closed for three days", 3, 3, 1)
		closed.hours(3, controller.ComputeSpendableYes)
		closed.require("open again", 3, 3, 1)

		owner := closed.device(closed.memberA, bridge.MemberRole_MEMBER_ROLE_OWNER)
		month := closed.clock.Now().UTC().Format("2006-01")
		for _, query := range []url.Values{{"month": {month}, "part": {handler.ComputeStatementPartLots}}, {"month": {month}}} {
			answer, err := handler.NewComputeStatementHandler(closed.settings)(closed.env, t3.ctx, owner, &handler.ComputeApiRequest{Query: query})
			if err != nil {
				t.Fatal(err)
			}
			extensions := answer.(*handler.ComputeStatementAnswer).Extensions
			if len(extensions) != 1 || extensions[0].DayCount != 3 || extensions[0].EndTimeMs-extensions[0].StartTimeMs != (72*time.Hour).Milliseconds() {
				t.Errorf("the statement for %v: %+v", query, extensions)
			}
		}
		member := closed.device(closed.memberB, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		answer, err := handler.NewComputeStatementHandler(closed.settings)(closed.env, t3.ctx, member, &handler.ComputeApiRequest{Query: url.Values{"month": {month}}})
		if err != nil || len(answer.(*handler.ComputeStatementAnswer).Extensions) != 0 {
			t.Errorf("a Member's statement: %+v %v", answer, err)
		}

		// a second time is a second line, and the first isn't counted again
		closed.hours(23, controller.ComputeSpendableNo)
		closed.hours(1, controller.ComputeSpendableYes)
		closed.require("closed for another day", 4, 4, 2)
	})
}

// What nobody can say starts nothing. After a no it counts for three days and ends there, however long it lasts; a yes
// after a shorter silence ends the time then.
func TestCreditClosedWhileNobodyCanSay(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		start := computeT3Midday(time.Now().UTC())
		closed := newComputeT3CreditClosed(t3, start)
		closed.hours(40, controller.ComputeSpendableUnknown)
		closed.require("never known", 0, 0, 0)
		closed.hours(23, controller.ComputeSpendableNo)
		closed.check(24, controller.ComputeSpendableNo, controller.ComputeSpendableUnknown)
		closed.require("a day closed and a day unknown", 0, 2, 1)
		closed.hours(1, controller.ComputeSpendableYes)
		closed.require("then open", 2, 2, 1)
		closed.hours(12, controller.ComputeSpendableNo)
		closed.hours(24*30, controller.ComputeSpendableUnknown)
		// twelve hours and three days
		closed.require("unknown for a month", 6, 6, 2)
		// the job itself didn't run for a month: the next one ends the time three days after its last check
		closed.hours(12, controller.ComputeSpendableNo)
		closed.clock.Advance(30 * 24 * time.Hour)
		closed.hours(1, controller.ComputeSpendableNo)
		closed.require("no run for a month", 10, 10, 4)
	})
}

// Credit whose date comes while nothing can spend it neither lapses nor owes a notice, and lapses at the date the time
// moved it to; credit that lapsed before isn't brought back.
func TestCreditClosedKeepsCreditFromLapsing(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		t := t3.t
		day := 24 * time.Hour
		start := computeT3Midday(time.Now().UTC())
		closed := newComputeT3CreditClosed(t3, start)
		early := server.NewId()
		newComputeT3Clocked(t3, start.Add(-10*day)).purchase(early, computeT3Usd(5), nil)

		closed.clock.AdvanceTo(closed.expire.Add(-2 * day))
		if result := closed.expireCredits(); closed.creditAccount(early).SettledNanoUsd != 0 || result.NetworkCount != 1 {
			t.Fatalf("the earlier credit's date: %+v", result)
		}
		notices := len(computeT3CreditNotices(closed.networkId))
		closed.hours(24*4, controller.ComputeSpendableNo)
		if result := closed.expireCredits(); result.NetworkCount != 0 || closed.creditAccount(closed.networkId).SettledNanoUsd != closed.creditNanoUsd ||
			len(computeT3CreditNotices(closed.networkId)) != notices {
			t.Fatalf("two days past the date, everything closed: %+v", result)
		}
		closed.hours(1, controller.ComputeSpendableYes)
		// four days and an hour
		closed.require("open again", 5, 5, 1)
		if closed.creditAccount(early).SettledNanoUsd != 0 ||
			t3.queryInt(`SELECT count(*) FROM compute_credit_closed WHERE network_id = $1`, early) != 0 {
			t.Error("credit that had lapsed came back")
		}
		closed.clock.AdvanceTo(closed.expire.Add(5*day - time.Minute))
		if closed.expireCredits(); closed.creditAccount(closed.networkId).SettledNanoUsd != closed.creditNanoUsd {
			t.Error("the credit lapsed before its new date")
		}
		closed.clock.AdvanceTo(closed.expire.Add(5 * day))
		if result := closed.expireCredits(); result.NetworkCount != 1 || closed.creditAccount(closed.networkId).SettledNanoUsd != 0 {
			t.Errorf("at the new date: %+v", result)
		}
		if t3.queryInt(`SELECT count(*) FROM compute_lot WHERE network_id = $1 AND kind = $2`, closed.networkId, int16(model.ComputeLotKindPurchase)) != 2 {
			t.Error("the extension wrote a lot")
		}
	})
}
