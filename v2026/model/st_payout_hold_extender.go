package model

// What a payout hold keeps of its network's extenders (owner decision 56,
// 2026-12-12, "Holds match extender ids"; controller
// st_ledger_v2_payout_hold.go). A hold pays its pay_to the census rows of its
// network's extenders, matched by extender id: the ids recorded here while a
// hold named the network, beside those the network has now. An account
// deletion stubs its extenders at once (network_extender_account_deletion.go),
// and a stub names no network, so only this record keeps a deleted account's
// extenders in its hold.
//
// The settlement turn records the held networks' extenders and marks every
// recorded one of them still held (KeepStPayoutHoldExtenders), and the account
// deletion records a held network's extenders in the transaction that stubs
// them (KeepStPayoutHoldExtendersInTx). A network no hold has named for
// StPayoutHoldExtenderRetention loses its record: its extender ids stay linked
// to it only while a hold may still need them. A hold placed only after its
// network's account was deleted finds none of the account's extenders: their
// stubs name no network, and nothing recorded them.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// How long a network's recorded extenders are kept after a hold last named
// it. A hold matters only until the first root that covers its epochs is
// built, and a hold the operator drops by mistake and puts back within this
// keeps its record.
const StPayoutHoldExtenderRetention = 30 * 24 * time.Hour

// Records every extender each of networkIds has now and marks every extender
// recorded for them as held at now, then removes the record of every network
// no hold has named since StPayoutHoldExtenderRetention before now. With no
// networks it only removes. Returns how many extenders it recorded anew and
// how many it removed.
func KeepStPayoutHoldExtenders(ctx context.Context, networkIds []server.Id, now time.Time) (recorded int64, removed int64) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		recorded, removed = 0, 0
		if 0 < len(networkIds) {
			// network_extender has no index on its network; there are few
			// holds, and a held network's extenders are read once a turn
			recorded = server.RaisePgResult(tx.Exec(
				ctx,
				`
				INSERT INTO st_payout_hold_extender (network_id, extender_id, record_time, hold_time)
				SELECT network_id, extender_id, $2, $2
				FROM network_extender
				WHERE network_id = ANY($1)
				ON CONFLICT (network_id, extender_id) DO NOTHING
				`,
				networkIds,
				now.UTC(),
			)).RowsAffected()
			// the stubs of a deleted account are no longer the network's,
			// and stay held by their record
			server.RaisePgResult(tx.Exec(
				ctx,
				`
				UPDATE st_payout_hold_extender
				SET hold_time = $2
				WHERE network_id = ANY($1) AND hold_time < $2
				`,
				networkIds,
				now.UTC(),
			))
		}
		removed = server.RaisePgResult(tx.Exec(
			ctx,
			`DELETE FROM st_payout_hold_extender WHERE hold_time < $1`,
			now.UTC().Add(-StPayoutHoldExtenderRetention),
		)).RowsAffected()
	}, server.TxReadCommitted)
	return
}

// Records extenderIds as networkId's, held at now, inside tx: the account
// deletion's record of a held network's extenders, in the transaction that
// stubs them.
func KeepStPayoutHoldExtendersInTx(ctx context.Context, tx server.PgTx, networkId server.Id, extenderIds []server.Id, now time.Time) {
	if len(extenderIds) == 0 {
		return
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		INSERT INTO st_payout_hold_extender (network_id, extender_id, record_time, hold_time)
		SELECT $1, extender_id, $3, $3
		FROM unnest($2::uuid[]) AS extender_id
		ON CONFLICT (network_id, extender_id) DO UPDATE SET hold_time = EXCLUDED.hold_time
		`,
		networkId,
		extenderIds,
		now.UTC(),
	))
}

// Each extender of networkIds, recorded while a hold named its network or the
// network's now, mapped to its network. An identity key's row never moves to
// another network, so an extender id names one network at most; should two
// name it, the lower network id is taken.
func GetStPayoutHoldExtenderNetworks(ctx context.Context, networkIds []server.Id) map[server.Id]server.Id {
	extenderNetworkIds := map[server.Id]server.Id{}
	if len(networkIds) == 0 {
		return extenderNetworkIds
	}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
			SELECT extender_id, network_id FROM st_payout_hold_extender WHERE network_id = ANY($1)
			UNION
			SELECT extender_id, network_id FROM network_extender WHERE network_id = ANY($1)
			ORDER BY extender_id, network_id
			`,
			networkIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var extenderId server.Id
				var networkId server.Id
				server.Raise(result.Scan(&extenderId, &networkId))
				if _, ok := extenderNetworkIds[extenderId]; !ok {
					extenderNetworkIds[extenderId] = networkId
				}
			}
		})
	})
	return extenderNetworkIds
}
