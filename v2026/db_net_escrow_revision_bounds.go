package server

import "strings"

// transfer_contract's escrow revision trigger reads the escrow of the
// contracts a statement inserted, deleted or reopened or closed, through a
// lateral on each contract id of the statement's transition tables. Those ids
// are values of the rows, not of the plan, so no plan pruned transfer_escrow by
// them: every execution opened and locked every escrow partition and its
// indexes, once for each statement that wrote transfer_contract, the contract
// inserts and outcome claims included (incident 2026-12-01, REVIEW-TRIGGER.md).
//
// The bounded body first reads the smallest and the largest id of the
// contracts the branch would read escrow for (uuid has no min or max aggregate
// in PostgreSQL 18, so each is the first of a sorted array_agg), and returns
// before reading any
// escrow when there are none: advance_net_escrow_revision of no balance writes
// nothing. The escrow read then bounds contract_id by them as well as by each
// contract's id. The bounds are plpgsql variables, which the function's
// plan_cache_mode = force_custom_plan makes constants of every plan, so
// PostgreSQL prunes transfer_escrow at plan time to the partitions that hold
// the ids, one for a statement of one contract. A generic plan would keep every
// partition and lock them all before it pruned.
//
// Every filter, branch and the result is the Redis body's
// (NetEscrowContractsRedisRevisionFunctionBodySql): the bounds hold every id the
// lateral is joined to, so they remove no row it would read.
var NetEscrowContractsBoundedRevisionFunctionBodySql = `
DECLARE
	lower_contract_id uuid;
	upper_contract_id uuid;
BEGIN
	IF TG_OP = 'INSERT' THEN
		SELECT (array_agg(contract_id ORDER BY contract_id))[1], (array_agg(contract_id ORDER BY contract_id DESC))[1]
		INTO lower_contract_id, upper_contract_id
		FROM new_escrow_contracts WHERE outcome IS NULL;
		IF lower_contract_id IS NULL THEN
			RETURN NULL;
		END IF;
		PERFORM advance_net_escrow_revision(ARRAY(
			SELECT escrow.balance_id FROM new_escrow_contracts AS contract
			CROSS JOIN LATERAL (
				SELECT balance_id, settled, balance_byte_count, redis_reserved FROM transfer_escrow
				WHERE contract_id = contract.contract_id
					AND contract_id >= lower_contract_id AND contract_id <= upper_contract_id OFFSET 0
			) AS escrow
			WHERE contract.outcome IS NULL AND NOT escrow.settled AND escrow.balance_byte_count <> 0 AND NOT escrow.redis_reserved
		));
	ELSIF TG_OP = 'DELETE' THEN
		SELECT (array_agg(contract_id ORDER BY contract_id))[1], (array_agg(contract_id ORDER BY contract_id DESC))[1]
		INTO lower_contract_id, upper_contract_id
		FROM old_escrow_contracts WHERE outcome IS NULL;
		IF lower_contract_id IS NULL THEN
			RETURN NULL;
		END IF;
		PERFORM advance_net_escrow_revision(ARRAY(
			SELECT escrow.balance_id FROM old_escrow_contracts AS contract
			CROSS JOIN LATERAL (
				SELECT balance_id, settled, balance_byte_count, redis_reserved FROM transfer_escrow
				WHERE contract_id = contract.contract_id
					AND contract_id >= lower_contract_id AND contract_id <= upper_contract_id OFFSET 0
			) AS escrow
			WHERE contract.outcome IS NULL AND NOT escrow.settled AND escrow.balance_byte_count <> 0 AND NOT escrow.redis_reserved
		));
	ELSE
		SELECT (array_agg(changed.contract_id ORDER BY changed.contract_id))[1], (array_agg(changed.contract_id ORDER BY changed.contract_id DESC))[1]
		INTO lower_contract_id, upper_contract_id FROM (
			SELECT COALESCE(old_contract.contract_id, new_contract.contract_id) AS contract_id
			FROM old_escrow_contracts AS old_contract
			FULL JOIN new_escrow_contracts AS new_contract USING (contract_id)
			WHERE old_contract.contract_id IS NULL OR new_contract.contract_id IS NULL
				OR (old_contract.outcome IS NULL) <> (new_contract.outcome IS NULL)
		) AS changed;
		IF lower_contract_id IS NULL THEN
			RETURN NULL;
		END IF;
		PERFORM advance_net_escrow_revision(ARRAY(
			SELECT escrow.balance_id FROM (
				SELECT COALESCE(old_contract.contract_id, new_contract.contract_id) AS contract_id
				FROM old_escrow_contracts AS old_contract
				FULL JOIN new_escrow_contracts AS new_contract USING (contract_id)
				WHERE old_contract.contract_id IS NULL OR new_contract.contract_id IS NULL
					OR (old_contract.outcome IS NULL) <> (new_contract.outcome IS NULL)
			) AS changed
			CROSS JOIN LATERAL (
				SELECT balance_id, settled, balance_byte_count, redis_reserved FROM transfer_escrow
				WHERE contract_id = changed.contract_id
					AND contract_id >= lower_contract_id AND contract_id <= upper_contract_id OFFSET 0
			) AS escrow
			WHERE NOT escrow.settled AND escrow.balance_byte_count <> 0 AND NOT escrow.redis_reserved
		));
	END IF;
	RETURN NULL;
END
`

// The function's configuration: custom plans for every statement it runs, so
// its bounds are constants when each escrow read is planned.
const NetEscrowContractsBoundedRevisionFunctionConfig = "plan_cache_mode=force_custom_plan"

// Replaces the function under the same name and signature; the three statement
// triggers keep calling it. CREATE OR REPLACE FUNCTION invalidates every
// session's cached plans of the old body; it scans and rewrites nothing.
var netEscrowContractsBoundedRevisionSql = `
	CREATE OR REPLACE FUNCTION transfer_contract_escrow_revision()
	RETURNS trigger LANGUAGE plpgsql
	SET ` + strings.Replace(NetEscrowContractsBoundedRevisionFunctionConfig, "=", " = ", 1) + `
	AS $contract$` + NetEscrowContractsBoundedRevisionFunctionBodySql + `$contract$;
`

// The version of the migration that installs the bounded body, its position in
// the migration list, for the monitor's contract of the function. Zero when the
// list lacks it.
func NetEscrowContractsBoundedRevisionMigrationVersion() int {
	return sqlMigrationVersion(netEscrowContractsBoundedRevisionSql)
}
