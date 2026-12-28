// The side tables that let a contract close become a HOT update
// (docs/HOT-CONTRACT-CLOSE.md; owner 2026-12-17, "Full redesign").
//
// A close sets outcome, close_time and provider_usage, and so the stored
// generated open. Ten indexes of transfer_contract read one of those columns in
// their keys or predicates, so every close writes a new heap tuple, usually on
// another page, and an entry in every index of the table: about 213M updates
// of a day's partition, 10M of them HOT. These tables carry the same access
// paths outside transfer_contract, kept by one trigger function in the
// closing transaction, so the ten indexes can go and the close touches only
// its own heap page:
//
//   - contract_open_set: one row per contract whose outcome is NULL (open, or
//     disputed and unresolved), with the columns the open readers find
//     contracts by (all set at creation; dispute is the one that changes while
//     open): the primary key replaces transfer_contract_outcome_null, and its
//     partial indexes replace the open and dispute create time partials, the
//     unresolved pair partials and the unresolved payer partial.
//     About 730K rows on Main, an insert at every contract's creation and a
//     delete at its close.
//   - contract_close_set: one row per contract with a close time: the close
//     time, the destination and the outcome (NULL for a dispute closed without
//     one). Its primary key replaces transfer_contract_closed_usage, its
//     partial index transfer_contract_audit_closed_null_day, and its
//     destination index transfer_contract_destination_id_close_time.
//     Partitioned by close time (RANGE), with a DEFAULT partition that takes
//     every close time no daily leaf covers, so the capture never fails for
//     want of a leaf.
//   - contract_close_unstamped: one row per contract with an outcome and no
//     close time, which the closed usage index's NULL end and
//     transfer_contract_usage_missing_time served. The usage guard refuses a
//     credited outcome without a close time and no current writer sets
//     another without one, so it is empty in practice; the census and the
//     usage probes read it instead of scanning.
//   - contract_hot_close_state: one row, written by the operator with the
//     triggers. Readers use a side table only once the state says it holds
//     every row they could read (model/contract_hot_close.go).
//
// The side tables are access paths only. Every reader that moves to them
// takes contract ids from a side table and reads each contract from
// transfer_contract by its primary key, keeping every original condition, so
// a side row that is stale (a backfill row whose contract closed, a row whose
// contract's partition was dropped) can never change a result: it fails the
// conditions.
//
// The capture. contract_hot_close_capture() runs AFTER each row change of
// transfer_contract that moves a contract into, out of or within either set:
// an insert of an open or closed contract, an update of outcome, dispute,
// close_time, the endpoints or the open set's other columns that changes one
// of them, and a delete of an open or closed contract. The WHEN clauses keep
// every other update (provider_usage, usage_unverified, stream_id, reap_time
// and the rest) out of plpgsql. The triggers are row triggers on the
// partitioned parent, cloned to every leaf; they block no HOT update, since
// only indexes do.
//
// What this migration does. The three tables, their indexes and the capture
// function are additive: nothing existing is locked, scanned or rewritten,
// and every one is created only when absent, under a five-second lock bound.
// It creates no trigger, on any database: CREATE TRIGGER on transfer_contract
// takes SHARE ROW EXCLUSIVE on the parent and every leaf, which waits for any
// vacuum and queues every writer behind it, so on Main the operator creates
// the triggers and the state row in one transaction, by hand, in a vacuum gap
// with a short lock timeout (ContractHotCloseOperatorSql). Until then nothing
// writes or reads the side tables, and every reader keeps its previous
// statement.
package server

