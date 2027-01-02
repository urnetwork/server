// Published versions from 794 through head share one ordered artifact/SQL contract. These
// predicates read catalogs only and remain safe before the additive DDL exists.
package monitor

import (
	"fmt"
	"slices"
	"strings"

	"github.com/urnetwork/server"
)

// Keep previously published single predicates byte-for-byte; their owning
// native tests also extract the exact emitted SQL from the complete probe.
func migrationCurrentSuffix(version int, name string, predicates ...string) snMainnetMigrationContract {
	contract := snMainnetMigration(version, name, predicates...)
	if len(predicates) == 1 {
		contract.query = predicates[0]
	}
	return contract
}

// The contracts in version order. An artifact's row column is its version's
// position, so the probe emits the queries in that order whatever order
// separately developed branches merged the list in.
func migrationCurrentSuffixContractsInVersionOrder(contracts []snMainnetMigrationContract) []snMainnetMigrationContract {
	ordered := slices.Clone(contracts)
	slices.SortStableFunc(ordered, func(a snMainnetMigrationContract, b snMainnetMigrationContract) int {
		return a.artifact.requiredVersion - b.artifact.requiredVersion
	})
	return ordered
}

func migrationCurrentSuffixArtifacts() []migrationArtifact {
	artifacts := make([]migrationArtifact, 0, len(migrationCurrentSuffixContracts()))
	for _, contract := range migrationCurrentSuffixContracts() {
		artifacts = append(artifacts, contract.artifact)
	}
	return artifacts
}

// The first version of the suffix; its row column follows the legacy payer
// columns (version - 589).
const migrationCurrentSuffixFirstVersion = 794

// One expression per version from the first through the newest contract, in
// version order, so a contract's row column is its version however the list
// is ordered, including versions a merge places by their position in the
// server's migration list. A version with no contract, a migration the
// monitor does not pin, holds a true placeholder that no artifact reads.
func migrationCurrentSuffixArtifactQueries() string {
	return migrationCurrentSuffixVersionQueries(migrationCurrentSuffixContracts())
}

// The expressions of contracts in version order with placeholders, as above.
func migrationCurrentSuffixVersionQueries(contracts []snMainnetMigrationContract) string {
	versionQueries := map[int]string{}
	lastVersion := migrationCurrentSuffixFirstVersion - 1
	for _, contract := range contracts {
		version := contract.artifact.requiredVersion
		if _, duplicate := versionQueries[version]; duplicate || version < migrationCurrentSuffixFirstVersion {
			panic(fmt.Errorf("migration suffix contract version %d is duplicated or out of range", version))
		}
		versionQueries[version] = contract.query
		lastVersion = max(lastVersion, version)
	}
	queries := make([]string, 0, lastVersion-migrationCurrentSuffixFirstVersion+1)
	for version := migrationCurrentSuffixFirstVersion; version <= lastVersion; version++ {
		query, ok := versionQueries[version]
		if !ok {
			query = "true"
		}
		queries = append(queries, query)
	}
	return strings.Join(queries, ",\n")
}

// Every version's contract: the one its owner wrote by hand, or else the one its row makes
// (migration_group_schema.go).
var migrationCurrentSuffixContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return migrationCurrentSuffixContractsInVersionOrder(slices.Concat(migrationCurrentSuffixHandContracts(), migrationGroupSchemaContracts()))
})

