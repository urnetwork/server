// Pending TEE grants and direct dollar accounts. Never read a payment row in the probe.
package monitor

import "github.com/urnetwork/server"

// Register each contract at its statement's position, wherever the group lands.
func computePaymentMigrationContracts() []snMainnetMigrationContract {
	if !server.SidecarMgC2Linked() {
		return nil
	}
	const grant = "compute_tee_grant"
	const account = "compute_direct_usd_account"
	const request = "compute_direct_usd_request"
	const owner = "FOREIGN KEY (provider, account_id) REFERENCES compute_direct_usd_account(provider, account_id)"
	return []snMainnetMigrationContract{
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion(grant), "one-use TEE grants and billing recovery",
			migrationFp2Table(grant),
			snMainnetMigrationColumns(grant,
				snMainnetMigrationColumn{name: "nonce_digest", kind: "bytea", notNull: true},
				snMainnetMigrationColumn{name: "admission_digest", kind: "bytea", notNull: true},
				snMainnetMigrationColumn{name: "key_digest", kind: "bytea", notNull: true},
				snMainnetMigrationColumn{name: "issued", kind: "timestamp with time zone", notNull: true},
				snMainnetMigrationColumn{name: "expires", kind: "timestamp with time zone", notNull: true},
				snMainnetMigrationColumn{name: "request_digest", kind: "bytea"},
				snMainnetMigrationColumn{name: "lookup_id", kind: "uuid"},
				snMainnetMigrationColumn{name: "op_key", kind: "uuid"},
				snMainnetMigrationColumn{name: "operation", kind: "bytea"},
				snMainnetMigrationColumn{name: "dispatched", kind: "boolean", notNull: true, defaultExpression: "false"},
				snMainnetMigrationColumn{name: "decision", kind: "bytea"},
				snMainnetMigrationColumn{name: "finished", kind: "timestamp with time zone"}),
			snMainnetMigrationConstraints(grant, "PRIMARY KEY (nonce_digest)", "UNIQUE (request_digest)", "UNIQUE (lookup_id)", "UNIQUE (op_key)")),
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion("compute_tee_grant_unused"), "unused TEE grants by expiry",
			migrationFp2Index(grant, "compute_tee_grant_unused", "expires", "(op_key IS NULL)", false)),
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion("compute_tee_grant_finished"), "completed TEE billing receipts",
			migrationFp2Index(grant, "compute_tee_grant_finished", "finished", "(finished IS NOT NULL)", false)),
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion(account), "direct provider account balances and payment pauses",
			migrationFp2Table(account),
			snMainnetMigrationColumns(account,
				snMainnetMigrationColumn{name: "provider", kind: "smallint", notNull: true},
				snMainnetMigrationColumn{name: "account_id", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "balance_nano_usd", kind: "bigint"},
				snMainnetMigrationColumn{name: "balance_read_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "held_nano_usd", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "unreflected_nano_usd", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "pause_payment_id", kind: "uuid"},
				snMainnetMigrationColumn{name: "pause_time", kind: "timestamp with time zone"}),
			snMainnetMigrationConstraints(account, "PRIMARY KEY (provider, account_id)")),
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion(request), "direct account holds and billed costs",
			migrationFp2Table(request),
			snMainnetMigrationColumns(request,
				snMainnetMigrationColumn{name: "request_id", kind: "uuid", notNull: true},
				snMainnetMigrationColumn{name: "provider", kind: "smallint", notNull: true},
				snMainnetMigrationColumn{name: "account_id", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "held_nano_usd", kind: "bigint", notNull: true},
				snMainnetMigrationColumn{name: "served_nano_usd", kind: "bigint", notNull: true, defaultExpression: "0"},
				snMainnetMigrationColumn{name: "state", kind: "smallint", notNull: true},
				snMainnetMigrationColumn{name: "hold_time", kind: "timestamp with time zone", notNull: true},
				snMainnetMigrationColumn{name: "settle_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "reflected_time", kind: "timestamp with time zone"}),
			snMainnetMigrationConstraints(request, "PRIMARY KEY (request_id)", owner),
			snMainnetMigrationForeignKey(request, account, owner)),
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion("compute_direct_usd_request_reflect"), "unreflected direct charges by account",
			migrationFp2Index(request, "compute_direct_usd_request_reflect", "provider, account_id, settle_time", "((state = 2) AND (reflected_time IS NULL))", false)),
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion("compute_direct_usd_request_settle"), "settled direct receipts by time",
			migrationFp2Index(request, "compute_direct_usd_request_settle", "settle_time", "(settle_time IS NOT NULL)", false)),
		migrationCurrentSuffix(server.ComputePaymentMigrationVersion("compute_chain_stop"), "durable payment stop and operator clears",
			migrationFp2Table("compute_chain_stop"),
			snMainnetMigrationColumns("compute_chain_stop",
				snMainnetMigrationColumn{name: "singleton", kind: "boolean", notNull: true},
				snMainnetMigrationColumn{name: "revision", kind: "bigint", notNull: true},
				snMainnetMigrationColumn{name: "incident_id", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "recorded_by", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "reason", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "set_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "first_by", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "first_key", kind: "bytea"},
				snMainnetMigrationColumn{name: "first_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "second_by", kind: "text", notNull: true},
				snMainnetMigrationColumn{name: "second_time", kind: "timestamp with time zone"},
				snMainnetMigrationColumn{name: "signer_revision", kind: "bigint", notNull: true}),
			snMainnetMigrationConstraints("compute_chain_stop", "PRIMARY KEY (singleton)")),
	}
}