// The function each capture runs, as the migration publishes it. The old row's
// side entries go first, then the new row's are written: a contract that
// leaves the open set (its outcome is set, or it is deleted) loses its row, a
// changed close time moves its close set row, which is keyed by the close
// time, and a contract that gains a close time or loses its outcome leaves the
// unstamped set. An upsert writes only when a column changed, so a repeated
// capture writes nothing.
const contractHotCloseCaptureBodySql = `
BEGIN
	IF TG_OP <> 'INSERT' THEN
		IF OLD.outcome IS NULL AND (TG_OP = 'DELETE' OR NEW.outcome IS NOT NULL) THEN
			DELETE FROM contract_open_set WHERE contract_id = OLD.contract_id;
		END IF;
		IF OLD.close_time IS NOT NULL AND (TG_OP = 'DELETE' OR NEW.close_time IS DISTINCT FROM OLD.close_time) THEN
			DELETE FROM contract_close_set WHERE close_time = OLD.close_time AND contract_id = OLD.contract_id;
		END IF;
		IF OLD.outcome IS NOT NULL AND OLD.close_time IS NULL AND (TG_OP = 'DELETE' OR NEW.outcome IS NULL OR NEW.close_time IS NOT NULL) THEN
			DELETE FROM contract_close_unstamped WHERE contract_id = OLD.contract_id;
		END IF;
	END IF;
	IF TG_OP <> 'DELETE' THEN
		IF NEW.outcome IS NULL THEN
			INSERT INTO contract_open_set (
				contract_id, source_id, destination_id, payer_network_id, create_time, expiration_time, dispute, transfer_byte_count, companion_contract_id, priority
			)
			VALUES (
				NEW.contract_id, NEW.source_id, NEW.destination_id, NEW.payer_network_id, NEW.create_time, NEW.expiration_time, NEW.dispute, NEW.transfer_byte_count, NEW.companion_contract_id, NEW.priority
			)
			ON CONFLICT (contract_id) DO UPDATE
			SET
				source_id = EXCLUDED.source_id,
				destination_id = EXCLUDED.destination_id,
				payer_network_id = EXCLUDED.payer_network_id,
				create_time = EXCLUDED.create_time,
				expiration_time = EXCLUDED.expiration_time,
				dispute = EXCLUDED.dispute,
				transfer_byte_count = EXCLUDED.transfer_byte_count,
				companion_contract_id = EXCLUDED.companion_contract_id,
				priority = EXCLUDED.priority
			WHERE (
				contract_open_set.source_id, contract_open_set.destination_id, contract_open_set.payer_network_id,
				contract_open_set.create_time, contract_open_set.expiration_time, contract_open_set.dispute, contract_open_set.transfer_byte_count,
				contract_open_set.companion_contract_id, contract_open_set.priority
			) IS DISTINCT FROM (
				EXCLUDED.source_id, EXCLUDED.destination_id, EXCLUDED.payer_network_id,
				EXCLUDED.create_time, EXCLUDED.expiration_time, EXCLUDED.dispute, EXCLUDED.transfer_byte_count,
				EXCLUDED.companion_contract_id, EXCLUDED.priority
			);
		END IF;
		IF NEW.close_time IS NOT NULL THEN
			INSERT INTO contract_close_set (close_time, contract_id, destination_id, outcome)
			VALUES (NEW.close_time, NEW.contract_id, NEW.destination_id, NEW.outcome)
			ON CONFLICT (close_time, contract_id) DO UPDATE
			SET
				destination_id = EXCLUDED.destination_id,
				outcome = EXCLUDED.outcome
			WHERE (contract_close_set.destination_id, contract_close_set.outcome)
				IS DISTINCT FROM (EXCLUDED.destination_id, EXCLUDED.outcome);
		ELSIF NEW.outcome IS NOT NULL THEN
			INSERT INTO contract_close_unstamped (contract_id, outcome)
			VALUES (NEW.contract_id, NEW.outcome)
			ON CONFLICT (contract_id) DO UPDATE
			SET outcome = EXCLUDED.outcome
			WHERE contract_close_unstamped.outcome IS DISTINCT FROM EXCLUDED.outcome;
		END IF;
	END IF;
	RETURN NULL;
END
`

// The capture's published body, for the catalog contracts.
func ContractHotCloseCaptureBodySql() string {
	return contractHotCloseCaptureBodySql
}

// The triggers' names on transfer_contract.
const (
	ContractHotCloseInsertTriggerName = "transfer_contract_hot_close_insert"
	ContractHotCloseUpdateTriggerName = "transfer_contract_hot_close_update"
	ContractHotCloseDeleteTriggerName = "transfer_contract_hot_close_delete"
)

