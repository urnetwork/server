// Registration v2 (owner decisions 52 and 53, 2026-12-12;
// startifact/client_key_registration_v2.go): each key history head records
// its first v2 generation, the step that re-states its v1 head (or generation
// one of a client first registered under v2), and when that was written. The
// history is served from that generation on, and its v1 generations, which
// name the client's network, are deleted once the step is 22 days old
// (model.StClientKeyHistoryV1PurgeFloor).
package server

import "strings"

// Two nullable columns without defaults are a catalog change: no row is
// rewritten or scanned, under the migration's 5-second lock bound. The head
// guard keeps every refusal it had and also refuses a first v2 generation
// that changes once set, passes the head, or comes without its time. The
// history guard keeps the retention's deletes unchanged and admits one more,
// only from a transaction that sets urnetwork.client_key_history_v1_purge:
// a generation before its head's first v2 generation, once that step is 22
// days old by the database's clock. An update and a truncate stay refused.
// Both statements replace functions only, so a rerun completes an interrupted
// apply.
const clientKeyRegistrationV2SchemaSql = `
	SET LOCAL lock_timeout = '5s';
	ALTER TABLE st_client_key_head
		ADD COLUMN IF NOT EXISTS v2_generation bigint NULL,
		ADD COLUMN IF NOT EXISTS v2_time timestamp NULL;
	CREATE OR REPLACE FUNCTION st_client_key_head_identity_guard()
	RETURNS trigger LANGUAGE plpgsql AS $st_client_key_head_identity_guard$
	BEGIN
		IF OLD.client_id IS DISTINCT FROM NEW.client_id OR
			OLD.domain_hash IS DISTINCT FROM NEW.domain_hash OR
			OLD.network_id IS DISTINCT FROM NEW.network_id OR
			NEW.generation < OLD.generation OR
			(OLD.retired AND NOT NEW.retired) OR
			(NOT OLD.is_current AND (NEW.is_current OR NEW.generation <> OLD.generation)) OR
			(OLD.v2_generation IS NOT NULL AND (NEW.v2_generation IS DISTINCT FROM OLD.v2_generation OR NEW.v2_time IS DISTINCT FROM OLD.v2_time)) OR
			(NEW.v2_generation IS NOT NULL AND (NEW.v2_generation <= 0 OR NEW.generation < NEW.v2_generation OR NEW.v2_time IS NULL)) OR
			(NEW.v2_generation IS NULL AND NEW.v2_time IS NOT NULL) THEN
			RAISE EXCEPTION 'client-key history head identity regressed';
		END IF;
		RETURN NEW;
	END
	$st_client_key_head_identity_guard$;
	CREATE OR REPLACE FUNCTION st_client_key_history_immutable_guard()
	RETURNS trigger LANGUAGE plpgsql AS $st_client_key_history_immutable_guard$
	BEGIN
		IF TG_OP = 'DELETE' AND current_setting('urnetwork.client_key_history_retention', true) = 'on' THEN
			IF EXISTS (
				SELECT 1 FROM st_client_key_gone
				WHERE
					st_client_key_gone.client_id = OLD.client_id AND
					st_client_key_gone.gone_time < (now() AT TIME ZONE 'UTC') - st_client_key_history_retention_floor()
			) AND NOT EXISTS (
				SELECT 1 FROM st_client_key_head
				WHERE st_client_key_head.client_id = OLD.client_id
			) AND NOT EXISTS (
				SELECT 1 FROM network_client
				WHERE network_client.client_id = OLD.client_id
			) THEN
				RETURN OLD;
			END IF;
		END IF;
		IF TG_OP = 'DELETE' AND current_setting('urnetwork.client_key_history_v1_purge', true) = 'on' THEN
			IF EXISTS (
				SELECT 1 FROM st_client_key_head
				WHERE
					st_client_key_head.client_id = OLD.client_id AND
					st_client_key_head.domain_hash = OLD.domain_hash AND
					OLD.generation < st_client_key_head.v2_generation AND
					st_client_key_head.v2_time < (now() AT TIME ZONE 'UTC') - interval '22 days'
			) THEN
				RETURN OLD;
			END IF;
		END IF;
		RAISE EXCEPTION 'signed client-key history is immutable';
	END
	$st_client_key_history_immutable_guard$;
`

// Versions are positions in the migration list, and branches merge in any
// order, so the monitor looks the contract up by migration content.
func ClientKeyRegistrationV2MigrationVersion() int {
	return migrationVersionOf(clientKeyRegistrationV2SchemaSql)
}

// The monitor pins the exact published function bodies.
func ClientKeyRegistrationV2HistoryGuardBodySql() string {
	return strings.Split(clientKeyRegistrationV2SchemaSql, "$st_client_key_history_immutable_guard$")[1]
}

func ClientKeyRegistrationV2HeadGuardBodySql() string {
	return strings.Split(clientKeyRegistrationV2SchemaSql, "$st_client_key_head_identity_guard$")[1]
}
