// The return list without the contract row (model/contract_unlink.go).
//
// A closed contract keeps anchoring return contracts until its deadline. The
// reads find it by its pair in contract_origin_linger and took its two networks
// and its payer from the contract row. A close that takes the user out of the
// row leaves nothing there to take, so the list holds them itself, for the hour
// at most that its row lives. The capture reads the row as it was before the
// write, since the same write closes the contract and removes the names.
//
// Three nullable columns, added under bounded locks (db_contract_column_add.go),
// and then the capture's body, which needs no lock on the list. The trigger,
// which calls the function by name, stays as it is on every database. Nothing is
// rewritten. A running release reads the contract row, which keeps its names until the switch
// (contract_user_cut.unlink_at_close) is on.
package server

// The function each capture runs. The rows' types differ between partitions, so
// the row before the write is held as a record.
const contractOriginLingerCaptureNamesBodySql = `
DECLARE
	named record;
BEGIN
	IF TG_OP = 'UPDATE' THEN
		named := OLD;
	ELSE
		named := NEW;
	END IF;
	IF named.source_id = '00000000-0000-0000-0000-000000000000' OR
		named.destination_id = '00000000-0000-0000-0000-000000000000'
	THEN
		-- an earlier write took the names, and captured them
		RETURN NULL;
	END IF;
	INSERT INTO contract_origin_linger (
		source_id, destination_id, contract_id, prune_time,
		source_network_id, destination_network_id, payer_network_id
	)
	VALUES (
		named.source_id,
		named.destination_id,
		NEW.contract_id,
		COALESCE(NEW.expiration_time, NEW.create_time + interval '60 minutes'),
		named.source_network_id,
		named.destination_network_id,
		named.payer_network_id
	)
	ON CONFLICT (source_id, destination_id, contract_id) DO UPDATE
	SET
		prune_time = EXCLUDED.prune_time,
		source_network_id = EXCLUDED.source_network_id,
		destination_network_id = EXCLUDED.destination_network_id,
		payer_network_id = EXCLUDED.payer_network_id
	WHERE
		contract_origin_linger.prune_time IS DISTINCT FROM EXCLUDED.prune_time OR
		contract_origin_linger.source_network_id IS DISTINCT FROM EXCLUDED.source_network_id OR
		contract_origin_linger.destination_network_id IS DISTINCT FROM EXCLUDED.destination_network_id OR
		contract_origin_linger.payer_network_id IS DISTINCT FROM EXCLUDED.payer_network_id;
	RETURN NULL;
END
`

// The capture's body since this migration, for the catalog contracts.
func ContractOriginLingerCaptureNamesBodySql() string {
	return contractOriginLingerCaptureNamesBodySql
}

var contractOriginLingerNamesColumns = &contractColumnAdd{
	table: "contract_origin_linger",
	columns: []addedContractColumn{
		{name: "source_network_id", kind: "uuid"},
		{name: "destination_network_id", kind: "uuid"},
		{name: "payer_network_id", kind: "uuid"},
	},
}

const contractOriginLingerNamesMigrationId = "20261230_contract_origin_linger_names"

const contractOriginLingerCaptureNamesSql = `
	CREATE OR REPLACE FUNCTION contract_origin_linger_capture()
	RETURNS trigger LANGUAGE plpgsql AS $contract_origin_linger_capture$` + contractOriginLingerCaptureNamesBodySql + `$contract_origin_linger_capture$;
`

// The position of the migration, for its tests and the monitor's contracts.
func ContractOriginLingerNamesSchemaMigrationVersion() int {
	return CodeMigrationVersion(contractOriginLingerNamesMigrationId)
}
