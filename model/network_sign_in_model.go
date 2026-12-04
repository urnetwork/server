package model

import (
	"context"

	"github.com/urnetwork/server"
)

// Whether a network's admin user has a login method (HasAnyAuthMethod): a
// password or verified email or phone, an SSO, a wallet or a seed phrase. A
// legacy guest network has none, and neither does a network that does not
// exist. For a purchase made for a network the buyer names, where the
// caller's own session says nothing about it.
//
// A team's admin user is its owner of record, which never signs in (D-TEAM-2),
// so a team is signed in to by its live Owners, and one of them having a login
// method answers for it. A network converted into a team in place (owner
// decision 854) is bought for as it was before.
func NetworkHasAnyAuthMethod(ctx context.Context, networkId server.Id) bool {
	userIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`SELECT admin_user_id FROM network WHERE network_id = $1`,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				var adminUserId *server.Id
				server.Raise(result.Scan(&adminUserId))
				if adminUserId != nil {
					userIds = append(userIds, *adminUserId)
				}
			}
		})
		if len(userIds) == 0 || !server.SidecarMg6Linked() {
			return
		}
		// a personal network holds no member
		result, err = conn.Query(
			ctx,
			`
				SELECT user_id
				FROM network_member
				WHERE network_id = $1 AND role = $2 AND NOT pending
				ORDER BY member_id
			`,
			networkId,
			string(NetworkMemberRoleOwner),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var userId server.Id
				server.Raise(result.Scan(&userId))
				userIds = append(userIds, userId)
			}
		})
	})
	for _, userId := range userIds {
		if HasAnyAuthMethod(ctx, userId) {
			return true
		}
	}
	return false
}
