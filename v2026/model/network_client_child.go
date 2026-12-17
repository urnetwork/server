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

// The child clients among clientIds, active or not, in no particular order. A
// client with no row is not one. One indexed read for the whole set.
func ChildNetworkClients(ctx context.Context, clientIds []server.Id) (children []server.Id, resultErr error) {
	if len(clientIds) == 0 {
		return nil, nil
	}
	raised := server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			result, err := conn.Query(ctx, `SELECT client_id FROM network_client WHERE client_id = ANY($1) AND source_client_id IS NOT NULL`, clientIds)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var clientId server.Id
					server.Raise(result.Scan(&clientId))
					children = append(children, clientId)
				}
			})
		}, server.OptReadOnly())
	})
	if raised != nil {
		if err, ok := raised.(error); ok {
			return nil, err
		}
		return nil, fmt.Errorf("%v", raised)
	}
	return children, nil
}
