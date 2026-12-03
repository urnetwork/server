package model

import (
	"context"

	"github.com/urnetwork/server"
)

// Whether the user administers the network, read in the caller's transaction.
// The account changes that a network's own sign-in alone may make (an email
// change, a payout wallet disconnect) check it in the transaction of the
// change, so a user who no longer administers the network changes nothing.
func networkAdminInTx(ctx context.Context, tx server.PgTx, userId server.Id, networkId server.Id) (admin bool) {
	result, err := tx.Query(ctx, `SELECT 1 FROM network WHERE network_id = $1 AND admin_user_id = $2`, networkId, userId)
	server.WithPgResult(result, err, func() {
		admin = result.Next()
	})
	return
}

// Whether the user's own account may change from a credential of the network,
// read in the caller's transaction: the user administers the network, its
// personal network, or holds a live membership of it, no JIT pending one, since
// a person's own account is the person's in a team as in a personal network
// (QD-1716), the first Owner of a network converted into a team among them,
// who holds no personal network. The change is to the user's own account alone,
// its email sign-in, never the network's; a network change, such as a payout
// wallet's disconnect, keeps networkAdminInTx.
func networkAccountHolderInTx(ctx context.Context, tx server.PgTx, userId server.Id, networkId server.Id) bool {
	if networkAdminInTx(ctx, tx, userId, networkId) {
		return true
	}
	if !server.SidecarMg6Linked() {
		return false
	}
	member := getNetworkMemberOfUserWithQuery(ctx, tx, networkId, userId)
	return member != nil && !member.Pending
}