// The triggers, as the operator creates them. Every contract is in exactly
// one set or two (open and closed for a dispute with a close time), so every
// insert and delete enters the capture; an update enters it only when it
// changes one of the side tables' columns for a contract in a set before or
// after, so provider_usage, usage_unverified, stream_id, reap_time and the
// rest never enter plpgsql.
const ContractHotCloseInsertTriggerSql = `CREATE TRIGGER transfer_contract_hot_close_insert
	AFTER INSERT ON transfer_contract
	FOR EACH ROW
	EXECUTE FUNCTION contract_hot_close_capture()`

const ContractHotCloseUpdateTriggerSql = `CREATE TRIGGER transfer_contract_hot_close_update
	AFTER UPDATE OF outcome, dispute, close_time, source_id, destination_id, payer_network_id, create_time, expiration_time, transfer_byte_count, companion_contract_id, priority ON transfer_contract
	FOR EACH ROW
	WHEN (
		(
			(OLD.outcome IS NULL OR NEW.outcome IS NULL) AND (
				(OLD.outcome IS NULL) <> (NEW.outcome IS NULL) OR
				OLD.dispute IS DISTINCT FROM NEW.dispute OR
				OLD.source_id IS DISTINCT FROM NEW.source_id OR
				OLD.destination_id IS DISTINCT FROM NEW.destination_id OR
				OLD.payer_network_id IS DISTINCT FROM NEW.payer_network_id OR
				OLD.create_time IS DISTINCT FROM NEW.create_time OR
				OLD.expiration_time IS DISTINCT FROM NEW.expiration_time OR
				OLD.transfer_byte_count IS DISTINCT FROM NEW.transfer_byte_count OR
				OLD.companion_contract_id IS DISTINCT FROM NEW.companion_contract_id OR
				OLD.priority IS DISTINCT FROM NEW.priority
			)
		) OR (
			(OLD.outcome IS NOT NULL OR NEW.outcome IS NOT NULL OR OLD.close_time IS NOT NULL OR NEW.close_time IS NOT NULL) AND (
				OLD.close_time IS DISTINCT FROM NEW.close_time OR
				OLD.outcome IS DISTINCT FROM NEW.outcome OR
				OLD.destination_id IS DISTINCT FROM NEW.destination_id
			)
		)
	)
	EXECUTE FUNCTION contract_hot_close_capture()`

const ContractHotCloseDeleteTriggerSql = `CREATE TRIGGER transfer_contract_hot_close_delete
	AFTER DELETE ON transfer_contract
	FOR EACH ROW
	EXECUTE FUNCTION contract_hot_close_capture()`

// How far past the triggers' commit the close set holds every close: a close
// committed before the triggers carries a close time at most this far ahead of
// its commit, stamped by an application clock that runs ahead of the
// database's, as the contract id margin (model.ContractIdCreateTimeMargin)
// bounds the clocks that mint ids.
const contractHotCloseCloseSetMargin = `interval '15 minutes'`

// The operator's statements on Main, in one transaction after db migrate: the
// three triggers, and the state row. From the commit every change captures.
// The close set holds every close from close_set_from on, and every close once
// no contract that closed before close_set_from is left
// (close_set_complete_time); the open set and the unstamped set are complete
// once the fill has copied the contracts that were open, or terminal without a
// close time, before the triggers (open_set_complete_time). The session sets
// its own lock bounds.
const ContractHotCloseOperatorSql = ContractHotCloseInsertTriggerSql + `;
	` + ContractHotCloseUpdateTriggerSql + `;
	` + ContractHotCloseDeleteTriggerSql + `;
	INSERT INTO contract_hot_close_state (singleton, capture_time, close_set_from)
	VALUES (
		true,
		clock_timestamp() AT TIME ZONE 'UTC',
		clock_timestamp() AT TIME ZONE 'UTC' + ` + contractHotCloseCloseSetMargin + `
	)
	ON CONFLICT (singleton) DO NOTHING`

// The operator's rollback, in this order: the state row goes first, so every
// process falls back to the previous statements within one state read
// interval (model.DefaultContractHotCloseSettings), and only after that
// interval and the longest read do the triggers go. The side tables stay,
// emptied by TRUNCATE before a later capture starts again.
const ContractHotCloseRollbackStateSql = `DELETE FROM contract_hot_close_state WHERE singleton`

