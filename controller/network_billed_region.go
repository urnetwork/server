package controller

// The payments that say whether a network is billed outside the EEA and the UK (model/network_billed_region.go): the
// App Store's and Play's for Pro, a Team and compute's tiers, Stripe's for Pro, a Team, and compute's credits, top-ups and
// tiers. A free trial, a tester's purchase, a family member's copy, a crypto payment and a promotion say nothing. What
// is kept never holds up or fails the payment's own credit.

import (
	"context"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Keeps where a payment came from in the credit's own transaction, under a savepoint: a failure takes back this alone,
// but for one that ends the whole transaction, which the credit handles.
func setBilledRegionInTx(tx server.PgTx, ctx context.Context, networkId server.Id, paidTime time.Time, countries ...string) {
	if !server.SidecarMg2Linked() {
		return
	}
	server.RaisePgResult(tx.Exec(ctx, `SAVEPOINT billed_region`))
	failure := func() (failure any) {
		defer func() {
			failure = recover()
		}()
		model.SetNetworkBilledRegionInTx(tx, ctx, networkId, paidTime, countries...)
		return nil
	}()
	if failure == nil {
		server.RaisePgResult(tx.Exec(ctx, `RELEASE SAVEPOINT billed_region`))
		return
	}
	if winbackRedemptionFailureReruns(ctx, failure) {
		panic(failure)
	}
	server.RaisePgResult(tx.Exec(ctx, `ROLLBACK TO SAVEPOINT billed_region`))
	glog.Errorf("[quota]%s: where a payment came from was not kept; its credit went through: %v\n", networkId, failure)
}

// The same after a credit that committed on its own.
func setBilledRegion(ctx context.Context, networkId server.Id, paidTime time.Time, countries ...string) {
	if !server.SidecarMg2Linked() {
		return
	}
	if failure := server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			model.SetNetworkBilledRegionInTx(tx, ctx, networkId, paidTime, countries...)
		})
	}); failure != nil {
		glog.Errorf("[quota]%s: where a payment came from was not kept; its credit went through: %v\n", networkId, failure)
	}
}

// A credited App Store transaction of Pro's.
func appleSetBilledRegionInTx(tx server.PgTx, ctx context.Context, transaction *validatedAppleTransaction) {
	if transaction.sandbox() || transaction.familyShared || transaction.priceMilliunits <= 0 {
		return
	}
	setBilledRegionInTx(tx, ctx, transaction.networkId, transaction.purchaseTime, model.CountryCodeFromStorefront(transaction.storefront))
}

// A credited App Store transaction of a Team's.
func teamAppleSetBilledRegion(ctx context.Context, networkId server.Id, transaction *teamAppleTransaction) {
	if transaction.sandbox || transaction.shared {
		return
	}
	setBilledRegion(ctx, networkId, transaction.purchaseTime, model.CountryCodeFromStorefront(transaction.storefront))
}

// A credited Play window of Pro's or of data. Play names no time of the charge, so it is now.
func playSetBilledRegionInTx(tx server.PgTx, ctx context.Context, networkId server.Id, sub *PlaySubscription, credit playCredit) {
	if sub.testPurchase() || credit == playCreditTrial || credit == playCreditNotCharged {
		return
	}
	setBilledRegionInTx(tx, ctx, networkId, server.NowUtc(), sub.RegionCode)
}

// A credited Stripe invoice of Pro's or a Team's, paid with the subscription's payment method.
func stripeSetBilledRegion(ctx context.Context, sub *stripe.Subscription, invoice *StripeEventInvoiceObject) {
	if sub == nil || invoice.Total <= 0 {
		return
	}
	networkId, err := server.ParseId(sub.Metadata[stripeMetadataNetworkId])
	if err != nil {
		return
	}
	setBilledRegion(ctx, networkId, stripeBilledTime(invoice.Created), stripeBilledCountries(sub.DefaultPaymentMethod, nil)...)
}

// A credited payment of compute's, its payment method and its charge read with it.
func computeStripeSetBilledRegion(ctx context.Context, networkId server.Id, intent *stripe.PaymentIntent) {
	if intent == nil || intent.AmountReceived <= 0 {
		return
	}
	setBilledRegion(ctx, networkId, stripeBilledTime(intent.Created), stripeBilledCountries(intent.PaymentMethod, intent.LatestCharge)...)
}

// When Stripe made what was paid, and now where it does not say.
func stripeBilledTime(created int64) time.Time {
	if created <= 0 {
		return server.NowUtc()
	}
	return time.Unix(created, 0).UTC()
}

// The countries that a payment at Stripe names: its billing addresses and the issuer of its card or its bank account.
func stripeBilledCountries(method *stripe.PaymentMethod, charge *stripe.Charge) (countries []string) {
	if method != nil {
		if method.BillingDetails != nil && method.BillingDetails.Address != nil {
			countries = append(countries, method.BillingDetails.Address.Country)
		}
		if method.Card != nil {
			countries = append(countries, method.Card.Country)
		}
		if method.SEPADebit != nil {
			countries = append(countries, method.SEPADebit.Country)
		}
	}
	if charge != nil {
		if charge.BillingDetails != nil && charge.BillingDetails.Address != nil {
			countries = append(countries, charge.BillingDetails.Address.Country)
		}
		if charge.PaymentMethodDetails != nil && charge.PaymentMethodDetails.Card != nil {
			countries = append(countries, charge.PaymentMethodDetails.Card.Country)
		}
	}
	return
}
