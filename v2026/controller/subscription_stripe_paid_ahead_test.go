package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stripe/stripe-go/v85"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// Stripe calls a subscription trialing until a charge the server moved. Every
// reader of a free trial tells the two apart by the server's stamp: no trial in the
// plan's details, no "your trial ends" notice, no card check, no mail about a first
// charge. A date somebody else set since is a trial's end again.
func TestDaysPaidAheadAreNoFreeTrial(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	trialEnd := now.Add(3 * 24 * time.Hour)
	for _, entry := range []struct {
		name      string
		paidAhead string
		wantTrial bool
	}{
		{"a free trial", "", true},
		{"days paid ahead", stripePaidAheadValue(trialEnd.Unix(), "in_paid"), false},
		{"a date set by somebody else since", stripePaidAheadValue(trialEnd.Unix()-60, "in_paid"), true},
		{"a stamp without an invoice", fmt.Sprint(trialEnd.Unix()), true},
	} {
		metadata := map[string]string{stripeMetadataNetworkId: server.NewId().String(), stripeMetadataPaidAhead: entry.paidAhead}
		got := map[string]bool{}
		got["the details"] = stripeSubscriptionTrial(&stripeCustomerSubscription{Id: "sub_a", Status: "trialing", TrialEnd: trialEnd.Unix(), Metadata: metadata}, now) != nil
		got["the card check"] = stripeSubscriptionInTrial(&stripe.Subscription{ID: "sub_a", Status: stripe.SubscriptionStatusTrialing, TrialEnd: trialEnd.Unix(), Metadata: metadata}, now)
		_, _, got["the notice"] = stripeTrialEndingNotice(&stripeTrialWillEndSubscription{Id: "sub_a", Status: "trialing", TrialEnd: trialEnd.Unix(), Metadata: metadata}, now)
		_, got["the first charge"] = stripeTrialFirstChargeEnd(&stripeDunningInvoice{Created: trialEnd.Unix()}, &stripeDunningSubscription{TrialEnd: trialEnd.Unix(), Metadata: metadata})
		for reader, trial := range got {
			if trial != entry.wantTrial {
				t.Errorf("%s: %s sees a trial: %t, want %t", entry.name, reader, trial, entry.wantTrial)
			}
		}
	}
}

// The plan's details say that its days were paid ahead while they are, so a client
// can say what a change to yearly costs before it asks for the amount. Once Stripe
// has charged again, the month is an ordinary one, though the old date and its
// stamp stay on the subscription.
func TestDetailsSayDaysArePaidAhead(t *testing.T) {
	trialEnd := server.NowUtc().Add(3 * 24 * time.Hour).Truncate(time.Second)
	mine := map[string]string{stripeMetadataPaidAhead: stripePaidAheadValue(trialEnd.Unix(), "in_paid")}
	for _, entry := range []struct {
		name     string
		status   string
		metadata map[string]string
		want     bool
	}{
		{"days paid ahead", "trialing", mine, true},
		{"charged again since", "active", mine, false},
		{"a free trial", "trialing", nil, false},
	} {
		sub := &stripeCustomerSubscription{Id: "sub_a", Status: entry.status, TrialEnd: trialEnd.Unix(), CurrentPeriodEnd: trialEnd.Unix(), Metadata: entry.metadata}
		detail := &SubscriptionDetail{Store: "stripe"}
		applySubscriptionStoreState(detail, stripeSubscriptionState(sub))
		if detail.PaidAhead != entry.want {
			t.Errorf("%s: paid_ahead is %t, want %t", entry.name, detail.PaidAhead, entry.want)
		}
	}
}

// Which subscriptions get another date for their next charge. Stripe takes no date
// more than two years ahead, so a later one is set in steps.
func TestStripeMoveNextCharge(t *testing.T) {
	stripeFake := installOtherPlanStripe(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	day := 24 * time.Hour
	end, chargeAt := now.Add(30*day), now.Add(50*day)
	farthest := now.Add(stripePaidAheadMax)
	paidAhead := func(at time.Time, invoiceId string) map[string]any {
		return map[string]any{"trial_end": at.Unix(), "metadata": map[string]any{stripeMetadataPaidAhead: stripePaidAheadValue(at.Unix(), invoiceId)}}
	}
	for _, entry := range []struct {
		name      string
		status    string
		periodEnd time.Time
		fields    map[string]any
		chargeAt  time.Time
		want      time.Time
		changed   bool
	}{
		{"a running plan", "active", end, nil, chargeAt, chargeAt, true},
		{"farther than Stripe allows", "active", end, nil, now.Add(900 * day), farthest, true},
		{"already there", "trialing", chargeAt, paidAhead(chargeAt, "in_paid"), chargeAt, chargeAt, false},
		{"set for this invoice, now earlier", "trialing", chargeAt, paidAhead(chargeAt, "in_paid"), end, end, true},
		{"set for a later invoice", "trialing", chargeAt, paidAhead(chargeAt, "in_later"), end, end, false},
		{"a period that ends later by itself", "active", chargeAt, nil, end, end, false},
		{"a canceled plan", "canceled", end, nil, chargeAt, chargeAt, false},
		{"a later charge being retried", "past_due", end, nil, chargeAt, chargeAt, false},
	} {
		subId := stripeFake.set("in_"+server.NewId().String(), otherPlanTestSub(entry.status, entry.periodEnd, entry.fields))
		before := len(stripeFake.changes())
		set, err := stripeMoveNextCharge(ctx, subId, "in_paid", entry.chargeAt.Unix(), now)
		connect.AssertEqual(t, err, nil)
		if set != entry.want.Unix() {
			t.Errorf("%s: the charge is said to be at %d, want %d", entry.name, set, entry.want.Unix())
		}
		if changed := before < len(stripeFake.changes()); changed != entry.changed {
			t.Errorf("%s: changed at Stripe: %t, want %t", entry.name, changed, entry.changed)
		}
		if entry.changed && !stripeFake.sub(subId).periodEnd().Equal(entry.want) {
			t.Errorf("%s: Stripe charges at %s, want %s", entry.name, stripeFake.sub(subId).periodEnd(), entry.want)
		}
	}
}
