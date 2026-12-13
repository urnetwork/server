package model

// How long the extender directory keeps an extender's history, matched to what
// reads it (owner 2026-12-12, "Match the readers"). The hourly extender sweep
// (taskworker/work/extender_latency_work.go) makes four cuts:
//
//   - an activation's history row, which keeps its country only, after
//     NetworkExtenderActivationRetention, unless capture the flag's census of
//     its epoch is not captured yet: the census reads an epoch's activations
//     once its end is final, and holds them until then;
//   - an inactive address NetworkExtenderInactiveAddressRetention after it
//     last worked, its last passing probe or activation;
//   - a record or revocation on the publish queue after
//     NetworkExtenderPublishRetention, published or not;
//   - a revoked extender's place, its country and location ids and their
//     radius on its directory row, NetworkExtenderRevokedPlaceRetention after
//     its revocation. A re-activation writes them again.
//
// It also clears what the history rows written before 2026-12-12 kept beyond
// their country, once the release before may no longer run
// (ClearKeptNetworkExtenderActivationPlacesAfterTheMigration).
//
// The volunteer share reads the address rows too, to tell whether an open
// record ever listed an address (networkExtenderAddressPublishedInTx). An
// address cut here reads as never listed, as one an extender moved from
// already does, and a new key there may be signed into the gated tier, which
// costs only reach and publishes nothing.

