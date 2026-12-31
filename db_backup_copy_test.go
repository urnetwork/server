// The rows outside the contracts that say which provider somebody uses, for
// the database backups (backup_copy_schema.go), against the whole migrated
// schema.
package server

import (
	"maps"
	"strings"
	"testing"
)

// The tables outside the contracts' rule with a column that names a provider
// beside one that names a user, each with why a backup's file without contracts
// may hold it, or that a statement of backupCopyStatements covers it.
// A table that names both inside a text or a json value is not found by its
// columns, and is listed by hand.
var backupUserAndProviderReviewed = map[string]string{
	"provider_client_verdict":     "emptied in the copy",
	"st_payout_wallet_resolution": "a provider's own network and wallet",
	"st_verified_wallet_consent":  "a provider's own network and wallet",
	"provider_bandwidth_quota":    "client_id is the measured provider, and provider_bandwidth_quota_id the row's own id: no user",
	"proxy_exit_assignment":       "a hosted proxy's fixed exit, which a restored proxy needs",
	"proxy_device_config":         "a hosted proxy's settings, whose json names the provider it is pinned to",
}

// Sidecar's compute ledger (DESIGN-COMPUTE.md §9), once its groups are linked or
// registered. Its provider column is a small number for the company that serves
// a model, a search or an enclave, and never another user of the network. The
// rows are what a network was billed, which a restore needs.
var backupComputeProviderReviewed = map[string]string{
	"compute_charge":           "a company's number; the main dump holds none of its rows, some of which live 72 hours",
	"compute_charge_day":       "a company's number, in a network's bill by day",
	"compute_charge_total":     "a company's number, in a network's totals",
	"compute_direct_mismatch":  "a company's number, beside a call whose receipt named another model",
	"compute_dispute":          "a company's number, beside the units a bill is disputed by",
	"compute_enclave":          "a company's number and its name for the machine",
	"compute_op":               "a company's number; the main dump holds none of its rows, which live 24 to 72 hours",
	"compute_overrun_question": "a company's number, beside a network's answer about its overruns",
}

// Every table with a column for a provider and one for a user is found by the
// contracts' rule or reviewed, and every table a statement names exists.
func TestBackupTablesNamingAUserAndAProviderAreReviewed(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		contracts := readBackupContractTables(t)
		read := func(sql string) (values []string) {
			MaintenanceDb(ctx, func(conn PgConn) {
				values = nil
				result, err := conn.Query(ctx, sql)
				WithPgResult(result, err, func() {
					for result.Next() {
						var value string
						Raise(result.Scan(&value))
						values = append(values, value)
					}
				})
			})
			return
		}
		suspects := read(`
			SELECT relation.relname::text
			FROM pg_class AS relation
			INNER JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
			INNER JOIN pg_attribute AS field ON field.attrelid = relation.oid AND 0 < field.attnum AND NOT field.attisdropped
			WHERE namespace.nspname = 'public' AND relation.relkind IN ('r', 'p') AND NOT relation.relispartition AND relation.relpersistence = 'p'
			GROUP BY relation.relname
			HAVING
				bool_or(field.attname ~ '^(provider|exit|egress)(_[a-z]+)*_(client_id|network_id|device_id|id)$' OR field.attname = 'provider') AND
				bool_or(field.attname ~ '(^|_)(network_id|client_id|proxy_id|balance_id|user_id)$' AND field.attname !~ '^(provider|exit|egress)')
			ORDER BY 1
		`)
		statements := read(`SELECT statement FROM backup_copy_statements() ORDER BY statement_order`)
		exists := map[string]bool{}
		for _, table := range read(`SELECT relname::text FROM pg_class WHERE relkind IN ('r', 'p')`) {
			exists[table] = true
		}
		reviewed := maps.Clone(backupUserAndProviderReviewed)
		if exists["compute_op"] {
			maps.Copy(reviewed, backupComputeProviderReviewed)
		}
		for _, table := range suspects {
			if !contracts[table] && reviewed[table] == "" {
				t.Errorf("%s may say which provider somebody uses: take it out of the backups (backupCopyStatements), or say in backupUserAndProviderReviewed why it may stay", table)
			}
		}
		for table := range reviewed {
			if !exists[table] || contracts[table] {
				t.Errorf("%s is reviewed, but exists is %t and a contract table %t", table, exists[table], contracts[table])
			}
		}
		if len(statements) != len(backupCopyStatements) || !strings.Contains(strings.Join(statements, "\n"), "provider_client_verdict") {
			t.Errorf("the function returns %q", statements)
		}
		for _, statement := range statements {
			// each runs as it is
			Tx(ctx, func(tx PgTx) { RaisePgResult(tx.Exec(ctx, statement)) })
		}
	})
}
