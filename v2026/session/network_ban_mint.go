package session

// A banned network (server network_ban_schema.go, model/network_ban_model.go)
// mints no credential: RegisterAndSignInTx, the mint of every sign-in, client,
// hosted proxy, refresh and adoption, refuses it with network_banned (403), in
// the mint's own transaction. Credentials minted before the ban stay as they
// are; the ban removes the network's hosted proxies, whose revocation records
// refuse theirs.

import (
	"context"

	"github.com/urnetwork/server/v2026"
)

// network_banned when the network has a ban, nil otherwise.
func refuseBannedNetworkMintInTx(ctx context.Context, tx server.PgTx, networkId server.Id) error {
	var banned bool
	if err := tx.QueryRow(
		ctx,
		`SELECT EXISTS (SELECT 1 FROM network_ban WHERE network_id = $1)`,
		networkId,
	).Scan(&banned); err != nil {
		return err
	}
	if banned {
		return sessionError("network_banned")
	}
	return nil
}
