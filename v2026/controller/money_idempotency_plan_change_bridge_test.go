package controller

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A network's monthly card plan at a synthetic Stripe
// (subscription_stripe_plan_change_db_test.go), and the change to yearly its
// customer was shown the amount of.
type MoneyIdempotencyTestPlanChange struct {
	t      testing.TB
	stripe *planChangeStripe
	// The request that confirms the change.
	Args *StripePlanChangeArgs
}

func NewMoneyIdempotencyTestPlanChange(t testing.TB, ctx context.Context, networkId server.Id, userId server.Id) *MoneyIdempotencyTestPlanChange {
	t.Helper()
	installWinbackTestEnv(t)
	fake := installPlanChangeStripe(t)
	clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
		NetworkId: networkId,
		UserId:    userId,
	})
	monthEnd := server.NowUtc().Truncate(time.Second).Add(20 * runningPlanTestDay)
	fake.sellMonth(t, clientSession, monthEnd.Add(-30*runningPlanTestDay), monthEnd, map[string]any{
		stripeMetadataPriceTier: model.PriceTierStandard,
	})
	preview := planChangeTestPreview(t, clientSession)
	if preview.Error != nil {
		t.Fatalf("the preview answers %+v", preview.Error)
	}
	return &MoneyIdempotencyTestPlanChange{
		t:      t,
		stripe: fake,
		Args: &StripePlanChangeArgs{
			Plan:          model.PlanYearly,
			ProrationTime: preview.ProrationTime,
			AmountDue:     preview.AmountDue,
		},
	}
}

// Holds the change's charge from now on: entered closes once Stripe charges
// the card, and the charge ends at release, or once a second request for the
// change reaches Stripe.
func (self *MoneyIdempotencyTestPlanChange) HoldCharge() (entered <-chan struct{}, release func()) {
	enteredC := make(chan struct{})
	releaseC := make(chan struct{})
	enter := sync.OnceFunc(func() { close(enteredC) })
	release = sync.OnceFunc(func() { close(releaseC) })
	self.stripe.bank = func() {
		enter()
		<-releaseC
	}
	self.stripe.busy = release
	self.t.Cleanup(release)
	return enteredC, release
}

// How many requests for a change reached Stripe.
func (self *MoneyIdempotencyTestPlanChange) Requests() int {
	return self.stripe.changeRequests()
}

// How many times the card was charged for a change.
func (self *MoneyIdempotencyTestPlanChange) Charges() int {
	return len(self.stripe.charges())
}
