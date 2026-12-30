package model

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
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

// A paid team is no guest because its owner of record has no sign-in: its idle devices
// go as any other's while a live Owner of it can sign in. One whose Owners are all
// guests keeps them, since they are the only way in to it.
func TestIdleCleanupReadsATeamsOwnersSignIns(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		if !server.SidecarMg6Linked() {
			return
		}
		ctx := context.Background()
		now := server.NowUtc()
		idleAuthTime := now.Add(-TopLevelClientIdleExpiration - time.Hour)

		type member struct {
			role    NetworkMemberRole
			guest   bool
			pending bool
		}
		team := func(name string, members ...member) (networkId server.Id, clientId server.Id) {
			networkId = server.NewId()
			// the owner of record: a user with no sign-in of its own
			Testing_CreateLegacyGuestNetwork(ctx, networkId, server.NewId())
			AddSubscriptionRenewal(ctx, &SubscriptionRenewal{
				NetworkId:          networkId,
				SubscriptionType:   SubscriptionTypeSupporter,
				StartTime:          now.Add(-40 * 24 * time.Hour),
				EndTime:            now.Add(300 * 24 * time.Hour),
				NetRevenue:         UsdToNanoCents(40),
				SubscriptionMarket: SubscriptionMarketStripe,
				TransactionId:      "paid-team-" + networkId.String(),
			})
			clientId = server.NewId()
			Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "test", "test")
			memberUserIds := []server.Id{}
			for index, member := range members {
				userId := server.NewId()
				if member.guest {
					Testing_CreateLegacyGuestNetwork(ctx, server.NewId(), userId)
				} else {
					Testing_CreateNetwork(ctx, server.NewId(), name+string(rune('a'+index)), userId)
				}
				memberUserIds = append(memberUserIds, userId)
			}
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
				for index, member := range members {
					server.RaisePgResult(tx.Exec(
						ctx,
						`INSERT INTO network_member (member_id, network_id, user_id, role, pending) VALUES ($1, $2, $3, $4, $5)`,
						server.NewId(), networkId, memberUserIds[index], string(member.role), member.pending,
					))
				}
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_client SET auth_time = $2 WHERE client_id = $1`, clientId, idleAuthTime))
			})
			return
		}

		cases := []*struct {
			name    string
			members []member
			kept    bool
		}{
			{"a team whose Owner signs in", []member{{role: NetworkMemberRoleOwner}}, false},
			{"a team whose second Owner signs in", []member{{role: NetworkMemberRoleOwner, guest: true}, {role: NetworkMemberRoleOwner}}, false},
			{"a team whose only Owner is a guest", []member{{role: NetworkMemberRoleOwner, guest: true}, {role: NetworkMemberRoleMember}}, true},
			{"a team whose other Owner has not joined yet", []member{{role: NetworkMemberRoleOwner, guest: true}, {role: NetworkMemberRoleOwner, pending: true}}, true},
			{"a team with no Owner", nil, true},
		}
		networkIds := []server.Id{}
		clientIds := []server.Id{}
		for index, c := range cases {
			networkId, clientId := team("paidteam"+string(rune('a'+index)), c.members...)
			networkIds = append(networkIds, networkId)
			clientIds = append(clientIds, clientId)
			if guest := IsPaidGuestNetwork(ctx, networkId); guest != c.kept {
				t.Errorf("%s reads as a paid guest: %t, want %t", c.name, guest, c.kept)
			}
		}

		RemoveDisconnectedNetworkClients(ctx, now.Add(-8*time.Hour), now.Add(-NetworkClientReapAfterDeactivate), now.Add(-TopLevelClientIdleExpiration))

		for index, c := range cases {
			active := false
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT active FROM network_client WHERE client_id = $1`, clientIds[index]).Scan(&active))
			})
			if active != c.kept {
				t.Errorf("the idle device of %s: active=%t, want %t", c.name, active, c.kept)
			}
		}
	})
}