const ContractHotCloseRollbackTriggersSql = `DROP TRIGGER IF EXISTS transfer_contract_hot_close_insert ON transfer_contract;
	DROP TRIGGER IF EXISTS transfer_contract_hot_close_update ON transfer_contract;
	DROP TRIGGER IF EXISTS transfer_contract_hot_close_delete ON transfer_contract`

// The migration's statements.
const contractHotCloseSchemaSql = `
	SET LOCAL lock_timeout = '5s';
	CREATE TABLE IF NOT EXISTS contract_open_set (
		contract_id uuid NOT NULL,
		source_id uuid NOT NULL,
		destination_id uuid NOT NULL,
		payer_network_id uuid NULL,
		create_time timestamp NOT NULL,
		expiration_time timestamp NULL,
		dispute boolean NOT NULL,
		transfer_byte_count bigint NOT NULL,
		companion_contract_id uuid NULL,
		priority integer NOT NULL,
		PRIMARY KEY (contract_id)
	) WITH (
		vacuum_truncate = false,
		autovacuum_vacuum_scale_factor = 0.01,
		autovacuum_vacuum_cost_delay = 0,
		autovacuum_analyze_scale_factor = 0.02
	);
	CREATE INDEX IF NOT EXISTS contract_open_set_open_create_time
		ON contract_open_set (create_time, contract_id) WHERE NOT dispute;
	CREATE INDEX IF NOT EXISTS contract_open_set_dispute_create_time
		ON contract_open_set (create_time, contract_id) WHERE dispute;
	CREATE INDEX IF NOT EXISTS contract_open_set_source_pair
		ON contract_open_set (source_id, destination_id, create_time) WHERE NOT dispute;
	CREATE INDEX IF NOT EXISTS contract_open_set_destination_pair
		ON contract_open_set (destination_id, source_id, create_time) WHERE NOT dispute;
	CREATE INDEX IF NOT EXISTS contract_open_set_payer
		ON contract_open_set (payer_network_id, dispute, contract_id) INCLUDE (transfer_byte_count)
		WHERE payer_network_id IS NOT NULL;
	CREATE TABLE IF NOT EXISTS contract_close_set (
		close_time timestamp NOT NULL,
		contract_id uuid NOT NULL,
		destination_id uuid NOT NULL,
		outcome varchar(32) NULL,
		PRIMARY KEY (close_time, contract_id)
	) PARTITION BY RANGE (close_time);
	CREATE INDEX IF NOT EXISTS contract_close_set_destination_id_close_time
		ON contract_close_set (destination_id, close_time);
	CREATE INDEX IF NOT EXISTS contract_close_set_unresolved_close_time
		ON contract_close_set (close_time, contract_id) WHERE outcome IS NULL;
	CREATE TABLE IF NOT EXISTS contract_close_set_default
		PARTITION OF contract_close_set DEFAULT;
	CREATE TABLE IF NOT EXISTS contract_close_unstamped (
		contract_id uuid NOT NULL,
		outcome varchar(32) NOT NULL,
		PRIMARY KEY (contract_id)
	) WITH (vacuum_truncate = false);
	CREATE TABLE IF NOT EXISTS contract_hot_close_state (
		singleton boolean NOT NULL DEFAULT true CHECK (singleton),
		capture_time timestamp NOT NULL,
		close_set_from timestamp NOT NULL,
		close_set_complete_time timestamp NULL,
		open_set_complete_time timestamp NULL,
		PRIMARY KEY (singleton)
	);
	CREATE OR REPLACE FUNCTION contract_hot_close_capture()
	RETURNS trigger LANGUAGE plpgsql AS $contract_hot_close_capture$` + contractHotCloseCaptureBodySql + `$contract_hot_close_capture$;
`

var contractHotCloseMigration = newSqlMigration(contractHotCloseSchemaSql)

// The migration's version: its position in the list, from 1.
func ContractHotCloseMigrationVersion() int {
	return migrationVersionOf(contractHotCloseSchemaSql)
}

// An index of the side tables as pg_get_indexdef renders it.
type ContractHotCloseIndexDefinition struct {
	Table      string
	Name       string
	Definition string
}

