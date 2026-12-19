// The ledger's direct provider questions and nullable charge details (§44).
// Every predicate inspects only catalogs, including before its table exists.
package monitor

import "github.com/urnetwork/server"

// The four ledger steps move with mg-c1. The table must keep one question
// per provider and network, and the initial state must be unanswered.
func computeOverrunMigrationContracts() []snMainnetMigrationContract {
	if !server.SidecarMgC1Linked() {
		return nil
	}
	const table = "compute_overrun_question"
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(server.ComputeOverrunMigrationVersion("compute_charge_declared"), "declared direct model",
			snMainnetMigrationColumns("compute_charge", snMainnetMigrationColumn{name: "declared_id", kind: "text"})),
		migrationCurrentSuffix(server.ComputeOverrunMigrationVersion(table), "direct provider overrun decisions",
			migrationFp2Table(table),
			snMainnetMigrationColumns(table,
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "provider", kind: "smallint", notNull: true},
				snMainnetMigrationColumn{name: "first_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "latest_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "window_start", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "overrun_count", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "overrun_nano_usd", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "since_answer", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "paused", kind: "boolean", notNull: true, defaultExpression: "false"},
				snMainnetMigrationColumn{name: "answer", kind: "text", notNull: true, defaultExpression: "''::text"},
				snMainnetMigrationColumn{name: "answer_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "sidecar_id", kind: "uuid"},
				snMainnetMigrationColumn{name: "revision", kind: "bigint", notNull: true, defaultExpression: "0"}),
			snMainnetMigrationConstraints(table, "PRIMARY KEY (network_id, provider)",
				"CHECK ((answer = ANY (ARRAY[''::text, 'keep'::text, 'stop'::text, 'resume'::text])))")),
		migrationCurrentSuffix(server.ComputeOverrunMigrationVersion("compute_op_binding"), "limiting direct reservation budget",
			snMainnetMigrationColumns("compute_op", snMainnetMigrationColumn{name: "binding_budget", kind: "text"})),
		migrationCurrentSuffix(server.ComputeOverrunMigrationVersion("compute_charge_binding"), "limiting direct charge budget",
			snMainnetMigrationColumns("compute_charge", snMainnetMigrationColumn{name: "binding_budget", kind: "text"})),
	}
}
