//go:build sidecar_pending

// Check metered subscription setup for personal and team accounts.
package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// A payer's network whose Stripe is the fake one: a personal network, or a Team with its seats paid.
type testComputePaygoStand struct {
	tb       testing.TB
	ctx      context.Context
	env      operator.Env
	instance *ComputeServerStripe
	rail     *computetest.FakeStripe
	// Stripe's
	clock *sidecartest.FakeClock
	// the service's
	envClock  *sidecartest.FakeClock
	close     func()
	networkId server.Id
	payer     server.Id
	account   *ComputeStripePaygoAccount
	seats     int64
	recipient string
}

func newTestComputePaygoStand(tb testing.TB, team bool) *testComputePaygoStand {
	tb.Helper()
	instance, _, env := newTestComputeRenew(tb)
	ctx := context.Background()
	serviceClock, err := env.Clock()
	if err != nil {
		tb.Fatal(err)
	}
	clock := sidecartest.NewFakeClock(serviceClock.Now().Add(-time.Hour))
	networkId, payer := server.NewId(), server.NewId()
	// a test makes several over one database, which holds each of Stripe's subscriptions once
	stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: "paygo " + networkId.String(), Clock: clock})
	if err != nil {
		tb.Fatal(err)
	}
	rail := stores.Stripe
	instance.settings.ApiUrl = rail.Url()
	instance.deps.ApiKey = func() (string, error) { return rail.ApiKey(), nil }
	instance.deps.Config = func() (*ComputeStripeConfig, error) {
		return &ComputeStripeConfig{ProductId: "prod_test_compute", SuccessUrl: "https://ur.example/success", CancelUrl: "https://ur.example/cancel",
			Paygo: ComputeStripePaygoConfig{SuccessUrl: "https://ur.example/app/account/compute?checkout=complete", CancelUrl: "https://ur.example/app/account/compute?checkout=cancel", TestOnly: true, PriceId: "price_test_compute_block", TeamPriceId: "price_test_team_compute_block", MeterId: "mtr_test_compute_blocks", EventName: "compute_blocks"}}, nil
	}
	InstallComputeNotices()
	recipient := model.Testing_CreateNetwork(ctx, networkId, "meter-"+networkId.String()[24:], payer)
	testComputeSpendableOnce.Do(func() {
		sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
	})
	testComputeSpendableSale.open(networkId)
	customer, err := instance.ComputeStripeCustomer(ctx, networkId, payer)
	if err != nil {
		tb.Fatal(err)
	}
	account := &ComputeStripePaygoAccount{}
	seats := int64(0)
	if team {
		seats = 7
		account.CustomerId = customer
		account.SubscriptionId = rail.OpenPaygo(customer, networkId.String(), seats)
	} else {
		rail.OpenPaygo(customer, "", 0)
	}
	instance.deps.PaygoAccount = func(ctx context.Context, network server.Id, member server.Id) (*ComputeStripePaygoAccount, error) {
		if network != networkId || member != payer {
			tb.Fatal("setup changed payer")
		}
		return account, nil
	}
	return &testComputePaygoStand{
		tb: tb, ctx: ctx, env: env, instance: instance, rail: rail, clock: clock, envClock: serviceClock.(*sidecartest.FakeClock), close: stores.Close,
		networkId: networkId, payer: payer, account: account, seats: seats, recipient: recipient,
	}
}

// Pay as you go as its page reads it.
func (self *testComputePaygoStand) read() *sidecarmodel.ComputePaygo {
	self.tb.Helper()
	state, err := sidecarcontroller.ComputePaygoOf(self.env, self.ctx, self.instance.deps.Ledger, self.networkId)
	if err != nil {
		self.tb.Fatal(err)
	}
	return state
}