import (
	"context"
	"fmt"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The windows of the four cuts.
const (
	// The longest reader of the history reads a week: the proven hosts of an
	// activation budget (controller ExtenderActivateSettings.ProvenHostMaxAge).
	// The run counts read a day, the restart loops hours, and capture the
	// flag's census its epoch, a week, as soon as the epoch ends.
	NetworkExtenderActivationRetention = 14 * 24 * time.Hour
	// The probes for an address's return read three days after it last
	// worked, the proven hosts a week after its activation, and an epoch's
	// census the addresses of every record known in the week, right after it.
	NetworkExtenderInactiveAddressRetention = 8 * 24 * time.Hour
	// The gossip service drains the queue in seconds; the restart loops read
	// a revocation for a few hours.
	NetworkExtenderPublishRetention = 2 * 24 * time.Hour
	// An epoch's census reads the place of a record revoked during the week,
	// right after it.
	NetworkExtenderRevokedPlaceRetention = 14 * 24 * time.Hour
)

var (
	networkExtenderActivationRetention = newTimeOrderedRetention(RetentionTableNetworkExtenderActivation, "activation_id", "activate_time")
	networkExtenderPublishRetention    = newTimeOrderedRetention(RetentionTableNetworkExtenderPublish, "publish_id", "create_time")
)

// The inactive addresses that last worked before $1, at most $2 of them, found
// by a scan of the table, a row per family of every extender ever activated.
// The conditions are checked again on the row deleted, so an address an
// activation brings back meanwhile stays.
const networkExtenderInactiveAddressRetentionSql = `
	DELETE FROM network_extender_address
	WHERE
		ctid = ANY(ARRAY(
			SELECT ctid
			FROM network_extender_address
			WHERE
				NOT active AND
				GREATEST(activate_time, last_probe_success_time) < $1
			LIMIT $2
		)) AND
		NOT active AND
		GREATEST(activate_time, last_probe_success_time) < $1
`

// The place of the extenders revoked before $1, at most $2 of them. An
// extender a writer holds is left for the next run, and one an activation
// brought back is no longer revoked.
const networkExtenderRevokedPlaceSql = `
	UPDATE network_extender
	SET
		country_code = DEFAULT,
		location_id = NULL,
		city_location_id = NULL,
		region_location_id = NULL,
		country_location_id = NULL,
		accuracy_km = NULL
	WHERE
		extender_id IN (
			SELECT extender_id
			FROM network_extender
			WHERE
				NOT active AND
				revoke_time < $1 AND
				(
					country_code <> '' OR
					location_id IS NOT NULL OR
					city_location_id IS NOT NULL OR
					region_location_id IS NOT NULL OR
					country_location_id IS NOT NULL OR
					accuracy_km IS NOT NULL
				)
			ORDER BY extender_id
			LIMIT $2
			FOR UPDATE SKIP LOCKED
		) AND
		NOT active AND
		revoke_time < $1
`

// What one sweep of the history cut.
type NetworkExtenderHistoryCuts struct {
	Activations int64 `json:"activations,omitempty"`
	Addresses   int64 `json:"addresses,omitempty"`
	Publishes   int64 `json:"publishes,omitempty"`
	// revoked extenders whose place was cleared
	Places int64 `json:"places,omitempty"`
	// history rows of the release before whose hash and finer place were
	// cleared
	KeptPlaces int64 `json:"kept_places,omitempty"`
	// whether capture the flag's census holds every activation, having
	// captured none
	ActivationsHeld bool `json:"activations_held,omitempty"`
}

// Makes the four cuts from `now`, each table in bounded batches for at most
// retentionRunBudget, and clears the history rows of the release before once
// it may no longer run. Deleted rows are counted by table.
func RemoveExpiredNetworkExtenderHistory(ctx context.Context, now time.Time) *NetworkExtenderHistoryCuts {
	cuts := &NetworkExtenderHistoryCuts{}

	activationCut := now.Add(-NetworkExtenderActivationRetention)
	holdFrom, holdAll := networkExtenderActivationHold(ctx)
	switch {
	case holdAll:
		cuts.ActivationsHeld = true
	default:
		if holdFrom != nil && holdFrom.Before(activationCut) {
			activationCut = *holdFrom
		}
		cuts.Activations, _ = networkExtenderActivationRetention.RemoveBefore(ctx, activationCut, retentionBatchSize, time.Now().Add(retentionRunBudget))
	}

	cuts.Addresses, _ = removeRetentionBatches(ctx, RetentionTableNetworkExtenderAddress, retentionBatchSize, time.Now().Add(retentionRunBudget), func(tx server.PgTx) int64 {
		return server.RaisePgResult(tx.Exec(
			ctx,
			networkExtenderInactiveAddressRetentionSql,
			now.Add(-NetworkExtenderInactiveAddressRetention).UTC(),
			retentionBatchSize,
		)).RowsAffected()
	})

	cuts.Publishes, _ = networkExtenderPublishRetention.RemoveBefore(ctx, now.Add(-NetworkExtenderPublishRetention), retentionBatchSize, time.Now().Add(retentionRunBudget))

	cuts.Places = clearNetworkExtenderRevokedPlaces(ctx, now.Add(-NetworkExtenderRevokedPlaceRetention), retentionBatchSize, time.Now().Add(retentionRunBudget))

	cuts.KeptPlaces = ClearKeptNetworkExtenderActivationPlacesAfterTheMigration(ctx)
	return cuts
}

// Where capture the flag's census holds the activations from: the end of the
// newest census captured, while the census is on, since the census of each
// later epoch reads its activations once the epoch ends. holdAll is true
// while the census is on and none is captured yet. With the census off,
// nothing is held.
func networkExtenderActivationHold(ctx context.Context) (holdFrom *time.Time, holdAll bool) {
	if !CtfDataSettings().Census.Enabled {
		return nil, false
	}
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT max(end_time) FROM ctf_census`).Scan(&holdFrom))
	})
	if holdFrom == nil {
		return nil, true
	}
	return holdFrom, false
}

// Clears the place of the extenders revoked before minRevokeTime, batchSize
// to a transaction, until a batch comes back short or deadline passes.
// Returns how many it cleared.
func clearNetworkExtenderRevokedPlaces(ctx context.Context, minRevokeTime time.Time, batchSize int, deadline time.Time) (clearedCount int64) {
	for {
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			batchCount = server.RaisePgResult(tx.Exec(ctx, networkExtenderRevokedPlaceSql, minRevokeTime.UTC(), batchSize)).RowsAffected()
		}, server.TxReadCommitted)
		clearedCount += batchCount
		if batchCount < int64(batchSize) || !time.Now().Before(deadline) || ctx.Err() != nil {
			return
		}
	}
}

// The history rows that keep more than their country, at most $1 of them: the
// release before wrote the address hash, the finer place and its radius.
const clearKeptNetworkExtenderActivationPlacesSql = `
	UPDATE network_extender_activation
	SET
		client_address_hash = NULL,
		location_id = NULL,
		city_location_id = NULL,
		region_location_id = NULL,
		accuracy_km = NULL
	WHERE activation_id IN (
		SELECT activation_id
		FROM network_extender_activation
		WHERE
			client_address_hash IS NOT NULL OR
			location_id IS NOT NULL OR
			city_location_id IS NOT NULL OR
			region_location_id IS NOT NULL OR
			accuracy_km IS NOT NULL
		LIMIT $1
		FOR UPDATE SKIP LOCKED
	)
`

// ClearKeptNetworkExtenderActivationPlacesAfterTheMigration is the hourly
// sweep's clearing: it leaves the history rows that keep more than their
// country while the release before may still run, within
// server.ReleaseBeforeWindow of the migration, as that release's derive phase
// reads an extender's latest activation, and clears them after, for at most
// retentionRunBudget a run. Returns how many rows it cleared.
func ClearKeptNetworkExtenderActivationPlacesAfterTheMigration(ctx context.Context) int64 {
	if server.ReleaseBeforeMayRun(ctx, server.ExtenderHistorySchemaVersion()) {
		return 0
	}
	deadline := time.Now().Add(retentionRunBudget)
	return clearKeptNetworkExtenderActivationPlaces(ctx, &deadline)
}

// ClearKeptNetworkExtenderActivationPlaces clears the address hash, the finer
// place and the radius of every history row that keeps them, in bounded
// batches until none is left: at once after the deploy (`bringyourctl db
// replace-kept-places`). Idempotent. Returns how many rows it cleared.
func ClearKeptNetworkExtenderActivationPlaces(ctx context.Context) int64 {
	return clearKeptNetworkExtenderActivationPlaces(ctx, nil)
}

// Clears batches until one comes back short, ctx ends or the deadline, when
// there is one, passes.
func clearKeptNetworkExtenderActivationPlaces(ctx context.Context, deadline *time.Time) (clearedCount int64) {
	for {
		var batchCount int64
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			batchCount = server.RaisePgResult(tx.Exec(ctx, clearKeptNetworkExtenderActivationPlacesSql, retentionBatchSize)).RowsAffected()
		}, server.TxReadCommitted)
		clearedCount += batchCount
		if batchCount < int64(retentionBatchSize) || ctx.Err() != nil {
			return
		}
		if deadline != nil && !time.Now().Before(*deadline) {
			return
		}
	}
}

// The cuts of one sweep, as a log line names them.
func (self *NetworkExtenderHistoryCuts) String() string {
	return fmt.Sprintf(
		"activations=%d addresses=%d publishes=%d places=%d kept_places=%d held=%t",
		self.Activations,
		self.Addresses,
		self.Publishes,
		self.Places,
		self.KeptPlaces,
		self.ActivationsHeld,
	)
}
