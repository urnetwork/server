// Tie metered billing schema checks to the versions of the corresponding compute migrations.
package monitor

import "github.com/urnetwork/server"

// Each metered billing table and index in MG-C1 has a separate publication boundary.
// The setup token and meter references must remain unique, and deleting the
// network's subscription must still remove its private setup and usage.
func computePaygoMigrationContracts() []snMainnetMigrationContract {
	if !server.SidecarMgC1Linked() {
		return nil
	}
	const networkKey = "FOREIGN KEY (network_id) REFERENCES compute_paygo(network_id) ON DELETE CASCADE"
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(server.ComputePaygoMigrationVersion("compute_paygo"), "network metered billing subscription",
			migrationFp2Table("compute_paygo"),
			snMainnetMigrationColumns("compute_paygo",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "stripe_sub", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "threshold_nano_usd", kind: "bigint", notNull: true},
				snMainnetMigrationColumn{name: "bill_at_nano_usd", kind: "bigint", notNull: true},
				snMainnetMigrationColumn{name: "cap_nano_usd", kind: "bigint", notNull: true},
				snMainnetMigrationColumn{name: "period_start", kind: "timestamp with time zone", notNull: true},
				snMainnetMigrationColumn{name: "period_blocks_nano_usd", kind: "bigint", notNull: true},
				snMainnetMigrationColumn{name: "first_paid", kind: "boolean", notNull: true},
				snMainnetMigrationColumn{name: "state", kind: "smallint", notNull: true},
				snMainnetMigrationColumn{name: "update_time", kind: "timestamp with time zone", notNull: true}),
			snMainnetMigrationConstraints("compute_paygo", "PRIMARY KEY (network_id)")),
		migrationCurrentSuffix(server.ComputePaygoMigrationVersion("compute_paygo_setup"), "metered billing setup",
			migrationFp2Table("compute_paygo_setup"),
			snMainnetMigrationColumns("compute_paygo_setup",
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "setup_id", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "member_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "payer_hash", kind: "bytea", notNull: true},
				snMainnetMigrationColumn{name: "customer_id", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "item_id", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "anchor", kind: "timestamp with time zone", notNull: true},
				snMainnetMigrationColumn{name: "team", kind: "boolean", notNull: true}),
			snMainnetMigrationConstraints("compute_paygo_setup", "PRIMARY KEY (network_id)", "UNIQUE (setup_id)", networkKey)),
		migrationCurrentSuffix(server.ComputePaygoMigrationVersion("compute_paygo_usage"), "metered billing usage",
			migrationFp2Table("compute_paygo_usage"),
			snMainnetMigrationColumns("compute_paygo_usage",
				snMainnetMigrationColumn{name: "reference", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "stripe_sub", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "customer_id", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "create_time", kind: "timestamp with time zone", notNull: true},
				snMainnetMigrationColumn{name: "sent", kind: "boolean", notNull: true, defaultExpression: "false"},
				snMainnetMigrationColumn{name: "invoice_id", kind: "text"},
				snMainnetMigrationColumn{name: "paid", kind: "boolean", notNull: true, defaultExpression: "false"},
				snMainnetMigrationColumn{name: "failed", kind: "boolean", notNull: true, defaultExpression: "false"},
				snMainnetMigrationColumn{name: "final_failure", kind: "boolean", notNull: true, defaultExpression: "false"}),
			snMainnetMigrationConstraints("compute_paygo_usage", "PRIMARY KEY (reference)", networkKey)),
		migrationCurrentSuffix(server.ComputePaygoMigrationVersion("compute_paygo_usage_period"), "metered billing period lookup",
			migrationFp2Index("compute_paygo_usage", "compute_paygo_usage_period", "network_id, stripe_sub, create_time", "", false)),
		migrationCurrentSuffix(server.ComputePaygoMigrationVersion("compute_paygo_sub"), "unique metered billing subscription",
			migrationFp2Index("compute_paygo", "compute_paygo_sub", "stripe_sub", "", true)),
	}
}
