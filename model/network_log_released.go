package model

// A log that our servers hold and that went home: it is stopped here at the tip that the store of the network's own took
// it at, and that store goes on with it (config_log_handback.go's Release). Its head row and its copy stay for as long as
// the grace or the credits say, so neither of them tells who writes the log. The hand-back that waits does: until it is
// adopted, api appends nothing.

import (
	"context"
	"errors"

	"github.com/urnetwork/server"
)

// The state that api answers for such a log, beside the states of a move here (network_log_arrival.go). A store of the
// network's own that holds the tip named with it is the one that writes the log; one that doesn't is from before.
const NetworkLogReleasedState = "released"

// Whether the log of the network that the SQL expression networkId names went home and has not come back, as SQL: the
// person moved it (networkLogMovedSql), and its hand-back waits. It says so of any plan, and whether the device that has it
// answers or not.
func networkLogReleasedSql(networkId string) string {
	if !configLogHandbackEnabled() {
		return `false`
	}
	return `(` + networkLogMovedSql(networkId) + ` AND EXISTS (
		SELECT 1
		FROM network_config_handback released
		WHERE released.network_id = ` + networkId + ` AND released.adopted_version IS NULL
	))`
}

// Whether the network's log went on at a store of its own, read fresh.
func NetworkLogReleased(ctx context.Context, networkId server.Id) (released bool, returnErr error) {
	if !configLogHandbackEnabled() {
		return false, nil
	}
	if r := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(
				ctx,
				`SELECT EXISTS (SELECT 1 FROM network_config_handback WHERE network_id = $1 AND adopted_version IS NULL)`,
				networkId,
			).Scan(&released))
		})
	}); r != nil {
		return false, errors.New("network log released: where the log went on did not read")
	}
	return
}
