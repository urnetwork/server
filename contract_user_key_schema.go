// The keys that seal and mark the user side of a contract
// (model/contract_user_key.go), and the switches of the parts of a contract
// that name its user (model/contract_user_cut.go).
//
// contract_user_key is UNLOGGED: no WAL record carries a key, no standby and no
// physical copy holds one, and the database dumps leave the rows of every
// unlogged table out. After a crash of the primary it is empty, and the
// processes that hold the keys store them again. It has no CHECK: PostgreSQL
// writes the row a constraint refuses into its log and into the error, and this
// row is the key. The one writer checks what it writes. And user_key keeps no
// statistics.
//
// Two migrations that each make one new table. Nothing existing is locked, and
// a running release reads neither. Apply before deploying the api, connect and
// the taskworker.
package server

const contractUserKeySchemaSql = `
	CREATE UNLOGGED TABLE IF NOT EXISTS contract_user_key (
		key_id uuid NOT NULL PRIMARY KEY,
		purpose smallint NOT NULL,
		user_key bytea NOT NULL,
		seal_start_time timestamp NOT NULL,
		seal_end_time timestamp NOT NULL,
		open_end_time timestamp NOT NULL
	);
	ALTER TABLE contract_user_key ALTER COLUMN user_key SET STATISTICS 0;
`

// One row at most, and none until an operator writes one: a missing row is the
// code's defaults.
const contractUserCutSchemaSql = `
	CREATE TABLE IF NOT EXISTS contract_user_cut (
		singleton_id int NOT NULL PRIMARY KEY CHECK (singleton_id = 1),
		side_records boolean NULL,
		update_time timestamp NOT NULL
	);
`

// The positions of the migrations, for their tests and the monitor's contracts.
func ContractUserKeySchemaMigrationVersion() int {
	return sqlMigrationVersion(contractUserKeySchemaSql)
}

func ContractUserCutSchemaMigrationVersion() int {
	return sqlMigrationVersion(contractUserCutSchemaSql)
}
