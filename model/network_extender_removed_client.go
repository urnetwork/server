package model

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// The withdrawal of an extender whose client was removed (connect/EXTENDER.md
// C3, C4).
//
// An extender's record names a host that a client of the network runs. The
// client can be removed while its host goes on answering: a removal of one or
// of thousands, a session revoked, the account deleted, the reap of an
// abandoned client. Each deactivates or deletes the client's row, and none
// reached its extender, so a host that still answered its tcp probes kept its
// record in every directory for as long as it ran, and a probe for its return
// brought back one the probes had revoked.
//
// So the uptime task withdraws them (RevokeNetworkExtendersOfRemovedClients),
// which it does from the state every one of those paths leaves -- no active
// row for the client -- rather than in each path: the paths need not know of
// extenders or hold the key that signs a revocation, a removal takes no more
// locks, and an extender left by a path written later, or before this existed,
// is withdrawn by the next pass all the same.
//
// Between the removal and that pass nothing signs for the extender: an
// activation the removal overtook is not stored, and the drip, the dns and
// seed publishers, an activation's bootstrap, a release and a probe for its
// return leave it out (networkExtenderClientNotRemovedSql,
// networkExtenderClientRemovedInTx). These read the client's row and refuse an
// inactive one. A row that is gone was inactive for the whole of
// NetworkClientReapAfterDeactivate first, or is a child reaped while active,
// which the withdrawal finds.
//
// The deactivation of a client is terminal, so none of this locks the client:
// a client found removed stays removed. The host comes back by signing in
// again and activating under its new client, whose record is issued after the
// revocation and wins over it (B5).

// True of a network_extender row whose client was not removed. The row is
// read under the table's own name.
const networkExtenderClientNotRemovedSql = `
	NOT EXISTS (
		SELECT 1
		FROM network_client
		WHERE
			network_client.client_id = network_extender.client_id AND
			NOT network_client.active
	)
`

// The active extenders with no active client: removed, or gone.
const networkExtenderWithoutActiveClientSql = `
	network_extender.active AND
	NOT EXISTS (
		SELECT 1
		FROM network_client
		WHERE
			network_client.client_id = network_extender.client_id AND
			network_client.active
	)
`

// Whether the client was removed.
func networkExtenderClientRemovedInTx(ctx context.Context, tx server.PgTx, clientId server.Id) (removed bool) {
	result, err := tx.Query(
		ctx,
		`
		SELECT NOT active
		FROM network_client
		WHERE client_id = $1
		`,
		clientId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&removed))
		}
	})
	return
}

// The time to revoke the extender at: revokeTime, raised past its newest
// record. A revocation at or before that record loses to it (B5), whatever
// the clocks of the hosts that issued them say.
func networkExtenderRevokeTime(extender *NetworkExtender, revokeTime time.Time) time.Time {
	if extender.RecordIssueTime != nil {
		if recordAfter := extender.RecordIssueTime.Add(time.Millisecond); revokeTime.Before(recordAfter) {
			return recordAfter
		}
	}
	return revokeTime
}

// Withdraws at most limit extenders whose client was removed, in one
// transaction, and returns how many: each is revoked, its revocation signed
// and queued, and its addresses are deactivated with no failures, so the
// probes for an address's return, which take back only what the probes removed
// (GetNetworkExtenderRecoveryProbeTargets), leave them alone. A return of
// limit means there may be more.
//
// An extender another transaction holds is passed over rather than waited
// for, and left for the next call: an activation that holds it may be moving
// it to a new client.
func RevokeNetworkExtendersOfRemovedClients(
	ctx context.Context,
	revokeTime time.Time,
	limit int,
	signRevocation NetworkExtenderRevocationSigner,
) (revokedCount int) {
	server.Tx(ctx, func(tx server.PgTx) {
		revokedCount = 0

		readExtenderIds := func(sql string, args ...any) []server.Id {
			extenderIds := []server.Id{}
			result, err := tx.Query(ctx, sql, args...)
			server.WithPgResult(result, err, func() {
				for result.Next() {
					var extenderId server.Id
					server.Raise(result.Scan(&extenderId))
					extenderIds = append(extenderIds, extenderId)
				}
			})
			return extenderIds
		}

		lockedExtenderIds := readExtenderIds(
			`
			SELECT network_extender.extender_id
			FROM network_extender
			WHERE `+networkExtenderWithoutActiveClientSql+`
			ORDER BY network_extender.extender_id
			LIMIT $1
			FOR UPDATE SKIP LOCKED
			`,
			limit,
		)
		if len(lockedExtenderIds) == 0 {
			return
		}
		// Read again under the locks: an activation that committed since the
		// statement above took its snapshot may have moved an extender to a
		// client the snapshot does not hold.
		extenderIds := readExtenderIds(
			`
			SELECT network_extender.extender_id
			FROM network_extender
			WHERE
				network_extender.extender_id = ANY($1) AND `+networkExtenderWithoutActiveClientSql+`
			ORDER BY network_extender.extender_id
			`,
			lockedExtenderIds,
		)
		if len(extenderIds) == 0 {
			return
		}

		// the inactive ones too: one the probes deactivated while its sibling
		// family stayed up would still be probed for its return
		server.RaisePgResult(tx.Exec(
			ctx,
			`
			UPDATE network_extender_address
			SET
				active = false,
				consecutive_probe_failures = 0
			WHERE extender_id = ANY($1)
			`,
			extenderIds,
		))
		for _, extenderId := range extenderIds {
			extender := getNetworkExtenderInTx(ctx, tx, extenderId)
			revokeNetworkExtenderInTx(
				ctx,
				tx,
				extender,
				networkExtenderRevokeTime(extender, revokeTime),
				signRevocation,
			)
			revokedCount += 1
		}
	}, server.TxReadCommitted)
	return
}
