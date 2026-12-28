package model

// The devices list of a network with more clients than an app can read.
//
// The apps read GET /network/clients a page at a time and keep the whole list:
// at most 2 MiB of answers within 30 seconds, and they refuse a longer list
// whole. A network with thousands of providers then has no device list in any
// app, so its user can't remove a device. For such a network an app's first
// page is its newest devices, at most a page of them, with no next page and
// `newest_devices_only` set. The network's providers are left out of it: they
// don't count toward the device limit, so removing one frees no slot. Every
// other caller, and an app of a network the apps can read, walks every client
// as before.

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The most top-level clients a network may have for an app to walk its whole
// devices list. A client is about 400 bytes to 1 KB of an answer, so this many
// fit the apps' 2 MiB in twenty of their pages of 100. Variable only so tests
// can change it.
var networkClientListWalkMaxCount = 2_000

// Testing_SetNetworkClientListWalkMaxCount sets the size past which an app
// reads the newest devices alone, and returns a function that restores it.
// Tests that use it must not run in parallel.
func Testing_SetNetworkClientListWalkMaxCount(maxCount int) func() {
	prev := networkClientListWalkMaxCount
	networkClientListWalkMaxCount = maxCount
	return func() {
		networkClientListWalkMaxCount = prev
	}
}

// Whether the caller reads the devices list as the apps do, under their bounds:
// an app or the website, by its client info, without an API key.
func appReadsNetworkClientList(clientSession *session.ClientSession) bool {
	return isAppSession(clientSession) ||
		!clientSession.ApiKeyAuthenticated && clientSession.ClientInfo.DeviceType == "web"
}

// Whether a network has more than $2 active top-level clients. The partial
// index network_client_network_id_top_level holds exactly these rows, and the
// read stops one past the bound.
const networkClientListTooLongSql = `
	SELECT $2 < COUNT(*)
	FROM (
		SELECT 1
		FROM network_client
		WHERE
			network_client.network_id = $1 AND
			network_client.active = true AND
			network_client.source_client_id IS NULL
		LIMIT $2::bigint + 1
	) t
`

// A network's newest devices, by client id (ids are in creation order), with
// the bounds and parameters of countNetworkActiveDevicesSql: $2 the most
// devices, $3 the most clients read, here child clients included, which the
// client id index holds beside the top-level ones, $4 the most looked up for
// provider evidence. Ordered at each level, which that index serves backward.
var newestNetworkDevicesSql = `
	SELECT candidate.client_id
	FROM (
		SELECT top_level.client_id, top_level.create_time
		FROM (
			SELECT network_client.client_id, network_client.create_time, network_client.source_client_id
			FROM network_client
			WHERE
				network_client.network_id = $1 AND
				network_client.active = true
			ORDER BY network_client.client_id DESC
			LIMIT $3
		) top_level
		WHERE
			top_level.source_client_id IS NULL AND
			NOT EXISTS (
				SELECT 1 FROM network_client_provider_intent
				WHERE network_client_provider_intent.client_id = top_level.client_id
			) AND
			NOT EXISTS (
				SELECT 1 FROM proxy_device_config
				WHERE proxy_device_config.client_id = top_level.client_id
			)
		ORDER BY top_level.client_id DESC
		LIMIT $4
	) candidate
	WHERE NOT ` + recordlessProviderSql("candidate.client_id", "candidate.create_time", "$5", "$6") + `
	ORDER BY candidate.client_id DESC
	LIMIT $2
`

// The settings newestNetworkDevicesSql runs under. With no sort the plan reads
// network_client_network_id_active_client_id backward and stops at its limits;
// a large network's row estimate is far too low, and with a sort allowed the
// plan reads and sorts every client of the network. The list's own settings
// (networkClientListSessionSettings) apply too.
var newestNetworkDevicesSessionSettings = append(
	slices.Clone(networkClientListSessionSettings),
	`SET LOCAL enable_sort = off`,
)

// newestNetworkDeviceClientIds returns the network's newest devices, at most
// limit, when the network has more clients than an app can read
// (networkClientListWalkMaxCount). newestOnly is false for every other network,
// whose list is read as before. The ids are never nil when it is true.
func newestNetworkDeviceClientIds(ctx context.Context, networkId server.Id, limit int) (clientIds []server.Id, newestOnly bool) {
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, networkClientListTooLongSql, networkId, networkClientListWalkMaxCount).Scan(&newestOnly))
	})
	if !newestOnly {
		return nil, false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		clientIds = []server.Id{}
		for _, setting := range newestNetworkDevicesSessionSettings {
			server.RaisePgResult(tx.Exec(ctx, setting))
		}
		result, err := tx.Query(
			ctx,
			newestNetworkDevicesSql,
			networkId,
			limit,
			max(limit, topLevelClientCountExamineBudget),
			max(limit, topLevelClientEvidenceBudget),
			ProvideModePublic,
			providerInstallRecordsSince,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				clientIds = append(clientIds, clientId)
			}
		})
	}, pgx.ReadOnly)
	return clientIds, true
}
