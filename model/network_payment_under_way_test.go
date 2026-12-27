//go:build sidecar_pending

package model

// Payments on their way and open invoices, as the deletion after a plan's end reads them (network_payment_under_way.go).

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// An invoice of the network made at now for an hour, and what it received in state, none for "".
func testingPaymentInvoice(t testing.TB, ctx context.Context, networkId server.Id, now time.Time, state string) server.Id {
	t.Helper()
	intentId := server.NewId()
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO crypto_payment_intent (intent_id, status_token_hash, asset, delivery, network_id, item,
				price_usd_nano_cents, regular_price_usd_nano_cents, address, amount_atomic, rate_usd, quoted_at, expires_at)
			VALUES ($1, '\x01', 'BTC', $2, $3, 'pro_month', 1, 1, $4, 1000, 1, $5, $6)
		`, intentId, CryptoDeliveryAccount, networkId, "synthetic-"+intentId.String(), now, now.Add(time.Hour)))
		if state != "" {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO crypto_payment_receipt (asset, tx_id, output_key, intent_id, amount_atomic, first_seen_at, state, update_time)
				VALUES ('BTC', $1, '0', $2, 1000, $3, $4, $3)
			`, "synthetic-"+intentId.String(), intentId, now, state))
		}
	})
	return intentId
}

func testingPaymentStates(ctx context.Context, networkId server.Id, now time.Time) (paying bool, invoicing bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT `+networkPaymentUnderWaySql(`$1::uuid`, `$2`)+`, `+networkInvoiceOpenSql(`$1::uuid`, `$2`), networkId, now).Scan(&paying, &invoicing))
	})
	return
}

func TestNetworkPaymentsOnTheirWay(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		require := func(what string, networkId server.Id, at time.Time, wantPaying bool, wantInvoicing bool) {
			t.Helper()
			if paying, invoicing := testingPaymentStates(ctx, networkId, at); paying != wantPaying || invoicing != wantInvoicing {
				t.Fatalf("%s: on its way %t, an invoice open %t", what, paying, invoicing)
			}
		}
		exec := func(statement string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) { server.RaisePgResult(tx.Exec(ctx, statement, args...)) })
		}
		require("nothing", server.NewId(), now, false, false)

		for state, wants := range map[string][3]bool{
			// after 2 hours, 29 days and a year
			CryptoReceiptStateSeen:      {true, true, true},
			CryptoReceiptStateConfirmed: {true, true, true},
			CryptoReceiptStateReview:    {true, true, true},
			CryptoReceiptStateOrphaned:  {true, true, false},
			CryptoReceiptStateCredited:  {},
			CryptoReceiptStateIgnored:   {},
			CryptoReceiptStateReturned:  {},
		} {
			networkId := server.NewId()
			testingPaymentInvoice(t, ctx, networkId, now, state)
			for index, wait := range []time.Duration{2 * time.Hour, 29 * day, 365 * day} {
				require("a transfer that is "+state+" after "+wait.String(), networkId, now.Add(wait), wants[index], false)
			}
			require("another network's", server.NewId(), now, false, false)
		}

		networkId := server.NewId()
		intentId := testingPaymentInvoice(t, ctx, networkId, now, "")
		require("an open invoice", networkId, now, false, true)
		require("an invoice whose time is over", networkId, now.Add(time.Hour), false, false)
		for _, column := range []string{"credited_at", "voided_at"} {
			exec(`UPDATE crypto_payment_intent SET `+column+` = $2 WHERE intent_id = $1`, intentId, now)
			require("an invoice with "+column, networkId, now, false, false)
			exec(`UPDATE crypto_payment_intent SET `+column+` = NULL WHERE intent_id = $1`, intentId)
		}

		networkId = server.NewId()
		reference := "synthetic-" + networkId.String()
		exec(`INSERT INTO solana_payment_intent (payment_reference, network_id, expires_at) VALUES ($1, $2, $3)`, reference, networkId, now.Add(time.Hour))
		require("an open Solana invoice", networkId, now, false, true)
		require("a Solana invoice whose time is over", networkId, now.Add(time.Hour), false, false)
		exec(`UPDATE solana_payment_intent SET tx_signature = $2 WHERE payment_reference = $1`, reference, reference)
		require("a paid Solana invoice", networkId, now, false, false)
		exec(`INSERT INTO solana_unfulfilled_payment (tx_signature, reason, token_amount_usd, network_id) VALUES ($1, 'underpaid', 1, $2)`, reference, networkId)
		require("a Solana transfer for an operator", networkId, now.Add(365*day), true, false)
		exec(`UPDATE solana_unfulfilled_payment SET reason = $2 WHERE tx_signature = $1`, reference, SolanaUnfulfilledReasonReturned)
		require("one that was given back", networkId, now, false, false)
		exec(`UPDATE solana_unfulfilled_payment SET reason = $2 WHERE tx_signature = $1`, reference, SolanaUnfulfilledReasonUnderpaid)
		exec(`DELETE FROM solana_unfulfilled_payment WHERE tx_signature = $1`, reference)
		require("one that an operator matched", networkId, now, false, false)
	})
}

// A completed checkout whose money takes days counts from the event that says so for 14 days, however often it is told; a
// day more once the money came, never longer than it did; and no more once none will come.
func TestNetworkCheckoutUnpaid(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc().Truncate(time.Millisecond)
		day := 24 * time.Hour
		networkId, otherId := server.NewId(), server.NewId()
		until := func(want time.Time) {
			t.Helper()
			for _, at := range []time.Time{want.Add(-time.Millisecond), want} {
				if paying, invoicing := testingPaymentStates(ctx, networkId, at); paying != at.Before(want) || invoicing {
					t.Fatalf("on its way at %s: %t, until %s", at, paying, want)
				}
			}
		}
		add := func(checkoutId string, at time.Time) {
			t.Helper()
			connect.AssertEqual(t, AddNetworkCheckoutUnpaid(ctx, networkId, checkoutId, at), nil)
		}
		end := func(checkoutId string, paid bool, at time.Time) {
			t.Helper()
			connect.AssertEqual(t, EndNetworkCheckoutUnpaid(ctx, networkId, checkoutId, paid, at), nil)
		}
		add("cs_synthetic_1", now)
		add("cs_synthetic_1", now.Add(3*day))
		until(now.Add(14 * day))
		if paying, _ := testingPaymentStates(ctx, otherId, now); paying {
			t.Fatal("another network's checkout counts")
		}
		end("cs_synthetic_1", true, now.Add(4*day))
		until(now.Add(5 * day))
		end("cs_synthetic_1", true, now.Add(6*day))
		until(now.Add(5 * day))

		add("cs_synthetic_2", now.Add(day))
		until(now.Add(15 * day))
		end("cs_synthetic_unknown", false, now)
		until(now.Add(15 * day))
		end("cs_synthetic_2", false, now.Add(2*day))
		until(now.Add(5 * day))

		removeEndedNetworkCheckouts(ctx, now.Add(3*day))
		until(now.Add(5 * day))
		removeEndedNetworkCheckouts(ctx, now.Add(5*day))
		count := 0
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM network_checkout_unpaid`).Scan(&count))
		})
		connect.AssertEqual(t, count, 0)
	})
}

