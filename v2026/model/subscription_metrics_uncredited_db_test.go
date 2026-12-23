package model

// Database-backed test of the received-but-uncredited payments in the
// subscriptions snapshot (subscriptionMetricsUncreditedQuery): per rail, the
// payments that reached us at least the minimum age ago
// and that no credit consumed, with the oldest's age. Needs the test database
// (server.DefaultTestEnv).

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Per rail, the payments past the minimum age that no credit consumed, with
// the oldest's age; credited, orphaned, ignored and young ones are not
// counted.
func TestLoadSubscriptionMetricsSnapshotCountsReceivedPaymentsNeverCredited(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		// USDC into a Solana receiver that bought nothing: one two hours
		// old, one ten minutes old (still the webhook's and the legs')
		for _, payment := range []struct {
			signature string
			age       time.Duration
		}{
			{"uncredited-old", 2 * time.Hour},
			{"uncredited-young", 10 * time.Minute},
		} {
			transactionTime := now.Add(-payment.age)
			sender := "synthetic-sender"
			err := RecordUnfulfilledSolanaPayment(ctx, &UnfulfilledSolanaPayment{
				TxSignature:     payment.signature,
				Reason:          SolanaUnfulfilledReasonNoIntent,
				TokenAmountUsd:  40,
				TransactionTime: &transactionTime,
				SenderAccount:   &sender,
			})
			connect.AssertEqual(t, err, nil)
		}

		receipt := func(asset string, txId string, state string, firstSeen time.Time) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO crypto_payment_receipt
						(asset, tx_id, output_key, address, address_index, amount_atomic,
						 confirmations, first_seen_at, state)
						VALUES ($1, $2, '0', 'synthetic-address', 7, 1000, 1, $3, $4)
					`,
					asset,
					txId,
					firstSeen,
					state,
				))
			})
		}
		// a Monero payment in a block for an hour, a Zcash one held for
		// review: uncredited
		receipt(CryptoAssetXmr, "xmr-confirmed", CryptoReceiptStateConfirmed, now.Add(-time.Hour))
		receipt(CryptoAssetZec, "zec-review", CryptoReceiptStateReview, now.Add(-3*time.Hour))
		// credited, gone from the chain, never counted, or young: not
		receipt(CryptoAssetXmr, "xmr-credited", CryptoReceiptStateCredited, now.Add(-time.Hour))
		receipt(CryptoAssetXmr, "xmr-orphaned", CryptoReceiptStateOrphaned, now.Add(-time.Hour))
		receipt(CryptoAssetZec, "zec-ignored", CryptoReceiptStateIgnored, now.Add(-time.Hour))
		receipt(CryptoAssetXmr, "xmr-young", CryptoReceiptStateSeen, now.Add(-5*time.Minute))

		snapshot := LoadSubscriptionMetricsSnapshot(ctx, now)
		connect.AssertEqual(t, snapshot.UncreditedPayments, map[string]int64{
			CryptoAssetUsdcSolana: 1,
			CryptoAssetXmr:        1,
			CryptoAssetZec:        1,
		})
		ageNear := func(rail string, want time.Duration) {
			age := time.Duration(snapshot.UncreditedOldestAgeSeconds[rail]) * time.Second
			if age < want-time.Minute || want+time.Minute < age {
				t.Fatalf("%s oldest age = %s, want %s", rail, age, want)
			}
		}
		ageNear(CryptoAssetUsdcSolana, 2*time.Hour)
		ageNear(CryptoAssetXmr, time.Hour)
		ageNear(CryptoAssetZec, 3*time.Hour)

		// the payments are rows of their own ledgers, not of the snapshot:
		// nothing was credited, removed or changed by counting them
		_, err := GetUnfulfilledSolanaPayment(ctx, "uncredited-old")
		connect.AssertEqual(t, err, nil)
	})
}

// A recorded Solana payment under the dust floor is not a purchase and is not
// counted, however old: on Main a dust transfer recorded underpaid against a
// plan's quote months earlier kept the usdc_solana count above zero
// and so kept the uncredited payments alert firing for a payment no one can
// credit. A payment at the floor still counts, and the oldest age is the
// oldest counted payment's, not the dust's.
func TestLoadSubscriptionMetricsSnapshotLeavesSolanaDustUncounted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		settings := DefaultSubscriptionMetricsSettings()

		record := func(signature string, reason string, amountUsd float64, age time.Duration) {
			transactionTime := now.Add(-age)
			err := RecordUnfulfilledSolanaPayment(ctx, &UnfulfilledSolanaPayment{
				TxSignature:     signature,
				Reason:          reason,
				TokenAmountUsd:  amountUsd,
				TransactionTime: &transactionTime,
			})
			connect.AssertEqual(t, err, nil)
		}
		// dust: a cent against a quote, and a transfer just under the floor
		record("uncredited-dust-cent", SolanaUnfulfilledReasonUnderpaid, 0.02, 60*24*time.Hour)
		record("uncredited-dust-under", SolanaUnfulfilledReasonNoIntent, settings.UncreditedSolanaDustUsd-0.000001, 3*time.Hour)
		// a purchase: exactly the floor, and a plan's price
		record("uncredited-floor", SolanaUnfulfilledReasonNoIntent, settings.UncreditedSolanaDustUsd, 90*time.Minute)
		record("uncredited-price", SolanaUnfulfilledReasonNoIntent, 3, 2*time.Hour)

		snapshot := LoadSubscriptionMetricsSnapshotWithSettings(ctx, now, settings)
		connect.AssertEqual(t, snapshot.UncreditedPayments[CryptoAssetUsdcSolana], int64(2))
		age := time.Duration(snapshot.UncreditedOldestAgeSeconds[CryptoAssetUsdcSolana]) * time.Second
		if age < 2*time.Hour-time.Minute || 2*time.Hour+time.Minute < age {
			t.Fatalf("usdc_solana oldest age = %s, want the 2 h payment's, not the dust's", age)
		}

		// a zero floor counts every recorded payment
		settings.UncreditedSolanaDustUsd = 0
		snapshot = LoadSubscriptionMetricsSnapshotWithSettings(ctx, now, settings)
		connect.AssertEqual(t, snapshot.UncreditedPayments[CryptoAssetUsdcSolana], int64(4))
	})
}

// The x402 rail counts each settle transaction whose grant failed
// (settled_not_granted) or that the facilitator broadcast and could not
// confirm (settlement_pending), once, while no real event of the
// reconciler's resolving actions for its kind resolves it, aged from its
// first open record. Before, a settlement_pending event was counted nowhere:
// a broadcast that later confirmed was money taken with nothing surfaced.
func TestLoadSubscriptionMetricsSnapshotCountsX402SettlementsNotGranted(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		event := func(store string, action string, evidence string, age time.Duration, dryRun bool) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`
						INSERT INTO payment_reconciliation_event
						(event_id, run_id, store, action, evidence, dry_run, event_time)
						VALUES ($1, $2, $3, $4, $5, $6, $7)
					`,
					server.NewId(),
					server.NewId(),
					store,
					action,
					evidence,
					dryRun,
					now.Add(-age),
				))
			})
		}
		x402 := func(action string, evidence string, age time.Duration) {
			event(SubscriptionMarketX402, action, evidence, age, false)
		}

		// counted: open, or resolved only by a dry run, or settled with only a
		// settlement_failed against it, or open in one of its two records
		x402(PaymentReconcileActionSettlementPending, "x402-pending-open", 3*time.Hour)
		x402(PaymentReconcileActionSettlementPending, "x402-pending-dry-resolved", 2*time.Hour)
		event(SubscriptionMarketX402, PaymentReconcileActionCredited, "x402-pending-dry-resolved", time.Hour, true)
		x402(PaymentReconcileActionSettledNotGranted, "x402-settled-open", time.Hour)
		x402(PaymentReconcileActionSettledNotGranted, "x402-settled-failed", 2*time.Hour)
		x402(PaymentReconcileActionSettlementFailed, "x402-settled-failed", time.Hour)
		x402(PaymentReconcileActionSettlementPending, "x402-both", 90*time.Minute)
		x402(PaymentReconcileActionSettledNotGranted, "x402-both", 80*time.Minute)
		x402(PaymentReconcileActionSettlementFailed, "x402-both", time.Hour)

		// not counted: resolved, young, dry run, or another store's
		x402(PaymentReconcileActionSettlementPending, "x402-pending-failed", 2*time.Hour)
		x402(PaymentReconcileActionSettlementFailed, "x402-pending-failed", time.Hour)
		x402(PaymentReconcileActionSettlementPending, "x402-pending-support", 30*time.Hour)
		x402(PaymentReconcileActionCreditUnfulfillable, "x402-pending-support", 5*time.Hour)
		x402(PaymentReconcileActionSettlementPending, "x402-pending-retried", 2*time.Hour)
		x402(PaymentReconcileActionAlreadyCredited, "x402-pending-retried", time.Hour)
		x402(PaymentReconcileActionSettledNotGranted, "x402-settled-credited", 2*time.Hour)
		x402(PaymentReconcileActionCredited, "x402-settled-credited", time.Hour)
		x402(PaymentReconcileActionSettlementPending, "x402-pending-young", 10*time.Minute)
		event(SubscriptionMarketX402, PaymentReconcileActionSettlementPending, "x402-pending-dry-run", 5*time.Hour, true)
		event(SubscriptionMarketStripe, PaymentReconcileActionSettlementPending, "x402-other-store", 6*time.Hour, false)

		snapshot := LoadSubscriptionMetricsSnapshot(ctx, now)
		if got := snapshot.UncreditedPayments[SubscriptionMarketX402]; got != 5 {
			t.Fatalf("x402 uncredited = %d, want the 5 open settlements", got)
		}
		age := time.Duration(snapshot.UncreditedOldestAgeSeconds[SubscriptionMarketX402]) * time.Second
		if age < 3*time.Hour-time.Minute || 3*time.Hour+time.Minute < age {
			t.Fatalf("x402 oldest age = %s, want the open pending settlement's 3 h", age)
		}
	})
}

// The uncredited query reads the four ledgers, names a closed rail set, and
// exports only rails, counts and ages.
func TestSubscriptionMetricsUncreditedQueryContract(t *testing.T) {
	for _, required := range []string{
		"FROM solana_unfulfilled_payment unfulfilled",
		"WHERE $3 <= unfulfilled.token_amount_usd",
		"COALESCE(unfulfilled.transaction_time, unfulfilled.record_time)",
		"FROM crypto_payment_receipt receipt",
		"receipt.state IN ('seen', 'confirmed', 'review')",
		"FROM gamma_charge charge",
		"charge.state = 'spent'",
		"intent.credited_at IS NULL",
		"intent.voided_at IS NULL",
		"FROM payment_reconciliation_event event",
		"event.action IN ('settled_not_granted', 'settlement_pending')",
		"AND NOT event.dry_run",
		"AND NOT resolved.dry_run",
		"resolved.action IN (" + subscriptionMetricsSqlList(PaymentReconcileSettledNotGrantedResolvingActions()) + ")",
		"resolved.action IN (" + subscriptionMetricsSqlList(PaymentReconcileSettlementPendingResolvingActions()) + ")",
		"GROUP BY event.evidence",
		"WHERE received_at <= $2",
		"rail IN (" + subscriptionMetricsSqlList(SubscriptionMetricsUncreditedRails()) + ")",
	} {
		if !strings.Contains(subscriptionMetricsUncreditedQuery, required) {
			t.Errorf("uncredited query is missing %q", required)
		}
	}
	rails := SubscriptionMetricsUncreditedRails()
	for _, asset := range CryptoAssets {
		if !slices.Contains(rails, asset) {
			t.Errorf("uncredited rails %v omit the crypto asset %s", rails, asset)
		}
	}
	// the x402 rail is the x402 market's name
	for _, rail := range []string{SubscriptionMetricsRailGamma, SubscriptionMarketX402} {
		if !slices.Contains(rails, rail) {
			t.Errorf("uncredited rails %v omit %s", rails, rail)
		}
	}
	selectTail := subscriptionMetricsUncreditedQuery[strings.LastIndex(subscriptionMetricsUncreditedQuery, "SELECT "):]
	for _, identifier := range []string{
		"network_id", "tx_signature", "tx_id", "intent_id", "sender_account", "address", "reference",
		"evidence", "details", "event_id", "run_id",
	} {
		if strings.Contains(selectTail, identifier) {
			t.Errorf("uncredited result tail exports identifier %q: %s", identifier, selectTail)
		}
	}
}
