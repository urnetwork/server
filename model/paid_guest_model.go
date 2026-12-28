package model

// A guest network with something paid has one way in: the device it is signed in
// on. Until a sign-in is added, no cleanup takes that device or the network away.

import (
	"context"
	"slices"
	"time"

	"github.com/urnetwork/server"
)

// HasUsableAuthMethod reports whether userId can sign in again on another device: a
// wallet, a seedphrase, an SSO login, or an email or phone whose code was entered.
// HasAnyAuthMethod also counts an added email or phone that is not confirmed, which
// may be mistyped and is released when another account claims it
// (claimUserAuthInTx).
func HasUsableAuthMethod(ctx context.Context, userId server.Id) bool {
	usable := false
	server.Db(ctx, func(conn server.PgConn) {
		usable = usableAuthUserIds(ctx, conn, []server.Id{userId})[userId]
	})
	return usable
}

func usableAuthUserIds(ctx context.Context, query server.PgCanQuery, userIds []server.Id) map[server.Id]bool {
	usable := map[server.Id]bool{}
	result, err := query.Query(
		ctx,
		`
			SELECT user_id FROM network_user_auth_password WHERE user_id = ANY($1) AND verified
			UNION ALL
			SELECT user_id FROM network_user_auth_sso WHERE user_id = ANY($1)
			UNION ALL
			SELECT user_id FROM network_user_auth_wallet WHERE user_id = ANY($1)
			UNION ALL
			SELECT user_id FROM network_user_auth_seedphrase WHERE user_id = ANY($1)
		`,
		userIds,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var userId server.Id
			server.Raise(result.Scan(&userId))
			usable[userId] = true
		}
	})
	return usable
}

// The networks among networkIds with a plan or paid data that has not ended. The
// data of a Play data plan has only a subsidy revenue, and no renewal beside it.
func paidNetworkIdsInTx(ctx context.Context, tx server.PgTx, networkIds []server.Id, now time.Time) map[server.Id]bool {
	paid := map[server.Id]bool{}
	result, err := tx.Query(
		ctx,
		`
			SELECT network_id
			FROM subscription_renewal
			WHERE network_id = ANY($1) AND $2 < end_time
			UNION
			SELECT network_id
			FROM transfer_balance
			WHERE network_id = ANY($1) AND active AND $2 < end_time AND paid AND (NOT pro OR 0 < net_revenue_nano_cents)
		`,
		networkIds,
		now.UTC(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			server.Raise(result.Scan(&networkId))
			paid[networkId] = true
		}
	})
	return paid
}

// IsPaidGuestNetwork reports whether the network has something paid and nothing that
// signs back in to it.
func IsPaidGuestNetwork(ctx context.Context, networkId server.Id) bool {
	paidGuest := false
	server.Tx(ctx, func(tx server.PgTx) {
		paidGuest = paidGuestNetworkIdsInTx(ctx, tx, []server.Id{networkId}, server.NowUtc())[networkId]
	})
	return paidGuest
}

// The networks among networkIds that have something paid and nothing that signs
// back in to them: in a team, no live Owner of it. Few networks of a batch have
// anything paid, so the sign-ins are read for those only.
func paidGuestNetworkIdsInTx(ctx context.Context, tx server.PgTx, networkIds []server.Id, now time.Time) map[server.Id]bool {
	guests := map[server.Id]bool{}
	paid := paidNetworkIdsInTx(ctx, tx, networkIds, now)
	if len(paid) == 0 {
		return guests
	}
	paidIds := []server.Id{}
	for networkId := range paid {
		paidIds = append(paidIds, networkId)
	}
	// who can open the network again: its admin user, or a team's live Owners. A team's
	// admin user is its owner of record, which never signs in, so by it every paid team
	// would be a guest and no idle device of one would ever be signed out.
	networkUserIds := map[server.Id][]server.Id{}
	userIds := []server.Id{}
	keyholdersSql := `SELECT network_id, admin_user_id FROM network WHERE network_id = ANY($1)`
	args := []any{paidIds}
	if server.SidecarMg6Linked() {
		keyholdersSql = `
			SELECT network_id, admin_user_id
			FROM network
			WHERE
				network_id = ANY($1) AND
				NOT EXISTS (SELECT 1 FROM network_team WHERE network_team.network_id = network.network_id)
			UNION ALL
			SELECT network_team.network_id, network_member.user_id
			FROM network_team
			LEFT JOIN network_member ON
				network_member.network_id = network_team.network_id AND
				network_member.role = $2 AND
				NOT network_member.pending
			WHERE network_team.network_id = ANY($1)
		`
		args = append(args, string(NetworkMemberRoleOwner))
	}
	result, err := tx.Query(ctx, keyholdersSql, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			// null for a team with no live Owner
			var userId *server.Id
			server.Raise(result.Scan(&networkId, &userId))
			if _, ok := networkUserIds[networkId]; !ok {
				networkUserIds[networkId] = []server.Id{}
			}
			if userId != nil {
				networkUserIds[networkId] = append(networkUserIds[networkId], *userId)
				userIds = append(userIds, *userId)
			}
		}
	})
	usable := usableAuthUserIds(ctx, tx, userIds)
	for networkId, userIds := range networkUserIds {
		if !slices.ContainsFunc(userIds, func(userId server.Id) bool { return usable[userId] }) {
			guests[networkId] = true
		}
	}
	return guests
}
