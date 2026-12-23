package model

// What an account deletion does to the network's extenders (owner 2026-12-12,
// "Revoke, delete, keep stub"; network_deletion_cleanup.go). Before it, a
// deleted account's extenders stayed in the directory as they were: active,
// with their addresses, their activation history and their place, and the
// drip and the geo dns sets went on signing and serving them.
//
// The cleanup's first run retires each extender of the network:
//   - an extender not yet revoked is revoked now, its revocation signed and
//     queued in the same transaction, as the probes revoke one
//     (revokeNetworkExtenderInTx), so every directory learns it was withdrawn;
//   - its activation history, its addresses, its queued records and the
//     revocations already published, its measurement probes and its derived
//     place are deleted; a revocation not yet published stays queued for the
//     gossip service, and goes with the publish queue's retention
//     (RemoveExpiredNetworkExtenderHistory);
//   - its live measurement certificates are withdrawn, which takes its name
//     out of the measurement zone and has the issuance chain revoke them;
//   - its row becomes a key-only stub: the identity key, the revocation time
//     and the record time stay, every other column goes back to its default,
//     and the network and the client become NetworkExtenderRetiredId;
//   - when a payout hold names the network, its extender ids are recorded for
//     the hold first (KeepHeldExtenders, owner decision 56), as the stubs
//     will name no network.
//
// The extender's software may still run, and keeps posting activations. The
// key stays registered so that no network can claim it: an activation stores
// only for the network a key's row names (ActivateNetworkExtender), and no
// network is the sentinel. The seed bundles go on revoking the key from the
// stub's revocation time (GetRevokedNetworkExtendersByPublicKey), and the
// epoch censuses, which read every record known in an epoch, leave stubs out
// (stExtenderCensusRecordsSql).

import (
	"context"
	"errors"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The network and the client a retired extender's stub names: the max UUID,
// which server.NewId never mints, so no network or client has it.
var NetworkExtenderRetiredId = server.RequireParseId("ffffffff-ffff-ffff-ffff-ffffffffffff")

// The reason the measurement certificates of a deleted account's extender are
// withdrawn with.
const NetworkExtenderMeasurementAccountDeletedReason = "the extender's account was deleted"

// The counter labels of the extenders a cleanup revoked and retired, in
// DeletedNetworkCleanupResult.RowCounts.
const (
	DeletedNetworkCleanupRevokedExtenders = "network_extender_revoked"
	DeletedNetworkCleanupRetiredExtenders = "network_extender_retired"
)

// A cleanup that must revoke an extender has no signer for its revocation.
var errDeletedNetworkNoExtenderRevocationSigner = errors.New("deleted network cleanup: an extender must be revoked and no revocation signer is set")

// The network's extenders' activation history, at most rowBatchCount rows a
// statement. network_extender has no index on its network, and holds one row
// per identity key ever activated, so the join reads it whole.
const deletedNetworkExtenderActivationSql = `
	DELETE FROM network_extender_activation
	WHERE activation_id IN (
		SELECT network_extender_activation.activation_id
		FROM network_extender
		INNER JOIN network_extender_activation ON
			network_extender_activation.extender_id = network_extender.extender_id
		WHERE network_extender.network_id = $1
		LIMIT $2
	)
`

// Deletes the activation history of a deleted network's extenders, a bounded
// batch per transaction, and then retires one batch of the extenders
// (retireDeletedNetworkExtendersInTx). Returns true when the batch was full,
// so more extenders may be left.
func removeDeletedNetworkExtenders(
	ctx context.Context,
	networkId server.Id,
	now time.Time,
	settings *DeletedNetworkCleanupSettings,
	cleanupResult *DeletedNetworkCleanupResult,
) (full bool) {
	rowBatchCount := settings.rowBatchCount()
	for {
		var removedCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			removedCount = 0
			if deletedNetworkExistsInTx(ctx, tx, networkId) {
				return
			}
			removedCount = server.RaisePgResult(tx.Exec(
				ctx,
				deletedNetworkExtenderActivationSql,
				networkId,
				rowBatchCount,
			)).RowsAffected()
		}, server.TxReadCommitted, server.TxLockTimeout(settings.LockTimeout))
		cleanupResult.add("network_extender_activation", removedCount)
		if removedCount < int64(rowBatchCount) {
			break
		}
	}

	tableCounts := map[string]int64{}
	server.MaintenanceTx(ctx, func(tx server.PgTx) {
		full = false
		tableCounts = map[string]int64{}
		if deletedNetworkExistsInTx(ctx, tx, networkId) {
			return
		}
		full = retireDeletedNetworkExtendersInTx(ctx, tx, networkId, now, settings, tableCounts)
	}, server.TxReadCommitted, server.TxLockTimeout(settings.LockTimeout))
	for table, count := range tableCounts {
		cleanupResult.add(table, count)
	}
	return
}