// The contracts written by hand, in the order separately developed branches
// added them.
var migrationCurrentSuffixHandContracts = migrationCatalogValue(func() []snMainnetMigrationContract {
	return slices.Concat(
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(794, "tiered extender directory and release custody",
				snMainnetMigrationColumns("network_extender",
					snMainnetMigrationColumn{name: "directory_tier", kind: "smallint", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "canary_channel", kind: "character varying"}),
				migrationFp2Table("network_extender_release_request"),
				snMainnetMigrationColumns("network_extender_release_request",
					snMainnetMigrationColumn{name: "request_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "identity", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "vantage", kind: "character varying", notNull: true},
					snMainnetMigrationColumn{name: "request_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_extender_release_request", "PRIMARY KEY (request_id)"),
				migrationFp2Index("network_extender_release_request", "network_extender_release_request_identity_request_time", "identity, request_time", "", false),
				migrationFp2Index("network_extender_release_request", "network_extender_release_request_vantage_request_time", "vantage, request_time", "", false),
				migrationFp2Table("network_extender_release"),
				snMainnetMigrationColumns("network_extender_release",
					snMainnetMigrationColumn{name: "release_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "identity", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "country_code", kind: "character varying", notNull: true},
					snMainnetMigrationColumn{name: "epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "release_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_extender_release", "PRIMARY KEY (release_id)"),
				migrationFp2Index("network_extender_release", "network_extender_release_extender_id_country_code_release_time", "extender_id, country_code, release_time", "", false),
				migrationFp2Index("network_extender_release", "network_extender_release_release_time", "release_time", "", false),
				migrationFp2Table("network_extender_block_report"),
				snMainnetMigrationColumns("network_extender_block_report",
					snMainnetMigrationColumn{name: "report_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "country_code", kind: "character varying", notNull: true},
					snMainnetMigrationColumn{name: "report_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_extender_block_report", "PRIMARY KEY (report_id)"),
				// PostgreSQL truncates the published 66-byte identifier to 63 bytes.
				migrationFp2Index("network_extender_block_report", "network_extender_block_report_extender_id_country_code_report_t", "extender_id, country_code, report_time", "", false),
				migrationFp2Index("network_extender_block_report", "network_extender_block_report_report_time", "report_time", "", false)),
			migrationCurrentSuffix(795, "extender release identity and epoch index",
				migrationFp2Index("network_extender_release", "network_extender_release_identity_epoch", "identity, epoch, extender_id", "", false)),
			migrationCurrentSuffix(796, "task run-once wake and claim generations", taskRunOnceGenerationArtifactQuery),
			migrationCurrentSuffix(797, "per-network top-level client limit",
				migrationFp2Table("network_top_level_client_limit"),
				snMainnetMigrationColumns("network_top_level_client_limit",
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "top_level_client_limit", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_top_level_client_limit", "PRIMARY KEY (network_id)")),
			migrationCurrentSuffix(798, "per-client data cap and usage drain custody",
				migrationFp2Table("network_client_data_cap"),
				snMainnetMigrationColumns("network_client_data_cap",
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "monthly_byte_limit", kind: "bigint"},
					snMainnetMigrationColumn{name: "total_byte_limit", kind: "bigint"},
					snMainnetMigrationColumn{name: "total_period_start", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "total_used_byte_count", kind: "bigint", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "monthly_capped_period_start", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "total_capped", kind: "boolean", notNull: true, defaultExpression: "false"},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_client_data_cap", "PRIMARY KEY (client_id)"),
				migrationFp2Index("network_client_data_cap", "network_client_data_cap_network_id_client_id", "network_id, client_id", "((monthly_byte_limit IS NOT NULL) OR (total_byte_limit IS NOT NULL))", false),
				migrationFp2Index("network_client_data_cap", "network_client_data_cap_total_capped", "client_id", "total_capped", false),
				migrationFp2Index("network_client_data_cap", "network_client_data_cap_monthly_capped", "monthly_capped_period_start", "(monthly_capped_period_start IS NOT NULL)", false),
				migrationFp2Index("network_client_data_cap", "network_client_data_cap_monthly_paused", "client_id", "(monthly_byte_limit = 0)", false),
				migrationFp2Table("network_client_data_usage"),
				snMainnetMigrationColumns("network_client_data_usage",
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "period_start", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "used_byte_count", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_client_data_usage", "PRIMARY KEY (client_id, period_start)"),
				migrationFp2Index("network_client_data_usage", "network_client_data_usage_period_start", "period_start", "", false),
				migrationFp2Table("network_client_data_usage_drain"),
				snMainnetMigrationColumns("network_client_data_usage_drain",
					snMainnetMigrationColumn{name: "block_number", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "shard", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "drain_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_client_data_usage_drain", "PRIMARY KEY (block_number, shard)"),
				migrationFp2Index("network_client_data_usage_drain", "network_client_data_usage_drain_drain_time", "drain_time", "", false),
				migrationFp2Table("network_client_data_usage_rollup"),
				snMainnetMigrationColumns("network_client_data_usage_rollup",
					snMainnetMigrationColumn{name: "singleton_id", kind: "smallint", notNull: true},
					snMainnetMigrationColumn{name: "max_drained_block", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_client_data_usage_rollup", "PRIMARY KEY (singleton_id)")),
			migrationCurrentSuffix(799, "services contact-sales lead storage",
				migrationFp2Table("services_lead"),
				snMainnetMigrationColumns("services_lead",
					snMainnetMigrationColumn{name: "lead_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "name", kind: "character varying(256)", notNull: true},
					snMainnetMigrationColumn{name: "email", kind: "character varying(256)", notNull: true},
					snMainnetMigrationColumn{name: "company", kind: "character varying(256)", notNull: true},
					snMainnetMigrationColumn{name: "monthly_active_users", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "monthly_data_budget_byte_count", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "message", kind: "text", notNull: true},
					snMainnetMigrationColumn{name: "notify_time", kind: "timestamp without time zone"}),
				snMainnetMigrationConstraints("services_lead", "PRIMARY KEY (lead_id)"),
				migrationFp2Index("services_lead", "services_lead_create_time", "create_time", "", false)),
			migrationCurrentSuffix(800, "per-client ACL group storage",
				migrationFp2Table("network_client_acl_group"),
				snMainnetMigrationColumns("network_client_acl_group",
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "acl_group", kind: "character varying(32)", notNull: true},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_client_acl_group", "PRIMARY KEY (client_id)"),
				migrationFp2Index("network_client_acl_group", "network_client_acl_group_network_id", "network_id, client_id", "", false)),
			migrationCurrentSuffix(801, "network Embed enablement storage",
				migrationFp2Table("network_embed"),
				snMainnetMigrationColumns("network_embed",
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "enable_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_embed", "PRIMARY KEY (network_id)")),
			migrationCurrentSuffix(802, "network Embed retained disable timestamp",
				snMainnetMigrationColumns("network_embed",
					snMainnetMigrationColumn{name: "disable_time", kind: "timestamp without time zone"})),
			migrationCurrentSuffix(803, "retained contract close source identity and exact owner assignment", contractCloseOwnerArtifactQueries()[0]),
			migrationCurrentSuffix(804, "escrow-free source close due index", contractCloseOwnerArtifactQueries()[1]),
			migrationCurrentSuffix(805, "unresolved contract close owner registration index", contractCloseOwnerArtifactQueries()[2]),
			migrationCurrentSuffix(806, "session associations and durable operation custody",
				snMainnetMigrationColumns("network_client",
					snMainnetMigrationColumn{name: "session_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "session_create_time", kind: "timestamp without time zone"}),
				snMainnetMigrationColumns("auth_code", snMainnetMigrationColumn{name: "origin_session_id", kind: "uuid"}),
				migrationFp2Table("network_session_operation"),
				snMainnetMigrationColumns("network_session_operation",
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "operation_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "action", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "fingerprint", kind: "character varying(64)", notNull: true},
					snMainnetMigrationColumn{name: "actor", kind: "jsonb", notNull: true},
					snMainnetMigrationColumn{name: "credential_epoch", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "target_session_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "kept_session_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "status", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "result", kind: "jsonb"},
					snMainnetMigrationColumn{name: "target_session_ids", kind: "jsonb", notNull: true, defaultExpression: "'[]'::jsonb"},
					snMainnetMigrationColumn{name: "quota_reserved", kind: "boolean", notNull: true, defaultExpression: "true"},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "retain_until", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_session_operation", "PRIMARY KEY (network_id, operation_id)"),
				migrationFp2Index("network_session_operation", "network_session_operation_recovery", "update_time, network_id, operation_id", "((status)::text = ANY ((ARRAY['prepared'::character varying, 'enforced'::character varying])::text[]))", false),
				migrationFp2Index("network_session_operation", "network_session_operation_quota", "network_id, action, create_time", "quota_reserved", false),
				migrationFp2Table("auth_code_redemption"),
				snMainnetMigrationColumns("auth_code_redemption",
					snMainnetMigrationColumn{name: "code_sha256", kind: "character varying(64)", notNull: true},
					snMainnetMigrationColumn{name: "request_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "fingerprint", kind: "character varying(64)", notNull: true},
					snMainnetMigrationColumn{name: "credential", kind: "jsonb", notNull: true},
					snMainnetMigrationColumn{name: "status", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "result", kind: "jsonb"},
					snMainnetMigrationColumn{name: "retain_until", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("auth_code_redemption", "PRIMARY KEY (code_sha256, request_id)", "UNIQUE (request_id)"),
				migrationFp2Index("auth_code_redemption", "auth_code_redemption_retention", "retain_until", "", false),
				migrationFp2Table("network_session_index_outbox"),
				snMainnetMigrationColumns("network_session_index_outbox",
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "revision", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "next_review_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_session_index_outbox", "PRIMARY KEY (network_id)")),
			migrationCurrentSuffix(807, "active client session lookup index",
				migrationFp2Index("network_client", "network_client_session_active", "network_id, session_id, client_id", "(active AND (session_id IS NOT NULL))", false)),
			migrationCurrentSuffix(808, "active auth-code origin session index",
				migrationFp2Index("auth_code", "auth_code_origin_session", "network_id, origin_session_id", "(active AND (origin_session_id IS NOT NULL))", false)),
			migrationCurrentSuffix(809, "normalized task-function due-order polling index",
				migrationFp2Index("pending_task", "pending_task_function_poll_order",
					"regexp_replace((function_name)::text, '/v[0-9]+'::text, ''::text, 'g'::text), available_block, run_priority DESC, run_max_time_seconds DESC, task_id", "", false)),
			migrationCurrentSuffix(810, "closed-day audit lookup for contracts without an outcome",
				migrationFp2Index("transfer_contract", "transfer_contract_audit_closed_null_day",
					"close_time, contract_id", "((outcome IS NULL) AND (close_time IS NOT NULL))", false)),
			migrationCurrentSuffix(811, "recurring transfer-grant task receipts",
				migrationFp2Table("transfer_balance_grant_run"),
				snMainnetMigrationColumns("transfer_balance_grant_run",
					snMainnetMigrationColumn{name: "run_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "grant_kind", kind: "character varying(32)", notNull: true},
					snMainnetMigrationColumn{name: "start_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "end_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("transfer_balance_grant_run", "PRIMARY KEY (run_id, grant_kind)")),
			migrationCurrentSuffix(812, "deadline closure preserves retained usage evidence", contractDeadlineUsageGuardArtifactQuery()),
			migrationCurrentSuffix(813, "conservative legacy close checkpoints",
				snMainnetMigrationColumns("contract_close",
					snMainnetMigrationColumn{name: "legacy_checkpoint_byte_count", kind: "bigint"},
					snMainnetMigrationColumn{name: "identified_checkpoint_byte_count", kind: "bigint"})),
			// Presence of the published payout planning schema. The positional row
			// protocol needs one contract per version before later versions can be read.
			migrationCurrentSuffix(814, "durable payout plan assignment and sweep owner guard",
				migrationFp2Table("payment_plan_assignment"),
				migrationFp2Table("payment_plan_sweep"),
				migrationFp2Index("payment_plan_assignment", "payment_plan_assignment_pending", "(true)", "(complete_time IS NULL)", true),
				paymentPlanSweepOwnerGuardArtifactQuery()),
			migrationCurrentSuffix(815, "committed payout reliability windows",
				migrationFp2Table("payment_plan_reliability_window"),
				migrationFp2Table("payment_plan_reliability_partial")),
			migrationCurrentSuffix(816, "unread sweep destination index removed",
				migrationIndexRemoved("transfer_escrow_sweep", "transfer_escrow_sweep_destination_id_sweep_time")),
			migrationCurrentSuffix(817, "legacy open pair index removed",
				migrationIndexRemoved("transfer_contract", "transfer_contract_pair_open_create_time")),
			migrationCurrentSuffix(818, "legacy open destination index removed",
				migrationIndexRemoved("transfer_contract", "transfer_contract_open_destination_partial")),
			migrationCurrentSuffix(819, "unread task reschedule error index removed",
				migrationIndexRemoved("pending_task", "pending_task_has_reschedule_error")),
			migrationCurrentSuffix(820, "open connection handler index",
				migrationFp2Index("network_client_connection", "network_client_connection_connected_handler_id", "handler_id", "connected", false)),
			migrationCurrentSuffix(821, "settlement v2 ledger records and vault2 mirror",
				migrationFp2Table("st_ledger_v2_epoch_rows"),
				snMainnetMigrationColumns("st_ledger_v2_epoch_rows",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "no_id", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "provider_chunks", kind: "text[]"},
					snMainnetMigrationColumn{name: "declared_by", kind: "character varying(256)"},
					snMainnetMigrationColumn{name: "rebuild_requested_by", kind: "character varying(256)"},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("st_ledger_v2_epoch_rows",
					"PRIMARY KEY (deployment_key, no_id, epoch)",
					"CHECK ((no_id > 0))",
					"CHECK ((epoch > 0))",
					"CHECK (((provider_chunks IS NULL) <> (declared_by IS NULL)))"),
				migrationFp2Table("st_ledger_v2_account"),
				snMainnetMigrationColumns("st_ledger_v2_account",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "no_id", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "account_index", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "coldkey", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "root_index", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("st_ledger_v2_account",
					"PRIMARY KEY (deployment_key, no_id, account_index)",
					"UNIQUE (deployment_key, no_id, coldkey)",
					"CHECK ((no_id > 0))",
					"CHECK ((account_index >= 0))",
					"CHECK ((octet_length(coldkey) = 32))",
					"CHECK ((root_index >= 0))"),
				migrationFp2Index("st_ledger_v2_account", "st_ledger_v2_account_coldkey", "deployment_key, coldkey", "", false),
				migrationFp2Table("st_ledger_v2_funding"),
				snMainnetMigrationColumns("st_ledger_v2_funding",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "no_id", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "funded_through", kind: "numeric(78,0)", notNull: true},
					snMainnetMigrationColumn{name: "observed", kind: "numeric(78,0)", notNull: true},
					snMainnetMigrationColumn{name: "amount", kind: "numeric(78,0)", notNull: true},
					snMainnetMigrationColumn{name: "deferred", kind: "boolean", notNull: true},
					snMainnetMigrationColumn{name: "block_number", kind: "bigint", notNull: true}),
				snMainnetMigrationConstraints("st_ledger_v2_funding", "PRIMARY KEY (deployment_key, no_id, epoch)"),
				migrationFp2Table("st_ledger_v2_root"),
				snMainnetMigrationColumns("st_ledger_v2_root",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "no_id", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "seq", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "root", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "total", kind: "numeric(78,0)", notNull: true},
					snMainnetMigrationColumn{name: "leaf_count", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "ledger_hash", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "commit_block", kind: "bigint"},
					snMainnetMigrationColumn{name: "status", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "status_block", kind: "bigint"},
					snMainnetMigrationColumn{name: "root_index", kind: "bigint"},
					snMainnetMigrationColumn{name: "recorded_time", kind: "timestamp without time zone"}),
				snMainnetMigrationConstraints("st_ledger_v2_root",
					"PRIMARY KEY (deployment_key, no_id, seq)",
					"UNIQUE (deployment_key, no_id, root_index)",
					"CHECK ((seq > 0))",
					"CHECK ((octet_length(root) = 32))",
					"CHECK ((octet_length(ledger_hash) = 32))",
					"CHECK (((status)::text = ANY ((ARRAY['pending'::character varying, 'finalized'::character varying, 'replaced'::character varying, 'deleted'::character varying])::text[])))",
					"CHECK ((((status)::text = 'finalized'::text) = (root_index IS NOT NULL)))",
					"CHECK (((recorded_time IS NULL) OR ((status)::text = 'finalized'::text)))"),
				migrationFp2Index("st_ledger_v2_root", "st_ledger_v2_root_status", "deployment_key, no_id, status, seq", "", false),
				migrationFp2Table("st_ledger_v2_demand"),
				snMainnetMigrationColumns("st_ledger_v2_demand",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "no_id", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "seq", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "root_index", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "account_index", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "demander", kind: "character varying(42)", notNull: true},
					snMainnetMigrationColumn{name: "demand_block", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "answerer", kind: "character varying(42)"},
					snMainnetMigrationColumn{name: "answer_block", kind: "bigint"}),
				snMainnetMigrationConstraints("st_ledger_v2_demand", "PRIMARY KEY (deployment_key, no_id, seq, root_index, account_index)"),
				migrationFp2Index("st_ledger_v2_demand", "st_ledger_v2_demand_open", "deployment_key, no_id, seq", "(answer_block IS NULL)", false),
				migrationFp2Table("st_ledger_v2_amount"),
				snMainnetMigrationColumns("st_ledger_v2_amount",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "no_id", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "coldkey", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "amount", kind: "numeric(78,0)", notNull: true},
					snMainnetMigrationColumn{name: "root_index", kind: "bigint", notNull: true}),
				snMainnetMigrationConstraints("st_ledger_v2_amount",
					"PRIMARY KEY (deployment_key, no_id, epoch, coldkey)",
					"CHECK ((octet_length(coldkey) = 32))",
					"CHECK ((amount > (0)::numeric))"),
				migrationFp2Index("st_ledger_v2_amount", "st_ledger_v2_amount_coldkey", "deployment_key, coldkey, epoch", "", false)),
			migrationCurrentSuffix(822, "settlement v2 verified consent chains and FleetBound scan",
				migrationFp2Table("st_verified_wallet_consent"),
				snMainnetMigrationColumns("st_verified_wallet_consent",
					snMainnetMigrationColumn{name: "scope_hash", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "kind", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "owner", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "generation", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "original_hash", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "from_epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "through_epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "wallet", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "consent_head_hash", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "consent_generation", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "prospective_signer", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "prospective_block", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "prospective_epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "expires_at", kind: "bigint", notNull: true}),
				snMainnetMigrationConstraints("st_verified_wallet_consent",
					"PRIMARY KEY (scope_hash, kind, owner, generation)",
					"CHECK ((octet_length(scope_hash) = 32))",
					"CHECK (((kind)::text = ANY ((ARRAY['provider'::character varying, 'network'::character varying, 'delegation'::character varying, 'hotkey'::character varying])::text[])))",
					"CHECK ((octet_length(owner) = ANY (ARRAY[16, 32])))",
					"CHECK (((generation >= 1) AND (generation <= 4096)))",
					"CHECK ((octet_length(original_hash) = 32))",
					"CHECK ((octet_length(wallet) = 32))",
					"CHECK ((octet_length(network_id) = 16))",
					"CHECK ((octet_length(consent_head_hash) = 32))",
					"CHECK ((octet_length(prospective_signer) = 20))"),
				migrationFp2Table("st_fleet_bound_sync"),
				snMainnetMigrationColumns("st_fleet_bound_sync",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "next_block", kind: "bigint", notNull: true}),
				snMainnetMigrationConstraints("st_fleet_bound_sync", "PRIMARY KEY (deployment_key)")),
			migrationCurrentSuffix(823, "App Store transaction price and currency",
				snMainnetMigrationColumns("apple_subscription_transaction",
					snMainnetMigrationColumn{name: "price_milliunits", kind: "bigint"},
					snMainnetMigrationColumn{name: "currency", kind: "character varying(3)"})),
			// 824 and 825 retire composite artifacts (776, 767-769) that pinned the
			// dropped index, so each republishes the rest of that custody with the
			// index required absent instead. The session journal's partition
			// preparation replaces the append body and the receipt key's custody and
			// republishes the rest (providerWorkSessionPartitionCustodyPredicates).
			migrationCurrentSuffix(824, "provider session custody without the unread transaction index",
				providerWorkSessionCustodyPredicates(
					migrationIndexRemoved("provider_work_session_event", "provider_work_session_event_transaction"))...).removedAt(server.ProviderWorkSessionPartitionMigrationVersion()),
			// 857 replaces the evidence guard body and republishes the rest.
			migrationCurrentSuffix(825, "close evidence custody without the duplicate contract index",
				contractCloseEvidenceChainWithoutContractIndexArtifactQuery()).removedAt(857),
			migrationCurrentSuffix(826, "unread completed waiting probe index removed",
				migrationIndexRemoved("provider_egress_probe_cycle", "provider_probe_cycle_completed_waiting")),
			migrationCurrentSuffix(827, "unread slot completed waiting probe index removed",
				migrationIndexRemoved("provider_egress_probe_cycle", "provider_probe_cycle_slot_completed_waiting")),
			migrationCurrentSuffix(828, "connection tables keep emptied pages",
				migrationVacuumTruncateOff("network_client_connection"),
				migrationVacuumTruncateOff("network_client_handler")),
			migrationCurrentSuffix(829, "device network index",
				migrationFp2Index("device", "device_network_id", "network_id", "", false)),
			migrationCurrentSuffix(830, "device-leading audit device event index", auditDeviceEventDeviceIndexArtifactQuery),
			migrationCurrentSuffix(831, "time-leading audit device stats index removed",
				migrationIndexRemoved("audit_device_event", "audit_device_event_stats_device_id")),
			migrationCurrentSuffix(832, "settlement v2 activation record",
				migrationFp2Table("st_ledger_v2_activation"),
				snMainnetMigrationColumns("st_ledger_v2_activation",
					snMainnetMigrationColumn{name: "deployment_key", kind: "character varying(96)", notNull: true},
					snMainnetMigrationColumn{name: "no_id", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "first_epoch", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "vault_v2_address", kind: "character varying(42)", notNull: true},
					snMainnetMigrationColumn{name: "settlement_v2_address", kind: "character varying(42)", notNull: true},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("st_ledger_v2_activation",
					"PRIMARY KEY (deployment_key)",
					"CHECK ((no_id > 0))",
					"CHECK ((first_epoch > 0))")),
			migrationCurrentSuffix(833, "lag.dev guest networks, tracks, tickets and results",
				migrationFp2Table("lag_guest"),
				snMainnetMigrationColumns("lag_guest",
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "user_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "created_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "expires_at", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("lag_guest", "PRIMARY KEY (network_id)"),
				migrationFp2Index("lag_guest", "lag_guest_expires_at", "expires_at, network_id", "", false),
				migrationFp2Table("lag_track"),
				snMainnetMigrationColumns("lag_track",
					snMainnetMigrationColumn{name: "track_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "started_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "reissue_count", kind: "integer", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "client_asn", kind: "bigint"},
					snMainnetMigrationColumn{name: "client_asn_org", kind: "character varying(256)"},
					snMainnetMigrationColumn{name: "client_country_code", kind: "character varying(2)"},
					snMainnetMigrationColumn{name: "client_region", kind: "character varying(256)"},
					snMainnetMigrationColumn{name: "client_city", kind: "character varying(256)"},
					snMainnetMigrationColumn{name: "client_latitude", kind: "double precision"},
					snMainnetMigrationColumn{name: "client_longitude", kind: "double precision"},
					snMainnetMigrationColumn{name: "automated", kind: "boolean", notNull: true, defaultExpression: "false"},
					snMainnetMigrationColumn{name: "automated_reason", kind: "character varying(32)"},
					snMainnetMigrationColumn{name: "source", kind: "character varying(8)", notNull: true, defaultExpression: "'web'::character varying"}),
				snMainnetMigrationConstraints("lag_track", "PRIMARY KEY (track_id)"),
				migrationFp2Index("lag_track", "lag_track_started_at", "started_at, track_id", "", false),
				migrationFp2Table("lag_ticket"),
				snMainnetMigrationColumns("lag_ticket",
					snMainnetMigrationColumn{name: "ticket_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "track_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "position", kind: "smallint", notNull: true},
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "issued_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "expires_at", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("lag_ticket", "PRIMARY KEY (ticket_id)"),
				migrationFp2Index("lag_ticket", "lag_ticket_track_id_position", `track_id, "position"`, "", false),
				migrationFp2Index("lag_ticket", "lag_ticket_issued_at", "issued_at, ticket_id", "", false),
				migrationFp2Table("lag_result"),
				snMainnetMigrationColumns("lag_result",
					snMainnetMigrationColumn{name: "lag_result_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "track_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "track_position", kind: "smallint", notNull: true},
					snMainnetMigrationColumn{name: "ticket_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "extender_ip_family", kind: "smallint", notNull: true},
					snMainnetMigrationColumn{name: "session_start_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "window_start_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "ping_offset_ms", kind: "integer[]", notNull: true},
					snMainnetMigrationColumn{name: "ping_micros", kind: "integer[]", notNull: true},
					snMainnetMigrationColumn{name: "download_start_ms", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "download_ms", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "upload_start_ms", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "upload_ms", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "interval_ms", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "download_received_bytes", kind: "bigint[]", notNull: true},
					snMainnetMigrationColumn{name: "download_sent_bytes", kind: "bigint[]", notNull: true},
					snMainnetMigrationColumn{name: "upload_bytes", kind: "bigint[]", notNull: true},
					snMainnetMigrationColumn{name: "download_streams", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "upload_streams", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "upload_verified", kind: "boolean", notNull: true},
					snMainnetMigrationColumn{name: "end_reason", kind: "character varying(32)", notNull: true},
					snMainnetMigrationColumn{name: "own_load_latency_p50_ms", kind: "real"},
					snMainnetMigrationColumn{name: "own_load_latency_p95_ms", kind: "real"},
					snMainnetMigrationColumn{name: "outside_load_latency_p50_ms", kind: "real"},
					snMainnetMigrationColumn{name: "outside_load_latency_p95_ms", kind: "real"},
					snMainnetMigrationColumn{name: "download_p50_mbps", kind: "real"},
					snMainnetMigrationColumn{name: "download_p95_mbps", kind: "real"},
					snMainnetMigrationColumn{name: "upload_p50_mbps", kind: "real"},
					snMainnetMigrationColumn{name: "upload_p95_mbps", kind: "real"},
					snMainnetMigrationColumn{name: "lost_count", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "created_at", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("lag_result", "PRIMARY KEY (lag_result_id)", "UNIQUE (ticket_id)"),
				migrationFp2Index("lag_result", "lag_result_track_id_position", "track_id, track_position", "", false),
				migrationFp2Index("lag_result", "lag_result_created_at", "created_at, lag_result_id", "", false)),
			migrationCurrentSuffix(834, "lag.dev measurement certificates",
				snMainnetMigrationColumns("network_extender",
					snMainnetMigrationColumn{name: "measurement_ever_issued", kind: "boolean", notNull: true, defaultExpression: "false"},
					snMainnetMigrationColumn{name: "measurement_exposure_accepted", kind: "boolean", notNull: true, defaultExpression: "false"}),
				snMainnetMigrationConstraints("network_extender",
					"CHECK (((NOT measurement_ever_issued) OR measurement_exposure_accepted OR ((directory_tier = 0) AND (canary_channel IS NULL))))"),
				migrationFp2Table("network_extender_measurement"),
				snMainnetMigrationColumns("network_extender_measurement",
					snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "csr", kind: "bytea"},
					snMainnetMigrationColumn{name: "public_key", kind: "bytea"},
					snMainnetMigrationColumn{name: "names", kind: "character varying", notNull: true, defaultExpression: "''::character varying"},
					snMainnetMigrationColumn{name: "state", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "reason", kind: "character varying", notNull: true, defaultExpression: "''::character varying"},
					snMainnetMigrationColumn{name: "request_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "pending_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "retry_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "failure_count", kind: "integer", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("network_extender_measurement", "PRIMARY KEY (extender_id)"),
				migrationFp2Index("network_extender_measurement", "network_extender_measurement_pending_time", "pending_time, extender_id", "((state)::text = 'pending'::text)", false),
				migrationFp2Table("network_extender_measurement_cert"),
				snMainnetMigrationColumns("network_extender_measurement_cert",
					snMainnetMigrationColumn{name: "cert_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "extender_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "names", kind: "character varying", notNull: true},
					snMainnetMigrationColumn{name: "csr", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "public_key", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "chain_pem", kind: "text", notNull: true},
					snMainnetMigrationColumn{name: "serial_hex", kind: "character varying", notNull: true},
					snMainnetMigrationColumn{name: "not_before", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "not_after", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "issue_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "cap_counted", kind: "boolean", notNull: true},
					snMainnetMigrationColumn{name: "renew_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "renew_failure_count", kind: "integer", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "renewed_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "withdraw_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "withdraw_reason", kind: "character varying", notNull: true, defaultExpression: "''::character varying"},
					snMainnetMigrationColumn{name: "revoke_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "revoke_retry_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "revoke_failure_count", kind: "integer", notNull: true, defaultExpression: "0"}),
				snMainnetMigrationConstraints("network_extender_measurement_cert", "PRIMARY KEY (cert_id)"),
				migrationFp2Index("network_extender_measurement_cert", "network_extender_measurement_cert_extender_id_issue_time", "extender_id, issue_time", "", false),
				migrationFp2Index("network_extender_measurement_cert", "network_extender_measurement_cert_names_not_after", "names, not_after", "", false),
				migrationFp2Index("network_extender_measurement_cert", "network_extender_measurement_cert_counted_issue_time", "issue_time", "cap_counted", false),
				migrationFp2Index("network_extender_measurement_cert", "network_extender_measurement_cert_live_not_after", "not_after", "(withdraw_time IS NULL)", false),
				migrationFp2Index("network_extender_measurement_cert", "network_extender_measurement_cert_withdrawn_unrevoked", "withdraw_time", "((withdraw_time IS NOT NULL) AND (revoke_time IS NULL))", false)),
			migrationCurrentSuffix(835, "lag.dev measurement certificate publish time",
				snMainnetMigrationColumns("network_extender_measurement_cert",
					snMainnetMigrationColumn{name: "publish_time", kind: "timestamp without time zone"})),
			migrationCurrentSuffix(836, "fp2 modern provider evidence",
				migrationFp2Table("provider_modern_evidence"),
				snMainnetMigrationColumns("provider_modern_evidence",
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "post_quantum", kind: "boolean", notNull: true},
					snMainnetMigrationColumn{name: "key_exchange", kind: "character varying(64)", notNull: true, defaultExpression: "''::character varying"},
					snMainnetMigrationColumn{name: "window_resizable", kind: "boolean", notNull: true},
					snMainnetMigrationColumn{name: "max_receive_window_byte_count", kind: "bigint", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "measured_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "first_measured_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "run_count", kind: "integer", notNull: true, defaultExpression: "1"}),
				snMainnetMigrationConstraints("provider_modern_evidence", "PRIMARY KEY (client_id)")),
			migrationCurrentSuffix(arindbCanaryRollupMigrationVersion, "dual ARIN database canary rollup slots",
				migrationArindbCanaryRollupArtifacts()...),
			migrationCurrentSuffix(arindbCanaryLocationMigrationVersion, "dual ARIN database canary connection slots and old-slot write guard",
				migrationArindbCanaryLocationArtifacts()...),
			migrationCurrentSuffix(839, "lag.dev measurement certificate deliver time",
				snMainnetMigrationColumns("network_extender_measurement_cert",
					snMainnetMigrationColumn{name: "deliver_time", kind: "timestamp without time zone"})),
			migrationCurrentSuffix(840, "retained original registration session authority",
				snMainnetMigrationColumns("network_client_registration",
					snMainnetMigrationColumn{name: "session_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "session_create_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "session_accept_until", kind: "timestamp without time zone"})),
			migrationCurrentSuffix(841, "retained original verification seed window",
				snMainnetMigrationColumns("verify_original_transition",
					snMainnetMigrationColumn{name: "head_window", kind: "character varying(32)"})),
			migrationCurrentSuffix(842, "sealed competition evaluation and append-only automation custody", competitionMigration842ArtifactQuery()),
			migrationCurrentSuffix(843, "independent competition holds and immutable integrity incidents", competitionMigration843ArtifactQuery()),
			migrationCurrentSuffix(844, "competition source authority and atomic outbox custody", competitionMigration844ArtifactQuery()),
			migrationCurrentSuffix(845, "competition source abandonment and committed review custody", competitionMigration845ArtifactQuery()),
			migrationCurrentSuffix(846, "competition prospective round identity and readiness binding", competitionMigration846ArtifactQuery()).removedAt(server.CompetitionIntakeFirstMigrationVersion()),
			migrationCurrentSuffix(847, "isolated automation staging and current lifecycle guards", competitionMigration847ArtifactQuery()),
			migrationCurrentSuffix(848, "network-leading account feedback time index", competitionMigration848ArtifactQuery()),
			migrationCurrentSuffix(849, "wallet authentication key by user and chain",
				migrationFp2Table("network_user_auth_wallet"),
				snMainnetMigrationColumns("network_user_auth_wallet",
					snMainnetMigrationColumn{name: "user_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "blockchain", kind: "character varying(32)", notNull: true}),
				`EXISTS (SELECT 1 FROM pg_constraint k JOIN pg_index i ON i.indexrelid=k.conindid
 WHERE k.conrelid=to_regclass('public.network_user_auth_wallet')
 AND k.conname='network_user_auth_wallet_pkey' AND k.contype='p'
 AND k.convalidated AND NOT k.condeferrable AND NOT k.condeferred
 AND pg_get_constraintdef(k.oid)='PRIMARY KEY (user_id, blockchain)'
 AND i.indrelid=k.conrelid AND i.indisprimary AND i.indisunique AND i.indimmediate
 AND i.indisvalid AND i.indisready
 AND pg_get_indexdef(i.indexrelid)='CREATE UNIQUE INDEX network_user_auth_wallet_pkey ON public.network_user_auth_wallet USING btree (user_id, blockchain)'
 AND i.indexprs IS NULL AND i.indpred IS NULL)`),
			// 855 replaces the source authorization and round insert bodies and
			// republishes both custodies.
			migrationCurrentSuffix(850, "staging source graph of ten repositories", competitionMigration850ArtifactQuery()).removedAt(855),
			migrationCurrentSuffix(851, "exact competition runtime-blob capability guard", competitionMigration851ArtifactQuery()).removedAt(855),
			migrationCurrentSuffix(852, "device last-connected app version columns",
				snMainnetMigrationColumns("device",
					snMainnetMigrationColumn{name: "client_version", kind: "character varying(64)"},
					snMainnetMigrationColumn{name: "client_version_time", kind: "timestamp without time zone"})),
			migrationCurrentSuffix(853, "crypto payment rail tables, keys, indexes and nullable network intent",
				migrationFp2Table("crypto_payment_intent"),
				snMainnetMigrationColumns("crypto_payment_intent",
					snMainnetMigrationColumn{name: "intent_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "status_token_hash", kind: "bytea", notNull: true},
					snMainnetMigrationColumn{name: "extra_status_token_hashes", kind: "bytea[]", notNull: true, defaultExpression: "'{}'::bytea[]"},
					snMainnetMigrationColumn{name: "asset", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "delivery", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "item", kind: "character varying(32)", notNull: true},
					snMainnetMigrationColumn{name: "tier", kind: "character varying(32)"},
					snMainnetMigrationColumn{name: "offer_applied", kind: "boolean", notNull: true, defaultExpression: "false"},
					snMainnetMigrationColumn{name: "price_usd_nano_cents", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "regular_price_usd_nano_cents", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "email", kind: "character varying(256)"},
					snMainnetMigrationColumn{name: "address", kind: "text", notNull: true},
					snMainnetMigrationColumn{name: "address_index", kind: "bigint"},
					snMainnetMigrationColumn{name: "solana_reference", kind: "text"},
					snMainnetMigrationColumn{name: "amount_atomic", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "rate_usd", kind: "double precision", notNull: true},
					snMainnetMigrationColumn{name: "rate_sources", kind: "jsonb"},
					snMainnetMigrationColumn{name: "quoted_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "expires_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true, defaultExpression: "now()"},
					snMainnetMigrationColumn{name: "credited_at", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "credited_usd_nano_cents", kind: "bigint"},
					snMainnetMigrationColumn{name: "balance_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "balance_code_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "voided_at", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "refunded_at", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "credit_failure_count", kind: "integer", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "unlinked_at", kind: "timestamp without time zone"}),
				snMainnetMigrationConstraints("crypto_payment_intent", "PRIMARY KEY (intent_id)"),
				migrationFp2Table("crypto_payment_quote"),
				snMainnetMigrationColumns("crypto_payment_quote",
					snMainnetMigrationColumn{name: "intent_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "quoted_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "amount_atomic", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "rate_usd", kind: "double precision", notNull: true},
					snMainnetMigrationColumn{name: "rate_sources", kind: "jsonb"},
					snMainnetMigrationColumn{name: "expires_at", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("crypto_payment_quote", "PRIMARY KEY (intent_id, quoted_at)"),
				migrationFp2Table("crypto_payment_receipt"),
				snMainnetMigrationColumns("crypto_payment_receipt",
					snMainnetMigrationColumn{name: "asset", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "tx_id", kind: "character varying(128)", notNull: true},
					snMainnetMigrationColumn{name: "output_key", kind: "character varying(64)", notNull: true},
					snMainnetMigrationColumn{name: "intent_id", kind: "uuid"},
					snMainnetMigrationColumn{name: "address", kind: "text"},
					snMainnetMigrationColumn{name: "address_index", kind: "bigint"},
					snMainnetMigrationColumn{name: "pool", kind: "character varying(32)"},
					snMainnetMigrationColumn{name: "amount_atomic", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "block_height", kind: "bigint"},
					snMainnetMigrationColumn{name: "confirmations", kind: "integer", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "first_seen_at", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "first_seen_height", kind: "bigint"},
					snMainnetMigrationColumn{name: "first_seen_rate_usd", kind: "double precision"},
					snMainnetMigrationColumn{name: "confirmed_at", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "final_at", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "usd_value_nano_cents", kind: "bigint"},
					snMainnetMigrationColumn{name: "state", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "review_reason", kind: "character varying(32)"},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true, defaultExpression: "now()"}),
				snMainnetMigrationConstraints("crypto_payment_receipt", "PRIMARY KEY (asset, tx_id, output_key)"),
				migrationFp2Table("crypto_payment_address"),
				snMainnetMigrationColumns("crypto_payment_address",
					snMainnetMigrationColumn{name: "asset", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "address_index", kind: "bigint", notNull: true},
					snMainnetMigrationColumn{name: "address", kind: "text", notNull: true},
					snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true, defaultExpression: "now()"},
					snMainnetMigrationColumn{name: "allocated_at", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "intent_id", kind: "uuid"}),
				snMainnetMigrationConstraints("crypto_payment_address", "PRIMARY KEY (asset, address_index)", "UNIQUE (asset, address)"),
				migrationFp2Table("crypto_scan_cursor"),
				snMainnetMigrationColumns("crypto_scan_cursor",
					snMainnetMigrationColumn{name: "asset", kind: "character varying(16)", notNull: true},
					snMainnetMigrationColumn{name: "height", kind: "bigint", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "block_hash", kind: "text"},
					snMainnetMigrationColumn{name: "wallet_height", kind: "bigint"},
					snMainnetMigrationColumn{name: "node_height", kind: "bigint"},
					snMainnetMigrationColumn{name: "network_height", kind: "bigint"},
					snMainnetMigrationColumn{name: "last_success_at", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "last_error", kind: "text"},
					snMainnetMigrationColumn{name: "update_time", kind: "timestamp without time zone", notNull: true, defaultExpression: "now()"}),
				snMainnetMigrationConstraints("crypto_scan_cursor", "PRIMARY KEY (asset)"),
				migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_address", "asset, address", "(solana_reference IS NULL)", true),
				migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_solana_reference", "solana_reference", "(solana_reference IS NOT NULL)", true),
				migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_open", "network_id, asset, item, expires_at", "(credited_at IS NULL)", false),
				migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_asset_open", "asset, expires_at", "(credited_at IS NULL)", false),
				migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_unlink", "credited_at", "((credited_at IS NOT NULL) AND (unlinked_at IS NULL))", false),
				migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_unlink_uncredited", "create_time", "((credited_at IS NULL) AND (unlinked_at IS NULL))", false),
				migrationFp2Index("crypto_payment_intent", "crypto_payment_intent_address_index", "asset, address_index", "(address_index IS NOT NULL)", true),
				migrationFp2Index("crypto_payment_receipt", "crypto_payment_receipt_intent", "intent_id", "", false),
				migrationFp2Index("crypto_payment_receipt", "crypto_payment_receipt_open", "asset, state", "((state)::text = ANY ((ARRAY['seen'::character varying, 'confirmed'::character varying, 'review'::character varying])::text[]))", false),
				migrationFp2Index("crypto_payment_receipt", "crypto_payment_receipt_block_height", "asset, block_height", "", false),
				migrationFp2Index("crypto_payment_address", "crypto_payment_address_free", "asset, address_index", "(allocated_at IS NULL)", false),
				snMainnetMigrationColumns("solana_payment_intent",
					snMainnetMigrationColumn{name: "network_id", kind: "uuid"})),
			migrationCurrentSuffix(854, "optional client-key history registration copy",
				snMainnetMigrationColumns("st_client_key_history",
					snMainnetMigrationColumn{name: "registration", kind: "bytea"})),
			// v858 and v859 replace guard bodies this pins; they republish the set
			migrationCurrentSuffix(855, "elected-winner review and successor source guards", competitionMigration855ArtifactQuery()).removedAt(858),
			migrationCurrentSuffix(856, "contract id floor", contractIdFloorArtifactQuery()),
			// the move guard replaces the evidence guard body and republishes the rest
			migrationCurrentSuffix(857, "close evidence custody with age-bounded retention deletes",
				contractCloseEvidenceRetentionArtifactQuery()).removedAt(contractCloseEvidenceMoveGuardMigrationVersion),
			migrationCurrentSuffix(858, "production and staging source authorization of the ten live repositories", competitionMigration858ArtifactQuery()).removedAt(859),
			migrationCurrentSuffix(859, "scheduled round opening bound to its intent", competitionMigration859ArtifactQuery()).removedAt(891),
			migrationCurrentSuffix(860, "raw table and index bloat measurements", dbBloatMeasurementArtifactQuery),
			// the horizon guard replaces the guard body and republishes the rest
			migrationCurrentSuffix(contractCloseEvidenceMoveGuardMigrationVersion, "close evidence custody with moves into its partitions",
				contractCloseEvidenceMoveArtifactQuery()).removedAt(contractCloseEvidenceHorizonGuardMigrationVersion),
		},
		providerUsageArchivePartitionContracts(),
		[]snMainnetMigrationContract{
			retiredChildNetworkClientIndexMigrationContract(),
			clientKeyHistoryRetentionMigrationContract(),
			migrationCurrentSuffix(server.TaskHeartbeatFillfactorMigrationVersion(), "task queue pages keep room for heartbeat versions",
				pendingTaskFillfactorArtifactQuery),
			// the horizon drop guard replaces the drop guard body and republishes
			// the rest
			migrationCurrentSuffix(server.ProviderWorkSessionPartitionMigrationVersion(), "provider session custody on either layout of the weekly journal",
				providerWorkSessionPartitionCustodyPredicates()...).removedAt(server.ProviderWorkSessionEventHorizonDropGuardMigrationVersion()),
		},
		finishedTaskPartitionContracts(),
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathUserAuthAttemptDrop), "legacy auth attempt table dropped",
				migrationTableRemoved("user_auth_attempt")),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathHandlerHeartbeatIndexDrop), "handler heartbeat index removed",
				migrationIndexRemoved("network_client_handler", "network_client_handler_heartbeat_time")),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathTransferBalanceFillfactor), "transfer balance pages keep room for in-place debits",
				migrationFillfactor("transfer_balance", 85)),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathDeviceFillfactor), "device pages keep room for in-place updates",
				migrationFillfactor("device", 90)),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathSearchProviderStatsFillfactor), "search provider stats pages keep room for open-hour rollups",
				migrationFillfactor("search_provider_stats", 70)),
			// the journal's three contracts below are superseded by its custody in
			// either partition layout, from the drop guard's migration on
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathDebitJournalShardTimeIndex), "transfer debit journal age index keyed without applied",
				financialIndexArtifact("transfer_debit_journal", "transfer_debit_journal_shard_create_time", "shard, create_time")).removedAt(server.TransferDebitJournalDropGuardMigrationVersion()),
			// retires the v758 composite, which pinned the dropped age index
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathDebitJournalAgeIndexDrop), "transfer debit journal custody without the applied age index",
				transferDebitJournalHotArtifactQuery()).removedAt(server.TransferDebitJournalDropGuardMigrationVersion()),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathDebitJournalFillfactor), "transfer debit journal pages keep room for the applied version",
				migrationFillfactor("transfer_debit_journal", 70)).removedAt(server.TransferDebitJournalDropGuardMigrationVersion()),
			// retires the v723 composite, which pinned the dropped index
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathProbeCycleNextAttemptIndexDrop), "URL receipt history and durable probe queue without the unread full deadline index",
				migrationFp2DurableQueueWithoutFullDeadlineIndexQuery()),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathClientScoreWindowIndexDrop), "client score lookback window index removed",
				migrationIndexRemoved("client_connection_reliability_score", "client_connection_reliability_score_lookback_max_block")),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathClientScoreFillfactor), "client score pages keep room for a full pass rewrite",
				migrationFillfactor("client_connection_reliability_score", 50)),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathLocationReliabilityFillfactor), "location reliability pages keep room for changed rows",
				migrationFillfactor("network_client_location_reliability", 85)),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathConnectionOpenClientIndex), "open connections by client and extender",
				migrationFp2Index("network_client_connection", "network_client_connection_connected_client_id_extender_id", "client_id, extender_id", "connected", false)),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathConnectionOpenAddressIndex), "open connections by client address",
				migrationFp2Index("network_client_connection", "network_client_connection_connected_client_address_hash", "client_address_hash", "connected", false)),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathConnectionClosedDisconnectIndex), "closed connections by disconnect time",
				migrationFp2Index("network_client_connection", "network_client_connection_closed_disconnect_time", "disconnect_time", "(NOT connected)", false)),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathConnectionConnectedClientIndexDrop), "full connected client index removed",
				migrationIndexRemoved("network_client_connection", "network_client_connection_connected_client_id")),
			// retires the v666 index contract
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathConnectionClientExtenderIndexDrop), "full connection extender index removed",
				migrationIndexRemoved("network_client_connection", "network_client_connection_client_id_connected_extender_id")),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathConnectionAddressIndexDrop), "full connection address index removed",
				migrationIndexRemoved("network_client_connection", "network_client_connection_client_address_hash_connected")),
			migrationCurrentSuffix(server.WritePathMigrationVersion(server.WritePathConnectionDisconnectTimeIndexDrop), "full connection disconnect time index removed",
				migrationIndexRemoved("network_client_connection", "network_client_connection_connected_disconnect_time")),
		},
		[]snMainnetMigrationContract{
			// unpublished: named by its id, so its version follows the merge order
			migrationCurrentSuffix(server.CodeMigrationVersion(server.ApplicationTransactionTimeoutMigrationId),
				"application role transaction bound", transactionTimeoutRoleDefaultArtifactQuery),
		},
		[]snMainnetMigrationContract{
			// the legacy settlement queue's retirement (PARTITION-MAINTENANCE-PLAN.md
			// Part B); its version follows the migration's position
			migrationCurrentSuffix(server.LegacySettlementIntentRetirementMigrationVersion(),
				legacySettlementIntentRetirementArtifactName, legacySettlementIntentRetirementArtifactQuery()),
		},
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(891, "provider-aware winner review and scheduled round guards", competitionMigration891ArtifactQuery()).removedAt(892),
			migrationCurrentSuffix(892, "reviewed repository patch source and winner guard custody", competitionMigration892ArtifactQuery()).removedAt(893),
			migrationCurrentSuffix(893, "provider union review, identity and retained source custody", competitionMigration893ArtifactQuery()).removedAt(897),
		},
		[]snMainnetMigrationContract{
			// the post-quantum declaration of each provider's latest provide,
			// stored as its record; find-providers2 no longer reads it
			migrationCurrentSuffix(894, "provider capability declarations",
				migrationFp2Table("provide_capability"),
				snMainnetMigrationColumns("provide_capability",
					snMainnetMigrationColumn{name: "client_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "post_quantum_encryption", kind: "boolean", notNull: true},
					snMainnetMigrationColumn{name: "change_time", kind: "timestamp without time zone", notNull: true}),
				snMainnetMigrationConstraints("provide_capability", "PRIMARY KEY (client_id)")),
		},
		[]snMainnetMigrationContract{
			// the failed-renewal ledger of Stripe subscription invoices; its version
			// follows the migration's position. The past-due notice reads the open
			// rows of a network, and an ended subscription resolves its open rows,
			// each through its own partial index.
			migrationCurrentSuffix(server.StripeInvoicePaymentFailureMigrationVersion(), "stripe failed-renewal notice ledger",
				migrationFp2Table("stripe_invoice_payment_failure"),
				snMainnetMigrationColumns("stripe_invoice_payment_failure",
					snMainnetMigrationColumn{name: "invoice_id", kind: "character varying(128)", notNull: true},
					snMainnetMigrationColumn{name: "network_id", kind: "uuid", notNull: true},
					snMainnetMigrationColumn{name: "customer_id", kind: "character varying(128)", notNull: true},
					snMainnetMigrationColumn{name: "subscription_id", kind: "character varying(128)", notNull: true},
					snMainnetMigrationColumn{name: "hosted_invoice_url", kind: "character varying(2048)", notNull: true},
					snMainnetMigrationColumn{name: "attempt_count", kind: "integer", notNull: true},
					snMainnetMigrationColumn{name: "first_fail_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "last_fail_time", kind: "timestamp without time zone", notNull: true},
					snMainnetMigrationColumn{name: "first_notice_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "final_notice_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "resolve_time", kind: "timestamp without time zone"},
					snMainnetMigrationColumn{name: "resolve_reason", kind: "character varying(32)"}),
				snMainnetMigrationConstraints("stripe_invoice_payment_failure",
					"PRIMARY KEY (invoice_id)",
					"CHECK ((attempt_count >= 0))"),
				snMainnetMigrationPartialIndex("stripe_invoice_payment_failure", "stripe_invoice_payment_failure_network_open",
					"network_id, last_fail_time", "(resolve_time IS NULL)"),
				snMainnetMigrationPartialIndex("stripe_invoice_payment_failure", "stripe_invoice_payment_failure_subscription_open",
					"subscription_id", "(resolve_time IS NULL)")),
		},
		[]snMainnetMigrationContract{
			// These follow the capability and failed-renewal ledger migrations.
			migrationCurrentSuffix(896, "settlement completion checkpoint columns",
				snMainnetMigrationColumns("contract_close",
					snMainnetMigrationColumn{name: "settlement_completion", kind: "smallint", notNull: true, defaultExpression: "0"},
					snMainnetMigrationColumn{name: "settlement_completion_checkpoint_byte_count", kind: "bigint"})),
			// 900 replaces the source authorization body and republishes the rest.
			migrationCurrentSuffix(897, "two-member provider union review, identity and retained source custody", competitionMigration897ArtifactQuery()).removedAt(900),
		},
		snTopBoardMigrationContracts(),
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(900, "trusted instrument overlay with two-member review, identity and retained source custody",
				competitionMigration900ArtifactQuery()).removedAt(server.CompetitionProductionBenefitMigrationVersion()),
			snTopReplicaMigrationContract(),
			verifyCohortCensusMigrationContract(),
			competitionSubmissionMetricsMigrationContract(),
			// replaces the key history guard body the retention contract pins
			clientKeyHistoryRetentionFloorMigrationContract(),
		},
		// 905-909: the campaigns' consent evidence and the re-engagement tables
		reengagementMigrationContracts(),
		// the index diet's drops; each version follows its migration's position
		indexDietMigrationContracts(),
		[]snMainnetMigrationContract{
			// after the index diet's drops, as in the migration list; the window
			// guard replaces the guard body and republishes the rest
			migrationCurrentSuffix(contractCloseEvidenceHorizonGuardMigrationVersion, "close evidence custody with retention at the contract horizon",
				contractCloseEvidenceHorizonArtifactQuery()).removedAt(contractCloseEvidenceWindowGuardMigrationVersion),
			// the legacy drop guard replaces the drop guard body and republishes the
			// rest
			migrationCurrentSuffix(server.ProviderWorkSessionEventHorizonDropGuardMigrationVersion(), "provider session custody with drops at the contract horizon",
				providerWorkSessionHorizonCustodyPredicates()...).removedAt(server.ProviderWorkSessionEventLegacyDropGuardMigrationVersion()),
		},
		[]snMainnetMigrationContract{
			// the store country of each subscription row
			subscriptionRenewalCountryMigrationContract(),
			// the onboarding results' purchase.started count; its version follows
			// the migration's position
			onboardingResultsPurchaseStartedMigrationContract(),
		},
		// the re-engagement results, wherever merges place them
		[]snMainnetMigrationContract{reengagementResultsMigrationContract()},
		// the re-engagement program's win-back offers; its version follows
		// the migration's position
		[]snMainnetMigrationContract{networkWinbackOfferMigrationContract()},
		// which run of the extender process sent each activation
		[]snMainnetMigrationContract{extenderActivationRunMigrationContract()},
		// lag.dev's measurement api probes; the version follows the migration's position
		[]snMainnetMigrationContract{extenderMeasurementProbeMigrationContract()},
		// the extender camouflage key (phase 14b), versioned by its position
		[]snMainnetMigrationContract{extenderCamouflageKeyMigrationContract()},
		// the audited single-use competition job recovery; its version follows the
		// migration's position
		[]snMainnetMigrationContract{competitionJobReevaluationMigrationContract()},
		// the usage archive's export ledger, versioned by its position
		[]snMainnetMigrationContract{usageArchiveExportLedgerMigrationContract()},
		// the demand deposit funder's state; its version follows the migration's position
		[]snMainnetMigrationContract{stDemandMigrationContract()},
		// the one-tap Top 200 claim's tables, versioned by their position
		[]snMainnetMigrationContract{snFleetAutoMigrationContract()},
		// planner statistics on the opaque unresolved CASE; no sample is required
		[]snMainnetMigrationContract{transferContractUnresolvedStatisticsMigrationContract()},
		// Prospective finalization control, after all previously published history.
		[]snMainnetMigrationContract{competitionFinalizationHoldMigrationContract()},
		// The future executor slots and no-op evidence follow that origin prefix.
		[]snMainnetMigrationContract{competitionDistributedEvaluationMigrationContract().removedAt(server.CompetitionIntakeFirstMigrationVersion())},
		[]snMainnetMigrationContract{competitionProductionBenefitMigrationContract().removedAt(server.CompetitionIntakeFirstMigrationVersion())},
		[]snMainnetMigrationContract{competitionReevaluationPostCloseMigrationContract().removedAt(server.CompetitionDistributedReevaluationMigrationVersion())},
		// Version is resolved from the appended coverage migration, never fixed.
		[]snMainnetMigrationContract{competitionWorkCoverageMigrationContract().removedAt(server.CompetitionIntakeFirstMigrationVersion())},
		// The successor retains all four retired composites, replacing only
		// their exact operative guard bodies with scoped legacy-preserving ones.
		// The pending review handoff (below) re-creates three winner-review bodies
		// this custody pins, and carries the rest of it on from its own version.
		[]snMainnetMigrationContract{migrationCurrentSuffix(server.CompetitionIntakeFirstMigrationVersion(), "separate published-source intake and qualified grading custody", competitionIntakeFirstArtifactQuery()).removedAt(server.CompetitionReviewHandoffMigrationVersion())},
		// unique-exit hosted proxies: eleven additive migrations, each versioned by
		// its position
		proxyUniqueExitMigrationContracts(),
		// Independent prospective stop evidence does not retire prior recovery custody.
		[]snMainnetMigrationContract{competitionOperatorInterruptionMigrationContract()},
		// the exact-URL TLS finding verdicts, versioned by their position
		[]snMainnetMigrationContract{providerEgressTlsVerdictMigrationContract()},
		// the pending review handoff ledger, with the intake-first custody it
		// carries on; versioned by its position. The official review (below)
		// re-creates two winner-review bodies this custody pins and the review
		// identity body it carries, and carries the rest of it on from its own
		// version.
		[]snMainnetMigrationContract{competitionReviewHandoffMigrationContract().removedAt(server.CompetitionOfficialReviewMigrationVersion())},
		// the URL outcome catalog source and probation, versioned by its position
		[]snMainnetMigrationContract{providerEgressUrlSourceMigrationContract()},
		// the provider zero-carry verdicts, versioned by their position
		[]snMainnetMigrationContract{providerZeroCarryMigrationContract()},
		// the epoch-one official review authorization, with the handoff custody it
		// carries on; versioned by its position. The executor control amendment
		// (below) re-creates the equivalence guard and intake grading readiness
		// this custody carries, and carries the rest of it on from its own version.
		[]snMainnetMigrationContract{competitionOfficialReviewMigrationContract().removedAt(server.CompetitionExecutorControlAmendmentMigrationVersion())},
		// the operator's executor control amendment, with the official review
		// custody it carries on; versioned by its position. The qualification
		// recovery (below) re-creates the equivalence guard this custody pins, and
		// carries the rest of it on from its own version.
		[]snMainnetMigrationContract{competitionExecutorControlAmendmentMigrationContract().removedAt(server.CompetitionExecutorQualificationRecoveryMigrationVersion())},
		// the Pay with Gamma tables, versioned by their position
		[]snMainnetMigrationContract{gammaPayMigrationContract()},
		// the single-use executor qualification recovery, with the executor
		// control amendment custody it carries on; versioned by its position. The
		// admission exception (below) re-creates the whole-host readiness this
		// custody carries from the amendment, and carries the rest of it on from
		// its own version.
		[]snMainnetMigrationContract{competitionExecutorQualificationRecoveryMigrationContract().removedAt(server.CompetitionExecutorAdmissionExceptionMigrationVersion())},
		// the retained host admission exception, with the qualification recovery
		// custody it carries on; versioned by its position
		[]snMainnetMigrationContract{competitionExecutorAdmissionExceptionMigrationContract().removedAt(server.CompetitionExecutorAdmissionClaimMigrationVersion())},
		// the onboarding platform's distribution, versioned by its position
		[]snMainnetMigrationContract{networkOnboardingDistributionMigrationContract()},
		// the Bitcoin block scanner's kept chain, versioned by its position
		[]snMainnetMigrationContract{cryptoScanChainMigrationContract()},
		// the per-cycle Pro grants, versioned by their position
		[]snMainnetMigrationContract{proGrantCycleMigrationContract()},
		// The corrected claim trigger carries every earlier admission guard.
		[]snMainnetMigrationContract{competitionExecutorAdmissionClaimMigrationContract().removedAt(server.CompetitionDistributedReevaluationMigrationVersion())},
		// the HTTP/3 place evidence, versioned by its position
		[]snMainnetMigrationContract{providerEgressH3PlaceMigrationContract()},
		// the IPv6 place evidence, versioned by its position
		[]snMainnetMigrationContract{providerEgressIpv6PlaceMigrationContract()},
		// capture the flag's presence, census and lifecycle tables, versioned by
		// their position
		[]snMainnetMigrationContract{ctfMigrationContract()},
		// the per-target ping hour's evidence refusals, versioned by their
		// position
		[]snMainnetMigrationContract{networkPingTargetEvidenceMigrationContract()},
		// the carrier ports of each extender address, versioned by its position
		[]snMainnetMigrationContract{extenderAddressPortsMigrationContract()},
		// the network each capture the flag award was won for, versioned by its
		// position
		[]snMainnetMigrationContract{ctfAwardNetworkMigrationContract()},
		// the SN25 extender pool's tables and epoch row columns, versioned by
		// their position
		[]snMainnetMigrationContract{stLedgerV2ExtenderMigrationContract()},
		// the Solana receiver sweep's cursor, versioned by its position
		[]snMainnetMigrationContract{solanaReceiverSweepCursorMigrationContract()},
		// capability-aware FindProviders2's URL evidence columns, versioned by
		// their position
		[]snMainnetMigrationContract{providerEgressFp2EvidenceMigrationContract()},
		// the store notification flow, versioned by its position
		[]snMainnetMigrationContract{storeNotificationFlowMigrationContract()},
		// the sweep of every issued address of a per-address coin, versioned by
		// its position
		[]snMainnetMigrationContract{cryptoAddressSweepMigrationContract()},
		// the Shopify orders paid with Solana Pay, versioned by its position
		[]snMainnetMigrationContract{solanaShopifyOrderPaymentMigrationContract()},
		// the per-network mail context, versioned by its position
		[]snMainnetMigrationContract{networkMailContextMigrationContract()},
		// Exact closure, cycle transition and inherited legacy/source custody.
		[]snMainnetMigrationContract{competitionDistributedReevaluationMigrationContract().removedAt(server.CompetitionOperatorRequestedPatchRetryMigrationVersion())},
		// the gift of privacy's orders and Pro gift codes, versioned by their
		// position
		[]snMainnetMigrationContract{giftSchemaMigrationContract()},
		// what refunds, disputes and orphaned crypto payments did to a gift
		// order's codes, versioned by their position
		[]snMainnetMigrationContract{giftRefundSchemaMigrationContract()},
		// Exact unchanged-patch retry authority inherits every prior guard check.
		[]snMainnetMigrationContract{competitionOperatorRequestedPatchRetryMigrationContract().removedAt(server.CompetitionSecondRecoveryMigrationVersion())},
		// the bytes served per operator block of GET /account/epochs, versioned
		// by their position
		[]snMainnetMigrationContract{operatorBlockTrafficMigrationContract()},
		// the operator blocks the daily points award recorded expired, versioned
		// by its position
		[]snMainnetMigrationContract{operatorBlockPointsExpiredMigrationContract()},
		// the Pay with Gamma intent that pays a gift order, versioned by its
		// position
		[]snMainnetMigrationContract{giftGammaSchemaMigrationContract()},
		// the journal's drop guard with the legacy partition's early drop, which
		// supersedes the horizon drop guard's contract, versioned by its position;
		// the append for provider clients only supersedes it
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(server.ProviderWorkSessionEventLegacyDropGuardMigrationVersion(), "provider session custody with the legacy partition's early drop",
				providerWorkSessionLegacyDropCustodyPredicates()...).removedAt(server.ProviderWorkSessionProviderAppendMigrationVersion()),
		},
		// the journal's append for provider clients only, which supersedes the
		// legacy drop guard's contract, versioned by its position; the head
		// retention guard supersedes it
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(server.ProviderWorkSessionProviderAppendMigrationVersion(), "provider session custody with events for provider clients only",
				providerWorkSessionProviderAppendCustodyPredicates()...).removedAt(server.ProviderWorkSessionHeadRetentionGuardMigrationVersion()),
		},
		// the journal's head guard with the head retention's deletes, which
		// supersedes the provider append's contract, versioned by its position;
		// the journal's opt-in supersedes it
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(server.ProviderWorkSessionHeadRetentionGuardMigrationVersion(), "provider session custody with the head retention",
				providerWorkSessionHeadRetentionCustodyPredicates()...).removedAt(server.ProviderWorkSessionMutationOptInMigrationVersion()),
		},
		// the journal's trigger that appends only for a transaction that opts
		// in, which supersedes the head retention guard's contract, versioned by
		// its position
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(server.ProviderWorkSessionMutationOptInMigrationVersion(), "provider session custody with events for an opted-in writer only",
				providerWorkSessionMutationOptInCustodyPredicates()...),
		},
		// the key history floor at 7 days, which supersedes the 30-day floor's
		// contract, versioned by its position
		[]snMainnetMigrationContract{clientKeyHistoryRetentionSevenDayFloorMigrationContract()},
		// the device day rollup, versioned by its position
		[]snMainnetMigrationContract{auditDeviceDayMigrationContract()},
		// the debit journal's drop guard and its custody in either partition
		// layout, which supersedes its index, composite and fillfactor contracts,
		// versioned by its position
		[]snMainnetMigrationContract{
			migrationCurrentSuffix(server.TransferDebitJournalDropGuardMigrationVersion(), "transfer debit journal custody in either partition layout with its drop guard",
				transferDebitJournalPartitionCustodyArtifactQuery()),
		},
		// the redundant unique registration hash of the key history, dropped,
		// versioned by its position
		[]snMainnetMigrationContract{clientKeyHistoryRegistrationHashUniqueDropMigrationContract()},
		// The exact-job successor inherits all old audit/source/slot custody.
		[]snMainnetMigrationContract{competitionSecondRecoveryMigrationContract().removedAt(server.CompetitionOfficialReviewEpochTwoMigrationVersion())},
		// the lingering origins' side table, state and capture, with the
		// operator's trigger absent or exact, versioned by its position
		[]snMainnetMigrationContract{contractOriginLingerMigrationContract()},
		// the relay chunks of an epoch's extender component, versioned by its
		// position
		[]snMainnetMigrationContract{stLedgerV2ExtenderRelayMigrationContract()},
		[]snMainnetMigrationContract{competitionOfficialReviewEpochTwoMigrationContract().removedAt(server.CompetitionOfficialReviewEpochTwoAstra62MigrationVersion())},
		// the redundant unique event id of the device events, dropped by the
		// owner-run prepare and recorded, versioned by its position
		[]snMainnetMigrationContract{auditDeviceEventUniqueRecordMigrationContract()},
		// the record of deleted accounts, the App Store subscriptions moved from
		// them, and the backfill of the accounts deleted before the record, each
		// versioned by its position
		[]snMainnetMigrationContract{deletedNetworkMigrationContract()},
		[]snMainnetMigrationContract{appleSubscriptionMoveMigrationContract()},
		[]snMainnetMigrationContract{deletedNetworkBackfillMigrationContract()},
		// the verify cohort's rolling census: the validator's reported census on
		// each head summary, each member's last epoch and when the rolling census
		// started, versioned by its position
		[]snMainnetMigrationContract{verifyCohortRollingMigrationContract()},
		lagDriftMigrationContracts(),
		competitionEpochThreeFinaleMigrationContracts(),
		[]snMainnetMigrationContract{
			competitionOfficialReviewEpochTwoAstra62MigrationContract().removedAt(server.CompetitionSilleStorageRecoveryMigrationVersion()),
			competitionSilleStorageRecoveryMigrationContract().removedAt(server.CompetitionEpochThreeSourceRecoveryMigrationVersion()),
			// the competition custody that holds at MG0's permissive step, which
			// replaces the two source guard bodies it pins and republishes the rest
			// (migration_competition_sidecar_source.go); never retired while the
			// step is pending, its version zero
			competitionEpochThreeSourceRecoveryMigrationContract().removedAt(server.CompetitionSidecarSourceMigrationVersion()),
			competitionEpochThreeRuntimeCorrectionMigrationContract(),
			competitionEpochThreeExecutorBuilderCorrectionMigrationContract(),
			migrationCurrentSuffix(server.CompetitionEpochThreeGoofeAdmissionMigrationVersion(), "epoch-three exact Goofe retained admission exception",
				snMainnetMigrationFunction("competition_executor_admission_exception_guard()", "trigger", "plpgsql", "v", false, server.CompetitionEpochThreeGoofeAdmissionBodySql())).removedAt(server.CompetitionEpochThreeGoofeArchiveBindingCorrectionMigrationVersion()),
			migrationCurrentSuffix(server.CompetitionEpochThreeGoofeArchiveBindingCorrectionMigrationVersion(), "epoch-three Goofe retained archive binding correction",
				snMainnetMigrationFunction("competition_executor_admission_exception_guard()", "trigger", "plpgsql", "v", false, server.CompetitionEpochThreeGoofeArchiveBindingCorrectionBodySql())),
		},
		// the per client and day record of probed exits that differ from every
		// network their provider connects from, versioned by its position
		[]snMainnetMigrationContract{providerEgressExitDayMigrationContract()},
		// what decided each purchase intent's price tier, versioned by its
		// position
		[]snMainnetMigrationContract{priceTierEvidenceMigrationContract()},
		// close evidence custody with retention at its own window, 7 days
		// (owner, 2026-11-23), versioned by its position
		[]snMainnetMigrationContract{migrationCurrentSuffix(contractCloseEvidenceWindowGuardMigrationVersion, "close evidence custody with retention at its own window",
			contractCloseEvidenceWindowArtifactQuery())},
		// the referral terms: the existing-link flag, the referred networks and
		// their app use per day, versioned by its position
		[]snMainnetMigrationContract{networkReferralTermsMigrationContract()},
		// the fleet's URL outcomes by bucket of measured time and their overload
		// discount, versioned by its position
		[]snMainnetMigrationContract{providerEgressUrlFleetBucketMigrationContract()},
		// the settled earning wallets by coldkey within an epoch, the v2 earnings
		// readers' attribution index, versioned by its position
		[]snMainnetMigrationContract{stPayoutWalletResolutionColdkeyIndexMigrationContract()},
		// a network's unreleased unique-exit assignments, built online, versioned
		// by its position
		[]snMainnetMigrationContract{proxyExitAssignmentNetworkLiveIndexMigrationContract()},
		// discounted gift packs' redeem rule on gift_order, versioned by its
		// position
		[]snMainnetMigrationContract{giftDiscountRedeemRuleSchemaMigrationContract()},
		// the onboarding results' decision metrics, pro_start_d1_14d and
		// connect_d7_21d, versioned by its position
		[]snMainnetMigrationContract{onboardingResultsDecisionMetricsMigrationContract()},
		// the re-engagement results' decision metrics, reactivation_14d and
		// trial_to_paid_35d, versioned by its position
		[]snMainnetMigrationContract{reengagementResultsDecisionMetricsMigrationContract()},
		// the residential exit lock's egress class and unique-exit class columns,
		// each versioned by its position
		proxyResidentialLockMigrationContracts(),
		// where a sign-up came from, one row per network, versioned by its
		// position
		[]snMainnetMigrationContract{networkAcquisitionMigrationContract()},
		// the email answer a feedback carries, a nullable column on
		// account_feedback, versioned by its position
		[]snMainnetMigrationContract{accountFeedbackEmailReasonMigrationContract()},
		// the hosted proxies' WireGuard peers with a shared secret, versioned by
		// its position
		[]snMainnetMigrationContract{proxyClientWgPeerMigrationContract()},
		// the Pro (Founder) table, then its cutoff, each versioned by its position
		[]snMainnetMigrationContract{networkFounderMigrationContract()},
		[]snMainnetMigrationContract{networkFounderCutoffMigrationContract()},
		// transfer_contract's escrow revision trigger with its escrow read
		// bounded by the ids of its contracts, under custom plans, versioned by
		// its position
		[]snMainnetMigrationContract{netEscrowContractsBoundedRevisionMigrationContract()},
		// the product-updates email of a network with no email login, with its
		// consent evidence and double opt-in, versioned by its position
		[]snMainnetMigrationContract{productUpdatesEmailMigrationContract()},
		// the Embed monthly data grant, one row per network, versioned by its
		// position
		[]snMainnetMigrationContract{networkEmbedGrantMigrationContract()},
		// the mobile carrier filter's columns and index, each versioned by its
		// position
		providerCarrierMigrationContracts(),
		// self-serve Embed: the requests with their decisions and offers, and
		// the terms acceptances, versioned by its position
		[]snMainnetMigrationContract{embedRequestMigrationContract()},
		// the history of self-serve Embed requests, versioned by its position
		[]snMainnetMigrationContract{embedRequestHistoryMigrationContract()},
		// network bans, versioned by its position
		[]snMainnetMigrationContract{networkBanMigrationContract()},
		// one-click unsubscribe, versioned by its position
		[]snMainnetMigrationContract{emailUnsubscribeMigrationContract()},
		// the fronts' post-quantum server keys, versioned by its position
		[]snMainnetMigrationContract{platformAuthServerKeyMigrationContract()},
		// confidential oauth clients' secret hash, versioned by its position
		[]snMainnetMigrationContract{oauthClientSecretMigrationContract()},
		// the weekly pay-in sweep, versioned by its position
		[]snMainnetMigrationContract{payinSweepMigrationContract()},
		// the pg-freeze write heartbeat's row, versioned by its position
		[]snMainnetMigrationContract{monitorHeartbeatMigrationContract()},
		// the durable idempotency records, versioned by its position
		[]snMainnetMigrationContract{httpIdempotencyMigrationContract()},
		// one open purchase per account and item, versioned by its position
		[]snMainnetMigrationContract{purchaseReuseMigrationContract()},
		// what a client's row keeps of its connections, which are deleted as
		// they close, versioned by its position
		[]snMainnetMigrationContract{networkClientConnectFactsMigrationContract()},
		// the address-keyed account action attempts by time, built online,
		// versioned by its position
		[]snMainnetMigrationContract{accountActionAddressIndexMigrationContract()},
		// the mail policy's outcomes and the price tier in place of a reader's
		// country and zone, versioned by its position
		[]snMainnetMigrationContract{mailPolicyOutcomesMigrationContract()},
		// the outcomes of a purchase's country in place of the country,
		// versioned by its position
		[]snMainnetMigrationContract{purchaseOutcomesMigrationContract()},
		// a device's unique exit placed by its exit's country in place of its
		// caller's, versioned by its position
		[]snMainnetMigrationContract{uniqueExitPlaceMigrationContract()},
		// the extender ledger's client rows without a country and its country
		// counts without a client, versioned by its position
		[]snMainnetMigrationContract{extenderLedgerSplitMigrationContract()},
		// crypto payments unlinked with a refund hash,
		// versioned by its position
		[]snMainnetMigrationContract{cryptoPaymentRefundMigrationContract()},
		// SSO sign-ins keyed by the provider's subject, versioned by its
		// position
		[]snMainnetMigrationContract{ssoProviderSubMigrationContract()},
		// the OpenVPN profiles of hosted proxies, versioned by its position
		[]snMainnetMigrationContract{proxyClientOpenVpnProfileMigrationContract()},
		// the verification originals' 30-day retention: the request index by
		// its transition, the trails by their create time, and the guards
		// that admit the retention's deletes alone, which supersede v770 and
		// v773, each versioned by its position
		[]snMainnetMigrationContract{verifyOriginalRequestTrailIndexMigrationContract()},
		[]snMainnetMigrationContract{verifyTrailCreateTimeIndexMigrationContract()},
		[]snMainnetMigrationContract{verifyRetentionMigrationContract()},
		// the provider list's hourly transfer rollup, versioned by its
		// position
		[]snMainnetMigrationContract{providerTransferRollupMigrationContract()},
		// the extender directory's activation radius, versioned by its
		// position
		[]snMainnetMigrationContract{extenderHistoryMigrationContract()},
		// the unused provider exit day record dropped, versioned by its
		// position
		[]snMainnetMigrationContract{providerEgressExitDayDropMigrationContract()},
		// the Top 200 claim's members without a prefix hash, versioned by its
		// position
		[]snMainnetMigrationContract{snFleetAutoPrefixMigrationContract()},
		// the unique exits' second key, versioned by its position
		[]snMainnetMigrationContract{proxyUniqueExitEgressKeyAltMigrationContract()},
		// the verify egress key of each scoring window, versioned by its
		// position
		[]snMainnetMigrationContract{verifyEgressEpochKeyMigrationContract()},
		// the payout holds' record of their networks' extenders, versioned by
		// its position
		[]snMainnetMigrationContract{stPayoutHoldExtenderMigrationContract()},
		// registration v2's head columns and guards, which supersede the key
		// history floor at 7 days, versioned by its position
		[]snMainnetMigrationContract{clientKeyRegistrationV2MigrationContract()},
		// the gated release's epoch keys, versioned by its position
		[]snMainnetMigrationContract{extenderReleaseEpochKeyMigrationContract()},
		// a provider's held unique-exit assignments, built online, versioned by
		// its position
		[]snMainnetMigrationContract{proxyExitAssignmentProviderHeldIndexMigrationContract()},
		// the provider list's day rows packed to 90%, which supersedes the
		// rollup's contract and keeps its custody, versioned by its position
		[]snMainnetMigrationContract{providerTransferDayFillfactorMigrationContract()},
		// network_client's pages kept a tenth free and its vacuum at a pace of
		// its own, versioned by its position
		[]snMainnetMigrationContract{networkClientStorageMigrationContract()},
		// an authorization code's refresh family, versioned by its position
		[]snMainnetMigrationContract{oauthCodeRefreshFamilyMigrationContract()},
		// the address a password reset code was sent to, kept while it lives,
		// versioned by its position
		[]snMainnetMigrationContract{userAuthResetAddressMigrationContract()},
		// an x402 settle transaction's renewal, once: a unique index built
		// online, versioned by its position
		[]snMainnetMigrationContract{x402SettleTransactionIndexMigrationContract()},
		// the OpenVPN profiles a proxy's revoke revoked, versioned by its
		// position
		[]snMainnetMigrationContract{proxyClientOpenVpnProfileRevokeMigrationContract()},
		// the Embed terms acceptance without an address, versioned by its
		// position
		[]snMainnetMigrationContract{embedTermsAcceptanceAddressMigrationContract()},
		// the side tables of a HOT contract close, versioned by its position;
		// the operator's triggers are absent or exactly the published three
		[]snMainnetMigrationContract{contractHotCloseMigrationContract()},
		// the usage archive's capture leaves no copy of a zero-byte snapshot,
		// versioned by its position
		[]snMainnetMigrationContract{providerUsageArchiveZeroByteSkipMigrationContract()},
		// what a wallet challenge was issued for and to which network,
		// versioned by its position
		[]snMainnetMigrationContract{walletAuthChallengeBindingMigrationContract()},
		// the partial index of the paid sweeps, versioned by its position;
		// the operator prepares it on Main before the migration
		[]snMainnetMigrationContract{sweepPaymentPaidIndexMigrationContract()},
		// active child clients by parent, built online, versioned by its
		// position
		[]snMainnetMigrationContract{activeChildNetworkClientIndexMigrationContract()},
		// network ban warnings, versioned by its position
		[]snMainnetMigrationContract{networkBanWarningMigrationContract()},
		// agent sign-up, agent keys, per-key day usage, x402 purchases and x402
		// Team periods, versioned by its position
		[]snMainnetMigrationContract{agentAccountsMigrationContract()},
		// the latency split's stored share of a reliability block, versioned by
		// its position
		[]snMainnetMigrationContract{clientReliabilityLatencyShareMigrationContract()},
		// the daily free grant's progress, versioned by its position
		[]snMainnetMigrationContract{transferBalanceGrantProgressMigrationContract()},
		// what a Gamma purchase waits for, versioned by its position
		[]snMainnetMigrationContract{gammaSecondPurchaseMigrationContract()},
		// the Google Play purchases moved from accounts that are gone, versioned
		// by its position
		[]snMainnetMigrationContract{playPurchaseMoveMigrationContract()},
		[]snMainnetMigrationContract{locationMergeMigrationContract()},
		// the day a guest account was last used, versioned by its position
		[]snMainnetMigrationContract{guestUseDayMigrationContract()},
		[]snMainnetMigrationContract{providerEgressCountryTrialMigrationContract()},
		// the providers held in reserve for countries with too few, versioned
		// by its position
		[]snMainnetMigrationContract{providerCountryReserveMigrationContract()},
		// the last destination catalog that loaded, versioned by its position
		[]snMainnetMigrationContract{providerEgressCatalogMigrationContract()},
		// the providers whose pings contradict their listed country, versioned by
		// its position
		[]snMainnetMigrationContract{providerCountryVerdictMigrationContract()},
		// the real country of a provider, a table each, versioned by position
		providerRealCountryMigrationContracts(),
		// which tables hold contracts, for the backups, versioned by position
		[]snMainnetMigrationContract{backupContractTableMigrationContract()},
		// what a backup takes out of its copy, versioned by position
		[]snMainnetMigrationContract{backupCopyMigrationContract()},
		// the key columns without planner statistics, versioned by its position
		[]snMainnetMigrationContract{keyColumnStatisticsMigrationContract()},
		// the re-engagement results' outbound measures, versioned by its position
		[]snMainnetMigrationContract{reengagementResultsOutboundMigrationContract()},
		[]snMainnetMigrationContract{reengagementResultsTeamAnswersMigrationContract()},
		[]snMainnetMigrationContract{migrationCurrentSuffix(server.TeamLaunchNoticeMigrationVersion(), "Team launch notice consent",
			snMainnetMigrationColumns("account_preferences",
				snMainnetMigrationColumn{name: "team_launch_notice_time", kind: "timestamp without time zone"}))},
		// what the sign-in providers' tokens were used for, versioned by its position
		[]snMainnetMigrationContract{signInTokenUseMigrationContract()},
		// agents' spending, versioned by its position
		[]snMainnetMigrationContract{agentSpendMigrationContract()},
		// MG0's permissive competition step, once this binary links MG0: the
		// widened source guards with the epoch-three source recovery's custody, at
		// the step's position among the pending groups.
		competitionSidecarSourceMigrationContracts(),
		computePaygoMigrationContracts(),
		computeOverrunMigrationContracts(),
		computeEnclaveBalanceMigrationContracts(),
		computePaymentMigrationContracts(),
		mailDnsMigrationContracts(),
		feedbackMigrationContracts(),
		feedbackTriageMigrationContracts(),
		mailPolicyMigrationContracts(),
		mailObservationMigrationContracts(),
		teamChargesMigrationContracts(),
		servicesInquiryMigrationContracts(),
		memberSuspensionMigrationContracts(),
		planEndMigrationContracts(),
		planEndNoticeMigrationContracts(),
	)
})