// Opens the page of a setup up to cap, now, and finishes it after that time: the event as Stripe delivers it, the
// same at every delivery.
func (self *testComputePaygoStand) finishSetup(cap int64, after time.Duration) *StripeWebhookArgs {
	self.tb.Helper()
	change := &sidecarcontroller.ComputePaygoChange{NetworkId: self.networkId, MemberId: self.payer, On: true, CapNanoUsd: cap}
	if url, err := sidecarcontroller.ComputePaygoSet(self.env, self.ctx, self.instance.deps.Ledger, change, self.instance); err != nil || url == "" {
		self.tb.Fatalf("setup %q %v", url, err)
	}
	if err := self.rail.CompletePaygo(); err != nil {
		self.tb.Fatal(err)
	}
	event := &StripeWebhookArgs{}
	if err := json.Unmarshal(self.rail.Events().Last("checkout.session.completed").Body, event); err != nil {
		self.tb.Fatal(err)
	}
	event.Created = self.envClock.Now().Add(after).Unix()
	return event
}

// Two of Stripe's pages are open, and both are finished. The one that comes first counts. The other can never be
// used, so every delivery of it is answered, changes nothing, and the network's page says why it isn't used, until
// the person opens a new one.
func TestComputePaygoSecondSetupIsAnsweredAndTold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		stand := newTestComputePaygoStand(tb, false)
		defer stand.close()
		block := stand.instance.deps.Ledger.PaygoBlockNanoUsd
		deliver := func(event *StripeWebhookArgs) {
			tb.Helper()
			for range 3 {
				if handled, result, err := stand.instance.Webhook(stand.ctx, event); !handled || result == nil || err != nil {
					tb.Fatalf("handled=%t %+v %v", handled, result, err)
				}
			}
		}
		check := func(name string, state sidecarmodel.ComputePaygoState, cap int64, refusal sidecarmodel.ComputePaygoRefusal) {
			tb.Helper()
			if row := stand.read(); row.State != state || row.CapNanoUsd != cap || row.SetupRefused != refusal {
				tb.Fatalf("%s: %+v", name, row)
			}
		}

		other := stand.finishSetup(4*block, 3*time.Minute)
		first := stand.finishSetup(3*block, 2*time.Minute)
		deliver(first)
		check("the first", sidecarmodel.ComputePaygoStateOn, 3*block, sidecarmodel.ComputePaygoRefusalNone)
		deliver(other)
		check("the other one", sidecarmodel.ComputePaygoStateOn, 3*block, sidecarmodel.ComputePaygoRefusalChanged)
		deliver(first)
		check("the first again", sidecarmodel.ComputePaygoStateOn, 3*block, sidecarmodel.ComputePaygoRefusalChanged)

		// a card that Stripe names no fingerprint of can't be counted to a payer
		stand.envClock.Advance(10 * time.Minute)
		third := stand.finishSetup(5*block, time.Minute)
		check("a new page is open", sidecarmodel.ComputePaygoStateOn, 3*block, sidecarmodel.ComputePaygoRefusalNone)
		stand.rail.LosePaygoFingerprint(true)
		deliver(third)
		check("no card to bill", sidecarmodel.ComputePaygoStateOn, 3*block, sidecarmodel.ComputePaygoRefusalCard)
		stand.rail.LosePaygoFingerprint(false)

		// turned off, it is told no longer, and a page from before never turns it on again
		stand.envClock.Advance(10 * time.Minute)
		stale := stand.finishSetup(6*block, 2*time.Minute)
		stand.envClock.Advance(time.Minute)
		off := &sidecarcontroller.ComputePaygoChange{NetworkId: stand.networkId, MemberId: stand.payer}
		if _, err := sidecarcontroller.ComputePaygoSet(stand.env, stand.ctx, stand.instance.deps.Ledger, off, nil); err != nil {
			tb.Fatal(err)
		}
		check("off", sidecarmodel.ComputePaygoStateOff, 3*block, sidecarmodel.ComputePaygoRefusalNone)
		deliver(stale)
		check("a page from before it was turned off", sidecarmodel.ComputePaygoStateOff, 3*block, sidecarmodel.ComputePaygoRefusalChanged)
	})
}

