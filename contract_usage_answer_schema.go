// The settlement's answers about a contract's user, given at the close
// (model/contract_usage_answer.go), and the payer networks a close leaves out
// of the extender pool.
//
// Two migrations that each lock one table, so none waits for one while it holds
// another. The column is nullable without a default: nothing is rewritten, no
// index reads it, and a running release neither reads nor writes it. It is added
// under bounded locks (db_contract_column_add.go). A contract
// a running release closes has no answer and is read by its names, as before.
// Apply before deploying the api, connect and the taskworker.
package server

// The bits of transfer_contract.usage_answer from here on say which of the
// contract's providers are in its user's own network, one bit a provider
// (model/contract_usage_answer.go).
const ContractUsageAnswerSharesBit = 9

var contractUsageAnswerColumn = &contractColumnAdd{
	table:   "transfer_contract",
	columns: []addedContractColumn{{name: "usage_answer", kind: "bigint"}},
}

const contractUsageAnswerMigrationId = "20261230_transfer_contract_usage_answer"

// The set is one row, so a reader sees it whole. It holds the operator's own
// measurement and test accounts, no user.
const stMeasurementNetworksSchemaSql = `
	CREATE TABLE IF NOT EXISTS st_measurement_networks (
		singleton_id int NOT NULL PRIMARY KEY CHECK (singleton_id = 1),
		network_ids uuid[] NOT NULL,
		update_time timestamp NOT NULL
	);
`

// The positions of the migrations, for their tests and the monitor's contracts.
func ContractUsageAnswerSchemaMigrationVersion() int {
	return CodeMigrationVersion(contractUsageAnswerMigrationId)
}

func StMeasurementNetworksSchemaMigrationVersion() int {
	return sqlMigrationVersion(stMeasurementNetworksSchemaSql)
}
