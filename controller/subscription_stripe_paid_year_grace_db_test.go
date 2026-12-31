package controller

// Root-cause tests of the manual-payment grace after a paid card year that was
// credited before that grace ran 30 days (subscription_stripe_grace.go). Its
// window ended a day after the year and nothing moved that end, so a declined
// renewal ended Pro a day later, while a year credited since keeps Pro for 30
// days in which the renewal can still be paid. These drive the public entry
// points (the webhook, the hourly sweep, the hourly reconcile) against a fake
// Stripe API, so they read the same before and after the change. Needs the test
// database and redis (server.DefaultTestEnv).

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const paidYearGraceTestDay = 24 * time.Hour

// A month's Pro data. Without an amount no cycle is ever granted, and a check
// that the grace gets none would hold for nothing.
const paidYearGraceTestMonthData = 10 * model.Tib

// A network and its card year, whose renewal is made at paidEnd.
type paidYearGraceTestPlan struct {
	name          string
	networkId     server.Id
	clientSession *session.ClientSession
	paidStart     time.Time
	paidEnd       time.Time
}

func newPaidYearGraceTestPlan(t testing.TB, ctx context.Context, name string, paidEnd time.Time) *paidYearGraceTestPlan {
	setProCycleTestData(t, paidYearGraceTestMonthData)
	networkId, clientSession := newStripePaymentFailedTestNetwork(t, ctx, name, name+"@synthetic.example")
	return &paidYearGraceTestPlan{
		name:          name,
		networkId:     networkId,
		clientSession: clientSession,
		paidStart:     paidEnd.Add(-365 * paidYearGraceTestDay),
		paidEnd:       paidEnd,
	}
}

func (self *paidYearGraceTestPlan) subscriptionId() string { return "sub_synthetic_" + self.name }
func (self *paidYearGraceTestPlan) customerId() string     { return "cus_synthetic_" + self.name }
func (self *paidYearGraceTestPlan) yearInvoiceId() string {
	return "in_synthetic_" + self.name + "_year"
}
func (self *paidYearGraceTestPlan) failedInvoiceId() string {
	return "in_synthetic_" + self.name + "_renewal"
}

