package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
	"github.com/urnetwork/server/v2026"

	"github.com/urnetwork/server/v2026/session"
)

func TestSolanaPaymentIntents(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {

		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()

		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})

		reference := "test-reference-1"

		err := CreateSolanaPaymentIntent(reference, 10.00, "supporter", userSession)
		connect.AssertEqual(t, err, nil)

		// adding the same reference twice should fail
		err = CreateSolanaPaymentIntent(reference, 10.00, "supporter", userSession)
		connect.AssertNotEqual(t, err, nil)

		references := []string{"AAA", "BBB", "CCC", "DDD"}

		// test not found
		paymentSearchResult, err := SearchPaymentIntents(references, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, paymentSearchResult, nil)

		// test found
		references = append(references, reference)
		paymentSearchResult, err = SearchPaymentIntents(references, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, *paymentSearchResult.NetworkId, networkId)
		connect.AssertEqual(t, *&paymentSearchResult.PaymentReference, reference)

		// mark completed
		completed, err := MarkPaymentIntentCompleted(reference, "tx-signature-1", userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, completed, true)

		// marking again affects nothing -- the intent is consumed
		completed, err = MarkPaymentIntentCompleted(reference, "tx-signature-1", userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, completed, false)

	})
}

// TestSolanaConsumedIntentIsNotFoundAgain pins the single-credit gate. The webhook
// searches intents by reference and grants against whatever it finds; the ONLY thing
// standing between one on-chain payment and two grants is that a consumed intent
// (tx_signature IS NOT NULL) stops matching. If the search returned it again, a Helius
// redelivery of the same transaction would buy a second subscription with the same
// money.
func TestSolanaConsumedIntentIsNotFoundAgain(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {

		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()

		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})

		reference := "consumed-once-1"

		err := CreateSolanaPaymentIntent(reference, 5.00, SolanaPlanMonthly, userSession)
		connect.AssertEqual(t, err, nil)

		// open: found, with the quote intact
		search, err := SearchPaymentIntents([]string{reference}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, search, nil)
		connect.AssertEqual(t, search.ExpectedAmountUsd, 5.00)
		connect.AssertEqual(t, search.SubscriptionPlan, SolanaPlanMonthly)

		// a payment consumes it
		completed, err := MarkPaymentIntentCompleted(reference, "tx-sig-consumed-1", userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, completed, true)

		// consumed: never found again, so it can never be granted against again
		search, err = SearchPaymentIntents([]string{reference}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, search, nil)
	})
}

