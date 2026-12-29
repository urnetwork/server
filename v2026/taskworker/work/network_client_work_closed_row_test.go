package work

// No closed connection keeps a row (owner, 2026-12-10): a connection's row is
// deleted as it closes, and the reaper deletes, at its next run, a closed row
// a release before that left, with its location, where it used to keep it
// eight hours. Needs the test database.

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func TestRemoveDisconnectedNetworkClientsLeavesNoClosedRow(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		clientId := server.NewId()
		closedConnectionId := server.NewId()
		openConnectionId := server.NewId()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO network_client (client_id, network_id, create_time, auth_time) VALUES ($1, $2, $3, $3)`,
				clientId,
				server.NewId(),
				server.NowUtc(),
			))
			// as a connect service of the release before left them: one
			// closed a minute ago, one open
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client_connection (
						client_id, connection_id, connected, connect_time, disconnect_time,
						connection_host, connection_service, connection_block, client_address_hash, client_address_port
					)
					VALUES
						($1, $2, false, $4, $5, 'host', 'connect', 'test', $6, 40000),
						($1, $3, true, $4, NULL, 'host', 'connect', 'test', $6, 40001)
				`,
				clientId,
				closedConnectionId,
				openConnectionId,
				server.NowUtc().Add(-time.Hour),
				server.NowUtc().Add(-time.Minute),
				make([]byte, 32),
			))
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					INSERT INTO network_client_location (connection_id, client_id, city_location_id, region_location_id, country_location_id)
					VALUES ($1, $2, $3, $3, $3)
				`,
				closedConnectionId,
				clientId,
				server.NewId(),
			))
		})

		clientSession := session.Testing_CreateClientSession(ctx, nil)
		defer clientSession.Cancel()
		if _, err := RemoveDisconnectedNetworkClients(&RemoveDisconnectedNetworkClientsArgs{}, clientSession); err != nil {
			t.Fatal(err)
		}

		count := func(sql string, args ...any) (c int) {
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(ctx, sql, args...).Scan(&c))
			})
			return
		}
		if n := count(`SELECT COUNT(*) FROM network_client_connection WHERE connection_id = $1`, closedConnectionId); n != 0 {
			t.Fatal("the reaper kept a connection closed a minute ago")
		}
		if n := count(`SELECT COUNT(*) FROM network_client_location WHERE connection_id = $1`, closedConnectionId); n != 0 {
			t.Fatal("the reaper kept the closed connection's location")
		}
		if n := count(`SELECT COUNT(*) FROM network_client_connection WHERE connection_id = $1`, openConnectionId); n != 1 {
			t.Fatal("the reaper deleted an open connection")
		}
	})
}
