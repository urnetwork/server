package controller

// The plan's name in GET /subscription/balance (model/network_founder_model.go).
// Needs the test database and redis (server.DefaultTestEnv). Every network here
// is synthetic.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// A free network's plan is Free, a Pro network's Pro, and a Founder's Pro
// (Founder), on the balance and on its current subscription. A Founder row
// whose network has no Pro names nothing: the network is Free. Before Pro
// (Founder) the balance named no plan.
func TestSubscriptionBalanceNamesThePlan(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()

		balance := func(networkId server.Id) *SubscriptionBalanceResult {
			clientSession := session.Testing_CreateClientSession(ctx, &session.ByJwt{
				NetworkId: networkId,
				UserId:    server.NewId(),
			})
			result, err := SubscriptionBalance(clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}
		network := func(pro bool, founderState string) server.Id {
			networkId := server.NewId()
			model.Testing_CreateNetwork(ctx, networkId, "synthetic-plan-"+networkId.String()[24:], server.NewId())
			if pro {
				server.Tx(ctx, func(tx server.PgTx) {
					server.Raise(model.AddProTransferBalanceInTx(tx, ctx, networkId, model.ByteCount(1024*1024), now.Add(-time.Hour), now.Add(time.Hour)))
				})
				model.UpdateProNetwork(ctx, networkId)
			}
			if founderState != "" {
				server.Tx(ctx, func(tx server.PgTx) {
					server.RaisePgResult(tx.Exec(
						ctx,
						`INSERT INTO network_founder (network_id, state, basis, proxy_limit, cutoff_time) VALUES ($1, $2, $3, 1000, $4)`,
						networkId,
						founderState,
						model.NetworkFounderBasisPaid,
						now.Add(-24*time.Hour),
					))
				})
			}
			return networkId
		}

		free := balance(network(false, ""))
		connect.AssertEqual(t, free.PlanLabel, "Free")
		connect.AssertEqual(t, free.Founder, false)
		connect.AssertEqual(t, free.CurrentSubscription == nil, true)

		pro := balance(network(true, ""))
		connect.AssertEqual(t, pro.PlanLabel, "Pro")
		connect.AssertEqual(t, pro.CurrentSubscription.PlanLabel, "Pro")
		connect.AssertEqual(t, pro.CurrentSubscription.Plan, model.SubscriptionTypeSupporter)

		founder := balance(network(true, model.NetworkFounderStateActive))
		connect.AssertEqual(t, founder.PlanLabel, "Pro (Founder)")
		connect.AssertEqual(t, founder.Founder, true)
		connect.AssertEqual(t, founder.CurrentSubscription.PlanLabel, "Pro (Founder)")
		connect.AssertEqual(t, founder.CurrentSubscription.Founder, true)
		connect.AssertEqual(t, founder.CurrentSubscription.Plan, model.SubscriptionTypeSupporter)

		lost := balance(network(true, model.NetworkFounderStateLost))
		connect.AssertEqual(t, lost.PlanLabel, "Pro")

		lapsed := balance(network(false, model.NetworkFounderStateActive))
		connect.AssertEqual(t, lapsed.PlanLabel, "Free")
		connect.AssertEqual(t, lapsed.Founder, false)
	})
}
