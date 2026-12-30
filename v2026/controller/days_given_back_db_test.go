package controller

// Payments beside days given back (makegood:, as bringyourctl upgrade-plan writes
// them), against the test database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// Days given back to the network, as `bringyourctl upgrade-plan --given-back`
// writes them.
func daysGivenBackTestAdd(t testing.TB, ctx context.Context, networkId server.Id, start time.Time, paidEnd time.Time) {
	t.Helper()
	connect.AssertEqual(t, model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
		NetworkId:          networkId,
		SubscriptionType:   model.SubscriptionTypeSupporter,
		StartTime:          start,
		EndTime:            paidEnd.Add(SubscriptionGracePeriod),
		SubscriptionMarket: model.SubscriptionMarketManual,
		TransactionId:      model.MakeGoodTransactionId("upgrade-plan", server.NewId()),
		PaidEndTime:        &paidEnd,
	}), nil)
}

// Each way to pay beside days given back: a plan paid by card, with a coin or in
// USDC starts after them, and an App Store or Google Play period adds the days it
// covered of them at the end. Whoever pays gets every day.
func TestPaymentsBesideDaysGivenBackKeepThem(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		cryptoTestResetLimiters()
		cryptoTestEnable(t, cryptoTestConfig(), map[string]*fakeCryptoWallet{})
		solanaTestAmountSuffixes(t, 401)
		play := newPlayWebhookTestEnv(t, map[string]*Sku{
			playTerminalTestSubscriptionId: {FeeFraction: 0.3, PriceAmountUsd: 5.00, Supporter: true},
		})
		now := server.NowUtc().Truncate(time.Second)
		month := 30 * runningPlanTestDay
		givenEnd := now.Add(80 * runningPlanTestDay)

		for _, entry := range []struct {
			name   string
			length time.Duration
			pay    func(networkId server.Id, clientSession *session.ClientSession)
		}{
			{"a card plan", month, func(networkId server.Id, clientSession *session.ClientSession) {
				invoiceId := "in_" + networkId.String()
				credited, err := secondSubscriptionTestCredit(ctx, networkId, invoiceId, stripeInvoiceBillingReasonSubscriptionCreate, now, now.Add(month), model.UsdToNanoCents(5))
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, credited, true)
				paidAheadTestTerm(t, ctx, networkId, invoiceId, givenEnd, givenEnd.Add(month))
			}},
			{"an App Store plan", month, func(networkId server.Id, clientSession *session.ClientSession) {
				appleReversalDbNotify(t, ctx, "SUBSCRIBED", server.NewId().String(), appleReversalDbClaims(networkId, "given-"+networkId.String(), now, month))
			}},
			{"a Google Play plan", month, func(networkId server.Id, clientSession *session.ClientSession) {
				token := "synthetic-given-" + networkId.String()
				subscription := playTestSubscription(networkId, playTerminalTestSubscriptionId, now, now.Add(month))
				subscription.AcknowledgementState = "ACKNOWLEDGEMENT_STATE_ACKNOWLEDGED"
				play.subscriptions[token] = subscription
				_, err := PlaySubscriptionRenewal(playTerminalTestArgs(networkId, play.packageName, token), clientSession)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, activeRenewalCount(t, ctx, networkId, model.SubscriptionMarketGoogle), 1)
			}},
			{"a coin year", SubscriptionYearDuration, func(networkId server.Id, clientSession *session.ClientSession) {
				plan := cryptoDbCreateIntent(t, ctx, model.CryptoAssetXmr, &networkId, model.SolanaPlanYearly, 40, 940)
				connect.AssertEqual(t, cryptoRefundTestCredit(t, ctx, clientSession, plan, "tx-given-"+networkId.String()).CreditedAt != nil, true)
				connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketMonero).startTime.Equal(givenEnd), true)
			}},
			{"a USDC year", SubscriptionYearDuration, func(networkId server.Id, clientSession *session.ClientSession) {
				invoice, err := CreateCryptoPaymentIntent(&CreateCryptoPaymentIntentArgs{Asset: model.CryptoAssetUsdcSolana, Plan: model.SolanaPlanYearly}, clientSession)
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, invoice.Error, (*CryptoPaymentError)(nil))
				webhook, err := HeliusWebhook([]*SolanaTransaction{solanaTestPayment(invoice.Memo, "sig-given-year", 40.000401)}, session.Testing_CreateClientSession(ctx, nil))
				connect.AssertEqual(t, err, nil)
				connect.AssertEqual(t, webhook.Message, "Processed 1 matching payments")
				connect.AssertEqual(t, cryptoDbRenewals(t, ctx, networkId, model.SubscriptionMarketSolana).startTime.Equal(givenEnd), true)
			}},
		} {
			networkId, _, clientSession := cryptoDbTestNetwork(t, ctx, "given-"+server.NewId().String())
			daysGivenBackTestAdd(t, ctx, networkId, now.Add(-10*runningPlanTestDay), givenEnd)
			requirePaidUntil(t, ctx, "before "+entry.name, networkId, givenEnd)
			entry.pay(networkId, clientSession)
			requirePaidUntil(t, ctx, entry.name, networkId, givenEnd.Add(entry.length))
		}
	})
}