// Two setups are being applied at once, and each has made a subscription. The one that loses would count the same
// usage a second time, so its subscription is ended before the setup is answered for good. While Stripe doesn't end
// it, the setup's event stays unanswered, and Stripe delivers it again.
func TestComputePaygoLostSetupLeavesNoSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		stand := newTestComputePaygoStand(tb, false)
		defer stand.close()
		block := stand.instance.deps.Ledger.PaygoBlockNanoUsd
		first := stand.finishSetup(3*block, time.Minute)
		lost := stand.finishSetup(4*block, 2*time.Minute)
		firstErr := errors.New("the first setup wasn't delivered")
		stand.rail.OnPaygoSubscribed(func() {
			_, _, firstErr = stand.instance.Webhook(stand.ctx, first)
		})
		stand.rail.FailPaygoCancels(1)
		if handled, _, err := stand.instance.Webhook(stand.ctx, lost); !handled || err == nil || firstErr != nil {
			tb.Fatalf("handled=%t %v, the first %v", handled, err, firstErr)
		}
		row, err := sidecarcontroller.ComputePaygoRead(stand.env, stand.ctx, stand.networkId)
		if err != nil || row == nil || row.CapNanoUsd != 3*block {
			tb.Fatalf("applied %+v %v", row, err)
		}
		if billed := stand.rail.PaygoBilled(); len(billed) != 2 || !slices.Contains(billed, row.StripeSub) {
			tb.Fatalf("before Stripe ends it: %v, applied %s", billed, row.StripeSub)
		}
		for _, event := range []*StripeWebhookArgs{lost, first, lost} {
			if handled, _, err := stand.instance.Webhook(stand.ctx, event); !handled || err != nil {
				tb.Fatalf("handled=%t %v", handled, err)
			}
			if billed := stand.rail.PaygoBilled(); !slices.Equal(billed, []string{row.StripeSub}) {
				tb.Fatalf("billed %v, applied %s", billed, row.StripeSub)
			}
		}
		if state := stand.read(); state.State != sidecarmodel.ComputePaygoStateOn || state.CapNanoUsd != 3*block || state.SetupRefused != sidecarmodel.ComputePaygoRefusalChanged {
			tb.Fatalf("%+v", state)
		}
	})
}

// The process ends when Stripe has made a setup's subscription and before the setup is applied. Its event comes again,
// a day later too: the same subscription is used. Where the person finished another setup meanwhile, that one's
// subscription alone is left, whether or not the first one's event ever comes again.
func TestComputePaygoSetupCutShortLeavesNoSubscription(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		cutShort := func(stand *testComputePaygoStand) (event *StripeWebhookArgs, made string) {
			tb.Helper()
			event = stand.finishSetup(3*stand.instance.deps.Ledger.PaygoBlockNanoUsd, time.Minute)
			ctx, cancel := context.WithCancel(stand.ctx)
			defer cancel()
			stand.rail.OnPaygoSubscribed(cancel)
			err := errors.New("cut short")
			server.HandleError(func() {
				_, _, err = stand.instance.Webhook(ctx, event)
			})
			billed := stand.rail.PaygoBilled()
			if err == nil || len(billed) != 1 || stand.read().State != sidecarmodel.ComputePaygoStateOff {
				tb.Fatalf("%v, billed %v, %+v", err, billed, stand.read())
			}
			return event, billed[0]
		}
		deliver := func(stand *testComputePaygoStand, event *StripeWebhookArgs) {
			tb.Helper()
			if handled, _, err := stand.instance.Webhook(stand.ctx, event); !handled || err != nil {
				tb.Fatalf("handled=%t %v", handled, err)
			}
		}
		func() {
			stand := newTestComputePaygoStand(tb, false)
			defer stand.close()
			event, made := cutShort(stand)
			stand.rail.ForgetIdempotencyKeys()
			deliver(stand, event)
			if billed := stand.rail.PaygoBilled(); !slices.Equal(billed, []string{made}) || stand.read().State != sidecarmodel.ComputePaygoStateOn {
				tb.Fatalf("again: made %s, billed %v, %+v", made, billed, stand.read())
			}
		}()
		for _, later := range []time.Duration{0, time.Hour} {
			func() {
				stand := newTestComputePaygoStand(tb, false)
				defer stand.close()
				event, made := cutShort(stand)
				stand.clock.Advance(later)
				stand.envClock.Advance(10 * time.Minute)
				deliver(stand, stand.finishSetup(4*stand.instance.deps.Ledger.PaygoBlockNanoUsd, time.Minute))
				used, _, _, _ := stand.rail.PaygoUsage()
				billed := stand.rail.PaygoBilled()
				if used == made || !slices.Contains(billed, used) || slices.Contains(billed, made) != (later == 0) {
					tb.Fatalf("%s later: made %s, used %s, billed %v", later, made, used, billed)
				}
				deliver(stand, event)
				if billed := stand.rail.PaygoBilled(); !slices.Equal(billed, []string{used}) {
					tb.Fatalf("%s later, the first again: used %s, billed %v", later, used, billed)
				}
			}()
		}
	})
}