// Writes a window and its activation balance, as a credit before paid_end_time
// was recorded wrote them.
func (self *paidYearGraceTestPlan) creditWindow(
	ctx context.Context,
	market model.SubscriptionMarket,
	transactionId string,
	netRevenue model.NanoCents,
	startTime time.Time,
	endTime time.Time,
	paidEndTime *time.Time,
) {
	server.Tx(ctx, func(tx server.PgTx) {
		if market == model.SubscriptionMarketStripe {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO stripe_invoice (invoice_id, network_id) VALUES ($1, $2)`,
				transactionId,
				self.networkId,
			))
		}
		server.Raise(model.AddSubscriptionRenewalInTx(tx, ctx, &model.SubscriptionRenewal{
			NetworkId:          self.networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          startTime,
			EndTime:            endTime,
			NetRevenue:         netRevenue,
			SubscriptionMarket: market,
			TransactionId:      transactionId,
			PaidEndTime:        paidEndTime,
		}))
		model.AddTransferBalanceInTx(ctx, tx, &model.TransferBalance{
			NetworkId:             self.networkId,
			StartTime:             startTime,
			EndTime:               endTime,
			StartBalanceByteCount: 600 * model.Gib,
			SubsidyNetRevenue:     netRevenue,
			BalanceByteCount:      600 * model.Gib,
			Pro:                   true,
		})
	}, server.TxReadCommitted)
	model.UpdateProNetwork(ctx, self.networkId)
}

// The paid year as it was credited before the 30-day grace: it ends a day after
// the year, with no paid end on record.
func (self *paidYearGraceTestPlan) creditOlderYear(ctx context.Context) {
	self.creditWindow(
		ctx,
		model.SubscriptionMarketStripe,
		self.yearInvoiceId(),
		model.UsdToNanoCents(28),
		self.paidStart,
		self.paidEnd.Add(paidYearGraceTestDay),
		nil,
	)
}

// The same year as the webhook credits it now.
func (self *paidYearGraceTestPlan) creditYearNow(t testing.TB, ctx context.Context, env *stripePaymentFailedTestEnv) {
	self.setSubscription(env, "active", nil)
	self.setPaidInvoice(env, self.yearInvoiceId(), self.paidStart)
	self.deliverInvoicePaid(t, self.yearInvoiceId())
}

// Sets the subscription's status at Stripe, with more of its fields.
func (self *paidYearGraceTestPlan) setSubscription(env *stripePaymentFailedTestEnv, status string, fields map[string]any) {
	env.setSubscription(self.subscriptionId(), self.customerId(), &self.networkId, status)
	env.setLatestInvoice(self.subscriptionId(), self.failedInvoiceId())
	env.stateLock.Lock()
	defer env.stateLock.Unlock()
	for name, value := range fields {
		env.subscriptions[self.subscriptionId()][name] = value
	}
}

// The renewal's invoice after attemptCount failed attempts.
func (self *paidYearGraceTestPlan) setFailedRenewal(env *stripePaymentFailedTestEnv, attemptCount int) {
	next := server.NowUtc().Add(3 * paidYearGraceTestDay).Truncate(time.Second)
	self.setSubscription(env, "past_due", nil)
	env.setInvoice(self.failedInvoiceId(), self.subscriptionId(), self.customerId(), "open", attemptCount, self.paidEnd, &next, 4000)
}

// An invoice that took payment for the year from startTime on.
func (self *paidYearGraceTestPlan) setPaidInvoice(env *stripePaymentFailedTestEnv, invoiceId string, startTime time.Time) {
	env.setInvoice(invoiceId, self.subscriptionId(), self.customerId(), "paid", 1, startTime, nil, 4000)
	env.stateLock.Lock()
	defer env.stateLock.Unlock()
	env.invoices[invoiceId]["amount_paid"] = 4000
}

func (self *paidYearGraceTestPlan) deliverRenewalFailed(t testing.TB) {
	deliverStripePaymentFailedTestEvent(t, self.clientSession, self.failedInvoiceId())
}

func (self *paidYearGraceTestPlan) deliverInvoicePaid(t testing.TB, invoiceId string) {
	result, err := StripeWebhook(stripeWebhookEvent(t, "invoice.paid", map[string]any{
		"id":             invoiceId,
		"object":         "invoice",
		"billing_reason": "subscription_cycle",
		"total":          4000,
		"customer":       self.customerId(),
		"currency":       "usd",
	}), self.clientSession)
	if err != nil || result == nil {
		t.Fatalf("%s: invoice.paid: %+v %v", self.name, result, err)
	}
}

// The supporter windows of the network, one line each: market, transaction,
// start and paid end and end as hours from paidEnd, and the revenue.
func (self *paidYearGraceTestPlan) windows(ctx context.Context) (windows []string) {
	hours := func(at *time.Time) string {
		if at == nil {
			return "none"
		}
		return at.Sub(self.paidEnd).String()
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT market, COALESCE(transaction_id, ''), start_time, paid_end_time, end_time, net_revenue_nano_cents
				FROM subscription_renewal
				WHERE network_id = $1 AND subscription_type = $2
				ORDER BY start_time, end_time, market
			`,
			self.networkId,
			model.SubscriptionTypeSupporter,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var market, transactionId string
				var startTime, endTime time.Time
				var paidEndTime *time.Time
				var netRevenue model.NanoCents
				server.Raise(result.Scan(&market, &transactionId, &startTime, &paidEndTime, &endTime, &netRevenue))
				windows = append(windows, fmt.Sprintf(
					"%s %s from %s paid to %s ends %s revenue %d",
					market, transactionId, hours(&startTime), hours(paidEndTime), hours(&endTime), netRevenue,
				))
			}
		})
	})
	return
}

// The year's window, with the end offsets from paidEnd.
func (self *paidYearGraceTestPlan) yearWindow(paidEnd string, end time.Duration) string {
	return fmt.Sprintf(
		"stripe %s from %s paid to %s ends %s revenue %d",
		self.yearInvoiceId(), -365*paidYearGraceTestDay, paidEnd, end, model.UsdToNanoCents(28),
	)
}

