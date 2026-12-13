package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server/v2026"
)

// Whether the client is a child client: one created on behalf of another
// client (network_client.source_client_id), as an app's window clients and a
// hosted proxy's clients are. Active or not; a client with no row is not one.
// One primary key read.
func IsChildNetworkClient(ctx context.Context, clientId server.Id) (child bool, resultErr error) {
	raised := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			err := conn.QueryRow(ctx, `SELECT source_client_id IS NOT NULL FROM network_client WHERE client_id = $1`, clientId).Scan(&child)
			if errors.Is(err, pgx.ErrNoRows) {
				child = false
				return
			}
			server.Raise(err)
		}, server.OptReadOnly())
	})
	if raised != nil {
		if err, ok := raised.(error); ok {
			return false, err
		}
		return false, fmt.Errorf("%v", raised)
	}
	return child, nil
}