// TestSolanaPaymentIntentExpiry pins the quote's lifetime and WHO enforces it.
//
// An intent is quoted for an hour. The search does not check expires_at -- the
// periodic sweep (CleanupExpiredPaymentIntents) decides how long a payment still
// finds its intent, and it keeps an unpaid intent until its expiry plus
// SolanaUniqueAmountHold, while no other quote can take its amount. A late payment in
// that time lands rather than being orphaned; the sweep used to delete the intent an
// hour past its expiry, and a payment after that bought nothing. Once swept, the
// reference is gone: a payment against it finds no intent.
//
// A CONSUMED intent is never swept, however old: the completed row is the audit record
// tying the on-chain signature to the grant.
func TestSolanaPaymentIntentExpiry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {

		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()

		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})

		reference := "expiry-1"

		err := CreateSolanaPaymentIntent(reference, 40.00, SolanaPlanYearly, userSession)
		connect.AssertEqual(t, err, nil)

		now := server.NowUtc()

		// a fresh quote survives the sweep...
		err = CleanupExpiredPaymentIntents(ctx, now)
		connect.AssertEqual(t, err, nil)
		search, err := SearchPaymentIntents([]string{reference}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, search, nil)

		// ...for the hour the customer was given to pay and the amount's hold
		// after it...
		err = CleanupExpiredPaymentIntents(ctx, now.Add(time.Hour+SolanaUniqueAmountHold-time.Minute))
		connect.AssertEqual(t, err, nil)
		search, err = SearchPaymentIntents([]string{reference}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, search, nil)

		// ...and no longer
		err = CleanupExpiredPaymentIntents(ctx, now.Add(time.Hour+SolanaUniqueAmountHold+time.Minute))
		connect.AssertEqual(t, err, nil)
		search, err = SearchPaymentIntents([]string{reference}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, search, nil)

		// an intent expired 61 minutes ago, past the hour the sweep used to keep
		// it, is still payable: a payment that late lands instead of being
		// silently orphaned
		lateReference := "expiry-late-1"
		err = CreateSolanaPaymentIntent(lateReference, 40.00, SolanaPlanYearly, userSession)
		connect.AssertEqual(t, err, nil)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE solana_payment_intent SET expires_at = $2 WHERE payment_reference = $1`,
				lateReference,
				now.Add(-61*time.Minute),
			))
		})
		err = CleanupExpiredPaymentIntents(ctx, now)
		connect.AssertEqual(t, err, nil)
		search, err = SearchPaymentIntents([]string{lateReference}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertNotEqual(t, search, nil)

		// once its hold has run out, the reference is gone
		err = CleanupExpiredPaymentIntents(ctx, now.Add(SolanaUniqueAmountHold))
		connect.AssertEqual(t, err, nil)
		search, err = SearchPaymentIntents([]string{lateReference}, userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, search, nil)

		// a consumed intent is not swept, however far past expiry: keep the audit trail
		consumedReference := "expiry-consumed-1"
		err = CreateSolanaPaymentIntent(consumedReference, 40.00, SolanaPlanYearly, userSession)
		connect.AssertEqual(t, err, nil)
		completed, err := MarkPaymentIntentCompleted(consumedReference, "tx-sig-expiry-1", userSession)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, completed, true)

		err = CleanupExpiredPaymentIntents(ctx, now.Add(365*24*time.Hour))
		connect.AssertEqual(t, err, nil)

		// the search cannot see consumed rows (that is the point), so count directly
		var consumedRows int
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(
				ctx,
				`SELECT COUNT(*) FROM solana_payment_intent WHERE payment_reference = $1 AND tx_signature IS NOT NULL`,
				consumedReference,
			)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					server.Raise(result.Scan(&consumedRows))
				}
			})
		})
		connect.AssertEqual(t, consumedRows, 1)
	})
}

// TestSolanaMarkCompletedConcurrent pins the S4 race: two concurrent deliveries of
// the SAME transaction both try to consume the intent, and both set the SAME
// signature -- so the unique index on tx_signature can never fire, and the guarded
// UPDATE (tx_signature IS NULL, rows-affected checked) is the only thing standing
// between one payment and two credits. Exactly one caller may win.
func TestSolanaMarkCompletedConcurrent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {

		ctx := context.Background()

		networkId := server.NewId()
		clientId := server.NewId()

		userSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
			NetworkId: networkId,
			ClientId:  &clientId,
		})

		reference := "concurrent-mark-1"

		err := CreateSolanaPaymentIntent(reference, 5.00, SolanaPlanMonthly, userSession)
		connect.AssertEqual(t, err, nil)

		start := make(chan struct{})
		results := make(chan bool, 2)
		errs := make(chan error, 2)
		for i := 0; i < 2; i += 1 {
			go func() {
				<-start
				completed, err := MarkPaymentIntentCompleted(reference, "tx-sig-concurrent-1", userSession)
				results <- completed
				errs <- err
			}()
		}
		close(start)

		wins := 0
		for i := 0; i < 2; i += 1 {
			connect.AssertEqual(t, <-errs, nil)
			if <-results {
				wins += 1
			}
		}
		// exactly one delivery wins the credit
		connect.AssertEqual(t, wins, 1)
	})
}

// solanaTestSuffixes returns a picker that proposes the suffixes in order,
// repeating the last one.
func solanaTestSuffixes(suffixMicros ...int64) func() int64 {
	i := 0
	return func() int64 {
		suffixMicro := suffixMicros[min(i, len(suffixMicros)-1)]
		i += 1
		return suffixMicro
	}
}

// TestSolanaUniqueAmountReservation pins that no two intents are quoted the
// same amount while either could still be paid, so an amount identifies at
// most one intent.
func TestSolanaUniqueAmountReservation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		networkIdA := server.NewId()
		networkIdB := server.NewId()
		expiresAt := server.NowUtc().Add(time.Hour)

		amountUsd, err := CreateSolanaPaymentIntentWithUniqueAmount(ctx, "unique-a", networkIdA, 40, SolanaPlanYearly, expiresAt, solanaTestSuffixes(7))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, 40.000007)
		intent := GetSolanaPaymentIntent(ctx, "unique-a")
		connect.AssertEqual(t, intent.ExpectedAmountUsd, 40.000007)

		// the same suffix is taken: the next free one is used
		amountUsd, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "unique-b", networkIdB, 40, SolanaPlanYearly, expiresAt, solanaTestSuffixes(7, 7, 8))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, 40.000008)

		// the same suffix on another price is another amount
		amountUsd, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "unique-c", networkIdB, 5, SolanaPlanMonthly, expiresAt, solanaTestSuffixes(7))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, 5.000007)

		// no free suffix: the plain price, matchable by reference only
		amountUsd, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "unique-d", networkIdB, 40, SolanaPlanYearly, expiresAt, solanaTestSuffixes(7))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, float64(40))
		intents, err := ListSolanaPaymentIntentsByAmountMicro(ctx, 40_000_000, server.NowUtc().Add(-SolanaUniqueAmountHold))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(intents), 0)

		// a duplicate reference is refused and reserves nothing
		_, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "unique-a", networkIdB, 40, SolanaPlanYearly, expiresAt, solanaTestSuffixes(9))
		connect.AssertNotEqual(t, err, nil)
		amountUsd, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "unique-e", networkIdB, 40, SolanaPlanYearly, expiresAt, solanaTestSuffixes(9))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, 40.000009)

		intents, err = ListSolanaPaymentIntentsByAmountMicro(ctx, 40_000_007, server.NowUtc().Add(-SolanaUniqueAmountHold))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(intents), 1)
		connect.AssertEqual(t, intents[0].PaymentReference, "unique-a")
		connect.AssertEqual(t, intents[0].NetworkId, networkIdA)

		// a consumed intent still holds its amount and is still listed: a second
		// payment of it is ambiguous, not a credit for someone else
		completed, err := MarkPaymentIntentCompleted("unique-a", "sig-unique-a", session.Testing_CreateClientSession(ctx, nil))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, completed, true)
		amountUsd, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "unique-f", networkIdB, 40, SolanaPlanYearly, expiresAt, solanaTestSuffixes(7, 10))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, 40.00001)
		intents, err = ListSolanaPaymentIntentsByAmountMicro(ctx, 40_000_007, server.NowUtc().Add(-SolanaUniqueAmountHold))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(intents), 1)
		connect.AssertNotEqual(t, intents[0].TxSignature, nil)
	})
}

// TestSolanaUniqueAmountReusedOnlyAfterTheHold: an amount is quoted again only
// once its previous intent expired more than SolanaUniqueAmountHold ago, and
// the lookup for a payment then sees only the new intent.
func TestSolanaUniqueAmountReusedOnlyAfterTheHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		// expired just inside the hold: the amount is still held
		_, err := CreateSolanaPaymentIntentWithUniqueAmount(ctx, "hold-a", server.NewId(), 5, SolanaPlanMonthly, now.Add(-SolanaUniqueAmountHold+time.Hour), solanaTestSuffixes(42))
		connect.AssertEqual(t, err, nil)
		// expired before the hold: the amount is free again
		_, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "hold-b", server.NewId(), 40, SolanaPlanYearly, now.Add(-SolanaUniqueAmountHold-time.Hour), solanaTestSuffixes(42))
		connect.AssertEqual(t, err, nil)

		amountUsd, err := CreateSolanaPaymentIntentWithUniqueAmount(ctx, "hold-c", server.NewId(), 5, SolanaPlanMonthly, now.Add(time.Hour), solanaTestSuffixes(42, 43))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, 5.000043)

		amountUsd, err = CreateSolanaPaymentIntentWithUniqueAmount(ctx, "hold-d", server.NewId(), 40, SolanaPlanYearly, now.Add(time.Hour), solanaTestSuffixes(42))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, amountUsd, 40.000042)

		intents, err := ListSolanaPaymentIntentsByAmountMicro(ctx, 40_000_042, now.Add(-SolanaUniqueAmountHold))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(intents), 1)
		connect.AssertEqual(t, intents[0].PaymentReference, "hold-d")
	})
}

// The amount leg's listing: no_intent records sent inside the window and at
// least the dust amount, newest first; a record without an on-chain time, of
// another reason, under the dust amount, too old or too young is not listed.
func TestSolanaUnfulfilledPaymentsSentBetween(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc().Truncate(time.Second)
		record := func(signature string, reason string, amountUsd float64, sentAgo *time.Duration) {
			payment := &UnfulfilledSolanaPayment{
				TxSignature:    signature,
				Reason:         reason,
				TokenAmountUsd: amountUsd,
			}
			if sentAgo != nil {
				sentAt := now.Add(-*sentAgo)
				payment.TransactionTime = &sentAt
			}
			connect.AssertEqual(t, RecordUnfulfilledSolanaPayment(ctx, payment), nil)
		}
		ago := func(d time.Duration) *time.Duration {
			return &d
		}
		record("sig-between-old", SolanaUnfulfilledReasonNoIntent, 6.002411, ago(2*time.Hour))
		record("sig-between-new", SolanaUnfulfilledReasonNoIntent, 6.002412, ago(20*time.Minute))
		record("sig-between-young", SolanaUnfulfilledReasonNoIntent, 6.002413, ago(5*time.Minute))
		record("sig-between-ancient", SolanaUnfulfilledReasonNoIntent, 6.002414, ago(48*time.Hour))
		record("sig-between-dust", SolanaUnfulfilledReasonNoIntent, 0.0001, ago(time.Hour))
		record("sig-between-no-time", SolanaUnfulfilledReasonNoIntent, 6.002415, nil)
		record("sig-between-underpaid", SolanaUnfulfilledReasonUnderpaid, 6.002416, ago(time.Hour))

		payments := ListUnfulfilledSolanaPaymentsSentBetweenInConn(
			nil,
			ctx,
			SolanaUnfulfilledReasonNoIntent,
			now.Add(-24*time.Hour),
			now.Add(-10*time.Minute),
			0.5,
			10,
		)
		signatures := []string{}
		for _, payment := range payments {
			signatures = append(signatures, payment.TxSignature)
			connect.AssertEqual(t, payment.Reason, SolanaUnfulfilledReasonNoIntent)
			connect.AssertNotEqual(t, payment.TransactionTime, (*time.Time)(nil))
		}
		connect.AssertEqual(t, signatures, []string{"sig-between-new", "sig-between-old"})
		connect.AssertEqual(t, payments[0].TokenAmountUsd, 6.002412)
		connect.AssertEqual(t, payments[0].TransactionTime.Equal(now.Add(-20*time.Minute)), true)

		// the limit keeps the newest
		payments = ListUnfulfilledSolanaPaymentsSentBetweenInConn(nil, ctx, SolanaUnfulfilledReasonNoIntent, now.Add(-24*time.Hour), now.Add(-10*time.Minute), 0.5, 1)
		connect.AssertEqual(t, len(payments), 1)
		connect.AssertEqual(t, payments[0].TxSignature, "sig-between-new")
	})
}

// Each intent quoted an amount carries why its crypto invoice cannot take a
// credit by amount: credited, voided, refunded or a payment held for
// sanctions screening; nothing for an intent no invoice links, or one whose
// invoice can.
func TestSolanaIntentsByAmountCarryTheirInvoiceHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		expiresAt := now.Add(time.Hour)
		exec := func(sql string, args ...any) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, sql, args...))
			})
		}

		holds := map[string]string{}
		for i, c := range []struct {
			reference string
			hold      string
			setup     func(intentId server.Id)
		}{
			{reference: "hold-open", hold: ""},
			{
				reference: "hold-credited",
				hold:      SolanaInvoiceHoldCredited,
				setup: func(intentId server.Id) {
					exec(`UPDATE crypto_payment_intent SET credited_at = $2 WHERE intent_id = $1`, intentId, now)
				},
			},
			{
				reference: "hold-voided",
				hold:      SolanaInvoiceHoldVoided,
				setup: func(intentId server.Id) {
					exec(`UPDATE crypto_payment_intent SET voided_at = $2 WHERE intent_id = $1`, intentId, now)
				},
			},
			{
				reference: "hold-refunded",
				hold:      SolanaInvoiceHoldRefunded,
				setup: func(intentId server.Id) {
					exec(`UPDATE crypto_payment_intent SET refunded_at = $2 WHERE intent_id = $1`, intentId, now)
				},
			},
			{
				reference: "hold-screening",
				hold:      SolanaInvoiceHoldScreening,
				setup: func(intentId server.Id) {
					exec(
						`
							INSERT INTO crypto_payment_receipt (asset, tx_id, output_key, intent_id, amount_atomic, first_seen_at, state, review_reason)
							VALUES ($1, 'synthetic-held-tx', '0', $2, 1, $3, $4, $5)
						`,
						CryptoAssetUsdcSolana,
						intentId,
						now,
						CryptoReceiptStateReview,
						CryptoReviewReasonScreeningUnavailable,
					)
				},
			},
			{
				// a receipt in review for another reason holds nothing here
				reference: "hold-underpaid",
				hold:      "",
				setup: func(intentId server.Id) {
					exec(
						`
							INSERT INTO crypto_payment_receipt (asset, tx_id, output_key, intent_id, amount_atomic, first_seen_at, state, review_reason)
							VALUES ($1, 'synthetic-short-tx', '0', $2, 1, $3, $4, $5)
						`,
						CryptoAssetUsdcSolana,
						intentId,
						now,
						CryptoReceiptStateReview,
						CryptoReviewReasonUnderpaid,
					)
				},
			},
		} {
			suffixMicro := int64(100 + i)
			networkId := server.NewId()
			reference := c.reference
			intent := &CryptoPaymentIntent{
				IntentId:                 server.NewId(),
				StatusTokenHash:          []byte("synthetic-status-token-hash"),
				Asset:                    CryptoAssetUsdcSolana,
				Delivery:                 CryptoDeliveryNetwork,
				NetworkId:                &networkId,
				Item:                     SolanaPlanMonthly,
				PriceUsdNanoCents:        UsdToNanoCents(4),
				RegularPriceUsdNanoCents: UsdToNanoCents(4),
				Address:                  "SyntheticReceiver111111111111111111111111111",
				SolanaReference:          &reference,
				RateUsd:                  1,
				QuotedAt:                 now,
				ExpiresAt:                expiresAt,
			}
			connect.AssertEqual(t, CreateLinkedSolanaCryptoPaymentIntent(ctx, intent, 4, solanaTestSuffixes(suffixMicro)), nil)
			connect.AssertEqual(t, intent.AmountAtomic, 4_000_000+suffixMicro)
			if c.setup != nil {
				c.setup(intent.IntentId)
			}
			holds[reference] = c.hold
		}
		// an intent no invoice links
		_, err := CreateSolanaPaymentIntentWithUniqueAmount(ctx, "hold-unlinked", server.NewId(), 4, SolanaPlanMonthly, expiresAt, solanaTestSuffixes(200))
		connect.AssertEqual(t, err, nil)
		holds["hold-unlinked"] = ""

		for i, reference := range []string{"hold-open", "hold-credited", "hold-voided", "hold-refunded", "hold-screening", "hold-underpaid"} {
			intents, err := ListSolanaPaymentIntentsByAmountMicro(ctx, 4_000_000+int64(100+i), now.Add(-SolanaUniqueAmountHold))
			connect.AssertEqual(t, err, nil)
			connect.AssertEqual(t, len(intents), 1)
			connect.AssertEqual(t, intents[0].PaymentReference, reference)
			connect.AssertEqual(t, intents[0].InvoiceHold, holds[reference])
		}
		intents, err := ListSolanaPaymentIntentsByAmountMicro(ctx, 4_000_200, now.Add(-SolanaUniqueAmountHold))
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, len(intents), 1)
		connect.AssertEqual(t, intents[0].InvoiceHold, "")
	})
}