// The side tables' indexes, beside their primary keys, as the database
// renders them: the monitor's catalog contract pins these
// (monitor/migration_contract_hot_close.go), and
// TestContractHotCloseCatalogRendersAsPublished reads them from a migrated
// database.
var ContractHotCloseIndexDefinitions = []ContractHotCloseIndexDefinition{
	{"contract_open_set", "contract_open_set_open_create_time",
		"CREATE INDEX contract_open_set_open_create_time ON public.contract_open_set USING btree (create_time, contract_id) WHERE (NOT dispute)"},
	{"contract_open_set", "contract_open_set_dispute_create_time",
		"CREATE INDEX contract_open_set_dispute_create_time ON public.contract_open_set USING btree (create_time, contract_id) WHERE dispute"},
	{"contract_open_set", "contract_open_set_source_pair",
		"CREATE INDEX contract_open_set_source_pair ON public.contract_open_set USING btree (source_id, destination_id, create_time) WHERE (NOT dispute)"},
	{"contract_open_set", "contract_open_set_destination_pair",
		"CREATE INDEX contract_open_set_destination_pair ON public.contract_open_set USING btree (destination_id, source_id, create_time) WHERE (NOT dispute)"},
	{"contract_open_set", "contract_open_set_payer",
		"CREATE INDEX contract_open_set_payer ON public.contract_open_set USING btree (payer_network_id, dispute, contract_id) INCLUDE (transfer_byte_count) WHERE (payer_network_id IS NOT NULL)"},
	{"contract_close_set", "contract_close_set_destination_id_close_time",
		"CREATE INDEX contract_close_set_destination_id_close_time ON ONLY public.contract_close_set USING btree (destination_id, close_time)"},
	{"contract_close_set", "contract_close_set_unresolved_close_time",
		"CREATE INDEX contract_close_set_unresolved_close_time ON ONLY public.contract_close_set USING btree (close_time, contract_id) WHERE (outcome IS NULL)"},
}

// The triggers as pg_get_triggerdef renders them, by name, which the
// monitor's catalog contract pins once the operator has created them.
var ContractHotCloseTriggerDefinitions = map[string]string{
	ContractHotCloseInsertTriggerName: `CREATE TRIGGER transfer_contract_hot_close_insert AFTER INSERT ON public.transfer_contract FOR EACH ROW EXECUTE FUNCTION contract_hot_close_capture()`,
	ContractHotCloseUpdateTriggerName: `CREATE TRIGGER transfer_contract_hot_close_update AFTER UPDATE OF outcome, dispute, close_time, source_id, destination_id, payer_network_id, create_time, expiration_time, transfer_byte_count, companion_contract_id, priority ON public.transfer_contract FOR EACH ROW WHEN (((((old.outcome IS NULL) OR (new.outcome IS NULL)) AND (((old.outcome IS NULL) <> (new.outcome IS NULL)) OR (old.dispute IS DISTINCT FROM new.dispute) OR (old.source_id IS DISTINCT FROM new.source_id) OR (old.destination_id IS DISTINCT FROM new.destination_id) OR (old.payer_network_id IS DISTINCT FROM new.payer_network_id) OR (old.create_time IS DISTINCT FROM new.create_time) OR (old.expiration_time IS DISTINCT FROM new.expiration_time) OR (old.transfer_byte_count IS DISTINCT FROM new.transfer_byte_count) OR (old.companion_contract_id IS DISTINCT FROM new.companion_contract_id) OR (old.priority IS DISTINCT FROM new.priority))) OR (((old.outcome IS NOT NULL) OR (new.outcome IS NOT NULL) OR (old.close_time IS NOT NULL) OR (new.close_time IS NOT NULL)) AND ((old.close_time IS DISTINCT FROM new.close_time) OR ((old.outcome)::text IS DISTINCT FROM (new.outcome)::text) OR (old.destination_id IS DISTINCT FROM new.destination_id))))) EXECUTE FUNCTION contract_hot_close_capture()`,
	ContractHotCloseDeleteTriggerName: `CREATE TRIGGER transfer_contract_hot_close_delete AFTER DELETE ON public.transfer_contract FOR EACH ROW EXECUTE FUNCTION contract_hot_close_capture()`,
}
