package work

// The cleanup of disconnected clients also keeps the days that a restore of a lost
// phone's plan reads (model.KeepGuestUseDays). Needs the test database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// After one run of the task a guest account with a running store plan has its day, and
// the day of an account that is gone is removed.
func TestRemoveDisconnectedNetworkClientsKeepsTheDaysOfGuestAccounts(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		networkId := server.NewId()
		goneNetworkId := server.NewId()
		model.Testing_CreateLegacyGuestNetwork(ctx, networkId, server.NewId())
		model.AddSubscriptionRenewal(ctx, &model.SubscriptionRenewal{
			NetworkId:          networkId,
			SubscriptionType:   model.SubscriptionTypeSupporter,
			StartTime:          now.Add(-24 * time.Hour),
			EndTime:            now.Add(24 * time.Hour),
			NetRevenue:         model.UsdToNanoCents(40),
			SubscriptionMarket: model.SubscriptionMarketApple,
			TransactionId:      "guest-use-day-" + server.NewId().String(),
		})
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO guest_use_day (network_id, use_day) VALUES ($1, $2::date)`,
				goneNetworkId,
				now,
			))
		})

		clientSession := session.Testing_CreateClientSession(ctx, nil)
		defer clientSession.Cancel()
		if _, err := RemoveDisconnectedNetworkClients(&RemoveDisconnectedNetworkClientsArgs{}, clientSession); err != nil {
			t.Fatal(err)
		}

		hasDay := func(networkId server.Id) (has bool) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT EXISTS (SELECT 1 FROM guest_use_day WHERE network_id = $1)`,
					networkId,
				).Scan(&has))
			})
			return
		}
		if !hasDay(networkId) {
			t.Error("a guest account with a running store plan has no day after a run")
		}
		if hasDay(goneNetworkId) {
			t.Error("the day of an account that is gone is still there after a run")
		}
	})
}
