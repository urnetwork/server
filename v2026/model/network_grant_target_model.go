package model

// The check every operator tool that grants a network something runs on the
// id it is given: Pro (bringyourctl upgrade-plan, pro cycle-grant), data
// (balance grant, network embed-starter) or a moved balance (balance
// move-redeemed). A grant to an id that names no live network credits no one
// and is not seen by anyone. On 2025-09-14 a paid year was granted by hand to
// a user's id: a user's id is minted with its network's, so the two share
// their leading, time-ordered digits and are easy to confuse, and the
// customer never got Pro.
//
// A live network has its network row and no deletion record
// (deleted_network). An account deletion removes the network row and writes
// the record in one transaction, so the record is only a second witness. When
// the id is a user's, the refusal names the network that user administers
// (network.admin_user_id), which is almost always the network that was meant.

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The most networks a refusal names for one admin user.
const liveNetworkRefusalMaxAdminNetworks = 4

// LiveNetworkRefusal is why id does not name a live network, read with query
// (a transaction or a connection, read only), or "" when it names one. Every
// refusal starts "no network has id <id>", then says what the id is: the id
// of a deleted network, with its deletion time, or a user's id, with the
// networks that user administers.
func LiveNetworkRefusal(ctx context.Context, query server.PgCanQuery, id server.Id) string {
	var networkExists bool
	var deleteTime *time.Time
	var userExists bool
	result, err := query.Query(
		ctx,
		`
			SELECT
				EXISTS (SELECT 1 FROM network WHERE network_id = $1),
				(SELECT delete_time FROM deleted_network WHERE network_id = $1),
				EXISTS (SELECT 1 FROM network_user WHERE user_id = $1)
		`,
		id,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkExists, &deleteTime, &userExists))
		}
	})
	if networkExists && deleteTime == nil {
		return ""
	}

	refusal := fmt.Sprintf("no network has id %s", id)
	if deleteTime != nil {
		return fmt.Sprintf("%s: that network was deleted at %s", refusal, deleteTime.UTC().Format(time.RFC3339))
	}

	adminNetworks := []string{}
	result, err = query.Query(
		ctx,
		`
			SELECT network_id, network_name
			FROM network
			WHERE admin_user_id = $1
			ORDER BY network_id
			LIMIT $2
		`,
		id,
		liveNetworkRefusalMaxAdminNetworks,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var networkId server.Id
			var networkName string
			server.Raise(result.Scan(&networkId, &networkName))
			adminNetworks = append(adminNetworks, fmt.Sprintf("%s (%s)", networkId, networkName))
		}
	})
	switch {
	case 0 < len(adminNetworks):
		return fmt.Sprintf(
			"%s: it is the id of a user, the admin of network %s; name the network's id, not its admin's",
			refusal,
			strings.Join(adminNetworks, ", network "),
		)
	case userExists:
		return fmt.Sprintf("%s: it is the id of a user who administers no network", refusal)
	}
	return refusal
}

// GetLiveNetworkRefusal is LiveNetworkRefusal on a pooled connection of its
// own.
func GetLiveNetworkRefusal(ctx context.Context, id server.Id) (refusal string) {
	server.Db(ctx, func(conn server.PgConn) {
		refusal = LiveNetworkRefusal(ctx, conn, id)
	})
	return
}
