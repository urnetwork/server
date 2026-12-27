package controller

// Support's list of plans paid for twice and its gauge (model/payment_paid_twice_model.go, payment_paid_twice.go).

import (
	"errors"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// A second payment is on the list once however often its events come, the oldest first and with what a person needs to
// find it at Stripe; a decision takes it off for good, is written once, and an event after it brings nothing back. The
// gauge counts what waits.
func TestPaidTwiceWaitsUntilItIsDecided(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		waits := func(subscriptionIds ...string) []*model.PaidTwice {
			t.Helper()
			waiting := model.ListPaidTwice(ctx, 10)
			got := []string{}
			for _, paidTwice := range waiting {
				got = append(got, paidTwice.SubscriptionId)
			}
			connect.AssertEqual(t, got, append([]string{}, subscriptionIds...))
			observePaidTwice(ctx, nil)
			connect.AssertEqual(t, testutil.ToFloat64(paidTwiceWaiting), float64(len(subscriptionIds)))
			return waiting
		}
		waits()
		compute := &model.PaidTwice{
			NetworkId: server.NewId(), Plan: model.PaidTwicePlanCompute, SubscriptionId: "sub_synthetic_second", FirstSubscriptionId: "sub_synthetic_first",
			InvoiceId: "in_synthetic_second",
		}
		for range 2 {
			connect.AssertEqual(t, model.AddPaidTwice(ctx, compute), nil)
		}
		team := &model.PaidTwice{NetworkId: server.NewId(), Plan: model.PaidTwicePlanTeam, SubscriptionId: "sub_synthetic_team_second"}
		server.Tx(ctx, func(tx server.PgTx) {
			model.AddPaidTwiceInTx(ctx, tx, team)
		})
		waiting := waits(compute.SubscriptionId, team.SubscriptionId)
		if waiting[0].Time.IsZero() {
			t.Fatal("no time on the list")
		}
		compute.Time = waiting[0].Time
		connect.AssertEqual(t, *waiting[0], *compute)
		connect.AssertEqual(t, waiting[1].NetworkId, team.NetworkId)
		connect.AssertEqual(t, waiting[1].Plan, model.PaidTwicePlanTeam)
		connect.AssertEqual(t, len(model.ListPaidTwice(ctx, 1)), 1)

		connect.AssertEqual(t, model.DecidePaidTwice(ctx, compute.SubscriptionId, "refunded"), nil)
		connect.AssertEqual(t, errors.Is(model.DecidePaidTwice(ctx, compute.SubscriptionId, "kept"), model.ErrPaidTwiceNotWaiting), true)
		connect.AssertEqual(t, errors.Is(model.DecidePaidTwice(ctx, "sub_synthetic_unknown", "kept"), model.ErrPaidTwiceNotWaiting), true)
		connect.AssertEqual(t, model.AddPaidTwice(ctx, compute), nil)
		waits(team.SubscriptionId)
	})
}
