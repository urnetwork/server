package controller

// Tests of judging a paid data pack's charge before its codes are made
// (subscription_stripe_checkout_payment.go): what the charge and its disputes
// say of its fulfilment. No database. The fulfilment itself, through the
// webhook and the client's report, is in
// subscription_stripe_datapack_charge_test.go.

import (
	"testing"
)

// What a paid data pack's charge says of its fulfilment.
func TestStripeDataPackChargeVerdict(t *testing.T) {
	cases := []struct {
		charge          stripeReconcileCharge
		disputesVerdict string
		want            string
	}{
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500}, want: stripeDataPackChargeKept},
		// a partial refund keeps what the charge bought, as its clawback does
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, AmountRefunded: 100}, want: stripeDataPackChargeKept},
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, AmountRefunded: 500}, want: stripeDataPackChargeRefunded},
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, Refunded: true}, want: stripeDataPackChargeRefunded},
		// a refund decides before a dispute
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, AmountRefunded: 500, Disputed: true}, disputesVerdict: stripeChargeDisputesClear, want: stripeDataPackChargeRefunded},
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, Disputed: true}, disputesVerdict: stripeChargeDisputesClear, want: stripeDataPackChargeKept},
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, Disputed: true}, disputesVerdict: stripeChargeDisputesOpen, want: stripeDataPackChargeDisputeOpen},
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, Disputed: true}, disputesVerdict: stripeChargeDisputesLost, want: stripeDataPackChargeDisputeLost},
		// disputes not read: the funds are not known to be back
		{charge: stripeReconcileCharge{Status: "succeeded", Amount: 500, Disputed: true}, want: stripeDataPackChargeDisputeOpen},
	}
	for _, c := range cases {
		if got := stripeDataPackChargeVerdict(&c.charge, c.disputesVerdict); got != c.want {
			t.Errorf("charge %+v with disputes %q: %q, want %q", c.charge, c.disputesVerdict, got, c.want)
		}
	}
}

// What a charge's disputes say of its money: lost before open before clear,
// and a status this server does not know is open.
func TestStripeChargeDisputesVerdict(t *testing.T) {
	disputes := func(statuses ...string) []*StripeEventDisputeObject {
		list := []*StripeEventDisputeObject{}
		for _, status := range statuses {
			list = append(list, &StripeEventDisputeObject{Status: status})
		}
		return list
	}
	cases := []struct {
		disputes []*StripeEventDisputeObject
		want     string
	}{
		{disputes: disputes("warning_needs_response"), want: stripeChargeDisputesClear},
		{disputes: disputes("warning_closed"), want: stripeChargeDisputesClear},
		{disputes: disputes("won"), want: stripeChargeDisputesClear},
		{disputes: disputes("needs_response"), want: stripeChargeDisputesOpen},
		{disputes: disputes("under_review"), want: stripeChargeDisputesOpen},
		{disputes: disputes("synthetic_unknown_status"), want: stripeChargeDisputesOpen},
		{disputes: disputes("lost"), want: stripeChargeDisputesLost},
		{disputes: disputes("warning_closed", "needs_response"), want: stripeChargeDisputesOpen},
		{disputes: disputes("needs_response", "lost"), want: stripeChargeDisputesLost},
	}
	for _, c := range cases {
		if got := stripeChargeDisputesVerdict(c.disputes); got != c.want {
			t.Errorf("disputes %v: %q, want %q", stripeChargeDisputeStatuses(c.disputes), got, c.want)
		}
	}
}