// The network became a Team while the page was open, or the page isn't one of ours: answered, and nothing is set up.
func TestComputePaygoSetupOfAnotherPlanIsAnswered(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		stand := newTestComputePaygoStand(tb, false)
		defer stand.close()
		block := stand.instance.deps.Ledger.PaygoBlockNanoUsd
		event := stand.finishSetup(3*block, time.Minute)
		personal := *stand.account
		*stand.account = ComputeStripePaygoAccount{CustomerId: "cus_team", SubscriptionId: "sub_team"}
		foreign := *event
		foreign.Data = &StripeEventData{Object: bytes.Replace(event.Data.Object, []byte(stand.payer.String()), []byte("nobody"), 1)}
		for _, test := range []struct {
			event   *StripeWebhookArgs
			refusal sidecarmodel.ComputePaygoRefusal
		}{{&foreign, sidecarmodel.ComputePaygoRefusalNone}, {event, sidecarmodel.ComputePaygoRefusalChanged}} {
			for range 2 {
				if handled, _, err := stand.instance.Webhook(stand.ctx, test.event); !handled || err != nil {
					tb.Fatalf("handled=%t %v", handled, err)
				}
			}
			if row := stand.read(); row.State != sidecarmodel.ComputePaygoStateOff || row.SetupRefused != test.refusal {
				tb.Fatalf("want %q: %+v", test.refusal, row)
			}
		}
		if sub, _, _, _ := stand.rail.PaygoUsage(); sub != "" {
			tb.Fatalf("a subscription %q was made", sub)
		}

		// a payer who may not buy now may again later: this one fails, and Stripe repeats it until it counts
		*stand.account = personal
		event = stand.finishSetup(3*block, 2*time.Minute)
		account := stand.instance.deps.PaygoAccount
		stand.instance.deps.PaygoAccount = func(context.Context, server.Id, server.Id) (*ComputeStripePaygoAccount, error) {
			return nil, sidecarcontroller.ErrComputePaygoUnavailable
		}
		if handled, _, err := stand.instance.Webhook(stand.ctx, event); !handled || !errors.Is(err, sidecarcontroller.ErrComputePaygoUnavailable) {
			tb.Fatalf("handled=%t %v", handled, err)
		}
		stand.instance.deps.PaygoAccount = account
		if handled, _, err := stand.instance.Webhook(stand.ctx, event); !handled || err != nil || stand.read().State != sidecarmodel.ComputePaygoStateOn {
			tb.Fatalf("handled=%t %v", handled, err)
		}
	})
}

