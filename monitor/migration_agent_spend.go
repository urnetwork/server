// Agents' spending (server agent_spend_schema.go, model/agent_spend_model.go)
// belongs to the migration catalog.
package monitor

import "github.com/urnetwork/server"

// Two durable ordinary tables: each purchase's or job's hold with the usage it
// becomes, and which of a network's API keys each enclave belongs to. The keys
// and the index of the transactions keep one payment from counting twice.
// Follow the migration's position after merges instead of pinning a number.
var agentSpendMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.AgentSpendMigrationVersion(),
		"agents' spending",
		migrationFp2Table("agent_spend"),
		snMainnetMigrationColumns("agent_spend",
			snMainnetMigrationColumn{name: "spend_id", kind: "bytea", notNull: true},
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "api_key_id", kind: "uuid"},
			snMainnetMigrationColumn{name: "kind", kind: "text", notNull: true},
			snMainnetMigrationColumn{name: "sku_id", kind: "text", notNull: true},
			snMainnetMigrationColumn{name: "amount_nano_usd", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "credit_nano_usd", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "admitted_at", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "charge_nano_usd", kind: "bigint", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "enclave_seconds", kind: "bigint", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "model_calls", kind: "bigint", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "searches", kind: "bigint", notNull: true, defaultExpression: "0"},
			snMainnetMigrationColumn{name: "state", kind: "text", notNull: true},
			snMainnetMigrationColumn{name: "settlement_terms", kind: "jsonb"},
			snMainnetMigrationColumn{name: "fingerprint", kind: "bytea"},
			snMainnetMigrationColumn{name: "payer_in_payment", kind: "boolean", notNull: true, defaultExpression: "false"},
			snMainnetMigrationColumn{name: "transaction_id", kind: "text"},
			snMainnetMigrationColumn{name: "chain", kind: "text"},
			snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
		snMainnetMigrationConstraints("agent_spend",
			"PRIMARY KEY (spend_id)",
			"CHECK ((octet_length(spend_id) = 32))",
			"CHECK ((amount_nano_usd >= 0))",
			"CHECK ((credit_nano_usd >= 0))",
			"CHECK ((state = ANY (ARRAY['held'::text, 'pending'::text, 'paid'::text, 'posted'::text, 'refused'::text, 'unknown'::text])))"),
		migrationFp2Index("agent_spend", "agent_spend_network", "network_id, spend_id", "", false),
		migrationFp2Index("agent_spend", "agent_spend_open", "network_id, api_key_id, admitted_at",
			"(state <> ALL (ARRAY['posted'::text, 'refused'::text]))", false),
		migrationFp2Index("agent_spend", "agent_spend_unresolved", "update_time, spend_id",
			"((kind = 'payment'::text) AND (state <> ALL (ARRAY['posted'::text, 'refused'::text])))", false),
		migrationFp2Index("agent_spend", "agent_spend_transaction", "transaction_id", "(transaction_id IS NOT NULL)", true),
		migrationFp2Index("agent_spend", "agent_spend_finished", "admitted_at, spend_id",
			"((kind <> 'payment'::text) AND (state = ANY (ARRAY['posted'::text, 'refused'::text])))", false),
		migrationFp2Table("agent_enclave_owner"),
		snMainnetMigrationColumns("agent_enclave_owner",
			snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "enclave_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "sidecar_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "api_key_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "listing_safe", kind: "boolean", notNull: true, defaultExpression: "false"}),
		snMainnetMigrationConstraints("agent_enclave_owner",
			"PRIMARY KEY (network_id, enclave_id)", "UNIQUE (network_id, sidecar_id)"))
})
