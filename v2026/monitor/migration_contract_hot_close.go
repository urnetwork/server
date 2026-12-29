// The side tables of a HOT contract close (server contract_hot_close_schema.go;
// docs/HOT-CONTRACT-CLOSE.md) belong to the migration catalog: the open set
// with its key, partial indexes and storage options; the close set as a
// RANGE (close_time) parent with its DEFAULT partition, its key and its two
// indexes; the unstamped set; the one-row state table; and the capture
// function's exact body. The index and trigger renderings are the server's
// (server.ContractHotCloseIndexDefinitions, ContractHotCloseTriggerDefinitions),
// which the server's TestContractHotCloseCatalogRendersAsPublished reads from a
// migrated database.
// The three triggers on transfer_contract are the operator's on Main, created
// by hand after this migration (an owner-gated step), so from this version
// each is either absent or exactly the published one, and either all three
// are present or none: any other trigger under a published name, a disabled
// one, one that runs another function, or a partial set, is drift.
package monitor

import (
	"fmt"
	"strings"

	"github.com/urnetwork/server/v2026"
)

// The triggers' names in a fixed order.
var contractHotCloseTriggerNames = []string{
	server.ContractHotCloseInsertTriggerName,
	server.ContractHotCloseUpdateTriggerName,
	server.ContractHotCloseDeleteTriggerName,
}

// Every published trigger present: enabled, row level, on the published
// function, with the published definition.
var contractHotCloseTriggersPresent = migrationCatalogValue(func() string {
	present := []string{}
	for _, name := range contractHotCloseTriggerNames {
		present = append(present, fmt.Sprintf(`EXISTS(SELECT 1 FROM pg_trigger t
 WHERE t.tgrelid=to_regclass('public.transfer_contract') AND t.tgname=%s AND NOT t.tgisinternal
 AND t.tgenabled IN ('O','A') AND t.tgfoid=to_regprocedure('public.contract_hot_close_capture()')
 AND NOT t.tgdeferrable AND NOT t.tginitdeferred AND t.tgnargs=0
 AND pg_get_triggerdef(t.oid)=%s)`,
			snMainnetMigrationLiteral(name),
			snMainnetMigrationLiteral(server.ContractHotCloseTriggerDefinitions[name])))
	}
	return "(" + strings.Join(present, " AND ") + ")"
})

// No trigger of a published name: the operator has not created them yet.
var contractHotCloseTriggersAbsent = migrationCatalogValue(func() string {
	names := []string{}
	for _, name := range contractHotCloseTriggerNames {
		names = append(names, snMainnetMigrationLiteral(name))
	}
	return fmt.Sprintf(`NOT EXISTS(SELECT 1 FROM pg_trigger t
 WHERE t.tgrelid=to_regclass('public.transfer_contract') AND t.tgname IN (%s) AND NOT t.tgisinternal)`,
		strings.Join(names, ","))
})

// An index pinned by its complete definition as pg_get_indexdef renders it,
// valid and ready (on a partitioned parent: attached on every partition).
func contractHotCloseIndexArtifact(table, name, definition string) string {
	return fmt.Sprintf(`EXISTS(SELECT 1 FROM pg_index i WHERE i.indrelid=to_regclass('public.%s')
 AND i.indexrelid=to_regclass('public.%s') AND i.indisvalid AND i.indisready
 AND pg_get_indexdef(i.indexrelid)=%s)`,
		table, name, snMainnetMigrationLiteral(definition))
}

// Every published index of table (server.ContractHotCloseIndexDefinitions).
func contractHotCloseIndexArtifacts(table string) string {
	artifacts := []string{}
	for _, index := range server.ContractHotCloseIndexDefinitions {
		if index.Table == table {
			artifacts = append(artifacts, contractHotCloseIndexArtifact(index.Table, index.Name, index.Definition))
		}
	}
	return "(" + strings.Join(artifacts, " AND ") + ")"
}

// The open set's storage options: vacuum never truncates it, since the
// truncation's exclusive lock would stall every contract's creation and close
// behind the capture, and autovacuum keeps up with its churn of an insert and
// a delete per contract.
const contractOpenSetStorageArtifactQuery = `EXISTS (SELECT 1 FROM pg_class relation
		WHERE relation.oid = to_regclass('public.contract_open_set')
		AND coalesce(relation.reloptions, ARRAY[]::text[]) @> ARRAY['vacuum_truncate=false','autovacuum_vacuum_scale_factor=0.01','autovacuum_vacuum_cost_delay=0','autovacuum_analyze_scale_factor=0.02']::text[])`