// Free space a table keeps on every page it writes, so an update of an
// unindexed column can stay on its page (HOT) instead of writing index entries.
func migrationFillfactor(table string, fillfactor int) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM pg_class relation
		WHERE relation.oid = to_regclass('public.%s')
		AND coalesce(relation.reloptions, ARRAY[]::text[]) @> ARRAY['fillfactor=%d']::text[])`, table, fillfactor)
}

// A retired table stays dropped: a recreated copy under the published name
// would again be a table that nothing reads.
func migrationTableRemoved(table string) string {
	return fmt.Sprintf(`to_regclass('public.%s') IS NULL`, table)
}

// A fillfactor governs only later writes, so the published setting itself is
// the artifact. The version is looked up by the migration's SQL and follows it
// wherever a merge places it.
const pendingTaskFillfactorArtifactQuery = `EXISTS (SELECT 1 FROM pg_class relation
		WHERE relation.oid = to_regclass('public.pending_task')
		AND coalesce(relation.reloptions, ARRAY[]::text[]) @> ARRAY['fillfactor=50']::text[])`

// Vacuum truncation holds AccessExclusiveLock while it drops the cut pages
// from shared_buffers, which queues every statement on these tables.
func migrationVacuumTruncateOff(table string) string {
	return fmt.Sprintf(`EXISTS (SELECT 1 FROM pg_class relation
		WHERE relation.oid = to_regclass('public.%s')
		AND coalesce(relation.reloptions, ARRAY[]::text[]) @> ARRAY['vacuum_truncate=false']::text[])`, table)
}

// The devices series reads event_type from this index, so the covering column
// is pinned with the keys: without it every chunk would visit the heap.
const auditDeviceEventDeviceIndexArtifactQuery = `EXISTS (SELECT 1 FROM index_artifact
		WHERE table_name = 'audit_device_event' AND index_name = 'audit_device_event_device_id_event_time'
		AND definition = 'CREATE INDEX audit_device_event_device_id_event_time ON public.audit_device_event USING btree (device_id, event_time, event_id) INCLUDE (event_type)'
		AND predicate_definition IS NULL AND indisvalid AND indisready)`

// A dropped index stays dropped: a rebuilt copy under the published name would
// again be maintained on every write without a reader.
func migrationIndexRemoved(table, name string) string {
	return fmt.Sprintf(`NOT EXISTS (SELECT 1 FROM index_artifact
		WHERE table_name = '%s' AND index_name = '%s')`, table, name)
}

// The 814 guard fires only for payment_id changes, so tgattr names that column
// rather than being empty like the other row triggers in this suffix.
// Partitioned, every partition's clone of the guard is pinned too.
var paymentPlanSweepOwnerGuardArtifactQuery = migrationCatalogValue(func() string {
	return `EXISTS(SELECT 1 FROM pg_trigger t
 WHERE t.tgrelid=to_regclass('public.transfer_escrow_sweep') AND t.tgname='payment_plan_sweep_owner_guard'
 AND t.tgfoid=to_regprocedure('public.payment_plan_sweep_owner_guard()') AND NOT t.tgisinternal
 AND t.tgenabled IN ('O','A') AND t.tgtype=19 AND t.tgqual IS NULL AND t.tgnargs=0
 AND t.tgattr=(SELECT a.attnum::text::int2vector FROM pg_attribute a
  WHERE a.attrelid=to_regclass('public.transfer_escrow_sweep') AND a.attname='payment_id'))
 AND ` + migrationContractLeafTriggers("transfer_escrow_sweep", "payment_plan_sweep_owner_guard")
})

// The application roles' 15-minute transaction bound (server
// PARTITION-MAINTENANCE-PLAN.md A6) is a default of each pool's role in this
// database. The migration skips a superuser role, so an ordinary role carries
// it; a lost default is drift, as the 2026-08-13 database-level idle timeout
// went missing on main. The monitor reads as the main pool's role (pg.yml): when
// that role is a superuser, as on main, the migration set nothing for it and
// there is no default to lose. Only a boolean leaves the database, never a role
// name.
const transactionTimeoutRoleDefaultArtifactQuery = `(` + transactionTimeoutPoolRoleSuperuserQuery + ` OR EXISTS (SELECT 1
		FROM pg_db_role_setting setting_row
		JOIN pg_roles role_row ON role_row.oid = setting_row.setrole
		CROSS JOIN LATERAL unnest(setting_row.setconfig) AS setting
		WHERE setting_row.setdatabase = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND role_row.rolname = current_user
		AND NOT role_row.rolsuper
		AND setting = 'transaction_timeout=15min'))`

// Whether the role the monitor reads as -- the main pool's -- is a superuser,
// which the transaction bound's migration leaves unbounded.
const transactionTimeoutPoolRoleSuperuserQuery = `coalesce((SELECT rolsuper FROM pg_roles WHERE rolname = current_user), false)`