// Retires one batch of the network's extenders in tx: revoked where not yet,
// their rows deleted and their directory rows stubbed (see the file header).
// The extender rows are locked first, in extender id order, ahead of their
// addresses, the order every writer of more than one row of an extender takes
// (lockNetworkExtenderInTx). Returns true when the batch was full.
func retireDeletedNetworkExtendersInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	now time.Time,
	settings *DeletedNetworkCleanupSettings,
	tableCounts map[string]int64,
) (full bool) {
	batchCount := settings.clientBatchCount()
	extenderIds := []server.Id{}
	result, err := tx.Query(
		ctx,
		`
		SELECT extender_id
		FROM network_extender
		WHERE network_id = $1
		ORDER BY extender_id
		LIMIT $2
		FOR UPDATE
		`,
		networkId,
		batchCount,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var extenderId server.Id
			server.Raise(result.Scan(&extenderId))
			extenderIds = append(extenderIds, extenderId)
		}
	})
	if len(extenderIds) == 0 {
		return false
	}
	// a payout hold on the network keeps these ids, as the stubs will not
	// name it
	if settings.KeepHeldExtenders != nil {
		settings.KeepHeldExtenders(ctx, tx, networkId, extenderIds)
	}

	for _, extenderId := range extenderIds {
		extender := getNetworkExtenderInTx(ctx, tx, extenderId)
		if extender == nil || (!extender.Active && extender.RevokeTime != nil) {
			// revoked already, by the probes or a displacing activation, its
			// revocation queued then
			continue
		}
		if settings.ExtenderRevocationSigner == nil {
			panic(errDeletedNetworkNoExtenderRevocationSigner)
		}
		revokeTime := now.UTC()
		if extender.RecordIssueTime != nil {
			// a revocation at or before the newest record loses to it (B5)
			if recordAfter := extender.RecordIssueTime.Add(time.Millisecond); revokeTime.Before(recordAfter) {
				revokeTime = recordAfter
			}
		}
		revokeNetworkExtenderInTx(ctx, tx, extender, revokeTime, settings.ExtenderRevocationSigner)
		tableCounts[DeletedNetworkCleanupRevokedExtenders] += 1
	}

	for _, extenderId := range extenderIds {
		// the live measurement certificates leave the zone and are revoked at
		// the CA, and the request is withdrawn, its certificate request dropped
		withdrawNetworkExtenderMeasurementCertsInTx(ctx, tx, nil, &extenderId, NetworkExtenderMeasurementAccountDeletedReason, now)
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
		UPDATE network_extender_measurement
		SET
			state = $2,
			reason = $3,
			csr = NULL,
			pending_time = NULL,
			retry_time = NULL,
			update_time = $4
		WHERE extender_id = ANY($1)
		`,
		extenderIds,
		NetworkExtenderMeasurementStateWithdrawn,
		NetworkExtenderMeasurementAccountDeletedReason,
		now.UTC(),
	))

	statements := []*deletedNetworkStatement{
		{
			table: "network_extender_address",
			sql:   `DELETE FROM network_extender_address WHERE extender_id = ANY($1)`,
			args:  []any{extenderIds},
		},
		// every record, and every revocation the gossip service took; the one
		// just queued waits for it
		{
			table: "network_extender_publish",
			sql: `
				DELETE FROM network_extender_publish
				WHERE
					extender_id = ANY($1) AND
					NOT (kind = $2 AND published_time IS NULL)
			`,
			args: []any{extenderIds, NetworkExtenderPublishKindRevocation},
		},
		{
			table: "network_extender_activation",
			sql:   `DELETE FROM network_extender_activation WHERE extender_id = ANY($1)`,
			args:  []any{extenderIds},
		},
		{
			table: "network_extender_measurement_probe",
			sql:   `DELETE FROM network_extender_measurement_probe WHERE extender_id = ANY($1)`,
			args:  []any{extenderIds},
		},
		{
			table: "derived_location",
			sql:   `DELETE FROM derived_location WHERE node_kind = $2 AND node_id = ANY($1)`,
			args:  []any{extenderIds, DerivedLocationNodeKindExtender},
		},
		// the key-only stub: the identity key, its revocation and record times
		// and its measurement exposure stay; the rest is the column defaults
		{
			table: DeletedNetworkCleanupRetiredExtenders,
			sql: `
				UPDATE network_extender
				SET
					network_id = $2,
					client_id = $2,
					active = false,
					tcp_port = DEFAULT,
					udp_port = DEFAULT,
					dns_port = DEFAULT,
					dns_tld = DEFAULT,
					country_code = DEFAULT,
					location_id = NULL,
					city_location_id = NULL,
					region_location_id = NULL,
					country_location_id = NULL,
					accuracy_km = NULL,
					directory_tier = DEFAULT,
					canary_channel = NULL,
					reality_public_key = NULL,
					reality_public_key_network_id = NULL
				WHERE extender_id = ANY($1)
			`,
			args: []any{extenderIds, NetworkExtenderRetiredId},
		},
	}
	execDeletedNetworkStatementsInTx(ctx, tx, statements, 0, tableCounts)
	return len(extenderIds) == batchCount
}

// Whether the extender's row is a retired account's stub.
func (self *NetworkExtender) Retired() bool {
	return self.NetworkId == NetworkExtenderRetiredId
}
