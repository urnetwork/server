//go:build sidecar_pending

// Check metered subscription setup for personal and team accounts.
package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Setup, a metered event, invoice retries and a final failure through Stripe's
// actual HTTP adapter. Team seat invoices keep going through the Team branch.
func testComputePaygoSubscription(t *testing.T, team bool, first string, terminal string) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		instance, _, env := newTestComputeRenew(tb)
		ctx := context.Background()
		serviceClock, err := env.Clock()
		if err != nil {
			tb.Fatal(err)
		}
		clock := sidecartest.NewFakeClock(serviceClock.Now().Add(-time.Hour))
		stores, err := computetest.NewFakeStores(&computetest.FakeStoresArgs{Seed: "paygo", Clock: clock})
		if err != nil {
			tb.Fatal(err)
		}
		defer stores.Close()
		rail := stores.Stripe
		instance.settings.ApiUrl = rail.Url()
		instance.deps.ApiKey = func() (string, error) { return rail.ApiKey(), nil }
		instance.deps.Config = func() (*ComputeStripeConfig, error) {
			return &ComputeStripeConfig{ProductId: "prod_test_compute", SuccessUrl: "https://ur.example/success", CancelUrl: "https://ur.example/cancel",
				Paygo: ComputeStripePaygoConfig{SuccessUrl: "https://ur.example/app/account/compute?checkout=complete", CancelUrl: "https://ur.example/app/account/compute?checkout=cancel", TestOnly: true, PriceId: "price_test_compute_block", TeamPriceId: "price_test_team_compute_block", MeterId: "mtr_test_compute_blocks", EventName: "compute_blocks"}}, nil
		}
		networkId, payer := server.NewId(), server.NewId()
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
		settings := instance.deps.Ledger
		read := func() *sidecarmodel.ComputePaygo {
			tb.Helper()
			state, err := sidecarcontroller.ComputePaygoOf(env, ctx, settings, networkId)
			if err != nil {
				tb.Fatal(err)
			}
			return state
		}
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
		if first == "invoice.payment_failed" {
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
		for _, kind := range []string{terminal, "invoice.payment_failed"} {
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

// A final loss first reverses its block without promising a retry.
func TestComputePaygoFinalBeforeFailure(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.marked_uncollectible", "invoice.marked_uncollectible")
}

// A void invoice cannot trigger collection mail.
func TestComputePaygoVoidBeforeFailure(t *testing.T) {
	testComputePaygoSubscription(t, false, "invoice.voided", "invoice.voided")
}