// While a payment is on its way nobody is mailed and the day stays 14 days off, so one that fails after all leaves time for
// another, with the mails told again. An open invoice holds back no mail and moves no day.
func TestNetworkPlanEndPaymentOnItsWayKeepsTheDayAway(t *testing.T) {
	testingPlanEndMailsRun(t, func(t testing.TB) {
		mails := newTestingPlanEndMails(t, "customer_cancel")
		mails.run(mails.start)
		mails.send(30, mails.start.Add(time.Hour))
		mails.run(mails.start.Add(2 * time.Hour))
		day := mails.plan().DeleteTime
		at := day.Add(-planEndLead(14))
		testingPaymentInvoice(t, mails.ctx, mails.networkId, at, "")
		connect.AssertEqual(t, mails.run(at).WrittenCount, 1)
		connect.AssertEqual(t, mails.plan().invoicing && !mails.plan().paying && mails.plan().DeleteTime.Equal(day), true)
		mails.send(14, at.Add(time.Hour))

		at = day.Add(-planEndLead(7))
		connect.AssertEqual(t, AddNetworkCheckoutUnpaid(mails.ctx, mails.networkId, "cs_synthetic", at), nil)
		// before the hourly run has looked, too
		mails.now = at
		on := server.SidecarDowngradeGraceOn
		connect.AssertEqual(t, mails.plan().quotaPlanEnd(at, on).State, sidecar.QuotaPlanEndStateHeld)
		connect.AssertEqual(t, mails.plan().standing(at, DefaultNetworkPlanEndNoticeSettings()).Standing, NetworkPlanEndStandingHeld)
		connect.AssertEqual(t, mails.run(at).WrittenCount, 0)
		mails.requireHeld(NetworkPlanEndHeldPayment)
		moved := mails.plan().DeleteTime
		connect.AssertEqual(t, moved.Equal(networkPlanEndDay(at.Add(planEndLead(14)))), true)

		at = at.Add(planEndLead(3))
		connect.AssertEqual(t, EndNetworkCheckoutUnpaid(mails.ctx, mails.networkId, "cs_synthetic", false, at), nil)
		mails.run(at.Add(time.Minute))
		mails.requireHeld("")
		connect.AssertEqual(t, mails.plan().DeleteTime.Equal(moved), true)
		connect.AssertEqual(t, mails.plan().quotaPlanEnd(at.Add(time.Minute), on).State, sidecar.QuotaPlanEndStateKept)
	})
}
