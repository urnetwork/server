package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// The idle cleanup leaves the devices of a guest network with something paid: the
// device is the only way in to it. A free guest's idle device goes, as does one of
// a paid network that something signs back in to. Before, the paid guest's device
// was marked too, and its plan was lost with it.
func TestIdleCleanupKeepsThePaidGuestsDevice(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		now := server.NowUtc()
		idleAuthTime := now.Add(-TopLevelClientIdleExpiration - time.Hour)

		// device is a network's one device, last seen before the idle time
		device := func(networkId server.Id) (clientId server.Id) {
			clientId = server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "test", "test")
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET auth_time = $2 WHERE client_id = $1`, clientId, idleAuthTime))
			})
			return
		}
		guest := func() (networkId server.Id) {
			networkId = server.NewId()
			Testing_CreateLegacyGuestNetwork(ctx, networkId, server.NewId())
			return
		}
		payPlan := func(networkId server.Id, endTime time.Time) {
			AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          now.Add(-40 * 24 * time.Hour),
				EndTime:            endTime,
				NetRevenue:         UsdToNanoCents(40),
				SubscriptionMarket: SubscriptionMarketSolana,
				TransactionId:      "paid-guest-" + networkId.String(),
			})
		}
		payData := func(networkId server.Id) {
			AddTransferBalance(ctx, &TransferBalance{
				NetworkId:             networkId,
				StartTime:             now.Add(-40 * 24 * time.Hour),
				EndTime:               now.Add(300 * 24 * time.Hour),
				StartBalanceByteCount: 1024 * 1024 * 1024,
				BalanceByteCount:      1024 * 1024 * 1024,
				NetRevenue:            UsdToNanoCents(5),
			})
		}

		// as playCreditWindowInTx credits a data plan
		payPlayData := func(networkId server.Id) {
			AddTransferBalance(ctx, &TransferBalance{
				NetworkId:             networkId,
				StartTime:             now.Add(-20 * 24 * time.Hour),
				EndTime:               now.Add(20 * 24 * time.Hour),
				StartBalanceByteCount: 1024 * 1024 * 1024,
				BalanceByteCount:      1024 * 1024 * 1024,
				SubsidyNetRevenue:     UsdToNanoCents(5),
				PurchaseToken:         "play-data-" + networkId.String(),
			})
		}

		planNetworkId := guest()
		payPlan(planNetworkId, now.Add(300*24*time.Hour))
		dataNetworkId := guest()
		payData(dataNetworkId)
		playDataNetworkId := guest()
		payPlayData(playDataNetworkId)
		endedNetworkId := guest()
		payPlan(endedNetworkId, now.Add(-time.Hour))
		signInNetworkId := server.NewId()
		Testing_CreateNetwork(ctx, signInNetworkId, "paidwithsignin", server.NewId())
		payPlan(signInNetworkId, now.Add(300*24*time.Hour))

		devices := []*struct {
			name     string
			clientId server.Id
			kept     bool
		}{
			{"a guest with a paid plan", device(planNetworkId), true},
			{"a guest with paid data", device(dataNetworkId), true},
			{"a guest with a Play data plan", device(playDataNetworkId), true},
			{"a guest whose plan ended", device(endedNetworkId), false},
			{"a free guest", device(guest()), false},
			{"a paid network with a sign-in", device(signInNetworkId), false},
		}

		// a paid guest's device stays signed in however many runs find it idle
		for range 2 {
			RemoveDisconnectedNetworkClients(ctx, now.Add(-8*time.Hour), now.Add(-NetworkClientReapAfterDeactivate), now.Add(-TopLevelClientIdleExpiration))
		}

		for _, device := range devices {
			var active bool
			var authTime time.Time
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT active, auth_time FROM network_client WHERE client_id = $1`, device.clientId).Scan(&active, &authTime))
			})
			if active != device.kept {
				t.Errorf("the idle device of %s: active=%t, want %t", device.name, active, device.kept)
			}
			// the cleanup is no use of the device: a restore still reads its last one
			connect.AssertEqual(t, authTime.Sub(idleAuthTime).Abs() < time.Millisecond, true)
		}
	})
}