// The close set is a RANGE (close_time) parent of durable ordinary leaves with
// its DEFAULT partition, so a capture always finds a partition.
const contractCloseSetPartitionArtifactQuery = `(EXISTS (SELECT 1 FROM pg_partitioned_table partitioned
 JOIN pg_class parent ON parent.oid=partitioned.partrelid
 JOIN pg_attribute key_column ON key_column.attrelid=parent.oid AND key_column.attnum=partitioned.partattrs[0]
 WHERE parent.oid=to_regclass('public.contract_close_set') AND parent.relkind='p' AND parent.relpersistence='p'
 AND partitioned.partstrat='r' AND partitioned.partnatts=1 AND key_column.attname='close_time')
 AND EXISTS (SELECT 1 FROM pg_inherits inheritance JOIN pg_class leaf ON leaf.oid=inheritance.inhrelid
 WHERE inheritance.inhparent=to_regclass('public.contract_close_set')
 AND leaf.relname='contract_close_set_default' AND pg_get_expr(leaf.relpartbound, leaf.oid)='DEFAULT')
 AND NOT EXISTS (SELECT 1 FROM pg_partition_tree(to_regclass('public.contract_close_set')) tree
 JOIN pg_class leaf ON leaf.oid=tree.relid
 WHERE tree.relid<>to_regclass('public.contract_close_set')
 AND (NOT tree.isleaf OR leaf.relkind<>'r' OR leaf.relpersistence<>'p')))`

var contractHotCloseMigrationContract = migrationCatalogValue(func() snMainnetMigrationContract {
	return migrationCurrentSuffix(
		server.ContractHotCloseMigrationVersion(),
		"the side tables of a HOT contract close",
		migrationFp2Table("contract_open_set"),
		snMainnetMigrationColumns("contract_open_set",
			snMainnetMigrationColumn{name: "contract_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "source_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "destination_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "payer_network_id", kind: "uuid", notNull: false},
			snMainnetMigrationColumn{name: "create_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "expiration_time", kind: "timestamp without time zone", notNull: false},
			snMainnetMigrationColumn{name: "dispute", kind: "boolean", notNull: true},
			snMainnetMigrationColumn{name: "transfer_byte_count", kind: "bigint", notNull: true},
			snMainnetMigrationColumn{name: "companion_contract_id", kind: "uuid", notNull: false},
			snMainnetMigrationColumn{name: "priority", kind: "integer", notNull: true}),
		snMainnetMigrationConstraints("contract_open_set", "PRIMARY KEY (contract_id)"),
		contractHotCloseIndexArtifacts("contract_open_set"),
		contractOpenSetStorageArtifactQuery,
		contractCloseSetPartitionArtifactQuery,
		snMainnetMigrationColumns("contract_close_set",
			snMainnetMigrationColumn{name: "close_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "contract_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "destination_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "outcome", kind: "character varying(32)", notNull: false}),
		snMainnetMigrationConstraints("contract_close_set", "PRIMARY KEY (close_time, contract_id)"),
		contractHotCloseIndexArtifacts("contract_close_set"),
		migrationFp2Table("contract_close_unstamped"),
		snMainnetMigrationColumns("contract_close_unstamped",
			snMainnetMigrationColumn{name: "contract_id", kind: "uuid", notNull: true},
			snMainnetMigrationColumn{name: "outcome", kind: "character varying(32)", notNull: true}),
		snMainnetMigrationConstraints("contract_close_unstamped", "PRIMARY KEY (contract_id)"),
		migrationFp2Table("contract_hot_close_state"),
		snMainnetMigrationColumns("contract_hot_close_state",
			snMainnetMigrationColumn{name: "singleton", kind: "boolean", notNull: true, defaultExpression: "true"},
			snMainnetMigrationColumn{name: "capture_time", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "close_set_from", kind: "timestamp without time zone", notNull: true},
			snMainnetMigrationColumn{name: "close_set_complete_time", kind: "timestamp without time zone", notNull: false},
			snMainnetMigrationColumn{name: "open_set_complete_time", kind: "timestamp without time zone", notNull: false}),
		snMainnetMigrationConstraints("contract_hot_close_state", "PRIMARY KEY (singleton)", "CHECK (singleton)"),
		snMainnetMigrationFunction("contract_hot_close_capture()", "trigger", "plpgsql", "v", false, server.ContractHotCloseCaptureBodySql()),
		"("+contractHotCloseTriggersAbsent()+" OR "+contractHotCloseTriggersPresent()+")",
	)
})