// A person who ended the subscription on Stripe's own page can turn pay as you go on again: the ended one never bills
// any more, so the next setup starts another.
func TestComputePaygoAfterItsSubscriptionEnded(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		stand := newTestComputePaygoStand(tb, false)
		defer stand.close()
		block := stand.instance.deps.Ledger.PaygoBlockNanoUsd
		deliver := func(event *StripeWebhookArgs, want sidecarmodel.ComputePaygoState) {
			tb.Helper()
			for range 2 {
				if handled, _, err := stand.instance.Webhook(stand.ctx, event); !handled || err != nil {
					tb.Fatalf("handled=%t %v", handled, err)
				}
			}
			if row := stand.read(); row.State != want || row.SetupRefused != sidecarmodel.ComputePaygoRefusalNone {
				tb.Fatalf("want %v: %+v", want, row)
			}
		}
		deliver(stand.finishSetup(3*block, time.Minute), sidecarmodel.ComputePaygoStateOn)
		first, _, _, _ := stand.rail.PaygoUsage()
		if err := stand.rail.EndPaygo(); err != nil {
			tb.Fatal(err)
		}
		ended := &StripeWebhookArgs{}
		if err := json.Unmarshal(stand.rail.Events().Last("customer.subscription.deleted").Body, ended); err != nil {
			tb.Fatal(err)
		}
		deliver(ended, sidecarmodel.ComputePaygoStateOff)
		stand.envClock.Advance(10 * time.Minute)
		deliver(stand.finishSetup(3*block, time.Minute), sidecarmodel.ComputePaygoStateOn)
		if second, _, _, _ := stand.rail.PaygoUsage(); first == "" || second == "" || second == first {
			tb.Fatalf("subscriptions %q and %q", first, second)
		}
		// the ended one's late event ends nothing
		deliver(ended, sidecarmodel.ComputePaygoStateOn)

		// a subscription that ends with a block no invoice paid for: no page opens for a setup that couldn't be used
		if _, err := sidecarcontroller.ComputePaygoStep(stand.env, stand.ctx, stand.instance.deps.Ledger, stand.networkId, stand.instance); err != nil {
			tb.Fatal(err)
		}
		if unpaid, err := sidecarcontroller.ComputePaygoUnpaid(stand.env, stand.ctx, stand.networkId); err != nil || unpaid != 1 {
			tb.Fatalf("unpaid %d %v", unpaid, err)
		}
		if err := stand.rail.EndPaygo(); err != nil {
			tb.Fatal(err)
		}
		if err := json.Unmarshal(stand.rail.Events().Last("customer.subscription.deleted").Body, ended); err != nil {
			tb.Fatal(err)
		}
		deliver(ended, sidecarmodel.ComputePaygoStateOff)
		change := &sidecarcontroller.ComputePaygoChange{NetworkId: stand.networkId, MemberId: stand.payer, On: true, CapNanoUsd: 3 * block}
		if url, err := sidecarcontroller.ComputePaygoSet(stand.env, stand.ctx, stand.instance.deps.Ledger, change, stand.instance); url != "" || !errors.Is(err, sidecarcontroller.ErrComputePaygoSuspended) {
			tb.Fatalf("a page %q %v", url, err)
		}
	})
}

