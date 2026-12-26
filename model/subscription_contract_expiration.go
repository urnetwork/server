// Newly issued contracts have an immutable deadline independent of checkpoints.
package model

import (
	"context"
	"time"

	"github.com/urnetwork/server"
)

// The database creation clock starts this lifetime after admission lock waits.
// Only the deadline rounds down to wire milliseconds; create_time retains its
// full precision so it can never precede the admission fence that released it.
const DefaultContractExpiration = 60 * time.Minute

// A closed origin keeps anchoring companions until its original deadline, so
// settling a forward contract early never ends the provider's return path
// before an open one would have. Every origin read also requires the unexpired
// deadline, which never exceeds creation plus the lifetime above, and a close
// follows creation: this close-time bound admits every unexpired closed origin.
//
// A closed origin read takes the pair's early closes from the side table
// contract_origin_linger, which a trigger fills on every close before the
// deadline, then each contract by its primary key (contract_origin_linger.go);
// every origin read also bounds contract_id below (unexpiredContractIdAge).
// The side table's warmup after the operator creates its trigger is this
// linger plus the contract id margin (server contract_origin_linger_schema.go).
const CompanionOriginCloseLinger = DefaultContractExpiration

// Bound to the contract's day (contract_id_day_bound.go).
var contractExpirationTimeSql = boundContractIdEqualities(`SELECT expiration_time FROM transfer_contract WHERE contract_id=$1`, "contract_id=$1", 1)

// Reads the actual committed deadline for the signed contract response. Legacy
// rows remain nil; no deadline is inferred from a contract id or its age.
func GetContractExpirationTime(ctx context.Context, contractId server.Id) (expirationTime *time.Time, err error) {
	server.Db(ctx, func(conn server.PgConn) {
		err = conn.QueryRow(ctx, renderContractIdDays(contractExpirationTimeSql, contractId), contractId).Scan(&expirationTime)
	})
	return
}

// Missing deadlines fall back to the creation clock plus the maximum lifetime.
// Quiet contracts may close earlier; a checkpoint cannot extend either deadline.
func contractExpirationDue(expirationTime *time.Time, created, lastReport, cutoff, now time.Time) bool {
	deadline := created.Add(DefaultContractExpiration)
	if expirationTime != nil {
		deadline = *expirationTime
	}
	return !lastReport.After(cutoff) || !now.Before(deadline)
}

// Whether a contract's usage origin is its source, in a read of transfer_contract
// that a companion of it follows. Between two networks the origin is the paying
// side, whatever the row recorded; without a payer, and between two clients of
// one network, it is what the row recorded.
const contractUsageOriginIsSourceSql = `CASE
			WHEN source_network_id <> destination_network_id AND payer_network_id = source_network_id THEN true
			WHEN source_network_id <> destination_network_id AND payer_network_id = destination_network_id THEN false
			ELSE usage_origin_is_source END`

// validateCompanionContractExpirationInTx's reads of the origin contract, bound
// to the origin's day (contract_id_day_bound.go).
var (
	companionContractUnexpiredSql = boundContractIdEqualities(`SELECT count(*)=1,bool_and(`+contractUsageOriginIsSourceSql+`) FROM transfer_contract
		WHERE contract_id=$1 AND COALESCE(expiration_time, create_time + interval '60 minutes') > clock_timestamp() AT TIME ZONE 'UTC'`, "contract_id=$1", 1)
	// with the database clock the shard deadline is checked against
	companionContractUnexpiredAtSql = boundContractIdEqualities(`SELECT count(*)=1,bool_and(`+contractUsageOriginIsSourceSql+`),clock_timestamp() AT TIME ZONE 'UTC' FROM transfer_contract
		WHERE contract_id=$1 AND COALESCE(expiration_time, create_time + interval '60 minutes') > clock_timestamp() AT TIME ZONE 'UTC'`, "contract_id=$1", 1)
)

// Origin selection precedes funding/client lock waits. Recheck its immutable
// deadline after those waits, before publishing a new reverse reservation.
// Missing deadlines use the same creation-based limit as cleanup. An early
// close keeps the origin eligible within the caller's close linger. The same
// read returns the origin contract's usage origin, which decides the
// companion's (contractUsageOriginInsertArg): nil without an origin contract,
// or when neither its payer nor the row tells it.
func validateCompanionContractExpirationInTx(ctx context.Context, tx server.PgTx, originContractId *server.Id, shardDeadline *time.Time) (originUsageOriginIsSource *bool, returnErr error) {
	if originContractId == nil {
		return nil, nil
	}
	var valid bool
	var observedAt time.Time
	var queryErr error
	if shardDeadline == nil {
		queryErr = tx.QueryRow(ctx, renderContractIdDays(companionContractUnexpiredSql, *originContractId),
			*originContractId).Scan(&valid, &originUsageOriginIsSource)
	} else {
		queryErr = tx.QueryRow(ctx, renderContractIdDays(companionContractUnexpiredAtSql, *originContractId),
			*originContractId).Scan(&valid, &originUsageOriginIsSource, &observedAt)
	}
	if queryErr != nil {
		return nil, queryErr
	}
	if !valid {
		return nil, ErrMissingCompanionOrigin
	}
	if shardDeadline != nil && !observedAt.Before(*shardDeadline) {
		return nil, ErrProberShardRetired
	}
	return originUsageOriginIsSource, nil
}