// The Pro balances of the network, one line each: start and end as hours from
// paidEnd, and the data they started with.
func (self *paidYearGraceTestPlan) proBalances(ctx context.Context) (balances []string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT start_time, end_time, start_balance_byte_count
				FROM transfer_balance
				WHERE network_id = $1 AND pro
				ORDER BY start_time, end_time, start_balance_byte_count
			`,
			self.networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var startTime, endTime time.Time
				var byteCount model.ByteCount
				server.Raise(result.Scan(&startTime, &endTime, &byteCount))
				balances = append(balances, fmt.Sprintf(
					"from %s to %s with %d bytes",
					startTime.Sub(self.paidEnd), endTime.Sub(self.paidEnd), byteCount,
				))
			}
		})
	})
	return
}

// Whether the network holds Pro at an offset from paidEnd, and the data its Pro
// balances have then.
func (self *paidYearGraceTestPlan) proAt(ctx context.Context, offset time.Duration) (pro bool, byteCount model.ByteCount) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(
			ctx,
			`
				SELECT COUNT(*) > 0, COALESCE(SUM(balance_byte_count), 0)::bigint
				FROM transfer_balance
				WHERE network_id = $1 AND pro AND start_time <= $2 AND $2 < end_time
			`,
			self.networkId,
			self.paidEnd.Add(offset),
		).Scan(&pro, &byteCount))
	})
	return
}

// Checks that Pro runs from a second before the older window's end through the
// 30 days, with no data after the older window, and not a second longer.
func (self *paidYearGraceTestPlan) requireThirtyDays(t testing.TB, ctx context.Context) {
	t.Helper()
	for _, c := range []struct {
		offset time.Duration
		want   bool
	}{
		{offset: paidYearGraceTestDay - time.Second, want: true},
		{offset: paidYearGraceTestDay, want: true},
		{offset: 30*paidYearGraceTestDay - time.Second, want: true},
		{offset: 30 * paidYearGraceTestDay, want: false},
	} {
		pro, byteCount := self.proAt(ctx, c.offset)
		if pro != c.want {
			t.Fatalf("%s: Pro %s after the paid year is %t, want %t: %v", self.name, c.offset, pro, c.want, self.proBalances(ctx))
		}
		if paidYearGraceTestDay <= c.offset && byteCount != 0 {
			t.Fatalf("%s: the grace holds %d bytes %s after the paid year, want none", self.name, byteCount, c.offset)
		}
	}
	if windows, want := self.windows(ctx), []string{self.yearWindow("0s", 30*paidYearGraceTestDay)}; !slices.Equal(windows, want) {
		t.Fatalf("%s: windows %q, want %q", self.name, windows, want)
	}
	if !model.IsProNetwork(ctx, self.networkId) {
		t.Fatalf("%s: the network must read as Pro at once", self.name)
	}
}

// The renewal of an older paid year is declined two hours after the year: Pro
// goes on for 30 days, not for one. The window then reads as the one a credit
// writes now for the same year, and neither gets data or a grant cycle for the
// grace.
func TestStripeFailedRenewalKeepsProThirtyDaysAfterAnOlderPaidYear(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		paidEnd := server.NowUtc().Add(-2 * time.Hour).Truncate(time.Second)

		older := newPaidYearGraceTestPlan(t, ctx, "olderyear", paidEnd)
		older.creditOlderYear(ctx)
		older.setFailedRenewal(env, 1)
		older.deliverRenewalFailed(t)
		older.requireThirtyDays(t, ctx)

		now := newPaidYearGraceTestPlan(t, ctx, "yearcreditednow", paidEnd)
		now.creditYearNow(t, ctx, env)
		now.setFailedRenewal(env, 1)
		now.deliverRenewalFailed(t)
		now.requireThirtyDays(t, ctx)

		// the hourly sweep of the grants finds no cycle in either grace, and does
		// in the last hour of either year
		for _, plan := range []*paidYearGraceTestPlan{older, now} {
			grantAt := func(offset time.Duration) (granted bool) {
				server.Tx(ctx, func(tx server.PgTx) {
					granted = model.Testing_GrantProCycleInTx(tx, ctx, plan.networkId, paidEnd.Add(offset))
				}, server.TxReadCommitted)
				return
			}
			balances := plan.proBalances(ctx)
			if granted := grantAt(2 * paidYearGraceTestDay); granted || !slices.Equal(plan.proBalances(ctx), balances) {
				t.Fatalf("%s: the grace was granted a month's data: %v", plan.name, plan.proBalances(ctx))
			}
			if !grantAt(-time.Hour) {
				t.Fatalf("%s: the paid year must be granted its last month", plan.name)
			}
		}
	})
}

// A failure that arrives after the older window ran out brings Pro back at once,
// for the rest of the 30 days. Once those are over it changes nothing.
func TestStripeLateFailedRenewalGivesTheRestOfTheThirtyDays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		now := server.NowUtc().Truncate(time.Second)

		late := newPaidYearGraceTestPlan(t, ctx, "lateevent", now.Add(-5*paidYearGraceTestDay))
		late.creditOlderYear(ctx)
		if model.IsProNetwork(ctx, late.networkId) {
			t.Fatalf("the older window must have run out")
		}
		late.setFailedRenewal(env, 3)
		late.deliverRenewalFailed(t)
		late.requireThirtyDays(t, ctx)

		over := newPaidYearGraceTestPlan(t, ctx, "graceover", now.Add(-31*paidYearGraceTestDay))
		over.creditOlderYear(ctx)
		windows, balances := over.windows(ctx), over.proBalances(ctx)
		over.setFailedRenewal(env, 9)
		over.deliverRenewalFailed(t)
		if !slices.Equal(over.windows(ctx), windows) || !slices.Equal(over.proBalances(ctx), balances) || model.IsProNetwork(ctx, over.networkId) {
			t.Fatalf("a failure after the 30 days changed the network: %q %q", over.windows(ctx), over.proBalances(ctx))
		}
	})
}

// Copies of one event at once, each of Stripe's further attempts and the hourly
// sweep move the end once: one window, one marker, the same 30 days. The failure
// was on record before, with its notices owed, and still brings the grace.
func TestStripeRepeatedFailedRenewalExtendsAnOlderPaidYearOnce(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		paidEnd := server.NowUtc().Add(-2 * time.Hour).Truncate(time.Second)
		plan := newPaidYearGraceTestPlan(t, ctx, "repeatedevent", paidEnd)
		plan.setFailedRenewal(env, 8)
		// recorded before the window was looked at, both notices owed
		plan.deliverRenewalFailed(t)
		plan.creditOlderYear(ctx)

		const copyCount = 8
		var wait sync.WaitGroup
		errs := make(chan error, copyCount)
		for range copyCount {
			wait.Add(1)
			go func() {
				defer wait.Done()
				_, err := stripeHandleInvoicePaymentFailed(
					[]byte(fmt.Sprintf(`{"id":%q,"billing_reason":"subscription_cycle"}`, plan.failedInvoiceId())),
					plan.clientSession,
				)
				errs <- err
			}()
		}
		wait.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		plan.requireThirtyDays(t, ctx)
		balances := plan.proBalances(ctx)

		for attemptCount := 9; attemptCount <= 10; attemptCount += 1 {
			plan.setFailedRenewal(env, attemptCount)
			plan.deliverRenewalFailed(t)
		}
		if _, err := StripeDunningReport(ctx, true); err != nil {
			t.Fatal(err)
		}
		plan.requireThirtyDays(t, ctx)
		if after := plan.proBalances(ctx); !slices.Equal(after, balances) {
			t.Fatalf("a repeated failure changed the Pro balances: %q, before %q", after, balances)
		}
	})
}

// The hourly sweep gives the 30 days when the webhook never came. Its dry run
// changes nothing.
func TestStripeDunningSweepExtendsAnOlderPaidYear(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		plan := newPaidYearGraceTestPlan(t, ctx, "missedwebhook", server.NowUtc().Add(-3*paidYearGraceTestDay).Truncate(time.Second))
		plan.creditOlderYear(ctx)
		plan.setFailedRenewal(env, 2)

		windows := plan.windows(ctx)
		if _, err := StripeDunningReport(ctx, false); err != nil {
			t.Fatal(err)
		}
		if after := plan.windows(ctx); !slices.Equal(after, windows) {
			t.Fatalf("the dry run changed the windows: %q, before %q", after, windows)
		}
		if _, err := StripeDunningReport(ctx, true); err != nil {
			t.Fatal(err)
		}
		plan.requireThirtyDays(t, ctx)
	})
}

// The renewal is paid ten days into the grace: its year starts where the paid year
// ended, with its own 30 days and one month's grant, as after a year credited
// now, so no day and no data is lost or given twice. A late copy of the failure
// changes nothing.
func TestStripeRenewalPaidInTheGraceOfAnOlderPaidYear(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		paidEnd := server.NowUtc().Add(-10 * paidYearGraceTestDay).Truncate(time.Second)

		older := newPaidYearGraceTestPlan(t, ctx, "olderpaidlate", paidEnd)
		older.creditOlderYear(ctx)
		now := newPaidYearGraceTestPlan(t, ctx, "nowpaidlate", paidEnd)
		now.creditYearNow(t, ctx, env)

		balancesAfterYear := map[string][]string{}
		for _, plan := range []*paidYearGraceTestPlan{older, now} {
			plan.setFailedRenewal(env, 4)
			plan.deliverRenewalFailed(t)
			plan.requireThirtyDays(t, ctx)
			before := plan.proBalances(ctx)

			plan.setSubscription(env, "active", nil)
			plan.setPaidInvoice(env, plan.failedInvoiceId(), paidEnd)
			plan.deliverInvoicePaid(t, plan.failedInvoiceId())

			want := []string{
				plan.yearWindow("0s", 30*paidYearGraceTestDay),
				fmt.Sprintf(
					"stripe %s from 0s paid to %s ends %s revenue %d",
					plan.failedInvoiceId(), 365*paidYearGraceTestDay, 395*paidYearGraceTestDay, model.UsdToNanoCents(28),
				),
			}
			if windows := plan.windows(ctx); !slices.Equal(windows, want) {
				t.Fatalf("%s: windows after the payment %q, want %q", plan.name, windows, want)
			}
			after := plan.proBalances(ctx)
			balancesAfterYear[plan.name] = slices.DeleteFunc(slices.Clone(after), func(balance string) bool {
				return slices.Contains(before, balance)
			})

			// a late copy, and one that Stripe still answers as open
			plan.deliverRenewalFailed(t)
			plan.setFailedRenewal(env, 5)
			plan.deliverRenewalFailed(t)
			if windows, balances := plan.windows(ctx), plan.proBalances(ctx); !slices.Equal(windows, want) || !slices.Equal(balances, after) {
				t.Fatalf("%s: a failure after the payment changed the network: %q %q", plan.name, windows, balances)
			}
		}
		// the new year's marker and its first month, whose data is granted once
		added := balancesAfterYear[older.name]
		if len(added) != 2 || !slices.Equal(added, balancesAfterYear[now.name]) {
			t.Fatalf("the late payment added %q, after a year credited now %q", added, balancesAfterYear[now.name])
		}
		monthData := fmt.Sprintf(" with %d bytes", paidYearGraceTestMonthData)
		if months := len(slices.DeleteFunc(slices.Clone(added), func(balance string) bool {
			return !strings.HasSuffix(balance, monthData)
		})); months != 1 {
			t.Fatalf("the late payment was granted %d months of data, want 1: %q", months, added)
		}
	})
}

// A customer who canceled gets nothing more: canceled for the period's end or for
// a date while Stripe still collects the renewal, canceled at once, or gone
// between the read of the subscription and the write.
func TestStripeCanceledPlanGetsNoGraceAfterAnOlderPaidYear(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		paidEnd := server.NowUtc().Add(-2 * time.Hour).Truncate(time.Second)

		for _, c := range []struct {
			name   string
			status string
			fields map[string]any
			// the subscription's end was recorded, and Stripe's answer is older
			ended bool
		}{
			{name: "cancelatperiodend", status: "past_due", fields: map[string]any{"cancel_at_period_end": true}},
			{name: "cancelatdate", status: "past_due", fields: map[string]any{"cancel_at": paidEnd.Add(20 * paidYearGraceTestDay).Unix()}},
			{name: "cancelednow", status: "canceled"},
			{name: "endedsince", status: "past_due", ended: true},
		} {
			plan := newPaidYearGraceTestPlan(t, ctx, c.name, paidEnd)
			plan.setFailedRenewal(env, 1)
			if c.ended {
				plan.deliverRenewalFailed(t)
				stripeResolveSubscriptionPaymentFailures(ctx, plan.subscriptionId(), model.StripeInvoicePaymentFailureResolveSubscriptionEnded, server.NowUtc())
			}
			plan.creditOlderYear(ctx)
			windows, balances := plan.windows(ctx), plan.proBalances(ctx)

			plan.setSubscription(env, c.status, c.fields)
			plan.deliverRenewalFailed(t)
			if !slices.Equal(plan.windows(ctx), windows) || !slices.Equal(plan.proBalances(ctx), balances) {
				t.Errorf("%s: a canceled plan was extended: %q, before %q", c.name, plan.windows(ctx), windows)
			}
		}
	})
}

// After the end moved, the hourly reconcile treats the window as one credited now:
// it keeps the 30 days while Stripe retries and after Stripe gave up, and ends
// them within the hour when the customer cancels.
func TestPaymentReconcileKeepsTheGraceOfAnOlderPaidYearUntilACancel(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer disableAllReconcileStores(t)()
		env := newStripePaymentFailedTestEnv(t)
		paidEnd := server.NowUtc().Add(-15 * paidYearGraceTestDay).Truncate(time.Second)

		type reconcileCase struct {
			name   string
			status string
			reason string
			ends   bool
			plan   *paidYearGraceTestPlan
		}
		cases := []*reconcileCase{
			{name: "retried", status: "past_due"},
			{name: "keptunpaid", status: "unpaid"},
			{name: "gaveup", status: "canceled", reason: stripeCancellationReasonPaymentFailed},
			{name: "customercanceled", status: "canceled", reason: stripeCancellationReasonRequested, ends: true},
		}
		for _, c := range cases {
			c.plan = newPaidYearGraceTestPlan(t, ctx, c.name, paidEnd)
			c.plan.creditOlderYear(ctx)
			c.plan.setFailedRenewal(env, 5)
			c.plan.deliverRenewalFailed(t)
			c.plan.requireThirtyDays(t, ctx)
		}

		stripeEnv := newStripeReconcileTestEnv(t)
		for _, c := range cases {
			stripeEnv.fullInvoices[c.plan.yearInvoiceId()] = stripeGraceTestInvoice(
				c.plan.yearInvoiceId(), c.plan.subscriptionId(), c.plan.networkId,
				c.plan.paidStart, c.plan.paidEnd, 4000, c.status, c.reason,
			)
		}
		result := stripeGraceTestReconcile(t, ctx)
		connect.AssertEqual(t, result.Ended, 1)
		for _, c := range cases {
			if c.ends {
				if model.IsProNetwork(ctx, c.plan.networkId) {
					t.Errorf("%s: Pro must end with the cancel: %q", c.name, c.plan.proBalances(ctx))
				}
				continue
			}
			c.plan.requireThirtyDays(t, ctx)
		}
	})
}

// Every window but an older paid card year ends as its credit wrote it.
func TestStripeFailedRenewalLeavesOtherWindowsAsTheyAre(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		day := paidYearGraceTestDay
		paidEnd := server.NowUtc().Add(-2 * time.Hour).Truncate(time.Second)
		revenue := model.UsdToNanoCents(28)

		for _, c := range []struct {
			name       string
			market     model.SubscriptionMarket
			netRevenue model.NanoCents
			period     time.Duration
			// from paidEnd to the window's end
			grace time.Duration
			// the credit recorded the paid end
			paidEndRecorded bool
		}{
			{name: "oldermonth", market: model.SubscriptionMarketStripe, netRevenue: revenue, period: 31 * day, grace: day},
			{name: "month", market: model.SubscriptionMarketStripe, netRevenue: revenue, period: 31 * day, grace: 30 * day, paidEndRecorded: true},
			{name: "trial", market: model.SubscriptionMarketStripe, netRevenue: 0, period: 14 * day, grace: day, paidEndRecorded: true},
			{name: "oldertrial", market: model.SubscriptionMarketStripe, netRevenue: 0, period: 14 * day, grace: 30 * day},
			{name: "olderfreeyear", market: model.SubscriptionMarketStripe, netRevenue: 0, period: 365 * day, grace: day},
			{name: "yearwithgrace", market: model.SubscriptionMarketStripe, netRevenue: revenue, period: 365 * day, grace: 30 * day, paidEndRecorded: true},
			{name: "olderyearwithgrace", market: model.SubscriptionMarketStripe, netRevenue: revenue, period: 365 * day, grace: 30 * day},
			// no payment paid for it (subscription_stripe_grace.go)
			{name: "yearfromcredit", market: model.SubscriptionMarketStripe, netRevenue: revenue, period: 365 * day, grace: day, paidEndRecorded: true},
			// ended by a refund, a dispute or a cancel
			{name: "cutyear", market: model.SubscriptionMarketStripe, netRevenue: revenue, period: 365 * day, grace: 3 * time.Hour},
			// another subscription's year, whose renewal is not the one that failed
			{name: "otheryear", market: model.SubscriptionMarketStripe, netRevenue: revenue, period: 365 * day, grace: 40 * day},
			{name: "appleyear", market: model.SubscriptionMarketApple, netRevenue: revenue, period: 365 * day, grace: day},
			{name: "manualyear", market: model.SubscriptionMarketManual, netRevenue: 0, period: 365 * day, grace: day},
		} {
			plan := newPaidYearGraceTestPlan(t, ctx, c.name, paidEnd)
			var paidEndTime *time.Time
			if c.paidEndRecorded {
				paidEndTime = &paidEnd
			}
			plan.creditWindow(ctx, c.market, "tx_synthetic_"+c.name, c.netRevenue, paidEnd.Add(-c.period), paidEnd.Add(c.grace), paidEndTime)
			windows, balances := plan.windows(ctx), plan.proBalances(ctx)

			plan.setFailedRenewal(env, 1)
			plan.deliverRenewalFailed(t)
			if !slices.Equal(plan.windows(ctx), windows) || !slices.Equal(plan.proBalances(ctx), balances) {
				t.Errorf("%s: the failed renewal changed %q to %q, balances %q to %q", c.name, windows, plan.windows(ctx), balances, plan.proBalances(ctx))
			}
		}
	})
}

// Days added by hand from the older window's end through the 30 days stay the only
// ones, whatever comes after: nothing is written beside them. Fewer days added by
// hand are kept, and Pro runs to the same 30 days.
func TestStripeFailedRenewalAddsNothingToDaysAddedByHand(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		day := paidYearGraceTestDay
		paidEnd := server.NowUtc().Add(-2 * time.Hour).Truncate(time.Second)

		for _, c := range []struct {
			name     string
			days     int
			extended bool
		}{
			{name: "allbyhand", days: 29},
			{name: "somebyhand", days: 10, extended: true},
		} {
			plan := newPaidYearGraceTestPlan(t, ctx, c.name, paidEnd)
			plan.creditOlderYear(ctx)
			addedEnd := paidEnd.Add(time.Duration(1+c.days) * day)
			plan.creditWindow(ctx, model.SubscriptionMarketManual, "makegood:synthetic", 0, paidEnd.Add(day), addedEnd, &addedEnd)
			windows, balances := plan.windows(ctx), plan.proBalances(ctx)

			for attemptCount := 1; attemptCount <= 3; attemptCount += 1 {
				plan.setFailedRenewal(env, attemptCount)
				plan.deliverRenewalFailed(t)
			}
			if c.extended {
				windows = slices.Replace(windows, 0, 1, plan.yearWindow("0s", 30*day))
				balances = slices.Insert(balances, 1, fmt.Sprintf("from %s to %s with 0 bytes", -365*day, 30*day))
			}
			if after := plan.windows(ctx); !slices.Equal(after, windows) {
				t.Errorf("%s: windows %q, want %q", c.name, after, windows)
			}
			if after := plan.proBalances(ctx); !slices.Equal(after, balances) {
				t.Errorf("%s: Pro balances %q, want %q", c.name, after, balances)
			}
			if pro, _ := plan.proAt(ctx, 30*day-time.Second); !pro {
				t.Errorf("%s: Pro must run through the 30 days", c.name)
			}
			if pro, _ := plan.proAt(ctx, 30*day); pro {
				t.Errorf("%s: Pro runs longer than the 30 days: %q", c.name, plan.proBalances(ctx))
			}
		}
	})
}

// Another plan beside the older paid year keeps its window and its data, whether
// it ends before or after the 30 days, and the days that the network paid for end
// where they did, so a plan bought next starts at the same time as before.
func TestStripeFailedRenewalLeavesAPlanBesideAnOlderPaidYear(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		env := newStripePaymentFailedTestEnv(t)
		day := paidYearGraceTestDay
		paidEnd := server.NowUtc().Add(-2 * time.Hour).Truncate(time.Second)

		for _, c := range []struct {
			name    string
			market  model.SubscriptionMarket
			start   time.Duration
			paidEnd time.Duration
		}{
			{name: "coinyearbeside", market: model.SubscriptionMarketSolana, start: -100 * day, paidEnd: 265 * day},
			{name: "coinyearafter", market: model.SubscriptionMarketSolana, start: 0, paidEnd: 365 * day},
			{name: "coinyearwaiting", market: model.SubscriptionMarketSolana, start: 20 * day, paidEnd: 385 * day},
			{name: "cardmonthbeside", market: model.SubscriptionMarketStripe, start: -10 * day, paidEnd: 21 * day},
		} {
			plan := newPaidYearGraceTestPlan(t, ctx, c.name, paidEnd)
			plan.creditOlderYear(ctx)
			otherPaidEnd := paidEnd.Add(c.paidEnd)
			plan.creditWindow(
				ctx, c.market, "tx_synthetic_"+c.name, model.UsdToNanoCents(20),
				paidEnd.Add(c.start), otherPaidEnd.Add(30*day), &otherPaidEnd,
			)
			isOther := func(window string) bool { return strings.Contains(window, "tx_synthetic_"+c.name) }
			others := slices.DeleteFunc(plan.windows(ctx), func(window string) bool { return !isOther(window) })
			balances := plan.proBalances(ctx)
			coverEnd := model.GetPaidProCoverEnd(ctx, plan.networkId, server.NowUtc())

			plan.setFailedRenewal(env, 1)
			plan.deliverRenewalFailed(t)

			windows := plan.windows(ctx)
			if !slices.Contains(windows, plan.yearWindow("0s", 30*day)) || len(windows) != 2 {
				t.Errorf("%s: windows %q, want the paid year with its 30 days and the other plan", c.name, windows)
			}
			if after := slices.DeleteFunc(windows, func(window string) bool { return !isOther(window) }); !slices.Equal(after, others) {
				t.Errorf("%s: the other plan changed: %q, before %q", c.name, after, others)
			}
			after := plan.proBalances(ctx)
			for _, balance := range balances {
				if !slices.Contains(after, balance) {
					t.Errorf("%s: the balance %q is gone: %q", c.name, balance, after)
				}
			}
			if len(after) != len(balances)+1 {
				t.Errorf("%s: Pro balances %q, before %q", c.name, after, balances)
			}
			coverEndAfter := model.GetPaidProCoverEnd(ctx, plan.networkId, server.NowUtc())
			if coverEnd == nil || coverEndAfter == nil || !coverEndAfter.Equal(*coverEnd) {
				t.Errorf("%s: the paid days end at %v, before at %v", c.name, coverEndAfter, coverEnd)
			}
		}
	})
}