// Setup, a metered event, invoice retries and a final failure through Stripe's
// actual HTTP adapter. Team seat invoices keep going through the Team branch.
func testComputePaygoSubscription(t *testing.T, team bool, first string, terminal string) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		stand := newTestComputePaygoStand(tb, team)
		defer stand.close()
		ctx, env, instance, rail, clock, settings := stand.ctx, stand.env, stand.instance, stand.rail, stand.clock, stand.instance.deps.Ledger
		networkId, payer, account, seats, recipient := stand.networkId, stand.payer, stand.account, stand.seats, stand.recipient
		read := stand.read
		change := &sidecarcontroller.ComputePaygoChange{NetworkId: networkId, MemberId: payer, On: true, CapNanoUsd: 3 * settings.PaygoBlockNanoUsd}
		url, err := sidecarcontroller.ComputePaygoSet(env, ctx, settings, change, instance)
		if err != nil || url == "" || read().State != sidecarmodel.ComputePaygoStateOff {
			tb.Fatalf("setup %q %v", url, err)
		}
		if err := rail.CompletePaygo(); err != nil {
			tb.Fatal(err)
		}
		deliver := func(kind string, handled bool) {
			tb.Helper()
			event := &StripeWebhookArgs{}
			notice := rail.Events().Last(kind)
			if notice == nil {
				tb.Fatalf("no %s", kind)
			}
			if err := json.Unmarshal(notice.Body, event); err != nil {
				tb.Fatal(err)
			}
			for range 2 {
				got, _, err := instance.Webhook(ctx, event)
				if err != nil || got != handled {
					tb.Fatalf("%s handled=%t want %t %v", kind, got, handled, err)
				}
			}
		}
		deliver("checkout.session.completed", true)
		sub, actualSeats, threshold, count := rail.PaygoUsage()
		if sub == "" || team && sub != account.SubscriptionId || actualSeats != seats || threshold != 10 || count != 0 || read().State != sidecarmodel.ComputePaygoStateOn {
			tb.Fatalf("subscription %q seats=%d threshold=%d units=%d", sub, actualSeats, threshold, count)
		}
		for range 2 {
			if _, err := sidecarcontroller.ComputePaygoStep(env, ctx, settings, networkId, instance); err != nil {
				tb.Fatal(err)
			}
		}
		if _, _, _, count := rail.PaygoUsage(); count != 1 || read().PeriodBlocksNanoUsd != settings.PaygoBlockNanoUsd {
			tb.Fatalf("want one unit and one block, got %d and %+v", count, read())
		}
		clock.Advance(2 * time.Hour)
		const invoiceId = "in_block"
		const template = "compute_notice"
		key := model.AccountMessageKey(template, "compute/paygo/"+networkId.String()+"/"+invoiceId+"/"+recipient)
		checkMail := func(want int) {
			tb.Helper()
			var total, addressed int
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `
					SELECT count(*), count(*) FILTER (
						WHERE user_auth = $3 AND message_key = $4
							AND strpos(template_json::text, $5) = 0
							AND strpos(template_json::text, $6) = 0
					)
					FROM account_message_outbox
					WHERE network_id = $1 AND template_name = $2 AND template_json::jsonb->>'Kind' = 'paygo_failed'
				`, networkId, template, recipient, key, invoiceId, sub).Scan(&total, &addressed))
			})
			if total != want || addressed != want {
				tb.Fatalf("meter notices %d, properly addressed without Stripe references %d, want %d", total, addressed, want)
			}
		}
		checkMail(0)
		if err := rail.InvoicePaygo(invoiceId, first, 1); err != nil {
			tb.Fatal(err)
		}
		if first == "invoice.payment_failed" && !team {
			// No such compute line, then a quantity larger than the usage.
			// The latter must roll back the tentative binding.
			row, err := sidecarcontroller.ComputePaygoRead(env, ctx, networkId)
			if err != nil || row == nil {
				tb.Fatalf("read meter binding: %v", err)
			}
			for _, change := range []struct {
				from string
				to   string
				want error
			}{
				{from: row.ItemId, to: "si_unrelated"},
				{from: `"quantity":1`, to: `"quantity":2`, want: sidecarmodel.ErrComputePaygoInvoice},
			} {
				event := &StripeWebhookArgs{}
				if err := json.Unmarshal(rail.Events().Last(first).Body, event); err != nil {
					tb.Fatal(err)
				}
				raw := event.Data.Object
				if bytes.Count(raw, []byte(change.from)) != 1 {
					tb.Fatal("expected a single metered item")
				}
				event.Data.Object = bytes.Replace(raw, []byte(change.from), []byte(change.to), 1)
				if handled, _, err := instance.Webhook(ctx, event); !handled || !errors.Is(err, change.want) {
					tb.Fatalf("unmatched usage: handled=%t, err=%v", handled, err)
				}
				if read().State != sidecarmodel.ComputePaygoStateOn {
					tb.Fatal("unmatched usage suspended the meter")
				}
				checkMail(0)
			}
			if terminal == "invoice.paid" {
				// Fail the insert itself. A deferred error at commit would
				// miss an enqueue failure swallowed before commit.
				event := &StripeWebhookArgs{}
				if err := json.Unmarshal(rail.Events().Last(first).Body, event); err != nil {
					tb.Fatal(err)
				}
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `
						ALTER TABLE account_message_outbox ADD CONSTRAINT synthetic_paygo_mail
						CHECK (template_json::jsonb->>'Kind' IS DISTINCT FROM 'paygo_failed') NOT VALID
					`))
				})
				handled, _, err := instance.Webhook(ctx, event)
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `
						ALTER TABLE account_message_outbox DROP CONSTRAINT synthetic_paygo_mail
					`))
				})
				var failure *pgconn.PgError
				if !handled || !errors.As(err, &failure) || failure.ConstraintName != "synthetic_paygo_mail" {
					tb.Fatalf("the personal invoice did not propagate the outbox failure: handled=%t, err=%v", handled, err)
				}
				var unbound int
				server.Db(ctx, func(conn server.PgConn) {
					server.Raise(conn.QueryRow(ctx, `
						SELECT count(*) FROM compute_paygo_usage
						WHERE network_id = $1 AND sent AND invoice_id IS NULL AND NOT failed AND NOT paid AND NOT final_failure
					`, networkId).Scan(&unbound))
				})
				if unbound != 1 || read().State != sidecarmodel.ComputePaygoStateOn {
					tb.Fatal("outbox failure committed the invoice binding or suspension")
				}
				checkMail(0)
			}
		}
		deliver(first, !team)
		if first == "invoice.payment_failed" || first == "invoice.payment_action_required" {
			if read().State != sidecarmodel.ComputePaygoStateSuspended {
				tb.Fatal("failed invoice did not suspend the meter")
			}
			if !team {
				checkMail(1)
				// Simulate expiry of this single synthetic outbox key. The
				// durable invoice binding must still suppress a later replay.
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(ctx, `
						DELETE FROM account_message_outbox WHERE network_id = $1 AND message_key = $2
					`, networkId, key))
				})
				checkMail(0)
				deliver(first, true)
			}
		}
		checkMail(0)
		// Paid, voided and finally failed invoices cannot resume collection.
		for _, kind := range []string{terminal, "invoice.payment_failed", "invoice.payment_action_required"} {
			if err := rail.InvoicePaygo(invoiceId, kind, 1); err != nil {
				tb.Fatal(err)
			}
			deliver(kind, !team)
			checkMail(0)
			state := read()
			if terminal == "invoice.paid" {
				if state.State != sidecarmodel.ComputePaygoStateOn || !state.FirstPaid {
					tb.Fatal("a paid meter was not active")
				}
			} else if state.State != sidecarmodel.ComputePaygoStateSuspended {
				tb.Fatalf("%s did not retain the suspension", kind)
			}
		}
		balance, err := sidecarcontroller.ComputeBalanceOf(env, ctx, settings, networkId)
		var wantBalance int64
		if terminal == "invoice.paid" {
			wantBalance = settings.PaygoBlockNanoUsd
		}
		if err != nil || balance == nil || balance.BalanceNanoUsd != wantBalance {
			tb.Fatalf("only the unpaid block should reverse %+v %v", balance, err)
		}
		if len(rail.NotBuiltRequests()) != 0 {
			tb.Fatalf("unexpected Stripe calls %v", rail.NotBuiltRequests())
		}
	})
}

// A personal network gets a new subscription for the metered item.
func TestComputePaygoPersonalSubscription(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.payment_failed", "invoice.marked_uncollectible")
}

// A Team gets a new meter on the same subscription and keeps every seat.
func TestComputePaygoTeamSubscription(t *testing.T) {
	testComputePaygoSubscription(t, true, "invoice.payment_failed", "invoice.marked_uncollectible")
}

// An outbox failure rolls back, redelivery owes mail once and payment keeps the block.
func TestComputePaygoInvoiceRetryPaid(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.payment_failed", "invoice.paid")
}

// No retry notice after the meter has already been paid.
func TestComputePaygoPaidBeforeFailure(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.paid", "invoice.paid")
}

// An invoice that waits for the payer to confirm it with their bank is unpaid, though no attempt of it failed.
func TestComputePaygoInvoiceWaitingOnTheBank(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.payment_action_required", "invoice.paid")
}

// A final loss first reverses its block without promising a retry.
func TestComputePaygoFinalBeforeFailure(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.marked_uncollectible", "invoice.marked_uncollectible")
}

// A void invoice cannot trigger collection mail.
func TestComputePaygoVoidBeforeFailure(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.voided", "invoice.voided")
}
