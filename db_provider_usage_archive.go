// Billing retention archives the existing subnet proof in the same transaction
// that deletes its contract. Already deleted history is never reconstructed.
package server

// The only accepted append is an exact copy of an existing terminal contract.
// Update, delete and truncate cannot turn retained proof into different credit.
// Migration admission shares the exact body to detect an altered guard.
const ProviderUsageArchiveGuardFunctionBodySql = `
BEGIN
	IF TG_OP <> 'INSERT' THEN
		RAISE EXCEPTION 'archived provider usage is append-only';
	END IF;
	IF NOT EXISTS (
		SELECT 1 FROM transfer_contract AS source
		WHERE source.contract_id = NEW.contract_id
			AND source.outcome = NEW.outcome
			AND source.close_time IS NOT DISTINCT FROM NEW.close_time
			AND source.provider_usage IS NOT DISTINCT FROM NEW.provider_usage
	) THEN
		RAISE EXCEPTION 'provider usage archive differs from its terminal source';
	END IF;
	RETURN NEW;
END
`

// The capture as the archive's schema migration published it: every
// credit-outcome contract's snapshot, zero-byte ones included. That
// migration's SQL keeps it byte for byte (the published prefix);
// ProviderUsageArchiveCaptureFunctionBodySql replaces it.
//
// Copy the exact current reader surface, including historical missing proof.
// Capture failure aborts deletion; rollback removes the copy with the delete.
// A repeated delete sees no source row and cannot duplicate its accounting.
const ProviderUsageArchiveCaptureOriginalFunctionBodySql = `
BEGIN
	IF OLD.outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination') THEN
		INSERT INTO st_provider_usage_archive (contract_id,outcome,close_time,provider_usage)
		VALUES (OLD.contract_id,OLD.outcome,OLD.close_time,OLD.provider_usage);
	END IF;
	RETURN OLD;
END
`

// No backfill runs during this migration. Retained contracts remain the live
// source until deletion, and earlier missing/deleted history gains no credit.
const providerUsageArchiveSchemaSql = `
	CREATE TABLE st_provider_usage_archive (
		contract_id uuid PRIMARY KEY,
		outcome varchar NOT NULL CHECK (outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')),
		close_time timestamp NULL,
		provider_usage jsonb NULL
	);
	CREATE INDEX st_provider_usage_archive_close_time ON st_provider_usage_archive (close_time,contract_id);
	CREATE FUNCTION st_provider_usage_archive_guard()
	RETURNS trigger LANGUAGE plpgsql AS $archive_guard$` + ProviderUsageArchiveGuardFunctionBodySql + `$archive_guard$;
	CREATE TRIGGER st_provider_usage_archive_guard
	BEFORE INSERT OR UPDATE OR DELETE ON st_provider_usage_archive
	FOR EACH ROW EXECUTE FUNCTION st_provider_usage_archive_guard();
	CREATE TRIGGER st_provider_usage_archive_truncate_guard
	BEFORE TRUNCATE ON st_provider_usage_archive
	FOR EACH STATEMENT EXECUTE FUNCTION st_provider_usage_archive_guard();
	CREATE FUNCTION transfer_contract_usage_archive_capture()
	RETURNS trigger LANGUAGE plpgsql AS $archive_capture$` + ProviderUsageArchiveCaptureOriginalFunctionBodySql + `$archive_capture$;
	CREATE TRIGGER transfer_contract_usage_archive_capture
	BEFORE DELETE ON transfer_contract
	FOR EACH ROW EXECUTE FUNCTION transfer_contract_usage_archive_capture();
	CREATE TRIGGER transfer_contract_usage_archive_truncate_guard
	BEFORE TRUNCATE ON transfer_contract
	FOR EACH STATEMENT EXECUTE FUNCTION st_provider_usage_archive_guard();
`

// The capture keeps only snapshots that can credit (owner 2026-12-17: "i
// believe zero usage contracts are not used and can be immediately dropped",
// then "the rule for zero usage contracts can be just delete on close"). A
// settled contract whose snapshot is exactly zero-byte, with no expiry, no
// exclusion and no legacy exclusion, credits nothing in any reader of the
// archive: in the epoch usage statement it adds only zero-byte provider rows,
// which the epoch's rows leave out (a row has settled bytes), it adds nothing
// to the extender pool, the census of a large window holds no records, and the
// export compares the archive with itself (docs/DB-GROWTH-1217.md L4). Such a
// contract leaves no copy when it is deleted, whether at its close
// (model/contract_zero_usage_close.go), at the zero-byte horizon or at the
// contract horizon. Everything else is copied as before, a missing snapshot
// included: an expiry's or an exclusion's zero-byte snapshot keeps its
// retained reports, and a contract with a provider-work reservation keeps its
// window row for the whole-work inventory, which refuses a contract the
// provider's own cut lists and the window lacks.
//
// The condition on the deleted row named row (OLD in the capture). The
// reapers count what they archived with the same condition
// (model/contract_horizon_reaper.go).
func ProviderUsageArchiveKeepsSql(row string) string {
	return row + `.outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination') AND NOT (
		` + row + `.provider_usage IS NOT NULL
		AND jsonb_typeof(` + row + `.provider_usage) = 'object'
		AND jsonb_typeof(` + row + `.provider_usage->'byte_count') = 'number'
		AND ` + row + `.provider_usage->'byte_count' = '0'::jsonb
		AND ` + row + `.provider_usage->'expiry' IS NULL
		AND ` + row + `.provider_usage->'excluded_reason' IS NULL
		AND ` + row + `.provider_usage->'legacy_exclusion' IS NULL
		AND NOT EXISTS (
			SELECT 1 FROM provider_work_reservation_original AS work
			WHERE work.contract_id = ` + row + `.contract_id
		)
	)`
}

// The capture's body as the migration that skips zero-byte snapshots published
// it. That migration's SQL keeps it byte for byte;
// ProviderUsageArchiveCaptureFunctionBodySql replaces it.
var ProviderUsageArchiveCaptureZeroByteFunctionBodySql = `
BEGIN
	IF ` + ProviderUsageArchiveKeepsSql("OLD") + ` THEN
		INSERT INTO st_provider_usage_archive (contract_id,outcome,close_time,provider_usage)
		VALUES (OLD.contract_id,OLD.outcome,OLD.close_time,OLD.provider_usage);
	END IF;
	RETURN OLD;
END
`

// Replaces the capture's body under the same name; the BEFORE DELETE trigger
// on transfer_contract and every partition's copy keep calling it. CREATE OR
// REPLACE FUNCTION locks no table and rewrites nothing; sessions take the new
// body at their next call.
var providerUsageArchiveZeroByteSkipSql = `
	CREATE OR REPLACE FUNCTION transfer_contract_usage_archive_capture()
	RETURNS trigger LANGUAGE plpgsql AS $archive_capture$` + ProviderUsageArchiveCaptureZeroByteFunctionBodySql + `$archive_capture$;
`

// The version of the migration that installs
// ProviderUsageArchiveCaptureZeroByteFunctionBodySql, its position in the
// migration list, for the monitor's contract of the capture. Zero when the
// list lacks it.
func ProviderUsageArchiveZeroByteSkipMigrationVersion() int {
	return sqlMigrationVersion(providerUsageArchiveZeroByteSkipSql)
}
