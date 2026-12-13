package controller

import (
	"context"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The store purchase paths' onboarding bookkeeping: record the regional price
// tier and what the store's country resolves to on the subscription row, never
// the country (owner, 2026-12-10: "Rule outcomes only";
// model.PurchaseOutcomes), and stamp the welcome offer redeemed. Each helper
// runs after the store's own crediting, inside its transaction where there is
// one, and never fails the credit. The outcomes decide the campaigns' mail
// policy for a network with no onboarding row (reengagement_context.go).

// Apple offerType claim values (App Store Server API JWSTransactionDecodedPayload).
const (
	appleOfferTypeIntroductory = 1
	appleOfferTypePromotional  = 2
	appleOfferTypeOfferCode    = 3
	appleOfferTypeWinBack      = 4
)

// appleRecordOnboardingInTx: the tier and the country's outcomes from the
// transaction's storefront, and the offer when the purchase used an offer
// code (the one-time or custom code the offer carries) or a promotional offer.
func appleRecordOnboardingInTx(tx server.PgTx, ctx context.Context, transaction *validatedAppleTransaction) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[onboarding]apple record failed for transaction %s: %v\n", transaction.transactionId, r)
		}
	}()
	if code := model.CountryCodeFromStorefront(transaction.storefront); code != "" {
		tier := model.Pro().PriceTierForCountry(code)
		model.SetSubscriptionRenewalPriceTierByTransactionInTx(
			tx, ctx, transaction.networkId, model.SubscriptionMarketApple, transaction.transactionId, tier.Name,
		)
		model.SetSubscriptionRenewalCountryByTransactionInTx(
			tx, ctx, transaction.networkId, model.SubscriptionMarketApple, transaction.transactionId, code,
		)
	}
	switch transaction.offerType {
	case appleOfferTypeOfferCode, appleOfferTypePromotional:
		if model.RedeemOnboardingOfferInTx(tx, ctx, transaction.networkId, model.OnboardingStoreApple, server.NowUtc()) {
			glog.Infof(
				"[onboarding]offer redeemed on apple by network %s (transaction %s, offer %q)\n",
				transaction.networkId, transaction.transactionId, transaction.offerIdentifier,
			)
		}
	}
}

// playRecordOnboardingInTx: the tier and the country's outcomes from the
// purchase's region code, and the offer when a line item was bought under the
// welcome offer's tag.
func playRecordOnboardingInTx(tx server.PgTx, clientSession *session.ClientSession, sub *PlaySubscription, renewal *model.SubscriptionRenewal) {
	defer func() {
		if r := recover(); r != nil {
			glog.Errorf("[onboarding]play record failed for network %s: %v\n", renewal.NetworkId, r)
		}
	}()
	ctx := clientSession.Ctx
	if code := model.NormalizeCountryCode(sub.RegionCode); code != "" {
		tier := model.Pro().PriceTierForCountry(code)
		model.SetSubscriptionRenewalPriceTierByPurchaseTokenInTx(
			tx, ctx, renewal.NetworkId, model.SubscriptionMarketGoogle, renewal.PurchaseToken, renewal.EndTime, tier.Name,
		)
		model.SetSubscriptionRenewalCountryByPurchaseTokenInTx(
			tx, ctx, renewal.NetworkId, model.SubscriptionMarketGoogle, renewal.PurchaseToken, renewal.EndTime, code,
		)
	}
	if tag := model.Onboarding().Offer.PlayOfferTag; tag != "" && sub.HasOfferTag(tag) {
		if model.RedeemOnboardingOfferInTx(tx, ctx, renewal.NetworkId, model.OnboardingStorePlay, server.NowUtc()) {
			glog.Infof("[onboarding]offer redeemed on play by network %s (tag %s)\n", renewal.NetworkId, tag)
		}
	}
}

// solanaRecordOnboarding was the record, after an old endpoint's plan
// credit committed, of the tier recovered from the quoted price and of the
// welcome offer. The credit records both in its own transaction now
// (solanaRecordOnboardingInTx), before it unlinks the payment from its
// network: after the unlink the renewal no longer carries the reference this
// record found it by. Nothing is left to record after the credit.
func solanaRecordOnboarding(clientSession *session.ClientSession, paymentSearchResult *model.PaymentIntentSearchResult) {
	solanaRecordOnboardingInConn(nil, clientSession, paymentSearchResult)
}

// The callers after a credit (the webhook, the reconcile's legs, the status
// check) keep calling it; it records nothing (solanaRecordOnboarding).
func solanaRecordOnboardingInConn(connOwner server.PgConn, clientSession *session.ClientSession, paymentSearchResult *model.PaymentIntentSearchResult) {
}

// solanaRecordOnboardingInTx records, in an old endpoint's plan credit's
// transaction and before its unlink, the tier recovered from the quoted price
// (an intent carries a price, not a tier) on the renewal the credit wrote,
// and the welcome offer's redemption when the plan was the welcome offer.
// Never the network beside the payment in the log: a log line would outlive
// the unlink.
func solanaRecordOnboardingInTx(tx server.PgTx, ctx context.Context, paymentSearchResult *model.PaymentIntentSearchResult, now time.Time) {
	if paymentSearchResult == nil || paymentSearchResult.NetworkId == nil {
		return
	}
	networkId := *paymentSearchResult.NetworkId
	plan := paymentSearchResult.SubscriptionPlan
	offerApplied := plan == model.SolanaPlanYearlyOnboarding
	basePlan := plan
	if offerApplied {
		basePlan = model.PlanYearly
	}
	if basePlan == "" {
		basePlan = model.PlanYearly
	}
	tier := model.Pro().PriceTierForPrice(basePlan, paymentSearchResult.ExpectedAmountUsd, model.Onboarding().Offer.PercentOff)
	if tier != "" {
		model.SetSubscriptionRenewalPriceTierByTransactionInTx(
			tx, ctx, networkId, model.SubscriptionMarketSolana, paymentSearchResult.PaymentReference, tier,
		)
	}
	if offerApplied && model.RedeemOnboardingOfferInTx(tx, ctx, networkId, model.OnboardingStoreSolana, now) {
		glog.Infof("[onboarding]offer redeemed on solana (reference %s)\n", paymentSearchResult.PaymentReference)
	}
}
