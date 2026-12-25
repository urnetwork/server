package model

// What the Top 200 claim keeps (owner 2026-12-12, "Keep less";
// sn_fleet_auto.go). The claim's step (controller SnFleetAutoStep) runs
// RemoveExpiredSnFleetAuto for the deployment:
//
//   - a network's two newest generations stay, with their members; an older
//     one goes, with its members and their relays, once every relay of its
//     members is final on chain (done or failed);
//   - a device that left goes SnFleetAutoLeftDeviceRetention after it left,
//     unless it asked again since: its row is what keeps a device that still
//     asks from being chosen again until a person resets it;
//   - a deleted account's relays go once they are final, and at once when they
//     are no longer owed (snFleetAutoRelayOwedSql). The account deletion
//     takes the rest of the account's rows (network_deletion_cleanup.go) and
//     leaves the relays still owed to the chain, which the relay settles;
//   - from two days after the prefix migration, the zero bytes the release
//     before needed in sn_fleet_auto_member.prefix_hash are set to null.
//
// A relay that holds its key's highest nonce stays whatever else goes: the
// relay's next nonce is past it (GetSnFleetAutoRelayNonceFloor), so a lagging
// endpoint can never make the relay reuse one. It goes once a later relay of
// its key holds a higher one.

import (
	"context"
	"time"

	"github.com/urnetwork/server/v2026"
)

// How long a device that left is kept after it left, when it has not asked
// since.
const SnFleetAutoLeftDeviceRetention = 30 * 24 * time.Hour

// How many of a network's newest generations stay, whatever their relays.
const snFleetAutoKeptGenerations = 2

// Whether the relay row aliased holds its key's highest nonce, the floor the
// key's next transaction is signed above.
func snFleetAutoRelayNonceFloorSql(alias string) string {
	return `(
		` + alias + `.nonce IS NOT NULL AND
		` + alias + `.from_address IS NOT NULL AND
		NOT EXISTS (
			SELECT 1 FROM sn_fleet_auto_relay AS later
			WHERE
				later.deployment_key = ` + alias + `.deployment_key AND
				later.from_address = ` + alias + `.from_address AND
				` + alias + `.nonce < later.nonce
		)
	)`
}

// The generations of the deployment past each network's newest two whose
// members' relays are all final.
const snFleetAutoExpiredGenerationsSql = `
	SELECT ranked.network_id, ranked.generation
	FROM (
		SELECT
			network_id,
			generation,
			row_number() OVER (PARTITION BY network_id ORDER BY generation DESC) AS newer
		FROM sn_fleet_auto_generation
		WHERE deployment_key = $1
	) AS ranked
	WHERE
		$2 < ranked.newer AND
		NOT EXISTS (
			SELECT 1
			FROM sn_fleet_auto_member
			INNER JOIN sn_fleet_auto_relay ON sn_fleet_auto_relay.relay_id = sn_fleet_auto_member.relay_id
			WHERE
				sn_fleet_auto_member.deployment_key = $1 AND
				sn_fleet_auto_member.network_id = ranked.network_id AND
				sn_fleet_auto_member.generation = ranked.generation AND
				sn_fleet_auto_relay.status IN ('queued', 'sent')
		)
`

// What one retention run removed.
type SnFleetAutoRetention struct {
	Generations int64
	Members     int64
	Relays      int64
	Devices     int64
	// members whose prefix bytes were set to null
	ClearedPrefixes int64
}

// RemoveExpiredSnFleetAuto applies the claim's retention to the deployment
// (see the file header), each part in its own transaction.
func RemoveExpiredSnFleetAuto(ctx context.Context, deploymentKey StDeploymentKey, now time.Time) *SnFleetAutoRetention {
	key := requireStDeploymentKey(deploymentKey)
	retention := &SnFleetAutoRetention{}

	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		retention.Generations, retention.Members, retention.Relays = 0, 0, 0
		type generationKey struct {
			networkId  server.Id
			generation int64
		}
		expired := []generationKey{}
		result, err := tx.Query(ctx, snFleetAutoExpiredGenerationsSql, key, snFleetAutoKeptGenerations)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var expiredKey generationKey
				server.Raise(result.Scan(&expiredKey.networkId, &expiredKey.generation))
				expired = append(expired, expiredKey)
			}
		})
		for _, generation := range expired {
			retention.Members += server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM sn_fleet_auto_member WHERE deployment_key = $1 AND network_id = $2 AND generation = $3`,
				key,
				generation.networkId,
				generation.generation,
			)).RowsAffected()
			retention.Generations += server.RaisePgResult(tx.Exec(
				ctx,
				`DELETE FROM sn_fleet_auto_generation WHERE deployment_key = $1 AND network_id = $2 AND generation = $3`,
				key,
				generation.networkId,
				generation.generation,
			)).RowsAffected()
		}
		// the binds and cleanups no member names any more, those of the
		// generations just removed and a nonce floor a later relay has passed
		retention.Relays += server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM sn_fleet_auto_relay AS relay
			WHERE
				relay.deployment_key = $1 AND
				relay.kind IN ($2, $3) AND
				relay.status IN ('done', 'failed') AND
				NOT EXISTS (
					SELECT 1 FROM sn_fleet_auto_member
					WHERE sn_fleet_auto_member.deployment_key = $1 AND sn_fleet_auto_member.relay_id = relay.relay_id
				) AND
				NOT `+snFleetAutoRelayNonceFloorSql("relay")+`
			`,
			key,
			SnFleetAutoRelayBind,
			SnFleetAutoRelayCleanup,
		)).RowsAffected()
	}, server.TxReadCommitted)

	var deletedNetworkRelays int64
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		retention.Devices = server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM sn_fleet_auto_device
			WHERE
				deployment_key = $1 AND
				left_time < $2 AND
				last_check_time < $2
			`,
			key,
			now.UTC().Add(-SnFleetAutoLeftDeviceRetention),
		)).RowsAffected()
		// a deleted account's relays, once final or no longer owed
		deletedNetworkRelays = server.RaisePgResult(tx.Exec(
			ctx,
			`
			DELETE FROM sn_fleet_auto_relay AS relay
			WHERE
				relay.deployment_key = $1 AND
				(relay.status IN ('done', 'failed') OR NOT `+snFleetAutoRelayOwedSql("relay")+`) AND
				NOT EXISTS (SELECT 1 FROM network WHERE network.network_id = relay.network_id) AND
				NOT `+snFleetAutoRelayNonceFloorSql("relay")+`
			`,
			key,
		)).RowsAffected()
	}, server.TxReadCommitted)
	retention.Relays += deletedNetworkRelays

	if !server.ReleaseBeforeMayRun(ctx, server.SnFleetAutoPrefixMigrationVersion()) {
		retention.ClearedPrefixes = ClearKeptSnFleetAutoPrefixHashes(ctx)
	}
	return retention
}

// ClearKeptSnFleetAutoPrefixHashes sets every member's prefix bytes to null:
// the retention's once the release before is gone, or at once after the
// deploy (`bringyourctl db replace-kept-places`). Idempotent. Returns how many
// members it changed.
func ClearKeptSnFleetAutoPrefixHashes(ctx context.Context) (clearedCount int64) {
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		clearedCount = server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE sn_fleet_auto_member SET prefix_hash = NULL WHERE prefix_hash IS NOT NULL`,
		)).RowsAffected()
	}, server.TxReadCommitted)
	return
}
