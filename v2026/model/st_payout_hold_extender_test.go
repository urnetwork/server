package model

import (
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"

	"github.com/urnetwork/server/v2026"
)

// A payout hold keeps its network's extender ids while it lasts (owner
// decision 56, 2026-12-12, "Holds match extender ids"): the settlement turn
// records the held network's extenders, an extender the network adds is held
// at once and recorded at the next turn, and the account deletion's stubs,
// which name no network, stay held by their record, as do the extenders the
// deletion itself records. Another network's extenders are never recorded. A
// network no hold has named for 30 days loses its record.
func TestStPayoutHoldExtendersAreKeptWhileTheHoldLasts(t *testing.T) {
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		ctx := t.Context()
		now := server.NowUtc()
		day := 24 * time.Hour
		extender := func(networkId server.Id) server.Id {
			extenderId := server.NewId()
			Testing_CreateNetworkExtender(ctx, &NetworkExtender{
				ExtenderId: extenderId, NetworkId: networkId, ClientId: server.NewId(), PublicKey: extenderId.Bytes(), CreateTime: now,
				TcpPort: 443, UdpPort: 443, DnsPort: 53, DnsTld: connect.DefaultExtenderDnsTld, Active: true,
			}, nil)
			return extenderId
		}
		stub := func(networkId server.Id) {
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `UPDATE network_extender SET network_id = $2, client_id = $2 WHERE network_id = $1`, networkId, NetworkExtenderRetiredId))
			})
		}
		recordedRows := func(networkId server.Id) (count int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, `SELECT count(*) FROM st_payout_hold_extender WHERE network_id = $1`, networkId).Scan(&count))
			})
			return
		}
		held, other, deleted := server.NewId(), server.NewId(), server.NewId()
		first, otherExtender, deletedExtender := extender(held), extender(other), extender(deleted)

		// the hold is placed: the turn records its network's extender
		recorded, removed := KeepStPayoutHoldExtenders(ctx, []server.Id{held}, now)
		connect.AssertEqual(t, recorded, int64(1))
		connect.AssertEqual(t, removed, int64(0))
		connect.AssertEqual(t, GetStPayoutHoldExtenderNetworks(ctx, []server.Id{held}), map[server.Id]server.Id{first: held})

		// an extender the network adds is held at once, and recorded at the
		// next turn
		second := extender(held)
		connect.AssertEqual(t, GetStPayoutHoldExtenderNetworks(ctx, []server.Id{held}), map[server.Id]server.Id{first: held, second: held})
		recorded, _ = KeepStPayoutHoldExtenders(ctx, []server.Id{held}, now.Add(time.Hour))
		connect.AssertEqual(t, recorded, int64(1))

		// the account is deleted: its extenders are stubs that name no
		// network, and stay held by their record
		stub(held)
		connect.AssertEqual(t, GetStPayoutHoldExtenderNetworks(ctx, []server.Id{held}), map[server.Id]server.Id{first: held, second: held})

		// another held network's account is deleted with no turn since its
		// hold was placed: the deletion records its extender as it stubs it
		server.Tx(ctx, func(tx server.PgTx) {
			KeepStPayoutHoldExtendersInTx(ctx, tx, deleted, []server.Id{deletedExtender}, now)
		})
		stub(deleted)
		connect.AssertEqual(t, GetStPayoutHoldExtenderNetworks(ctx, []server.Id{deleted}), map[server.Id]server.Id{deletedExtender: deleted})

		// a network no hold names is never recorded
		connect.AssertEqual(t, recordedRows(other), 0)
		connect.AssertEqual(t, GetStPayoutHoldExtenderNetworks(ctx, []server.Id{other}), map[server.Id]server.Id{otherExtender: other})
		connect.AssertEqual(t, len(GetStPayoutHoldExtenderNetworks(ctx, nil)), 0)

		// while the hold lasts the turns keep its stubs; the deleted network's
		// hold ended at once, and 30 days on its record goes, then the held
		// network's 30 days after its last turn
		recorded, removed = KeepStPayoutHoldExtenders(ctx, []server.Id{held}, now.Add(20*day))
		connect.AssertEqual(t, recorded, int64(0))
		connect.AssertEqual(t, removed, int64(0))
		_, removed = KeepStPayoutHoldExtenders(ctx, nil, now.Add(40*day))
		connect.AssertEqual(t, removed, int64(1))
		connect.AssertEqual(t, recordedRows(deleted), 0)
		connect.AssertEqual(t, recordedRows(held), 2)
		_, removed = KeepStPayoutHoldExtenders(ctx, nil, now.Add(51*day))
		connect.AssertEqual(t, removed, int64(2))
		connect.AssertEqual(t, len(GetStPayoutHoldExtenderNetworks(ctx, []server.Id{held})), 0)
	})
}
