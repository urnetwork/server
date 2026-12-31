package server

import (
	"context"
	"fmt"

	"github.com/urnetwork/glog"
)

/*
Use manual editing to fix or backport changes.

To list all tables in Postgres:

```
SELECT * FROM pg_catalog.pg_tables
WHERE schemaname NOT IN  ('pg_catalog', 'information_schema')
```


*/

var DbMigrationVerbose = false

type SqlMigration struct {
	sql string
}

func newSqlMigration(sql string) *SqlMigration {
	return &SqlMigration{
		sql: sql,
	}
}

// OnlineSqlMigration runs catalog-changing SQL that postgres forbids inside a
// transaction (notably CREATE/DROP INDEX CONCURRENTLY). auditSql is the
// transaction-safe equivalent replayed into the schema audit's throwaway DB.
// Keeping both forms in the migration stream means online production changes
// remain part of the expected schema instead of becoming invisible code
// migrations.
type OnlineSqlMigration struct {
	recoverySql string
	sql         string
	auditSql    string
	completion  *onlineIndexMigrationCompletion
	// an index on a contract table, built per partition once the table is
	// partitioned (newContractIndexMigration)
	contractIndex *contractIndexMigration
}

func newOnlineSqlMigration(sql string, auditSql string) *OnlineSqlMigration {
	return &OnlineSqlMigration{sql: sql, auditSql: auditSql}
}

// newRestartableOnlineSqlMigration adds an independently committed recovery
// statement before the online DDL. Each statement is sent in its own protocol
// round trip: PostgreSQL forbids concurrent index operations even inside the
// implicit transaction created by one multi-statement query.
func newRestartableOnlineSqlMigration(recoverySql string, sql string, auditSql string) *OnlineSqlMigration {
	return &OnlineSqlMigration{recoverySql: recoverySql, sql: sql, auditSql: auditSql}
}

func (m *OnlineSqlMigration) productionSqlSteps() []string {
	steps := make([]string, 0, 2)
	if m.recoverySql != "" {
		steps = append(steps, m.recoverySql)
	}
	return append(steps, m.sql)
}

func executeOnlineSqlMigration(
	ctx context.Context,
	migration *OnlineSqlMigration,
	exec func(context.Context, string) error,
) error {
	for _, sql := range migration.productionSqlSteps() {
		if err := exec(ctx, sql); err != nil {
			return err
		}
	}
	return nil
}

// important these migration functions must be idempotent
//
// The schema audit (db_audit.go) never runs a callback: it builds the expected
// public catalog from the SQL migrations. A code migration whose callback also
// adds or changes tables, columns, indexes or constraints declares that DDL as
// auditSql (newSchemaCodeMigration), and the audit replays it in the
// callback's place. auditSql is not part of the migration's identity, which is
// its id.
type CodeMigration struct {
	id       string
	callback func(context.Context)
	auditSql string
}

func newCodeMigration(id string, callback func(context.Context)) *CodeMigration {
	return &CodeMigration{
		id:       id,
		callback: callback,
	}
}

// newSchemaCodeMigration is a code migration whose callback runs auditSql, the
// transaction-safe catalog DDL, besides its data work. Pass the callback's own
// statement, so the two cannot differ; the schema audit tests compare a
// migrated database with the replay.
func newSchemaCodeMigration(id string, auditSql string, callback func(context.Context)) *CodeMigration {
	return &CodeMigration{
		id:       id,
		callback: callback,
		auditSql: auditSql,
	}
}

func migrationSetIdleInTransactionTimeout(ctx context.Context) {
	MaintenanceDb(ctx, func(conn PgConn) {
		var alterSql string
		result, err := conn.Query(ctx, `
			SELECT format(
				'ALTER DATABASE %I SET idle_in_transaction_session_timeout = %L',
				current_database(),
				'5min'
			)
		`)
		WithPgResult(result, err, func() {
			if result.Next() {
				Raise(result.Scan(&alterSql))
			}
		})
		if alterSql == "" {
			panic("could not resolve current database for idle transaction timeout")
		}
		RaisePgResult(conn.Exec(ctx, alterSql))
	}, OptReadWrite(), OptNoRetry())
}

func migrationVacuumPendingTask(ctx context.Context) {
	// VACUUM cannot run inside the per-migration transaction. The table is a
	// small queue; this removes versions that became reclaimable after the idle
	// transaction guard above and refreshes the poll index statistics.
	MaintenanceDb(ctx, func(conn PgConn) {
		RaisePgResult(conn.Exec(ctx, `VACUUM (ANALYZE) pending_task`))
	}, OptReadWrite(), OptNoRetry())
}

func DbVersion(ctx context.Context) int {
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(
			ctx,
			`
            CREATE TABLE IF NOT EXISTS migration_audit (
                migration_time timestamp NOT NULL DEFAULT now(),
                start_version_number int NOT NULL,
                end_version_number int NULL,
                status varchar(32) NOT NULL
            )
            `,
		))
	})

	var endVersionNumber int
	MaintenanceDb(ctx, func(conn PgConn) {
		result, err := conn.Query(
			ctx,
			`
            SELECT COALESCE(MAX(end_version_number), 0) AS max_end_version_number
            FROM migration_audit
            WHERE status = 'success'
            `,
		)
		WithPgResult(result, err, func() {
			if result.Next() {
				Raise(result.Scan(&endVersionNumber))
			}
		})
	})

	return endVersionNumber
}

// MigrationCount is the number of migrations defined locally. The version a DB
// reaches after applying all of them is this count (versions are 1-indexed by
// end_version_number, which equals the migration's slice index + 1).
func MigrationCount() int {
	return len(migrations)
}

func ApplyDbMigrations(ctx context.Context) {
	ApplyDbMigrationsUpTo(ctx, len(migrations))
}

// ApplyDbMigrationsUpTo applies migrations until the DB reaches version upTo
// (i.e. it applies the migrations at slice indices [DbVersion, upTo)). Passing
// len(migrations) is equivalent to ApplyDbMigrations. Used by the schema audit
// to reconstruct the schema a given recorded version is supposed to produce.
func ApplyDbMigrationsUpTo(ctx context.Context, upTo int) {
	if upTo > len(migrations) {
		upTo = len(migrations)
	}
	startVersion := DbVersion(ctx)
	verifyMigrationCatalog(ctx, startVersion)
	for i := startVersion; i < upTo; i += 1 {
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO migration_audit (start_version_number, status) VALUES ($1, 'start')`,
				i,
			))
		})
		switch v := migrations[i].(type) {
		case *SqlMigration:
			if DbMigrationVerbose {
				glog.Infof("[migrate][%d/%d]sql = %s\n", i+1, len(migrations), v.sql)
			}
			MaintenanceTx(ctx, func(tx PgTx) {
				defer func() {
					if err := recover(); err != nil {
						// print the sql for debugging
						glog.Infof("[migrate][%d/%d]err = %s; sql = %s\n", i+1, len(migrations), err, v.sql)
						panic(err)
					}
				}()
				RaisePgResult(tx.Exec(ctx, v.sql))
			})
		case *OnlineSqlMigration:
			if DbMigrationVerbose {
				glog.Infof("[migrate][%d/%d]online sql = %s\n", i+1, len(migrations), v.sql)
			}
			runOnlineSqlMigration(ctx, v)
		case *CodeMigration:
			if DbMigrationVerbose {
				glog.Infof("[migrate][%d/%d]code = %v\n", i+1, len(migrations), v.callback)
			}
			v.callback(ctx)
		default:
			panic(fmt.Errorf("Unknown migration type %T", v))
		}
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(
				ctx,
				`INSERT INTO migration_audit (start_version_number, end_version_number, status) VALUES ($1, $2, 'success')`,
				i,
				i+1,
			))
			Raise(recordMigrationIdentityIfCatalogExists(ctx, tx, i))
		})
	}
}

// style: use varchar not ENUM
// style: in queries with two+ tables, use fully qualified column names
// FIXME perf: CREATE INDEX should always use CONCURRENTLY - we need to use raw connections for the sql, and the db to mark raw connections as not read only
var migrations = []any{
	// newSqlMigration(`CREATE TYPE audit_provider_event_type AS ENUM (
	//  'provider_offline',
	//  'provider_online_superspeed',
	//  'provider_online_not_superspeed'
	// )`),
	// newSqlMigration(`CREATE TYPE audit_event_type AS varchar(64)`),
	// newSqlMigration(`CREATE TYPE audit_event_details_type AS TEXT`),
	newSqlMigration(`
        CREATE TABLE audit_provider_event (
            event_id uuid NOT NULL,
            event_time timestamp NOT NULL DEFAULT now(),
            network_id uuid NOT NULL,
            device_id uuid NOT NULL,
            event_type varchar(64) NOT NULL,
            event_details text NULL,
            country_name varchar(128) NOT NULL,
            region_name varchar(128) NOT NULL,
            city_name varchar(128) NOT NULL,

            PRIMARY KEY (event_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX audit_provider_event_stats_device_id ON audit_provider_event (event_time, device_id, event_id)
    `),
	// newSqlMigration(`CREATE TYPE audit_extender_event_type AS ENUM (
	//  'extender_offline',
	//  'extender_online_superspeed',
	//  'extender_online_not_superspeed'
	// )`),
	newSqlMigration(`
        CREATE TABLE audit_extender_event (
            event_id uuid NOT NULL,
            event_time timestamp NOT NULL DEFAULT now(),
            network_id uuid NOT NULL,
            extender_id uuid NOT NULL,
            event_type varchar(64) NOT NULL,
            event_details text NULL,

            PRIMARY KEY (event_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX audit_extender_event_stats_extender_id ON audit_extender_event (event_time, extender_id, event_id)
    `),
	// newSqlMigration(`CREATE TYPE audit_network_event_type AS ENUM (
	//  'network_created',
	//  'network_deleted'
	// )`),
	newSqlMigration(`
        CREATE TABLE audit_network_event (
            event_id uuid NOT NULL,
            event_time timestamp NOT NULL DEFAULT now(),
            network_id uuid NOT NULL,
            event_type varchar(64) NOT NULL,
            event_details text NULL,

            PRIMARY KEY (event_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX audit_network_event_stats_network_id ON audit_network_event (event_time, network_id, event_id)
    `),
	// newSqlMigration(`CREATE TYPE audit_device_event_type AS ENUM (
	//  'device_added',
	//  'device_removed'
	// )`),
	newSqlMigration(`
        CREATE TABLE audit_device_event (
            event_id uuid NOT NULL,
            event_time timestamp NOT NULL DEFAULT now(),
            network_id uuid NOT NULL,
            device_id uuid NOT NULL,
            event_type varchar(64) NOT NULL,
            event_details text NULL,

            PRIMARY KEY (event_time, device_id, event_id),
            UNIQUE (event_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX audit_device_event_stats_device_id ON audit_device_event (event_time, device_id, event_id)
    `),
	// newSqlMigration(`CREATE TYPE audit_contract_event_type AS ENUM (
	//  'contract_closed_success'
	// )`),
	// RENAMED `transfer_bytes` to `transfer_byte_count`
	newSqlMigration(`
        CREATE TABLE audit_contract_event (
            event_id uuid NOT NULL,
            event_time timestamp NOT NULL DEFAULT now(),
            contract_id uuid NOT NULL,
            client_network_id uuid NOT NULL,
            client_device_id uuid NOT NULL,
            provider_network_id uuid NOT NULL,
            provider_device_id uuid NOT NULL,
            extender_network_id uuid NULL,
            extender_id uuid NULL,
            event_type varchar(64) NOT NULL,
            event_details text NULL,
            transfer_bytes bigint NOT NULL DEFAULT 0,
            transfer_packets bigint NOT NULL DEFAULT 0,

            PRIMARY KEY (event_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX audit_contract_event_stats ON audit_contract_event (event_time, transfer_bytes, transfer_packets)
    `),
	newSqlMigration(`
        CREATE INDEX audit_contract_event_stats_extender_id
        ON audit_contract_event (event_time, extender_id, transfer_bytes, transfer_packets)
    `),

	newSqlMigration(`
        CREATE TABLE network (
            network_id uuid NOT NULL,
            network_name varchar(256) NOT NULL,
            admin_user_id uuid NOT NULL,

            PRIMARY KEY (network_id),
            UNIQUE (network_name)
        )
    `),
	newSqlMigration(`
        CREATE INDEX network_admin_user_id ON network (admin_user_id, network_id)
    `),

	// DROPPED
	newSqlMigration(`
        CREATE TYPE auth_type AS ENUM (
            'password',
            'apple',
            'google'
        )
    `),
	// ALTER auth_type changed to varchar(32)
	// RENAME validate to verified
	// password_hash: 32-byte argon2 hash digest
	// password_salt: 32-byte random
	// FIXME add network_id
	newSqlMigration(`
        CREATE TABLE network_user (
            user_id uuid NOT NULL,
            user_name varchar(128) NOT NULL,
            auth_type auth_type NOT NULL,
            user_auth varchar(256) NULL,
            password_hash bytea NULL,
            password_salt bytea NULL,
            auth_jwt text NULL,
            validated bool NOT NULL DEFAULT false,

            PRIMARY KEY (user_id),
            UNIQUE (user_auth)
        )
    `),
	// the index of user_auth is covered by the unique index

	// MIGRATED client_ipv4/client_ip moved to client_address_hash/client_port
	// an attempt any of:
	// - network create
	// - login
	// - password login
	// - reset
	// - validation
	// client_ipv4: 4 bytes stored in dot notation
	newSqlMigration(`
        CREATE TABLE user_auth_attempt (
            user_auth_attempt_id uuid NOT NULL,
            user_auth varchar(256) NULL,
            attempt_time timestamp NOT NULL DEFAULT now(),
            client_ipv4 varchar(16) NOT NULL,
            success bool NOT NULL,

            PRIMARY KEY (user_auth_attempt_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX user_auth_attempt_client_ipv4 ON user_auth_attempt (client_ipv4, attempt_time)
    `),
	newSqlMigration(`
        CREATE INDEX user_auth_attempt_user_auth ON user_auth_attempt (user_auth, attempt_time)
    `),
	// reset_code: 64-byte hex
	// reset codes must be globally unique because of the way they are used
	newSqlMigration(`
        CREATE TABLE user_auth_reset (
            user_auth_reset_id uuid NOT NULL,
            user_id uuid NOT NULL,
            reset_time timestamp NOT NULL DEFAULT now(),
            reset_code varchar(256) NOT NULL,
            used bool NOT NULL DEFAULT false,

            PRIMARY KEY (user_auth_reset_id),
            UNIQUE (reset_code)
        )
    `),
	newSqlMigration(`
        CREATE INDEX user_auth_reset_user_id ON user_auth_reset (user_id, reset_code)
    `),
	// DROPPED and recreated as `user_auth_verify` (see below)
	newSqlMigration(`
        CREATE TABLE user_auth_validate (
            user_auth_validate_id uuid NOT NULL,
            user_id uuid NOT NULL,
            validate_time timestamp NOT NULL DEFAULT now(),
            validate_code varchar(16) NOT NULL,
            used bool NOT NULL DEFAULT false,

            PRIMARY KEY (user_auth_validate_id),
            UNIQUE (user_id, validate_code)
        )
    `),

	newSqlMigration(`
        CREATE TABLE account_feedback (
            feedback_id uuid NOT NULL,
            network_id uuid NOT NULL,
            user_id uuid NOT NULL,
            feedback_time timestamp NOT NULL DEFAULT now(),
            uses_personal bool NOT NULL DEFAULT false,
            uses_business bool NOT NULL DEFAULT false,
            needs_private bool NOT NULL DEFAULT false,
            needs_safe bool NOT NULL DEFAULT false,
            needs_global bool NOT NULL DEFAULT false,
            needs_collaborate bool NOT NULL DEFAULT false,
            needs_app_control bool NOT NULL DEFAULT false,
            needs_block_data_brokers bool NOT NULL DEFAULT false,
            needs_block_ads bool NOT NULL DEFAULT false,
            needs_focus bool NOT NULL DEFAULT false,
            needs_connect_servers bool NOT NULL DEFAULT false,
            needs_run_servers bool NOT NULL DEFAULT false,
            needs_prevent_cyber bool NOT NULL DEFAULT false,
            needs_audit bool NOT NULL DEFAULT false,
            needs_zero_trust bool NOT NULL DEFAULT false,
            needs_visualize bool NOT NULL DEFAULT false,
            needs_other text NULL,

            PRIMARY KEY (feedback_id)
        )
    `),
	newSqlMigration(`
        CREATE TABLE account_preferences (
            network_id uuid NOT NULL,
            product_updates bool NOT NULL DEFAULT false,

            PRIMARY KEY (network_id)
        )
    `),

	// DROPPED and re-created
	newSqlMigration(`
        CREATE TABLE search_value (
            realm varchar(16) NOT NULL,
            value_id uuid NOT NULL,
            value varchar(1024) NOT NULL,
            alias int NOT NULL DEFAULT 0,

            PRIMARY KEY(value_id, alias)
        )
    `),
	// DROPPED
	newSqlMigration(`
        CREATE INDEX search_value_realm_value ON search_value (realm, value, value_id, alias)
    `),

	// DROPPED and re-created
	newSqlMigration(`
        CREATE TABLE search_projection (
            realm varchar(16) NOT NULL,
            dim smallint NOT NULL,
            elen smallint NOT NULL,
            dord smallint NOT NULL,
            dlen smallint NOT NULL,
            vlen smallint NOT NULL,
            value_id uuid NOT NULL,
            alias int NOT NULL DEFAULT 0,

            PRIMARY KEY (realm, dim, elen, dord, dlen, vlen, value_id, alias)
        )
    `),
	// DROPPED
	newSqlMigration(`
        CREATE INDEX search_projection_value_id ON search_projection (value_id, alias)
    `),

	newSqlMigration(`
        ALTER TABLE network_user RENAME COLUMN validated TO verified
    `),
	newSqlMigration(`
        DROP TABLE user_auth_validate
    `),
	// verify_code: 4-byte hex
	newSqlMigration(`
        CREATE TABLE user_auth_verify (
            user_auth_verify_id uuid NOT NULL,
            user_id uuid NOT NULL,
            verify_time timestamp NOT NULL DEFAULT now(),
            verify_code varchar(16) NOT NULL,
            used bool NOT NULL DEFAULT false,

            PRIMARY KEY (user_auth_verify_id),
            UNIQUE (user_id, verify_code)
        )
    `),

	newSqlMigration(`
        ALTER TABLE audit_contract_event
        RENAME transfer_bytes TO transfer_byte_count
    `),

	// ADDED device_id
	// REMOVED device_spec
	// RESIZED device_spec to varchar(256)
	newSqlMigration(`
        CREATE TABLE network_client (
            client_id uuid NOT NULL,
            network_id uuid NOT NULL,
            active bool NOT NULL DEFAULT true,
            description varchar(256) NULL,
            device_spec varchar(64) NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            auth_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (client_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX network_client_network_id_active ON network_client (network_id, active)
    `),
	newSqlMigration(`
        CREATE INDEX network_client_network_id_create_time ON network_client (network_id, create_time)
    `),

	// newSqlMigration(`
	//  CREATE TYPE provide_mode AS ENUM (
	//      'network',
	//      'ff',
	//      'public',
	//      'stream'
	//  )
	// `),

	// DROPPED use `provide_key`
	newSqlMigration(`
        CREATE TABLE client_provide (
            client_id uuid NOT NULL,
            provide_mode int NOT NULL DEFAULT 0,

            PRIMARY KEY (client_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE provide_key (
            client_id uuid NOT NULL,
            provide_mode int NOT NULL,
            secret_key bytea NOT NULL,

            PRIMARY KEY (client_id, provide_mode)
        )
    `),

	// `client_address` is ip:port
	// ipv6 is at most 45 chars, plus 7 for the :port
	// see https://stackoverflow.com/questions/166132/maximum-length-of-the-textual-representation-of-an-ipv6-address
	newSqlMigration(`
        CREATE TABLE network_client_connection (
            client_id uuid NOT NULL,
            connection_id uuid NOT NULL,
            connected bool NOT NULL DEFAULT true,
            connect_time timestamp NOT NULL,
            disconnect_time timestamp NULL,
            connection_host varchar(128) NOT NULL,
            connection_service varchar(128) NOT NULL,
            connection_block varchar(128) NOT NULL,
            client_address varchar(52) NOT NULL,

            PRIMARY KEY (connection_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX network_client_connection_client_id_connected ON network_client_connection (client_id, connected)
    `),

	// DROPPED
	newSqlMigration(`
        CREATE TABLE ip_location_lookup (
            ip_address varchar(64) NOT NULL,
            lookup_time timestamp NOT NULL DEFAULT now(),
            result_json text NOT NULL,

            PRIMARY KEY (ip_address, lookup_time)
        )
    `),

	// newSqlMigration(`
	//  CREATE TYPE location_type AS ENUM (
	//      'city',
	//      'region',
	//      'country'
	//  )
	// `),

	// DROPPED and recreated
	newSqlMigration(`
        CREATE TABLE location (
            location_id uuid NOT NULL,
            location_type varchar(16) NOT NULL,
            location_name varchar(128) NOT NULL,
            city_location_id uuid NULL,
            region_location_id uuid NULL,
            country_location_id uuid NULL,
            country_code char(2) NOT NULL,

            PRIMARY KEY (location_id)
        )
    `),
	// DROPPED and recreated
	newSqlMigration(`
        CREATE INDEX location_type_country_code_name ON location (location_type, country_code, location_name, country_location_id, region_location_id, location_id)
    `),

	// DROPPED and recreated
	newSqlMigration(`
        CREATE TABLE location_group (
            location_group_id uuid NOT NULL,
            location_group_name varchar(128) NOT NULL,
            promoted bool NOT NULL DEFAULT false,

            PRIMARY KEY (location_group_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX location_group_name ON location_group (location_group_name, location_group_id)
    `),

	newSqlMigration(`
        CREATE TABLE location_group_member (
            location_group_id uuid NOT NULL,
            location_id uuid NOT NULL,

            PRIMARY KEY (location_group_id, location_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX location_group_member_location_id ON location_group_member (location_id, location_group_id)
    `),

	// this denormalizes to speed up finding client_ids by location
	// (connection_id, client_id)
	// (city_location_id, region_location_id, country_location_id)
	newSqlMigration(`
        CREATE TABLE network_client_location (
            connection_id uuid NOT NULL,
            client_id uuid NOT NULL,
            city_location_id uuid NOT NULL,
            region_location_id uuid NOT NULL,
            country_location_id uuid NOT NULL,

            PRIMARY KEY (connection_id)
        )
    `),
	// 3 separate indexes: city location id, region, country
	newSqlMigration(`
        CREATE INDEX network_client_location_city_client_id ON network_client_location (city_location_id, client_id)
    `),
	newSqlMigration(`
        CREATE INDEX network_client_location_region_client_id ON network_client_location (region_location_id, client_id)
    `),
	newSqlMigration(`
        CREATE INDEX network_client_location_country_client_id ON network_client_location (country_location_id, client_id)
    `),

	// ALTERED No columns are allowed null
	newSqlMigration(`
        CREATE TABLE network_client_resident (
            client_id uuid NOT NULL,
            instance_id uuid NOT NULL,
            resident_id uuid NULL,
            resident_host varchar(128) NULL,
            resident_service varchar(128) NULL,
            resident_block varchar(128) NULL,

            PRIMARY KEY (client_id),
            UNIQUE (resident_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX network_client_resident_host_port ON network_client_resident (resident_host, resident_id)
    `),

	newSqlMigration(`
        CREATE TABLE network_client_resident_port (
            client_id uuid NOT NULL,
            resident_id uuid NOT NULL,
            resident_internal_port int NOT NULL,

            PRIMARY KEY (client_id, resident_id, resident_internal_port)
        )
    `),

	// ADDED subsidy_net_revenue_nano_cents
	// ADDED paid
	// net_revenue_nano_cents is how much was received for this balance (revenue - intermediary fees)
	newSqlMigration(`
        CREATE TABLE transfer_balance (
            balance_id uuid NOT NULL,
            network_id uuid NOT NULL,
            start_time timestamp NOT NULL DEFAULT now(),
            end_time timestamp NOT NULL,
            start_balance_byte_count bigint NOT NULL,
            net_revenue_nano_cents bigint NOT NULL,

            balance_byte_count bigint NOT NULL,
            active bool GENERATED ALWAYS AS (0 < balance_byte_count) STORED,

            PRIMARY KEY (balance_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX transfer_balance_network_id_active_end_time ON transfer_balance (network_id, active, end_time)
    `),

	// newSqlMigration(`
	//  CREATE TYPE contract_outcome AS ENUM (
	//      'settled',
	//      'dispute_resolved_to_source',
	//      'dispute_resolved_to_destination'
	//  )
	// `),

	// ADDED companion_contract_id
	// ADDED priority
	// ADDED payer_network_id
	// ADDED payee_network_id
	newSqlMigration(`
        CREATE TABLE transfer_contract (
            contract_id uuid NOT NULL,
            source_network_id uuid NOT NULL,
            source_id uuid NOT NULL,
            destination_network_id uuid NOT NULL,
            destination_id uuid NOT NULL,
            open bool GENERATED ALWAYS AS (dispute = false AND outcome IS NULL) STORED,
            transfer_byte_count bigint NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            close_time timestamp NULL,

            dispute bool NOT NULL DEFAULT false,
            outcome varchar(32) NULL,

            PRIMARY KEY (contract_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX transfer_contract_open_source_id ON transfer_contract (open, source_id, destination_id, contract_id)
    `),
	newSqlMigration(`
        CREATE INDEX transfer_contract_open_destination_id ON transfer_contract (open, destination_id, source_id, contract_id)
    `),

	// newSqlMigration(`
	//  CREATE TYPE contract_party AS ENUM (
	//      'source',
	//      'destination'
	//  )
	// `),

	newSqlMigration(`
        CREATE TABLE contract_close (
            contract_id uuid NOT NULL,
            close_time timestamp NOT NULL DEFAULT now(),
            party varchar(16) NOT NULL,
            used_transfer_byte_count bigint NOT NULL,

            PRIMARY KEY (contract_id, party)
        )
    `),

	// creating an escrow must deduct the balances in the same transaction
	// settling an escrow must put `payout_byte_count` into the target account_balances, and `balance_byte_count - payout_byte_count` back into the origin balance
	// primary key is (contract_id, balance_id) because there can be multiple balances used per contract_id
	newSqlMigration(`
        CREATE TABLE transfer_escrow (
            contract_id uuid NOT NULL,
            balance_id uuid NOT NULL,
            balance_byte_count bigint NOT NULL,

            escrow_date timestamp NOT NULL DEFAULT now(),

            settled bool NOT NULL DEFAULT false,
            settle_time timestamp NULL,
            payout_byte_count bigint NULL,

            PRIMARY KEY (contract_id, balance_id)
        )
    `),

	// note the unpaid balance is `provided_balance_byte_count - paid_balance_byte_count`
	// this equals SUM(transfer_escrow_sweep.payout_byte_count) where payment_id IS NULL
	// the cents to pay out is SUM(transfer_escrow_sweep.net_revenue_cents)
	newSqlMigration(`
        CREATE TABLE account_balance (
            network_id uuid NOT NULL,
            provided_byte_count bigint NOT NULL DEFAULT 0,
            provided_net_revenue_nano_cents bigint NOT NULL DEFAULT 0,
            paid_byte_count bigint NOT NULL DEFAULT 0,
            paid_net_revenue_nano_cents bigint NOT NULL DEFAULT 0,

            PRIMARY KEY (network_id)
        )
    `),

	// sweeps escrow value into an account
	// the payment_id is the payment the swept value was paid out using
	// the value of the unpaid balance needs to go back to the escrows to where the balance came from
	// the cents contribution of each escrow is `(escrow.payout_byte_count / balance.balance_byte_count) * balance.net_revenue_cents`
	//
	// payment flow:
	// 1. create an `account_payment` entry which is `complete=false`
	// 2. associate unpaid `transfer_escrow_sweep` to that payment_id
	// 3. complete the payment with the final amount, and update the `payment_record` for the pending payment
	// 4. when the payment is complete, mark the payment `complete=true`
	newSqlMigration(`
        CREATE TABLE transfer_escrow_sweep (
            contract_id uuid NOT NULL,
            balance_id uuid NOT NULL,
            network_id uuid NOT NULL,
            payout_byte_count bigint NOT NULL,
            payout_net_revenue_nano_cents bigint NOT NULL,
            sweep_time timestamp NOT NULL DEFAULT now(),

            payment_id uuid NULL,

            PRIMARY KEY (contract_id, balance_id, network_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX transfer_escrow_sweep_payment_id ON transfer_escrow_sweep (payment_id)
    `),

	// circle uses the circle sdk for usdc
	// newSqlMigration(`
	//  CREATE TYPE wallet_type AS ENUM (
	//      'circle_uc',
	//      'xch',
	//      'sol'
	//  )
	// `),

	newSqlMigration(`
        CREATE TABLE account_wallet (
            wallet_id uuid NOT NULL,
            network_id uuid NOT NULL,
            wallet_type varchar(32) NOT NULL,
            blockchain varchar(32) NOT NULL,
            wallet_address text NOT NULL,
            active bool NOT NULL DEFAULT true,
            default_token_type varchar(16) NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (wallet_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX account_wallet_active_network_id ON account_wallet (active, network_id, wallet_id)
    `),

	//  `circle_uc_user_id` is the user_id for the circle user-controlled platform
	// DROPPED and recreated
	newSqlMigration(`
        CREATE TABLE circle_uc (
            network_id uuid NOT NULL,
            circle_uc_user_id uuid NOT NULL,

            PRIMARY KEY (network_id)
        )
    `),

	// this is the preferred wallet for payout
	newSqlMigration(`
        CREATE TABLE payout_wallet (
            network_id uuid NOT NULL,
            wallet_id uuid NOT NULL,

            PRIMARY KEY (network_id)
        )
    `),

	// ADDED subsidy_payout_nano_cents
	// payment record is what was submitted to the payment processor
	// payment receipt is the receipt from the payment processor
	newSqlMigration(`
        CREATE TABLE account_payment (
            payment_id uuid NOT NULL,
            payment_plan_id uuid NOT NULL,
            wallet_id uuid NOT NULL,
            payout_byte_count bigint NOT NULL,
            payout_nano_cents bigint NOT NULL,
            min_sweep_time timestamp NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),

            payment_record text NULL,
            token_type varchar(16) NULL,
            token_amount double precision NULL,
            payment_time timestamp NULL,

            payment_receipt text NULL,
            completed bool NOT NULL DEFAULT false,
            complete_time timestamp NULL,

            canceled bool NOT NULL DEFAULT false,
            cancel_time timestamp NULL,

            PRIMARY KEY (payment_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX account_payment_payment_plan ON account_payment (payment_plan_id, payment_id)
    `),

	newSqlMigration(`
        ALTER TABLE user_auth_attempt ALTER client_ipv4 DROP NOT NULL
    `),
	newSqlMigration(`
        ALTER TABLE user_auth_attempt ADD COLUMN client_ip varchar(64) NULL
    `),
	newSqlMigration(`
        ALTER TABLE user_auth_attempt ADD COLUMN client_port int NULL
    `),
	newSqlMigration(`
        CREATE INDEX user_auth_attempt_client_address ON user_auth_attempt (client_ip, client_port, attempt_time)
    `),

	newSqlMigration(`
        CREATE TABLE transfer_balance_code (
            balance_code_id uuid NOT NULL,
            create_time timestamp NOT NULL,
            start_time timestamp NOT NULL,
            end_time timestamp NOT NULL,
            balance_byte_count bigint NOT NULL,
            net_revenue_nano_cents bigint NOT NULL,
            balance_code_secret varchar(128) NOT NULL,

            purchase_event_id varchar(128) NOT NULL,
            purchase_record text NOT NULL,
            purchase_email varchar(256) NOT NULL,

            redeem_time timestamp NULL,
            redeem_balance_id uuid NULL,

            notify_count int NOT NULL DEFAULT 0,
            next_notify_time timestamp NULL,

            redeemed bool GENERATED ALWAYS AS (redeem_balance_id IS NOT NULL) STORED,

            PRIMARY KEY (balance_code_id),
            UNIQUE (balance_code_secret),
            UNIQUE (purchase_event_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX transfer_balance_code_redeemed_time ON transfer_balance_code (redeemed, end_time, next_notify_time)
    `),

	newSqlMigration(`
        DROP INDEX search_value_realm_value
    `),
	newSqlMigration(`
        DROP TABLE search_value
    `),

	newSqlMigration(`
        CREATE TABLE search_value (
            realm varchar(32) NOT NULL,
            value_id uuid NOT NULL,
            value_variant int NOT NULL,
            value varchar(1024) NOT NULL,
            alias int NOT NULL DEFAULT 0,

            vlen smallint GENERATED ALWAYS AS (LENGTH(value)) STORED,

            PRIMARY KEY(realm, value_id, value_variant, alias)
        )
    `),
	newSqlMigration(`
        CREATE INDEX search_value_realm_vlen ON search_value (realm, vlen)
    `),

	newSqlMigration(`
        DROP INDEX search_projection_value_id
    `),
	newSqlMigration(`
        DROP TABLE search_projection
    `),

	newSqlMigration(`
        CREATE TABLE search_projection (
            realm varchar(32) NOT NULL,
            dim smallint NOT NULL,
            elen smallint NOT NULL,
            dord smallint NOT NULL,
            dlen smallint NOT NULL,
            vlen smallint NOT NULL,
            value_id uuid NOT NULL,
            value_variant int NOT NULL,
            alias int NOT NULL DEFAULT 0,

            PRIMARY KEY (realm, dim, elen, dord, dlen, vlen, value_id, value_variant, alias)
        )
    `),

	newSqlMigration(`
        ALTER TABLE network_user ALTER COLUMN auth_type TYPE varchar(32)
    `),

	newSqlMigration(`
        DROP TYPE auth_type
    `),

	newSqlMigration(`
        DROP INDEX location_type_country_code_name
    `),

	newSqlMigration(`
        DROP TABLE location
    `),

	newSqlMigration(`
        CREATE TABLE location (
            location_id uuid NOT NULL,
            location_type varchar(16) NOT NULL,
            location_name varchar(128) NOT NULL,
            city_location_id uuid NULL,
            region_location_id uuid NULL,
            country_location_id uuid NULL,
            country_code char(2) NOT NULL,
            location_full_name varchar(256) NOT NULL,

            PRIMARY KEY (location_id),
            UNIQUE(location_full_name)
        )
    `),
	newSqlMigration(`
        CREATE INDEX location_type_country_code_name ON location (location_type, country_code, location_name, country_location_id, region_location_id, location_id)
    `),

	newSqlMigration(`
        DROP INDEX location_group_name
    `),

	newSqlMigration(`
        DROP TABLE location_group
    `),

	newSqlMigration(`
        CREATE TABLE location_group (
            location_group_id uuid NOT NULL,
            location_group_name varchar(128) NOT NULL,
            promoted bool NOT NULL DEFAULT false,

            PRIMARY KEY (location_group_id),
            UNIQUE (location_group_name)
        )
    `),

	newSqlMigration(`
        ALTER TABLE network_client ALTER COLUMN device_spec TYPE varchar(256)
    `),

	newSqlMigration(`
        DROP TABLE circle_uc
    `),

	newSqlMigration(`
        CREATE TABLE circle_uc (
            network_id uuid NOT NULL,
            user_id uuid NOT NULL,
            circle_uc_user_id uuid NOT NULL,

            PRIMARY KEY (network_id, user_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE auth_code (
            auth_code_id uuid NOT NULL,
            network_id uuid NOT NULL,
            user_id uuid NOT NULL,
            auth_code varchar(1024) NOT NULL,
            create_time timestamp NOT NULL,
            end_time timestamp NOT NULL,
            uses int NOT NULL,
            remaining_uses int NOT NULL,
            active bool GENERATED ALWAYS AS (0 < remaining_uses) STORED,

            PRIMARY KEY (auth_code_id),
            UNIQUE (auth_code)
        )
    `),

	newSqlMigration(`
        CREATE INDEX auth_code_active_network_id ON auth_code (active, network_id, auth_code_id)
    `),

	newSqlMigration(`
        CREATE INDEX auth_code_active_user_id ON auth_code (active, user_id, auth_code_id)
    `),

	newSqlMigration(`
        CREATE TABLE auth_code_session (
            auth_code_id uuid NOT NULL,
            auth_session_id uuid NOT NULL,

            PRIMARY KEY (auth_code_id, auth_session_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE auth_session (
            auth_session_id uuid NOT NULL,
            active bool NOT NULL DEFAULT true,

            network_id uuid NOT NULL,
            user_id uuid NOT NULL,

            PRIMARY KEY (auth_session_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX auth_session_active_network_id ON auth_session (active, network_id, auth_session_id)
    `),

	newSqlMigration(`
        CREATE INDEX auth_session_active_user_id ON auth_session (active, user_id, auth_session_id)
    `),

	newSqlMigration(`
        CREATE TABLE auth_session_expiration (
            network_id uuid NOT NULL,
            expire_time timestamp NOT NULL,

            PRIMARY KEY (network_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX search_projection_value ON search_projection (realm, value_id, value_variant, alias)
    `),

	newSqlMigration(`
        CREATE TABLE privacy_agent_request (
            privacy_agent_request_id uuid NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            country_of_residence varchar(256) NOT NULL,
            region_of_residence varchar(256) NOT NULL,
            correspondence_email varchar(256) NOT NULL,
            consent bool NOT NULL,
            email_text_to varchar(256) NOT NULL,
            email_text_subject text NOT NULL,
            email_text_body text NOT NULL,
            service_name varchar(256) NOT NULL,
            service_user varchar(256) NOT NULL,

            PRIMARY KEY (privacy_agent_request_id)
        )
    `),

	// ALTERED create_time timestamp with time zone -> timestamp
	newSqlMigration(`
        CREATE TABLE complete_privacy_policy (
            privacy_policy_id uuid NOT NULL,
            create_time timestamp with time zone NOT NULL DEFAULT now(),
            service_name varchar(256) NOT NULL,
            pending bool NOT NULL,
            privacy_policy_text text NULL,

            PRIMARY KEY (privacy_policy_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE complete_privacy_policy_service_url (
            privacy_policy_id uuid NOT NULL,
            service_url text NOT NULL
        )
    `),

	newSqlMigration(`
        CREATE INDEX complete_privacy_policy_service_url_privacy_policy_id ON complete_privacy_policy_service_url (privacy_policy_id)
    `),

	newSqlMigration(`
        CREATE TABLE complete_privacy_policy_extracted_url (
            privacy_policy_id uuid NOT NULL,
            extracted_url text NOT NULL
        )
    `),

	newSqlMigration(`
        CREATE INDEX complete_privacy_policy_extracted_url_privacy_policy_id ON complete_privacy_policy_extracted_url (privacy_policy_id)
    `),

	newSqlMigration(`
        CREATE TABLE latest_complete_privacy_policy (
            service_name varchar(256) NOT NULL,
            privacy_policy_id uuid NOT NULL,

            PRIMARY KEY (service_name)
        )
    `),

	newSqlMigration(`
        ALTER TABLE network_client ADD COLUMN device_id uuid NULL
    `),

	newSqlMigration(`
        CREATE INDEX network_client_device_id ON network_client (device_id, client_id)
    `),

	// RESIZED device_spec to varchar(256)
	// ALTERED create_time timestamp with time zone -> timestamp
	newSqlMigration(`
        CREATE TABLE device (
            device_id uuid NOT NULL,
            network_id uuid NOT NULL,
            device_name varchar(256) NOT NULL,
            device_spec varchar(64) NOT NULL,
            create_time timestamp with time zone NOT NULL DEFAULT now(),

            PRIMARY KEY(device_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE device_association_name (
            device_association_id uuid NOT NULL,
            network_id uuid NOT NULL,
            device_name varchar(256) NOT NULL,

            PRIMARY KEY(device_association_id, network_id)
        )
    `),

	// ALTERED add_time timestamp with time zone -> timestamp
	newSqlMigration(`
        CREATE TABLE device_add_history (
            network_id uuid NOT NULL,
            add_time timestamp with time zone NOT NULL DEFAULT now(),
            device_add_id uuid NOT NULL,
            code varchar(1024),
            device_association_id uuid NULL,

            PRIMARY KEY(network_id, add_time, device_add_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE device_association_code (
            device_association_id uuid NOT NULL,
            code varchar(1024),
            code_type varchar(16),

            PRIMARY KEY(device_association_id),
            UNIQUE(code)
        )
    `),

	newSqlMigration(`
        CREATE INDEX device_association_code_type ON device_association_code (code_type)
    `),

	// RESIZED device_spec to varchar(256)
	// ALTERED create_time timestamp with time zone -> timestamp
	// ALTERED expire_time timestamp with time zone -> timestamp
	newSqlMigration(`
        CREATE TABLE device_adopt (
            device_association_id uuid NOT NULL,
            adopt_secret varchar(1024) NOT NULL,
            device_name varchar(256) NOT NULL,
            device_spec varchar(64) NOT NULL,
            owner_network_id uuid NULL,
            owner_user_id uuid NULL,
            device_id uuid NULL,
            client_id uuid NULL,
            confirmed bool NOT NULL DEFAULT false,
            create_time timestamp with time zone NOT NULL DEFAULT now(),
            expire_time timestamp with time zone NULL,

            PRIMARY KEY(device_association_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX device_adopt_owner_network_id ON device_adopt (owner_network_id, confirmed)
    `),

	newSqlMigration(`
        CREATE TABLE device_adopt_auth_session (
            device_association_id uuid NOT NULL,
            auth_session_id uuid NOT NULL,

            PRIMARY KEY(device_association_id, auth_session_id)
        )
    `),

	// ALTERED create_time timestamp with time zone -> timestamp
	newSqlMigration(`
        CREATE TABLE device_share (
            device_association_id uuid NOT NULL,
            device_name varchar(256) NOT NULL,
            source_network_id uuid NOT NULL,
            guest_network_id uuid NULL,
            client_id uuid NULL,
            confirmed bool NOT NULL DEFAULT false,
            create_time timestamp with time zone NOT NULL DEFAULT now(),

            PRIMARY KEY(device_association_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX device_share_source_network_id ON device_share (source_network_id, confirmed)
    `),

	newSqlMigration(`
        CREATE INDEX device_share_guest_network_id ON device_share (guest_network_id, confirmed)
    `),

	newSqlMigration(`
        ALTER TABLE device_adopt ALTER COLUMN device_spec TYPE varchar(256)
    `),

	newSqlMigration(`
        ALTER TABLE device ALTER COLUMN device_spec TYPE varchar(256)
    `),

	newCodeMigration("20240124_populate_device", migration_20240124_PopulateDevice),

	// ALTERED the run_at_block size is 1 second
	// extract(epoch ...) is epoch in seconds
	// https://www.postgresql.org/docs/current/functions-datetime.html#FUNCTIONS-DATETIME-EXTRACT
	newSqlMigration(`
        CREATE TABLE pending_task (
            task_id uuid NOT NULL,
            function_name varchar(1024) NOT NULL,
            args_json TEXT NOT NULL,
            client_address varchar(128) NOT NULL,
            client_by_jwt_json TEXT NULL,
            run_at timestamp NOT NULL,
            run_at_block bigint GENERATED ALWAYS AS (extract(epoch from run_at) / 300) STORED,
            run_once_key varchar(1024) NULL,
            run_priority integer NOT NULL,
            run_max_time_seconds integer NOT NULL,

            claim_time timestamp NOT NULL,
            release_time timestamp NOT NULL,

            reschedule_error TEXT NULL,
            has_reschedule_error bool GENERATED ALWAYS AS (reschedule_error IS NOT NULL) STORED,

            PRIMARY KEY (task_id),
            UNIQUE (run_once_key)
        )
    `),
	newSqlMigration(`
        CREATE INDEX pending_task_run_at_block ON pending_task (run_at_block, run_priority, run_at)
    `),
	newSqlMigration(`
        CREATE INDEX pending_task_has_reschedule_error ON pending_task (has_reschedule_error, task_id)
    `),
	newSqlMigration(`
        CREATE INDEX pending_task_release_time ON pending_task (release_time, task_id)
    `),

	newSqlMigration(`
        CREATE TABLE finished_task (
            task_id uuid NOT NULL,
            function_name varchar(1024) NOT NULL,
            args_json TEXT NOT NULL,
            client_address varchar(128) NOT NULL,
            client_by_jwt_json TEXT NULL,
            run_at timestamp NOT NULL,
            run_once_key varchar(1024) NULL,
            run_priority integer NOT NULL,
            run_max_time_seconds integer NOT NULL,

            run_start_time timestamp NOT NULL,
            run_end_time timestamp NOT NULL,

            reschedule_error TEXT NULL,
            result_json TEXT NOT NULL,

            post_error TEXT NULL,
            post_completed bool NOT NULL DEFAULT true,

            PRIMARY KEY (task_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX finished_task_run_end_time ON finished_task (run_end_time, task_id)
    `),

	newSqlMigration(`
        CREATE INDEX auth_code_end_time ON auth_code (end_time, auth_code_id)
    `),

	newSqlMigration(`
        ALTER TABLE network_client DROP COLUMN device_spec
    `),

	// user_auth is stored trimmed in lower case
	// prior to this migration there were some cases where the value was not normalized
	newSqlMigration(`
        UPDATE network_user
        SET
            user_auth = lower(trim(user_auth))
        WHERE
            user_auth IS NOT NULL
    `),

	newSqlMigration(`
        CREATE TABLE subscription_payment (
            subscription_payment_id uuid NOT NULL,
            network_id uuid NOT NULL,
            user_id uuid NOT NULL,
            create_time timestamp NOT NULL default now(),

            PRIMARY KEY(subscription_payment_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX subscription_payment_network_id_create_time ON subscription_payment (network_id, create_time)
    `),

	newSqlMigration(`
        ALTER TABLE transfer_balance ADD COLUMN purchase_token varchar(1024) NULL
    `),

	newSqlMigration(`
        CREATE INDEX transfer_balance_purchase_token ON transfer_balance (purchase_token, end_time, start_time, balance_id)
    `),

	newSqlMigration(`
        ALTER TABLE transfer_contract ADD COLUMN companion_contract_id uuid NULL
    `),

	newSqlMigration(`
        CREATE INDEX transfer_contract_open_source_id_companion_contract_id ON transfer_contract (open, source_id, destination_id, companion_contract_id, create_time, contract_id)
    `),

	newSqlMigration(`
        ALTER TABLE complete_privacy_policy ALTER COLUMN create_time TYPE timestamp
    `),

	newSqlMigration(`
        ALTER TABLE device ALTER COLUMN create_time TYPE timestamp
    `),

	newSqlMigration(`
        ALTER TABLE device_add_history ALTER COLUMN add_time TYPE timestamp
    `),

	newSqlMigration(`
        ALTER TABLE device_adopt ALTER COLUMN create_time TYPE timestamp
    `),

	newSqlMigration(`
        ALTER TABLE device_adopt ALTER COLUMN expire_time TYPE timestamp
    `),

	newSqlMigration(`
        ALTER TABLE device_share ALTER COLUMN create_time TYPE timestamp
    `),

	newSqlMigration(`
        ALTER TABLE contract_close ADD COLUMN checkpoint bool NOT NULL DEFAULT false
    `),

	newSqlMigration(`
        DROP INDEX transfer_contract_open_source_id_companion_contract_id
    `),

	newSqlMigration(`
        CREATE INDEX transfer_contract_open_source_id_companion_contract_id ON transfer_contract (open, source_id, destination_id, companion_contract_id, close_time, create_time, contract_id)
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident ALTER COLUMN resident_id SET NOT NULL
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident ALTER COLUMN resident_host SET NOT NULL
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident ALTER COLUMN resident_service SET NOT NULL
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident ALTER COLUMN resident_block SET NOT NULL
    `),

	newSqlMigration(`
        CREATE INDEX network_client_connected_client_id ON network_client_connection (connected, client_id)
    `),

	newSqlMigration(`
        CREATE INDEX network_client_network_id_active_client_id ON network_client (network_id, active, client_id)
    `),
	newSqlMigration(`
        CREATE INDEX network_client_network_id_create_time_client_id ON network_client (network_id, create_time, client_id)
    `),
	newSqlMigration(`
        DROP INDEX network_client_network_id_active
    `),
	newSqlMigration(`
        DROP INDEX network_client_network_id_create_time
    `),

	newSqlMigration(`
        CREATE TABLE network_referral_code (
            network_id uuid NOT NULL,
            referral_code uuid NOT NULL,

            PRIMARY KEY (network_id),
            UNIQUE (referral_code)
        )
    `),
	newCodeMigration("20240725_populate_network_referral_codes", migration_20240725_PopulateNetworkReferralCodes),

	newSqlMigration(`
        ALTER TABLE transfer_contract ADD COLUMN payer_network_id uuid NULL
    `),

	newSqlMigration(`
        CREATE TABLE network_client_handler (
            handler_id uuid NOT NULL,
            heartbeat_time timestamp NOT NULL,
            handler_host varchar(128),

            PRIMARY KEY (handler_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX network_client_handler_heartbeat_time ON network_client_handler (heartbeat_time, handler_id)
    `),

	newSqlMigration(`
        ALTER TABLE network_client_connection ADD COLUMN handler_id uuid NULL
    `),

	newSqlMigration(`
        CREATE INDEX network_client_connection_handler_id ON network_client_connection (handler_id, connection_id)
    `),

	newSqlMigration(`
        CREATE INDEX network_client_connection_disconnect_time ON network_client_connection (disconnect_time, connection_id)
    `),

	newSqlMigration(`
        DELETE FROM network_client_connection WHERE handler_id IS NULL
    `),

	newSqlMigration(`
	    DROP TABLE client_provide
	`),

	newSqlMigration(`
        CREATE TABLE audit_account_payment (
            event_id uuid NOT NULL,
            event_time timestamp NOT NULL DEFAULT now(),
            payment_id uuid NOT NULL,
            event_type varchar(64) NOT NULL,
            event_details text NULL,

            PRIMARY KEY (event_id)
        )
    `),

	// adds circle_wallet_id and populates values with existing ids
	newSqlMigration(`
        ALTER TABLE account_wallet ADD COLUMN circle_wallet_id uuid NULL
    `),

	newCodeMigration("20240802_account_payment_populate_circle_wallet_id", migration_20240802_AccountPaymentPopulateCircleWalletId),

	newSqlMigration(`
        ALTER TABLE network_client_location
            ADD COLUMN net_type_vpn smallint NOT NULL DEFAULT 0,
            ADD COLUMN net_type_proxy smallint NOT NULL DEFAULT 0,
            ADD COLUMN net_type_tor smallint NOT NULL DEFAULT 0,
            ADD COLUMN net_type_relay smallint NOT NULL DEFAULT 0,
            ADD COLUMN net_type_hosting smallint NOT NULL DEFAULT 0,
            ADD COLUMN net_type_score smallint GENERATED ALWAYS AS (
                net_type_vpn +
                net_type_proxy +
                net_type_tor +
                net_type_relay +
                net_type_hosting
            ) STORED
    `),

	newSqlMigration(`
        ALTER TABLE ip_location_lookup ADD COLUMN valid bool NOT NULL DEFAULT true
    `),

	newSqlMigration(`
        CREATE INDEX transfer_escrow_sweep_network_id_payment_id_payout ON transfer_escrow_sweep (network_id, payment_id, payout_byte_count)
    `),

	// `subsidy_net_revenue_nano_cents` is the amount used for subsidy calculation
	// It is not used for revenue share, which is `net_revenue_nano_cents`
	newSqlMigration(`
        ALTER TABLE transfer_balance
        ADD COLUMN subsidy_net_revenue_nano_cents bigint NOT NULL DEFAULT 0,
        ADD COLUMN paid bool GENERATED ALWAYS AS (0 < subsidy_net_revenue_nano_cents OR 0 < net_revenue_nano_cents) STORED
    `),

	newSqlMigration(`
        CREATE TABLE subsidy_payment (
            payment_plan_id uuid NOT NULL,

            start_time timestamp NOT NULL,
            end_time timestamp NOT NULL,

            active_user_count bigint NOT NULL,
            paid_user_count bigint NOT NULL,

            net_payout_byte_count_paid bigint NOT NULL,
            net_payout_byte_count_unpaid bigint NOT NULL,
            net_revenue_nano_cents bigint NOT NULL,

            net_payout_nano_cents bigint NOT NULL,

            PRIMARY KEY (payment_plan_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX subsidy_payment_end_time_start_time ON subsidy_payment (end_time, start_time)
    `),

	newSqlMigration(`
        ALTER TABLE transfer_contract ADD priority int NOT NULL DEFAULT 100
    `),

	newSqlMigration(`
        CREATE TABLE subscription_renewal (
            network_id uuid NOT NULL,
            subscription_type varchar(32) NOT NULL,
            start_time timestamp NOT NULL,
            end_time timestamp NOT NULL,
            net_revenue_nano_cents bigint NOT NULL,
            purchase_token varchar(1024) NULL,

            PRIMARY KEY (network_id, subscription_type, end_time, start_time)
        )
    `),

	newSqlMigration(`
        ALTER TABLE account_payment ADD subsidy_payout_nano_cents bigint NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        ALTER TABLE network_client_connection ADD client_address_hash BYTEA NULL
    `),

	newSqlMigration(`
        CREATE INDEX network_client_connection_client_address_hash_connected ON network_client_connection (client_address_hash,connected)
    `),

	newSqlMigration(`
        ALTER TABLE account_payment ADD network_id uuid NULL
    `),

	newSqlMigration(`
        ALTER TABLE account_payment ALTER COLUMN wallet_id DROP NOT NULL
    `),

	newSqlMigration(`
        ALTER TABLE network ADD COLUMN create_time timestamp NOT NULL default now()
    `),

	newSqlMigration(`
        ALTER TABLE network_client_location ADD COLUMN network_id uuid NULL
    `),

	newSqlMigration(`
        ALTER TABLE network ADD COLUMN guest_upgrade_network_id uuid NULL
    `),

	newSqlMigration(`
        CREATE TABLE network_referral (
            network_id uuid NOT NULL,
            referral_network_id uuid NOT NULL,

            PRIMARY KEY (network_id, referral_network_id)
        )
    `),

	newSqlMigration(`
        ALTER TABLE subscription_renewal ADD COLUMN market varchar(64) NULL
    `),

	newSqlMigration(`
        ALTER TABLE subscription_renewal ADD COLUMN transaction_id varchar(64) NULL
    `),

	newSqlMigration(`
        ALTER TABLE network_referral ADD COLUMN create_time timestamp NOT NULL DEFAULT now()
    `),

	newSqlMigration(`
        -- drop constraint
        ALTER TABLE network_referral_code DROP CONSTRAINT IF EXISTS network_referral_code_referral_code_key;

        -- add temp col to hold the string representation of the UUIDs
        ALTER TABLE network_referral_code ADD COLUMN temp_referral_code varchar(64);

        -- insert strings into temp col
        UPDATE network_referral_code SET temp_referral_code = referral_code::text WHERE referral_code IS NOT NULL;

        -- drop the old referral_code column
        ALTER TABLE network_referral_code DROP COLUMN referral_code;

        -- add the new column, allowing null initially
        ALTER TABLE network_referral_code ADD COLUMN referral_code varchar(64) NULL;

        -- copy values from temporary col
        UPDATE network_referral_code SET referral_code = temp_referral_code;

        -- drop the temporary column
        ALTER TABLE network_referral_code DROP COLUMN temp_referral_code;

        -- add check constraint to prevent empty strings
        ALTER TABLE network_referral_code ADD CONSTRAINT check_referral_code_not_empty CHECK (referral_code <> '');

        -- set not null constraint
        ALTER TABLE network_referral_code ALTER COLUMN referral_code SET NOT NULL;

        -- network constraint
        ALTER TABLE network_referral_code ADD CONSTRAINT network_referral_code_referral_code_key UNIQUE (referral_code);
    `),

	newCodeMigration("20250402_referral_code_to_alphanumeric", migration_20250402_ReferralCodeToAlphaNumeric),

	newSqlMigration(
		`ALTER TABLE account_feedback ADD COLUMN star_count integer NOT NULL DEFAULT 0;`,
	),

	// RENAMED: account_point
	newSqlMigration(`
      CREATE TABLE network_point (
            network_id uuid NOT NULL,
            event varchar(64) NOT NULL,
            point_value int NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (network_id, event, create_time)
        )
    `),

	newSqlMigration(`
        CREATE TABLE stripe_customer (
            network_id uuid NOT NULL,
            customer_id varchar(64) NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (network_id, customer_id)
        )
    `),

	newSqlMigration(`
        ALTER TABLE stripe_customer ADD CONSTRAINT stripe_customer_id_unique UNIQUE (customer_id)
    `),

	newSqlMigration(`
        ALTER TABLE stripe_customer ADD COLUMN stripe_customer_email text NULL
    `),

	newSqlMigration(`
        DROP TABLE IF EXISTS stripe_customer
    `),

	newSqlMigration(`
        ALTER TABLE network_user
        ADD COLUMN wallet_address text,
        ADD COLUMN wallet_blockchain text
    `),

	newSqlMigration(`
        CREATE UNIQUE INDEX network_user_wallet_address_unique ON network_user (wallet_address)
        WHERE wallet_address IS NOT NULL
    `),

	newSqlMigration(`
        ALTER TABLE account_wallet
        ADD CONSTRAINT unique_network_wallet_address
        UNIQUE (network_id, wallet_address)
    `),

	newSqlMigration(`
        ALTER TABLE account_wallet
        ADD COLUMN has_seeker_token boolean NOT NULL DEFAULT false
    `),

	newSqlMigration(`
        ALTER TABLE network
        ADD COLUMN leaderboard_public boolean NOT NULL DEFAULT false
    `),

	newSqlMigration(`
        ALTER TABLE network_point RENAME TO account_point
    `),

	newSqlMigration(`
		ALTER TABLE network_referral
        DROP CONSTRAINT network_referral_pkey,
	    ADD PRIMARY KEY (network_id)
	`),

	newSqlMigration(`
        ALTER TABLE network_client_location
            ADD COLUMN net_type_score_speed smallint GENERATED ALWAYS AS (
                1 +
                net_type_vpn +
                net_type_proxy +
                net_type_tor +
                net_type_relay
                - net_type_hosting
            ) STORED
    `),

	newSqlMigration(`
        CREATE INDEX network_client_connection__connected_client_id ON network_client_connection (connected, client_id)
    `),

	newSqlMigration(`
        CREATE INDEX provide_key_provide_mode_client_id ON provide_key (provide_mode, client_id)
    `),

	newSqlMigration(`
        CREATE INDEX network_client_location_client_id ON network_client_location (client_id)
    `),

	newSqlMigration(`
        ALTER INDEX network_client_connection__connected_client_id RENAME TO network_client_connection_connected_client_id
    `),

	// for some reason this index is not in the main db
	// there might have been a bad migration at some point in the past
	newSqlMigration(`
        DROP INDEX IF EXISTS network_admin_user_id
    `),

	newSqlMigration(`
        CREATE INDEX network_admin_user_id ON network (admin_user_id, network_id)
    `),

	newSqlMigration(`
        CREATE INDEX account_payment_network_id_canceled ON account_payment (network_id, canceled)
    `),

	newSqlMigration(`
        CREATE INDEX network_client_connection_connected_connection_id ON network_client_connection (connected, connection_id)
    `),
	newSqlMigration(`
		ALTER TABLE account_point
	    ALTER COLUMN point_value TYPE bigint,
	    ADD COLUMN payment_plan_id uuid NULL,
	    ADD COLUMN linked_network_id uuid NULL
	`),
	newSqlMigration(`
		ALTER TABLE account_point
		ADD COLUMN account_payment_id uuid NULL
	`),
	newSqlMigration(`
		ALTER TABLE account_payment
		ADD COLUMN tx_hash TEXT NULL
	`),

	newSqlMigration(`
        DROP INDEX pending_task_run_at_block
    `),

	newSqlMigration(`
        ALTER TABLE pending_task
        DROP COLUMN run_at_block,
        ADD COLUMN run_at_block bigint GENERATED ALWAYS AS (extract(epoch from run_at) / 60) STORED
    `),

	newSqlMigration(`
        ALTER TABLE pending_task
        ADD COLUMN available_block bigint GENERATED ALWAYS AS (CASE WHEN (release_time <= run_at) THEN (1 + (extract(epoch from run_at) / 60)) ELSE (1 + (extract(epoch from release_time) / 60)) END) STORED
    `),

	newSqlMigration(`
        CREATE INDEX pending_task_available_block ON pending_task (available_block, run_priority, task_id)
    `),
	newSqlMigration(`
		ALTER TABLE network
		ADD COLUMN contains_profanity BOOLEAN NOT NULL DEFAULT false
	`),

	newSqlMigration(`
        CREATE INDEX transfer_balance_network_id_active_paid_end_time ON transfer_balance (network_id, active, paid, end_time)
    `),

	newSqlMigration(`
        DROP INDEX transfer_balance_network_id_active_end_time
    `),

	newSqlMigration(`
        CREATE INDEX transfer_balance_network_id_active_end_time ON transfer_balance (network_id, active, end_time)
    `),

	newSqlMigration(`
        DROP INDEX transfer_balance_network_id_active_paid_end_time
    `),

	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connection_client_address_hash_connected
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connection_connected_client_id
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connection_connected_connection_id
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connection_disconnect_time
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_network_id_create_time_client_id
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_resident_host_port
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS pending_task_release_time
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_balance_purchase_token
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_contract_open_destination_id
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_connection_connected_client_id ON network_client_connection (connected, client_id)
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_connection_connected_connection_id ON network_client_connection (connected, connection_id)
    `),
	// clean up unused index
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connected_client_id
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_connection_disconnect_time_connection_id ON network_client_connection (disconnect_time, connection_id)
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_resident_host ON network_client_resident (resident_host, resident_id)
    `),

	// clean up unused index
	newSqlMigration(`
        DROP INDEX network_client_connection_disconnect_time_connection_id
    `),
	newSqlMigration(`
        CREATE INDEX network_client_connection_connected_disconnect_time ON network_client_connection (connected, disconnect_time)
    `),

	newSqlMigration(`
        ALTER TABLE network_client_connection
        ALTER COLUMN client_address SET DEFAULT '',
        ADD COLUMN client_address_port int NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        ALTER TABLE network_client_connection
        DROP COLUMN client_address
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_open_create_time ON transfer_contract (open, create_time, contract_id)
    `),

	newSqlMigration(`
        ALTER TABLE user_auth_attempt
        ADD COLUMN client_address_hash BYTEA,
        ADD COLUMN client_address_port int NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS user_auth_attempt_client_address_hash_client_port_attempt_time ON user_auth_attempt (client_address_hash, client_address_port, attempt_time)
    `),

	newSqlMigration(`
        DROP INDEX user_auth_attempt_client_address
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_connection_client_address_hash_connected ON network_client_connection (client_address_hash, connected)
    `),

	newSqlMigration(`
	    ALTER TABLE user_auth_attempt
	    DROP COLUMN client_ip,
	    DROP COLUMN client_port
	`),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS user_auth_attempt_attempt_time_user_auth_attempt_id ON user_auth_attempt (attempt_time, user_auth_attempt_id)
    `),

	// clean up unused index
	newSqlMigration(`
        DROP INDEX user_auth_attempt_client_ipv4
    `),
	newSqlMigration(`
        ALTER TABLE user_auth_attempt
        DROP COLUMN client_ipv4
    `),

	newSqlMigration(`
        ALTER TABLE pending_task
        DROP COLUMN run_at_block,
        ADD COLUMN run_at_block bigint GENERATED ALWAYS AS (extract(epoch from run_at)) STORED,
        DROP COLUMN available_block,
        ADD COLUMN available_block bigint GENERATED ALWAYS AS (CASE WHEN (release_time <= run_at) THEN (1 + extract(epoch from run_at)) ELSE (1 + extract(epoch from release_time)) END) STORED
    `),

	newSqlMigration(`
        CREATE TABLE network_client_connection_error (
            error_time timestamp NOT NULL DEFAULT now(),
            network_id uuid NOT NULL,
            client_id uuid NOT NULL,
            connection_id uuid NOT NULL,
            operation varchar(16) NOT NULL,
            error_message text NOT NULL
        )
    `),
	newSqlMigration(`
        CREATE INDEX network_client_connection_error_error_time_network_id_client_id ON network_client_connection_error (error_time, network_id, client_id)
    `),
	newSqlMigration(`
        CREATE INDEX network_client_connection_error_network_id_error_time ON network_client_connection_error (network_id, error_time)
    `),
	newSqlMigration(`
        CREATE INDEX network_client_connection_error_client_id_error_time ON network_client_connection_error (client_id, error_time)
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_active_network_id_create_time ON network_client (active, network_id, create_time)
    `),
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_network_id_active_client_id
    `),

	newSqlMigration(`
        ALTER TABLE network_client
        ADD COLUMN source_client_id uuid NULL
    `),

	newSqlMigration(`
        DROP TABLE network_client_connection_error
    `),

	newSqlMigration(`
		CREATE TABLE exclude_network_client_location (
        	network_id uuid NOT NULL,
            client_location_id uuid NOT NULL,

            PRIMARY KEY (network_id, client_location_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX exclude_network_client_location_client_location_id_network_id ON exclude_network_client_location (client_location_id, network_id)
    `),

	newSqlMigration(`
		CREATE TABLE network_user_auth_sso
		(
			user_id uuid NOT NULL,
			auth_type varchar(32) NOT NULL,
			auth_jwt text NOT NULL,
			user_auth varchar(256) NOT NULL,
			create_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (user_id, auth_type),
			UNIQUE (user_auth, auth_type)
		)
	`),
	newSqlMigration(`
		CREATE TABLE network_user_auth_password
		(
			user_id uuid NOT NULL,
			user_auth varchar(256) NOT NULL,
			auth_type varchar(32) NOT NULL,
			password_hash bytea NULL,
            password_salt bytea NULL,
            verified bool NOT NULL DEFAULT false,
			create_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (user_id, auth_type),
			UNIQUE (user_auth, auth_type)
		)
	`),
	newSqlMigration(`
		CREATE TABLE network_user_auth_wallet
		(
			user_id uuid NOT NULL,
			wallet_address text NOT NULL,
			blockchain varchar(32) NOT NULL,
			create_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (user_id),
			UNIQUE (wallet_address, blockchain)
		)
	`),

	// UPDATE: PK changed to (block_number, client_address_hash, client_id)
	newSqlMigration(`
        CREATE TABLE client_reliability (
            block_number bigint NOT NULL,
            client_address_hash BYTEA NOT NULL,
            network_id uuid NOT NULL,
            client_id uuid NOT NULL,
            connection_new_count bigint NOT NULL DEFAULT 0,
            connection_established_count bigint NOT NULL DEFAULT 0,
            provide_enabled_count bigint NOT NULL DEFAULT 0,
            provide_changed_count bigint NOT NULL DEFAULT 0,
            receive_message_count bigint NOT NULL DEFAULT 0,
            receive_byte_count bigint NOT NULL DEFAULT 0,
            send_message_count bigint NOT NULL DEFAULT 0,
            send_byte_count bigint NOT NULL DEFAULT 0,
            valid bool GENERATED ALWAYS AS (
                connection_new_count = 0 AND
                1 <= connection_established_count AND
                1 <= provide_enabled_count AND
                provide_changed_count = 0 AND
                1 <= receive_message_count
            ) STORED,

            PRIMARY KEY (block_number, client_address_hash, network_id, client_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX client_reliability_valid_block_number_client_address_hash ON client_reliability (valid, block_number, client_address_hash)
    `),

	// independent_reliability_score: the total reliability score independent of normalization by ip hash or block window [0, inf)
	// reliability_score: the total reliability score normalized by ip hash [0, inf)
	// reliability_weight: the total reliability score normalized by ip hash and block window [0, 1]
	// UPDATED: add min_block_number
	// UPDATED: add max_block_number
	// UPDATED: add city_location_id
	// UPDATED: add region_location_id
	// UPDATED: add country_location_id
	newSqlMigration(`
        CREATE TABLE client_connection_reliability_score (
            client_id uuid NOT NULL,
            independent_reliability_score double precision NOT NULL,
            reliability_score double precision NOT NULL,
            reliability_weight double precision NOT NULL,

            PRIMARY KEY (client_id)
        )
    `),

	// the network values are the sum of all client scores for the network:
	// independent_reliability_score, reliability_score, reliability_weight
	// all of these values range [0, inf)
	// UPDATED: add country_location_id
	// UPDATED: change PK to (network_id, country_location_id)
	newSqlMigration(`
        CREATE TABLE network_connection_reliability_score (
            network_id uuid NOT NULL,
            independent_reliability_score double precision NOT NULL,
            reliability_score double precision NOT NULL,
            reliability_weight double precision NOT NULL,

            PRIMARY KEY (network_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE provide_key_change (
            client_id uuid NOT NULL,
            change_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (client_id, change_time)
        )
    `),

	newSqlMigration(`
        ALTER TABLE network_client_location
            ADD COLUMN net_type_hosting2 smallint NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        ALTER TABLE client_connection_reliability_score
            ADD COLUMN min_block_number bigint NOT NULL DEFAULT 0,
            ADD COLUMN max_block_number bigint NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        ALTER TABLE network_connection_reliability_score
            ADD COLUMN min_block_number bigint NOT NULL DEFAULT 0,
            ADD COLUMN max_block_number bigint NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        ALTER TABLE account_payment
        ADD COLUMN reliability_subsidy_nano_cents bigint NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        CREATE TABLE network_connection_reliability_window (
            network_id uuid NOT NULL,
            bucket_number bigint NOT NULL,
            reliability_weight double precision NOT NULL DEFAULT 0,
            client_count int NOT NULL DEFAULT 0,
            total_client_count int NOT NULL DEFAULT 0,

            PRIMARY KEY (network_id, bucket_number)
        )
    `),

	newSqlMigration(`
        ALTER TABLE client_reliability
            DROP CONSTRAINT client_reliability_pkey,
            ADD PRIMARY KEY (block_number, client_address_hash, client_id)
    `),

	newSqlMigration(`
        ALTER TABLE client_connection_reliability_score
            ADD COLUMN city_location_id uuid NOT NULL DEFAULT gen_random_uuid(),
            ADD COLUMN region_location_id uuid NOT NULL DEFAULT gen_random_uuid(),
            ADD COLUMN country_location_id uuid NOT NULL DEFAULT gen_random_uuid()
    `),

	newSqlMigration(`
        ALTER TABLE network_connection_reliability_score
            ADD COLUMN country_location_id uuid NOT NULL DEFAULT gen_random_uuid(),
            DROP CONSTRAINT network_connection_reliability_score_pkey,
            ADD PRIMARY KEY (network_id, country_location_id)
    `),

	// this table tells us if a connected client is valid (not messed up/suspicious from a routing perspective)
	// it has data from at least once connection for a disconnected client
	// it does not tell us if a disconnected client has ever been valid. The data is incomplete for this question.
	newSqlMigration(`
        CREATE TABLE network_client_location_reliability (
            client_id uuid NOT NULL,
            update_block_number bigint NOT NULL,
            city_location_id uuid,
            region_location_id uuid,
            country_location_id uuid,
            client_address_hash_count int NOT NULL DEFAULT 0,
            location_count int NOT NULL DEFAULT 0,
            valid bool GENERATED ALWAYS AS (
                country_location_id IS NOT NULL AND
                client_address_hash_count = 1 AND
                location_count = 1
            ) STORED,
            connected bool NOT NULL DEFAULT false,
            max_net_type_score smallint NOT NULL DEFAULT 0,
            max_net_type_score_speed smallint NOT NULL DEFAULT 0,

            PRIMARY KEY (client_id)
        )
    `),

	// DROPPED
	newSqlMigration(`
        CREATE INDEX network_client_location_reliability_valid_client_id ON network_client_location_reliability (valid, client_id)
    `),

	// DROPPED
	// RENAMED to network_client_location_reliability_connected_valid_country
	newSqlMigration(`
        CREATE INDEX network_client_location_reliability_connected_valid_location_id_client_id ON network_client_location_reliability (connected, valid, country_location_id, client_id)
    `),

	newSqlMigration(`
        CREATE INDEX network_client_location_reliability_update_block_number_client_id ON network_client_location_reliability (update_block_number, client_id)
    `),

	newSqlMigration(`
        CREATE TABLE network_client_location_reliability_multiplier (
            country_location_id uuid NOT NULL,
            reliability_multiplier double precision NOT NULL DEFAULT 1,

            PRIMARY KEY (country_location_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS account_payment_completed_complete_time_contract_id ON account_payment (completed, complete_time)
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_location_reliability_connected_client_id ON network_client_location_reliability (connected, client_id)
    `),

	newSqlMigration(`
        ALTER TABLE network_client_location_reliability
            ADD COLUMN network_id uuid NOT NULL DEFAULT gen_random_uuid()
    `),

	newSqlMigration(`
        ALTER INDEX network_client_location_reliability_connected_valid_location_id_client_id RENAME TO network_client_location_reliability_connected_valid_country
    `),

	// DROPPED
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_location_reliability_connected_valid_region ON network_client_location_reliability (connected, valid, region_location_id, client_id)
    `),

	// DROPPED
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_location_reliability_connected_valid_city ON network_client_location_reliability (connected, valid, city_location_id, client_id)
    `),

	// DROPPED
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_location_reliability_connected_valid_client_id ON network_client_location_reliability (connected, valid, client_id)
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_reliability_connected_client_id
    `),

	newSqlMigration(`
        CREATE TABLE network_client_latency (
            connection_id uuid NOT NULL,
            latency_ms integer NOT NULL,

            PRIMARY KEY (connection_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE network_client_speed (
            connection_id uuid NOT NULL,
            bytes_per_second bigint NOT NULL,

            PRIMARY KEY (connection_id)
        )
    `),

	newSqlMigration(`
        ALTER TABLE network_client_connection
            ADD COLUMN expected_latency_ms integer NOT NULL DEFAULT 0
    `),

	// relative latency is actual - expected
	newSqlMigration(`
        ALTER TABLE network_client_location_reliability
            ADD column max_bytes_per_second bigint NOT NULL DEFAULT 0,
            ADD column min_relative_latency_ms integer NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_location_reliability_valid_connected_client_id ON network_client_location_reliability (valid, connected, client_id)
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_reliability_connected_valid_country
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_reliability_connected_valid_region
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_reliability_connected_valid_city
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_reliability_valid_client_id
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_reliability_connected_valid_client_id
    `),

	newSqlMigration(`
		CREATE TABLE solana_payment_intent (
		    payment_reference text PRIMARY KEY,
		    network_id uuid NOT NULL,
		    created_at timestamp NOT NULL DEFAULT now(),
		    expires_at timestamp,
		    tx_signature text
		);

        CREATE INDEX IF NOT EXISTS solana_payment_intent_payment_reference
            ON solana_payment_intent (payment_reference)
            WHERE tx_signature IS NULL;

        CREATE UNIQUE INDEX IF NOT EXISTS solana_payment_intent_tx_signature
            ON solana_payment_intent (tx_signature)
            WHERE tx_signature IS NOT NULL;
    `),

	newSqlMigration(`
        ALTER TABLE network_user_auth_sso
            ADD COLUMN product_updates_sync bool NOT NULL DEFAULT false
    `),

	newSqlMigration(`
        ALTER TABLE network_user_auth_password
            ADD COLUMN product_updates_sync bool NOT NULL DEFAULT false
    `),

	newSqlMigration(`
        CREATE INDEX network_user_auth_sso_product_updates_sync_user_id ON network_user_auth_sso (product_updates_sync, user_id)
    `),

	newSqlMigration(`
        CREATE INDEX network_user_auth_password_product_updates_sync_user_id ON network_user_auth_password (product_updates_sync, user_id)
    `),

	newSqlMigration(`
        DROP TABLE ip_location_lookup
    `),

	newSqlMigration(`
        ALTER TABLE network
            ADD COLUMN product_updates_sync bool NOT NULL DEFAULT false
    `),

	newSqlMigration(`
        CREATE INDEX network_product_updates_sync_admin_user_id ON network (product_updates_sync, admin_user_id)
    `),

	newSqlMigration(`
        ALTER TABLE network_client_location_reliability
            ADD COLUMN has_speed_test bool DEFAULT true,
            ADD COLUMN has_latency_test bool DEFAULT true
    `),

	newSqlMigration(`
		CREATE TABLE stripe_customer (
		    network_id uuid NOT NULL,
		    stripe_customer_id varchar(64) NOT NULL UNIQUE,
		    create_time timestamp NOT NULL DEFAULT now(),
		    PRIMARY KEY (network_id, stripe_customer_id)
		)
    `),

	newSqlMigration(`
	    ALTER TABLE stripe_customer
        ADD CONSTRAINT stripe_customer_network_id_unique UNIQUE (network_id)
	`),

	newSqlMigration(`
        ALTER TABLE network_client_location
            ADD COLUMN net_type_privacy smallint NOT NULL DEFAULT 0,
            ADD COLUMN net_type_virtual smallint NOT NULL DEFAULT 0,
            DROP COLUMN net_type_score,
            ADD COLUMN net_type_score smallint GENERATED ALWAYS AS (
                net_type_privacy +
                net_type_virtual +
                net_type_hosting
            ) STORED,
            DROP COLUMN net_type_score_speed,
            ADD COLUMN net_type_score_speed smallint GENERATED ALWAYS AS (
                1 +
                net_type_privacy +
                net_type_virtual +
                - net_type_hosting
            ) STORED
    `),

	newSqlMigration(`
	    ALTER TABLE network_client_location
	        DROP COLUMN net_type_vpn,
	        DROP COLUMN net_type_proxy,
	        DROP COLUMN net_type_tor,
	        DROP COLUMN net_type_relay,
	        DROP COLUMN net_type_hosting2
	`),

	newSqlMigration(`
        CREATE TABLE search_value_update (
            realm varchar(32) NOT NULL,
            update_id bigint GENERATED ALWAYS AS IDENTITY,
            value_id uuid NOT NULL,
            value_variant int,
            value varchar(1024),
            remove bool NOT NULL DEFAULT false,

            PRIMARY KEY (realm, update_id)
        )
    `),

	newSqlMigration(`
        CREATE UNIQUE INDEX search_value_update_realm_value_id_variant ON search_value_update (realm, value_id, value_variant)
    `),

	newSqlMigration(`
        ALTER TABLE network_client_location
            ADD COLUMN net_type_foreign smallint NOT NULL DEFAULT 0,
            DROP COLUMN net_type_score_speed,
            ADD COLUMN net_type_score_speed smallint GENERATED ALWAYS AS (
                net_type_privacy +
                net_type_virtual
            ) STORED
    `),

	newSqlMigration(`
        ALTER TABLE network_client_location
            DROP COLUMN net_type_score,
            ADD COLUMN net_type_score smallint GENERATED ALWAYS AS (
                net_type_privacy +
                net_type_virtual +
                net_type_hosting +
                net_type_foreign
            ) STORED
    `),

	newSqlMigration(`
		CREATE TABLE payment_report (
			payment_plan_id uuid NOT NULL,
			total_payout_nano_cents bigint NOT NULL,
			total_nano_points bigint NOT NULL,
			point_scale_factor double precision NOT NULL,
			payout_points_per_payout int NOT NULL,
			time_scale_factor double precision NOT NULL,
			create_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (payment_plan_id)
        )
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_balance_network_id_active_end_time
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_contract_open_source_id_companion_contract_id
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_city_client_id
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_country_client_id
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_location_region_client_id
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident_port
        DROP CONSTRAINT network_client_resident_port_pkey,
        ADD PRIMARY KEY (resident_id, resident_internal_port),
        ALTER COLUMN client_id DROP NOT NULL
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_resident_host
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident
        DROP CONSTRAINT network_client_resident_pkey,
        ADD PRIMARY KEY (resident_id),
        DROP CONSTRAINT network_client_resident_resident_id_key,
        ADD UNIQUE (client_id)
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connection_client_id_connected
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connection_connected_connection_id
    `),

	newSqlMigration(`
	    ALTER TABLE network_client_resident_port
	    DROP COLUMN client_id
	`),

	newSqlMigration(`
        DROP TABLE privacy_agent_request
    `),

	newSqlMigration(`
        DROP TABLE complete_privacy_policy
    `),

	newSqlMigration(`
        DROP TABLE complete_privacy_policy_service_url
    `),

	newSqlMigration(`
        DROP TABLE complete_privacy_policy_extracted_url
    `),

	newSqlMigration(`
        DROP TABLE latest_complete_privacy_policy
    `),

	newSqlMigration(`
        CREATE TABLE network_connection_reliability_window_score (
            network_id uuid NOT NULL,
            independent_reliability_score double precision NOT NULL,
            reliability_score double precision NOT NULL,
            reliability_weight double precision NOT NULL,
            min_block_number bigint NOT NULL DEFAULT 0,
            max_block_number bigint NOT NULL DEFAULT 0,
            country_location_id uuid NOT NULL DEFAULT gen_random_uuid(),

            PRIMARY KEY (network_id, country_location_id)
        )
    `),

	newSqlMigration(`
        ALTER TABLE account_point
        ADD COLUMN account_point_id uuid NOT NULL default gen_random_uuid()
    `),

	newSqlMigration(`
	    CREATE INDEX IF NOT EXISTS account_point_network_id_event ON account_point (network_id, event, create_time, account_point_id)
	`),

	newSqlMigration(`
	    ALTER TABLE account_point
	    DROP CONSTRAINT network_point_pkey,
	    ADD PRIMARY KEY (account_point_id)
	`),

	newSqlMigration(`
        ALTER TABLE network_client_resident
        ADD COLUMN internal_ports VARCHAR(128) NOT NULL DEFAULT ''
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident
        ADD COLUMN create_time timestamp NOT NULL DEFAULT now()
    `),

	newSqlMigration(`
        ALTER TABLE network_client_resident
        DROP CONSTRAINT network_client_resident_pkey,
        ADD PRIMARY KEY (client_id),
        DROP CONSTRAINT network_client_resident_client_id_key,
        ADD UNIQUE (resident_id)
    `),

	newSqlMigration(`
    ALTER TABLE client_connection_reliability_score
    ADD COLUMN independent_reliability_weight double precision NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
    ALTER TABLE network_connection_reliability_score
    ADD COLUMN independent_reliability_weight double precision NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
    ALTER TABLE network_connection_reliability_window_score
    ADD COLUMN independent_reliability_weight double precision NOT NULL DEFAULT 0
    `),

	newSqlMigration(`
	DROP TABLE network_client_resident
    `),

	newSqlMigration(`
	DROP TABLE network_client_resident_port
    `),

	newSqlMigration(`
        ALTER TABLE network_client_location
        DROP COLUMN net_type_score_speed,
        ADD COLUMN net_type_score_speed smallint GENERATED ALWAYS AS (
            net_type_privacy +
            net_type_virtual +
            net_type_foreign
        ) STORED
    `),

	newSqlMigration(`
        ALTER TABLE network_client_latency
        ADD COLUMN sample_count bigint NOT NULL DEFAULT 1
    `),

	newSqlMigration(`
        ALTER TABLE network_client_speed
        ADD COLUMN sample_count bigint NOT NULL DEFAULT 1
    `),

	newSqlMigration(`
		CREATE INDEX IF NOT EXISTS transfer_contract_open_payer_network_id_transfer_byte_count
        ON transfer_contract (open, payer_network_id, transfer_byte_count)
	`),

	newSqlMigration(`
		CREATE INDEX IF NOT EXISTS transfer_balance_active_network_id_start_end_time
        ON transfer_balance (active, network_id, start_time, end_time)
	`),

	newSqlMigration(`
		CREATE INDEX IF NOT EXISTS subscription_renewal_network_type_start_end
		ON subscription_renewal (network_id, subscription_type, start_time, end_time)
	`),

	newSqlMigration(`
		ALTER TABLE subscription_renewal ALTER COLUMN transaction_id TYPE VARCHAR(128);
	`),

	newSqlMigration(`
        ALTER TABLE client_connection_reliability_score
        ADD COLUMN lookback_index integer NOT NULL DEFAULT 0,
        DROP CONSTRAINT client_connection_reliability_score_pkey,
        ADD PRIMARY KEY (client_id, lookback_index)
    `),

	newSqlMigration(`
        CREATE TABLE proxy_device_config (
            proxy_id uuid NOT NULL,
            client_id uuid NOT NULL,
            instance_id uuid NOT NULL,
            config_json TEXT NOT NULL,

            PRIMARY KEY (proxy_id)
        )
    `),

	newSqlMigration(`
        CREATE UNIQUE INDEX proxy_device_config_client_id_instance_id ON proxy_device_config (client_id, instance_id)
    `),

	newSqlMigration(`
		ALTER TABLE transfer_balance_code ADD COLUMN network_id uuid NULL;
    `),

	newSqlMigration(`
		CREATE INDEX transfer_balance_code_network_id_end_time
		ON transfer_balance_code(network_id, end_time);
    `),

	newSqlMigration(`
        CREATE TABLE proxy_client (
            proxy_id uuid NOT NULL,
            client_id uuid NOT NULL,
            instance_id uuid NOT NULL,
            proxy_host varchar(128) NOT NULL,
            block varchar(128) NOT NULL,
            client_ipv4 bigint NULL,
            client_public_key varchar(128) NULL,
            proxy_client_json text NOT NULL,

            PRIMARY KEY (proxy_id)
        )
    `),

	newSqlMigration(`
        CREATE UNIQUE INDEX proxy_client_proxy_host_block_client_ipv4 ON proxy_client (proxy_host, block, client_ipv4)
    `),

	newSqlMigration(`
        CREATE UNIQUE INDEX proxy_client_proxy_host_block_client_public_key ON proxy_client (proxy_host, block, client_public_key)
    `),

	newSqlMigration(`
        CREATE INDEX proxy_client_client_id_instance_id_proxy_id ON proxy_client (client_id, instance_id, proxy_id)
    `),

	newSqlMigration(`
        CREATE TABLE proxy_client_change (
            proxy_host varchar(128) NOT NULL,
            block varchar(128) NOT NULL,
            change_id bigint GENERATED ALWAYS AS IDENTITY,
            proxy_id uuid NOT NULL,

            PRIMARY KEY (proxy_host, block, change_id)
        )
    `),

	newSqlMigration(`
        CREATE TABLE proxy_client_ipv4 (
            sequence_id bigint NOT NULL,
            client_ipv4 bigint NOT NULL,

            PRIMARY KEY (sequence_id, client_ipv4)
        )
    `),

	newSqlMigration(`
        CREATE UNIQUE INDEX IF NOT EXISTS proxy_client_client_id ON proxy_client (client_id)
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS proxy_client_client_id_instance_id_proxy_id
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_contract_open_payer_network_id_transfer_byte_count
    `),

	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_contract_open_create_time
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_create_time ON transfer_contract (create_time, open, contract_id)
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_payer_network_id ON transfer_contract (payer_network_id, open, contract_id)
    `),

	newSqlMigration(`
        CREATE TABLE account_api_key (
            api_key_id uuid NOT NULL DEFAULT gen_random_uuid(),
            network_id uuid NOT NULL,
            api_key varchar(128) NOT NULL,
            name varchar(128) NOT NULL DEFAULT '',
            create_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (api_key_id),
            UNIQUE (api_key)
        )
    `),
	newSqlMigration(`
        CREATE INDEX account_api_key_network_id ON account_api_key (network_id, api_key_id)
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_open_payer_network_id_transfer_byte_count
        ON transfer_contract (open, payer_network_id, transfer_byte_count)
    `),

	// Per-client TLS certificate for the encryption handshake, keyed on
	// `client_id`, published via `EncryptedKey`. `tls_certificate_pem` is
	// concatenated PEM (leaf first); `client_key_signed_tls_certificate` is the
	// client's Ed25519 signature over the chain (nullable for older clients).
	newSqlMigration(`
        CREATE TABLE client_tls_certificate (
            client_id uuid NOT NULL,
            tls_certificate_pem bytea NOT NULL,
            client_key_signed_tls_certificate bytea NULL,
            set_time timestamp NOT NULL,

            PRIMARY KEY (client_id)
        )
    `),

	// a disputed contract is not `open` (`open` is generated as
	// `dispute = false AND outcome IS NULL`), so the expired dispute scan in
	// `ForceCloseOpenContractIds` needs its own index
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_dispute_create_time
        ON transfer_contract (dispute, outcome, create_time)
    `),

	newSqlMigration(`
		CREATE TABLE wallet_auth_challenge (
			challenge_id uuid NOT NULL,
			challenge_value varchar(128) NOT NULL,
			wallet_address text NULL,
			blockchain varchar(32) NULL,
			create_time timestamp NOT NULL DEFAULT now(),
			expire_time timestamp NOT NULL,
			used bool NOT NULL DEFAULT false,

			PRIMARY KEY (challenge_id),
			UNIQUE (challenge_value)
		)
	`),
	newSqlMigration(`
		CREATE INDEX wallet_auth_challenge_expire_time_used
		ON wallet_auth_challenge (expire_time, used)
	`),
	newSqlMigration(`
		CREATE TABLE wallet_auth_challenge_attempt (
			wallet_auth_challenge_attempt_id uuid NOT NULL,
			client_address_hash bytea NOT NULL,
			client_address_port int NOT NULL,
			attempt_time timestamp NOT NULL DEFAULT now(),
			success bool NOT NULL DEFAULT false,

			PRIMARY KEY (wallet_auth_challenge_attempt_id)
		)
	`),
	newSqlMigration(`
		CREATE INDEX wallet_auth_challenge_attempt_client_address_hash_port_attempt_time
		ON wallet_auth_challenge_attempt (client_address_hash, client_address_port, attempt_time)
	`),

	// `/verify` published proofs (sn/VALIDATOR.md §6.2): one row per
	// completed (status=1) or expired (status=2) trail. `hops_json` is
	// `[{"client_id", "time_ms"}, ...]`; sigs are null when expired. Poison
	// trails (§9) are never written here.
	newSqlMigration(`
        CREATE TABLE verify_trail (
            trail_id uuid PRIMARY KEY,
            vpk bytea NOT NULL,
            server_key_id smallint NOT NULL,
            server_nonce bytea NOT NULL,
            depth smallint NOT NULL,
            status smallint NOT NULL,
            hops_json text NOT NULL,
            final_sig bytea,
            verifier_sig bytea,
            create_time timestamp NOT NULL,
            complete_time timestamp
        )
    `),

	// `/verify` per-provider stat rollups (sn/VALIDATOR.md §7), upserted
	// periodically from the redis histograms. This exact shape is consumed by
	// the subnet scoring pipeline — do not change columns in place.
	newSqlMigration(`
        CREATE TABLE verify_provider_stats (
            period_start timestamp NOT NULL,
            period_end timestamp NOT NULL,
            client_id uuid NOT NULL,
            assignments bigint NOT NULL,
            confirmations bigint NOT NULL,
            latency_p50_ms int,
            latency_p90_ms int,
            latency_p99_ms int,

            PRIMARY KEY (period_start, client_id)
        )
    `),

	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS verify_provider_stats_client_id_period_start
        ON verify_provider_stats (client_id, period_start)
    `),

	// Subtensor (st) settlement subsystem (PLAN.md §5/§6).
	// `st_wallet` is a network's subnet claim wallet — deliberately separate
	// from account_wallet/payout_wallet so the USDC payout planner never
	// sees subnet wallets (D-2).
	newSqlMigration(`
        CREATE TABLE st_wallet (
            network_id uuid NOT NULL,
            coldkey_ss58 varchar(64) NOT NULL,
            coldkey_pubkey bytea NOT NULL,
            set_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (network_id)
        )
    `),

	// mirror of the contract epoch machine; all *_block columns are contract
	// (EVM) block numbers — the contract clock is authoritative.
	// status: open | closed | committed | finalized
	newSqlMigration(`
        CREATE TABLE st_epoch (
            epoch bigint NOT NULL,
            start_block bigint NOT NULL,
            commit_deadline_block bigint NOT NULL,
            trails_deadline_block bigint NOT NULL,
            finalize_block bigint NOT NULL,
            status varchar(16) NOT NULL,
            finalized_time timestamp NULL,

            PRIMARY KEY (epoch)
        )
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS st_epoch_status ON st_epoch (status, epoch)
    `),

	// one payout tree leaf per (epoch, no_id, coldkey) — the contract dedups
	// miner claims by (noId, coldkey). leaf_index is the deterministic input
	// order used to rebuild the tree byte-exactly. network_id is a
	// representative contributing network (informational).
	newSqlMigration(`
        CREATE TABLE st_payout_leaf (
            epoch bigint NOT NULL,
            no_id bigint NOT NULL,
            network_id uuid NOT NULL,
            coldkey bytea NOT NULL,
            share_bps int NOT NULL,
            leaf_index int NOT NULL,

            PRIMARY KEY (epoch, no_id, leaf_index),
            UNIQUE (epoch, no_id, coldkey)
        )
    `),

	// one row per attempted chain write (commit/deposit/finalize).
	// status: pending | confirmed | failed | skipped
	newSqlMigration(`
        CREATE TABLE st_publish (
            publish_id uuid NOT NULL,
            epoch bigint NOT NULL,
            kind varchar(32) NOT NULL,
            tx_hash varchar(80) NULL,
            status varchar(16) NOT NULL,
            error varchar(1024) NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            update_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (publish_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS st_publish_epoch_kind ON st_publish (epoch, kind, create_time)
    `),

	// mirrored contract event log (eth_getLogs sync, SP-4). kind is the
	// contract event name; data_json the decoded args.
	newSqlMigration(`
        CREATE TABLE st_event (
            block_number bigint NOT NULL,
            log_index int NOT NULL,
            tx_hash varchar(80) NOT NULL,
            kind varchar(64) NOT NULL,
            data_json text NOT NULL,

            PRIMARY KEY (block_number, log_index)
        )
    `),

	// single-row high-water mark for the event sync (next block to scan)
	newSqlMigration(`
        CREATE TABLE st_chain_sync (
            singleton_id int NOT NULL DEFAULT 1 CHECK (singleton_id = 1),
            high_water_block bigint NOT NULL,
            update_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (singleton_id)
        )
    `),

	// the epoch share computation scans sweeps by time window
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_escrow_sweep_sweep_time
        ON transfer_escrow_sweep (sweep_time)
    `),

	// mirror of the on-chain head-binding registry (WHITEPAPER §8.4/§11.4):
	// a provider promoted to the head tier, keyed by its client public key
	// (ckey — the 32-byte Ed25519 key GetClientPublicKey returns, the
	// contract's `clientId`) and bound to a head-tier hotkey/uid. Driven by
	// HeadBound/HeadUnbound events in block order; `active` is false after an
	// unbind. update_block is the contract block of the last transition and
	// guards out-of-order replays. The epoch-close payout excludes active
	// ckeys from every pool (paid natively by Yuma — never paid twice). The
	// set is small (~200) so a full active read per close is fine.
	newSqlMigration(`
        CREATE TABLE st_head_binding (
            ckey bytea NOT NULL,
            hotkey bytea NOT NULL,
            uid bigint NOT NULL,
            active bool NOT NULL,
            update_block bigint NOT NULL,
            update_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (ckey)
        )
    `),

	// stable per-payment idempotency key for the payment processor submit.
	// Created on the first submit attempt and reused on retries, so a crash
	// between the processor call and recording `payment_record` cannot
	// double-send funds. Cleared together with `payment_record` when a failed
	// transaction is reset for a fresh attempt.
	newSqlMigration(`
        ALTER TABLE account_payment
        ADD COLUMN circle_idempotency_key uuid NULL
    `),

	// Per-provider statistics APIs (/stats/providers, /stats/providers-last-n,
	// /stats/provider-last-n) aggregate transfer_contract by destination_id
	// (the provider client) over a time window. These indexes turn the
	// per-provider scans into index ranges instead of full-table scans.
	// transfer bytes bucket by close_time (settled); contracts/clients by
	// create_time (opened).
	//
	// On the large existing tables (transfer_contract, network_client_connection)
	// these must be built manually with CREATE INDEX CONCURRENTLY out of band —
	// migrations run inside a transaction, where CONCURRENTLY is illegal and a
	// plain CREATE INDEX takes a write-blocking lock (see FIXME above). The
	// IF NOT EXISTS gate makes this migration a no-op once they are pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_destination_id_create_time
        ON transfer_contract (destination_id, create_time)
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_destination_id_close_time
        ON transfer_contract (destination_id, close_time)
    `),
	// per-provider uptime / connected-events scans by client over a window
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_connection_client_id_connect_time
        ON network_client_connection (client_id, connect_time)
    `),

	// search-interest rollup. FindProviders2 increments a per-provider match
	// counter in redis on the hot path (never writes pg); RollupSearchProviderStats
	// drains those counters into this table once per hour. Same (period_start,
	// client_id) rollup shape as verify_provider_stats.
	newSqlMigration(`
        CREATE TABLE search_provider_stats (
            period_start timestamp NOT NULL,
            period_end timestamp NOT NULL,
            client_id uuid NOT NULL,
            match_count bigint NOT NULL,

            PRIMARY KEY (period_start, client_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS search_provider_stats_client_id_period_start
        ON search_provider_stats (client_id, period_start)
    `),

	// wallet-login challenge nonces. Single-use, short-lived server-issued nonces
	// that the client includes in the message it signs for wallet login, so a
	// captured (message, signature) pair cannot be replayed (see handleLoginWallet).
	newSqlMigration(`
        CREATE TABLE auth_wallet_nonce (
            nonce varchar(256) NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            expire_time timestamp NOT NULL,
            used bool NOT NULL DEFAULT false,

            PRIMARY KEY (nonce)
        )
    `),

	// the task poll orders by (available_block, run_priority DESC,
	// run_max_time_seconds DESC) FOR UPDATE SKIP LOCKED. The old index
	// (available_block, run_priority, task_id) cannot produce that order
	// (mixed sort directions), so every poll fetched and sorted the entire
	// ready backlog before applying LIMIT. This index matches the poll's sort
	// exactly, so the poll streams in index order and stops at LIMIT.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS pending_task_poll_order
        ON pending_task (available_block, run_priority DESC, run_max_time_seconds DESC)
    `),
	newSqlMigration(`
        DROP INDEX IF EXISTS pending_task_available_block
    `),
	// queue tables live and die by dead-tuple density: every claim/release
	// updates rows and every finished task deletes one, so at the default 20%
	// scale factor the live set is buried in dead tuples between vacuums
	newSqlMigration(`
        ALTER TABLE pending_task SET (
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),

	// GetTransferStats sums account_payment.payout_byte_count by
	// (network_id, completed); only (network_id, canceled) existed, so the
	// completed filter and the summed column both went to the heap
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS account_payment_network_id_completed
        ON account_payment (network_id, completed) INCLUDE (payout_byte_count)
    `),

	// RemoveCompletedContracts deletes transfer_balance by end_time; without
	// this index each pass was a full seq scan of the live balances
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_balance_end_time
        ON transfer_balance (end_time)
    `),

	// ForceCloseOpenContractIds polls `WHERE open AND create_time <= $1 ORDER
	// BY create_time LIMIT n`. The btree (create_time, open, contract_id)
	// walks every old *closed* contract to find the open ones. This partial
	// index contains only open contracts (small), is perfectly ordered for the
	// poll, and — unlike the dropped (open, create_time) full index — cannot
	// be chosen for queries that don't filter on open.
	//
	// transfer_contract is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_open_partial_create_time
        ON transfer_contract (create_time) WHERE open
    `),

	// high-water mark for the client_reliability redis rollup
	// (RollupClientReliabilityStats): all blocks <= max_drained_block are
	// fully drained from redis into `client_reliability`. Score computations
	// clamp their block ranges to this mark so windows only span fully
	// materialized blocks.
	newSqlMigration(`
        CREATE TABLE client_reliability_rollup (
            singleton_id int NOT NULL DEFAULT 1 CHECK (singleton_id = 1),
            max_drained_block bigint NOT NULL,
            update_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (singleton_id)
        )
    `),

	// transfer_contract index consolidation. Every index on this table is
	// maintained on each of the ~20M contract inserts/day and again on every
	// close (the generated `open` column flips, so closes are never HOT).
	//
	// The expired-dispute scan (`WHERE dispute AND outcome IS NULL AND
	// create_time <= $1 ORDER BY create_time`) is the only user of the
	// full-width (dispute, outcome, create_time) index, which carries an entry
	// for every contract. This partial index has entries only for undecided
	// disputes (a tiny set) and provides the same order.
	//
	// transfer_contract is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created. Created before the drops
	// below so the dispute scan never loses coverage.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_dispute_partial_create_time
        ON transfer_contract (create_time) WHERE (dispute AND outcome IS NULL)
    `),
	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_contract_dispute_create_time
    `),
	// the only payer_network_id query is the open-bytes SUM
	// (GetOpenTransferByteCount), which is served index-only by
	// (open, payer_network_id, transfer_byte_count) — this one is redundant
	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_contract_payer_network_id
    `),

	// network peers: string roles and an identity principal per client,
	// assigned at creation and immutable after (see model/peer_model.go).
	// The role values have no meaning to the network.
	newSqlMigration(`
        CREATE TABLE network_client_role (
            client_id uuid NOT NULL,
            role varchar(128) NOT NULL,

            PRIMARY KEY (client_id, role)
        )
    `),
	newSqlMigration(`
        ALTER TABLE network_client ADD COLUMN principal varchar(256) NOT NULL DEFAULT ''
    `),
	// auth codes carry roles and a principal so that logins minted from the
	// code (and clients created by those sessions) inherit them
	newSqlMigration(`
        CREATE TABLE auth_code_role (
            auth_code_id uuid NOT NULL,
            role varchar(128) NOT NULL,

            PRIMARY KEY (auth_code_id, role)
        )
    `),
	newSqlMigration(`
        ALTER TABLE auth_code ADD COLUMN principal varchar(256) NOT NULL DEFAULT ''
    `),

	// the top-level client count checks (the `AuthNetworkClient` create limit
	// and `NetworkPeersEnabled`, see model/peer_model.go) count only active
	// top-level clients per network. The existing (network_id, active,
	// client_id) index has an entry for every client ever created and forces a
	// heap check of source_client_id per row; this partial index has entries
	// for exactly the qualifying rows and serves the count index-only.
	//
	// network_client is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_network_id_top_level
        ON network_client (network_id) WHERE (active = true AND source_client_id IS NULL)
    `),

	// feedback log upload metadata. The log file content itself is not stored
	// (see controller.UploadLogFile) - one row per accepted upload attempt.
	// UNIQUE (network_id, rate_bucket) is the rate limiter: at most one upload
	// per network per bucket (`model.FeedbackLogUploadRatePeriod`).
	newSqlMigration(`
        CREATE TABLE feedback_log_upload (
            feedback_log_upload_id uuid NOT NULL,
            feedback_id uuid NOT NULL,
            network_id uuid NOT NULL,
            user_id uuid NOT NULL,
            client_id uuid NULL,
            upload_time timestamp NOT NULL DEFAULT now(),
            rate_bucket bigint NOT NULL,
            content_type varchar(256) NOT NULL DEFAULT '',
            byte_count bigint NOT NULL DEFAULT 0,
            complete bool NOT NULL DEFAULT false,

            PRIMARY KEY (feedback_log_upload_id),
            UNIQUE (network_id, rate_bucket)
        )
    `),

	// drained-coverage ranges for the client_reliability redis rollup
	// (`RollupClientReliabilityStats`): a block inside a range had its redis
	// counters fully drained into `client_reliability`. Blocks after the first
	// range that fall outside every range were lost before draining (redis
	// restart/expiry, drain outage) and the reliability score denominators
	// (`reliabilityCoveredBlockCount`) skip them instead of counting them as
	// unreliable gaps. Blocks before the first range (pre-rollup history, and
	// fixture/backfill environments where the table is empty) count as
	// covered. max_block_number is inclusive.
	newSqlMigration(`
        CREATE TABLE client_reliability_sync (
            min_block_number bigint NOT NULL,
            max_block_number bigint NOT NULL,
            update_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (min_block_number)
        )
    `),

	// `pro` marks a transfer balance as carrying the Pro entitlement. A network is
	// Pro iff it has any IN-WINDOW balance with pro = true. model/pro_model.go is
	// the single place this is tracked; nothing else should infer Pro.
	//
	// Entitlement is time-based, not byte-based: a subscriber stays Pro for the
	// period they paid for even after spending the whole balance. (Note the
	// existing `active` column is GENERATED AS (0 < balance_byte_count) -- bytes
	// remaining -- so it must NOT be used for the Pro check.)
	//
	// Defaults to true so every existing balance keeps conferring Pro through the
	// migration and nobody is downgraded. The backfill below then clears it on the
	// balances that never conferred Pro: the unpaid grants (free tier, referral
	// bonuses) carry no revenue and were excluded by the old `paid` heuristic that
	// IsPro used. Existing data-code balances DO carry revenue, so they stay
	// pro = true and are grandfathered; going forward data codes insert pro = false,
	// so buying data never grants Pro.
	newSqlMigration(`
        ALTER TABLE transfer_balance
        ADD COLUMN pro bool NOT NULL DEFAULT true
    `),
	newSqlMigration(`
        UPDATE transfer_balance
        SET pro = false
        WHERE
            net_revenue_nano_cents <= 0 AND
            subsidy_net_revenue_nano_cents <= 0
    `),
	// supports the Pro lookup in pro_model.go: in-window pro balances for a network
	newSqlMigration(`
        CREATE INDEX transfer_balance_pro ON transfer_balance (network_id, pro, start_time, end_time)
    `),

	// the auth session revocation deny-list was never enforced at runtime
	// (the check was short-circuited for perf) and is removed rather than
	// carried as dead logic: jwts are validated by signature and expiry only.
	// auth_session grew without bound (one row per login, never read); the
	// related propagation tables were part of the same removed machinery.
	newSqlMigration(`
        DROP TABLE IF EXISTS auth_session
    `),
	newSqlMigration(`
        DROP TABLE IF EXISTS auth_session_expiration
    `),
	newSqlMigration(`
        DROP TABLE IF EXISTS auth_code_session
    `),
	newSqlMigration(`
        DROP TABLE IF EXISTS device_adopt_auth_session
    `),

	// one reconnect per block no longer invalidates the block. A reconnect is
	// real user impact (it drops the provider's live clients), so it stays
	// penalized when it repeats -- but a SINGLE reconnect used to make the
	// whole block invalid, and at the 0.99 hour threshold one invalid block
	// (59/60 = 0.983) takes a provider out of the market for an hour. Any
	// handler rotation, mobile blip, or NAT rebind did that.
	//
	// `valid` is a STORED generated column: changing a generation expression
	// rewrites the table, which is not an option at this size. DROP EXPRESSION
	// turns it into a plain column with no rewrite (catalog only) and keeps
	// the existing (valid, block_number, client_address_hash) index working;
	// rows already written keep the values the strict rule gave them, and the
	// writers below supply the value from here on. Requires pg 13+.
	// the allowance is a bind parameter, not baked into the function, so
	// `model.ReliabilityAllowDisconnectCountPerBlock` is the one definition
	// and changing it needs no migration
	newSqlMigration(`
        CREATE OR REPLACE FUNCTION client_reliability_valid(
            connection_new_count bigint,
            connection_established_count bigint,
            provide_enabled_count bigint,
            provide_changed_count bigint,
            receive_message_count bigint,
            allow_disconnect_count bigint
        ) RETURNS bool
        LANGUAGE sql IMMUTABLE
        AS '
            SELECT
                connection_new_count <= allow_disconnect_count AND
                1 <= connection_established_count AND
                1 <= provide_enabled_count AND
                provide_changed_count = 0 AND
                1 <= receive_message_count
        '
    `),
	newSqlMigration(`
        ALTER TABLE client_reliability ALTER COLUMN valid DROP EXPRESSION
    `),

	// per-block client counts, recorded by the reliability drain
	// (`RollupClientReliabilityStats`). A block whose valid client count
	// collapses relative to its neighbors was a platform event (a connect
	// deploy rotating handlers, an outage) rather than a client event: the
	// affected clients could not announce, and the ones that reconnected are
	// marked invalid by the `connection_new_count = 0` rule. Such blocks are
	// excused for everyone (see `reliabilityDegradedBlocks`) so a deploy does
	// not drop every provider below the reliability threshold.
	newSqlMigration(`
        CREATE TABLE client_reliability_block (
            block_number bigint NOT NULL,
            client_count bigint NOT NULL,
            valid_client_count bigint NOT NULL,

            PRIMARY KEY (block_number)
        )
    `),

	// when a client was deactivated (user removal, or the idle top-level
	// client marker in RemoveDisconnectedNetworkClients). The reap deletes an
	// inactive client `NetworkClientReapAfterDeactivate` after this time;
	// pre-migration rows (NULL) fall back to create_time, matching the old
	// reap behavior. Metadata-only ALTER (nullable, no default).
	newSqlMigration(`
        ALTER TABLE network_client ADD COLUMN deactivate_time timestamp NULL
    `),

	// What a Solana payment was FOR.
	//
	// The intent recorded only a reference, so the webhook had nothing to check an
	// arriving payment against. It coped by hardcoding `TokenAmount >= 40` and always
	// granting a YEAR. Two consequences, both bad:
	//
	//   - the $5 monthly option offered on the site took the customer's money and
	//     delivered NOTHING (5 < 40, so the transfer was ignored as "no matching USDC
	//     payment");
	//   - any payment of 40 or more bought a full year, however large or small.
	//
	// Recording the quoted price and plan lets the webhook verify that what arrived is
	// what was asked for, and grant the plan that was actually bought.
	//
	// The defaults preserve the old behavior for intents created before these columns
	// existed: 0 accepts any amount, and an empty plan means yearly.
	newSqlMigration(`
        ALTER TABLE solana_payment_intent
        ADD COLUMN expected_amount_usd double precision NOT NULL DEFAULT 0,
        ADD COLUMN subscription_plan varchar(32) NOT NULL DEFAULT ''
    `),

	// Per-table autovacuum for the big churn tables. Measured 2026-07-12
	// (xops/db/STORAGE1-REVIEW.md): every large table showed
	// last_autovacuum = NULL while small tables vacuumed fine the same day.
	// At the defaults a vacuum pass on these tables cannot finish: the 2ms
	// cost delay caps it at a few MB/s, and each pass re-scans the full
	// (bloated, multi-hundred-GB) indexes once per autovacuum_work_mem batch
	// of dead tuples — so passes take days and any restart loses them. Dead
	// space is never reclaimed and the planner runs blind (last_autoanalyze
	// was NULL too).
	//
	// The policy for the contract chain: no cost delay, and FIXED thresholds
	// instead of scale factors — a fixed threshold keeps the per-pass work
	// small enough to complete regardless of table size, and keeps triggering
	// correct even when a stats reset zeroes n_live_tup (which the
	// measurement showed). At ~20M contracts/day, vacuum lands ~4x/day and
	// an unthrottled pass over these indexes completes in minutes-to-tens of
	// minutes. The insert threshold keeps visibility-map/freeze work steady
	// on the append-heavy tables (index-only scans + wraparound headroom).
	//
	// These reloptions only take a SHARE UPDATE EXCLUSIVE lock (no
	// read/write blocking), so the migration is safe on hot tables.
	//
	// Deliberately NOT set here:
	//   - client_reliability: now range-partitioned. Its daily leaf partitions
	//     are created at runtime by the maintenance task
	//     (`ensureClientReliabilityPartition`), NOT by a migration, so their
	//     autovacuum cannot be set here (and reloptions on the empty parent do
	//     not drive partition autovacuum). Nor do they need tuning: each
	//     partition is ~1 day, mostly insert-only, and dropped at 30 days, so
	//     the defaults vacuum it fine — unlike the old 4TB table, whose vacuum
	//     never completed. If ever needed, tune via a WITH(...) on the partition
	//     CREATE, measure-first (see STORAGE.md §3).
	//   - pending_task: already tuned above.
	// The existing bloat is not fixed by this (autovacuum only reclaims going
	// forward). A table shrinks only in a maintenance window, with VACUUM FULL,
	// until PostgreSQL 19 brings online compaction (REPACK CONCURRENTLY,
	// PARTITION-MAINTENANCE-PLAN.md A4); never pg_repack or another external
	// tool (owner rule, 2026-10-23).
	newSqlMigration(`
        ALTER TABLE contract_close SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_contract SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow_sweep SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE network_client_location_reliability SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),

	// The client-lifecycle tables are an order of magnitude smaller but churn
	// constantly (connect/disconnect updates, the idle-client reap deletes),
	// and the measurement showed the same never-vacuumed state. The
	// pending_task-style small scale factors are right here: live-set-
	// proportional passes over tens of GB complete quickly unthrottled.
	newSqlMigration(`
        ALTER TABLE network_client SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),
	newSqlMigration(`
        ALTER TABLE provide_key SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),
	newSqlMigration(`
        ALTER TABLE device SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),

	// the net-escrow reconcile task (model/subscription_model.go
	// `openEscrowReservedByBalance`, rescheduled every 5 minutes) sums open
	// escrow per balance by joining the full transfer_escrow and
	// transfer_contract tables filtered on `outcome IS NULL`. That predicate is
	// deliberate: a disputed-but-unsettled contract has the generated `open`
	// column false yet still holds its reservation, so `open` -- and every index
	// led by it -- cannot be used. With nothing indexing `outcome`, the join
	// falls back to a seq scan of the two largest tables on every run.
	//
	// This partial index carries only the live set (open + disputed-unsettled,
	// i.e. exactly `outcome IS NULL`) -- small and roughly steady-state
	// regardless of table growth -- and keys on contract_id so the scan
	// enumerates it index-only and nested-loops into transfer_escrow's
	// (contract_id, balance_id) PK.
	//
	// transfer_contract is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_outcome_null
        ON transfer_contract (contract_id) WHERE outcome IS NULL
    `),

	// restores the index dropped by the consolidation above (`DROP INDEX IF
	// EXISTS transfer_contract_open_source_id_companion_contract_id`). The
	// companion-pairing lookup in model/subscription_model.go
	// `CreateTransferEscrow` -- run on EVERY contract creation -- finds the
	// earliest source->dest contract with a null companion, matching either an
	// open contract OR a recently-closed one (`open = false AND close_time >=
	// $3`) and taking the earliest by create_time (LIMIT 1). Without this index
	// the closed branch degrades to scanning the pair's full closed-contract
	// history (or, via transfer_contract_create_time, an unbounded ordered scan
	// when the pair has no match) on that hot path. The composite makes both
	// branches a tight range: (open, source_id, destination_id,
	// companion_contract_id) equality plus the close_time range, with
	// create_time/contract_id trailing for the ORDER BY ... LIMIT 1 and an
	// index-only result.
	//
	// transfer_contract is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_open_source_id_companion_contract_id
        ON transfer_contract (open, source_id, destination_id, companion_contract_id, close_time, create_time, contract_id)
    `),

	// restores the covering index dropped by the consolidation
	// (`DROP INDEX IF EXISTS network_client_network_id_active_client_id`, which
	// swapped it for `network_client_active_network_id_create_time (active,
	// network_id, create_time)` -- that serves the filter but does not cover
	// client_id). The StatsProviders active-provider enumeration
	// (model/provider_model.go: `SELECT client_id FROM network_client JOIN
	// provide_key ... WHERE network_id = $1 AND active = true GROUP BY
	// client_id`) then heap-fetches client_id per active client before the
	// semi-join; for large provider networks that dominates. With (network_id,
	// active, client_id) the network_client side is index-only and feeds
	// client_id straight into the provide_key PK (client_id, provide_mode)
	// semi-join.
	//
	// network_client is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_network_id_active_client_id
        ON network_client (network_id, active, client_id)
    `),

	// covering index for the provider-payout stats scan (model/provider_model.go
	// StatsProviders: `SUM(payout_net_revenue_nano_cents) FROM
	// transfer_escrow_sweep ... WHERE sweep_time >= $2`, joined to
	// transfer_contract for destination_id). The plain (sweep_time) index below
	// made that a range scan plus a heap fetch per row; this carries contract_id
	// and the summed payout in the index, so the sweep side is index-only and
	// only the transfer_contract PK join touches a heap. It leads with
	// sweep_time, so it strictly supersedes transfer_escrow_sweep_sweep_time
	// (dropped next) -- every (sweep_time) lookup is a prefix of this one.
	//
	// Created before the drop so the sweep_time scan never loses coverage.
	// transfer_escrow_sweep is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_escrow_sweep_sweep_time_covering
        ON transfer_escrow_sweep (sweep_time, contract_id, payout_net_revenue_nano_cents)
    `),
	newSqlMigration(`
        DROP INDEX IF EXISTS transfer_escrow_sweep_sweep_time
    `),

	// candidate scan for the idle top-level client reap
	// (model/network_client_model.go `RemoveDisconnectedNetworkClients`, run
	// every 5 minutes). Each batch marks active top-level clients unseen for
	// TopLevelClientIdleExpiration inactive: `active = true AND source_client_id
	// IS NULL AND auth_time < $1`, LIMIT, inside the UPDATE ... SET active =
	// false transaction. No existing index serves that predicate globally -- the
	// network_client_network_id_top_level partial has the right WHERE but is
	// keyed on network_id, and the reap does not filter by network -- so the
	// subquery scanned the entire active top-level population and heap-fetched
	// auth_time per row, holding ROW EXCLUSIVE on network_client for the scan's
	// duration (colliding with DDL on the table and pinning the xmin horizon so
	// autovacuum could not keep up). This partial is keyed on auth_time over
	// exactly the reap's (active, top-level) set, so a batch is a bounded ordered
	// range scan (oldest auth_time first) that stops at LIMIT. It is tiny and
	// self-maintaining: a row leaves it the moment the reap flips active = false.
	// Pair with `ORDER BY auth_time` in the reap subquery so the plan is the
	// ordered range scan.
	//
	// network_client is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_idle_top_level_auth_time
        ON network_client (auth_time) WHERE (active = true AND source_client_id IS NULL)
    `),

	// hard-reap of inactive clients (model/network_client_model.go
	// `RemoveDisconnectedNetworkClients`, every 5 minutes): DELETE ... WHERE
	// COALESCE(deactivate_time, create_time) < $1 AND active = false. No index
	// served it -- `active = false` seeks only via (active, network_id,
	// create_time) whose reap key is create_time, not the COALESCE expression --
	// so it scanned the entire active = false band (now fed by the mark step
	// above), evaluating COALESCE per row, unbatched, holding locks on the hot
	// table. This functional partial index over exactly the inactive set makes
	// the (now batched) delete an ordered range scan, oldest deactivation first.
	//
	// network_client is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_inactive_reap_time
        ON network_client (COALESCE(deactivate_time, create_time)) WHERE (active = false)
    `),

	// targeted cascades delete the proxy change-log by proxy_id
	// (model/network_client_proxy_model.go RemoveProxyDeviceConfig,
	// model/network_client_model.go removeProxyClientData): `DELETE FROM
	// proxy_client_change WHERE proxy_id = $1 / = ANY($1)`. The table had only
	// its PK (proxy_host, block, change_id), so proxy_id was unindexed and every
	// proxy-config removal / client reap seq-scanned the whole change log. (The
	// reads use the PK prefix and are unaffected.)
	//
	// proxy_client_change is large: pre-create this manually with CREATE INDEX
	// CONCURRENTLY out of band (see FIXME above); the IF NOT EXISTS gate makes
	// this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS proxy_client_change_proxy_id
        ON proxy_client_change (proxy_id)
    `),

	// st_event is the on-chain subnet event log (PK (block_number, log_index)),
	// growing unboundedly with the chain. model/st_model.go SumStDepositedRao
	// (`WHERE kind = 'Deposited'`, per deposit-idempotency check) and
	// GetHeadBoundCkeysInEpoch (`WHERE kind IN (...) AND block_number <= $1
	// ORDER BY block_number, log_index`, every epoch close) both scanned the
	// whole log because `kind` was unindexed. Leading with kind bounds both to
	// the matching events, with block_number/log_index giving the range bound
	// and the ordering. Pre-create CONCURRENTLY out of band if the log is large.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS st_event_kind_block
        ON st_event (kind, block_number, log_index)
    `),

	// GetStEpochClientReliability (model/st_model.go) selects the epoch's rollup
	// rows by interval overlap: `WHERE $1 < period_end AND period_start < $2`.
	// The only indexed side was `period_start < $2` (PK leads with period_start),
	// an unbounded-below range that at epoch close scans almost the whole table;
	// the selective bound `period_end > $1` led no index. This indexes period_end
	// so the recent-tail bound drives the scan. NOTE: verify_provider_stats has
	// no retention task and grows per period x provider -- a reap (mirroring
	// RemoveOldSearchProviderStats) is still recommended.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS verify_provider_stats_period_end
        ON verify_provider_stats (period_end)
    `),

	// CancelHungAccountPayments (model/account_payment_model.go, daily) selects
	// old pending rows and then filters out all Circle retry markers. No index
	// served its create_time bound; it scanned the whole non-completed band,
	// which grows monotonically (canceled rows stay completed = false and
	// account_payment is never deleted). This partial index bounds that scan to
	// pending rows and orders it by create_time so the range stops early.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS account_payment_pending_create_time
        ON account_payment (create_time) WHERE (NOT completed AND NOT canceled)
    `),

	// UpdateClientReliabilityScores (model/network_client_reliability_model.go)
	// prunes superseded rows: `DELETE FROM client_connection_reliability_score
	// WHERE lookback_index = $1 AND max_block_number != $2`, once per lookback
	// each pass. The PK leads with client_id, so lookback_index was unindexed and
	// the delete seq-scanned the whole score table. This lets it seek
	// lookback_index = $1 and skip the current max_block_number. (The
	// network_connection_reliability_score / _window_score siblings delete on
	// `max_block_number != $1` with no equality anchor -- an index cannot serve a
	// bare !=, and they are small, so they are left as-is.)
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS client_connection_reliability_score_lookback_max_block
        ON client_connection_reliability_score (lookback_index, max_block_number)
    `),

	// the child-client reap (model/network_client_model.go
	// RemoveDisconnectedNetworkClients) deletes clients with a parent unseen
	// since minClientTime: `auth_time < $1 AND source_client_id IS NOT NULL AND
	// no live connection`. The inactive-reap partial added above is the OPPOSITE
	// predicate (source_client_id IS NULL), so this branch had no index and
	// seq-scanned the whole table every 5 minutes. This partial covers exactly
	// the child set; pair with the batched DELETE in the reap.
	//
	// network_client is large: pre-create CONCURRENTLY out of band; IF NOT
	// EXISTS makes this a no-op once pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_child_reap_auth_time
        ON network_client (auth_time) WHERE (source_client_id IS NOT NULL)
    `),

	// GetOverlappingTransferBalance (model/subscription_model.go, Google Play
	// renewal) looks up a paid balance by purchase_token overlapping an expiry.
	// The exact-fit index was dropped as "unused" (migration line 1882) but the
	// path is live; without it every renewal seq-scans transfer_balance (one of
	// the largest tables). Restored as a partial -- only paid balances carry a
	// token.
	//
	// transfer_balance is large: pre-create CONCURRENTLY out of band.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_balance_purchase_token
        ON transfer_balance (purchase_token, end_time, start_time, balance_id) WHERE purchase_token IS NOT NULL
    `),

	// GetAccountWalletByCircleId (model/account_wallet_model.go, Circle webhook)
	// filters account_wallet by circle_wallet_id, which was added without an
	// index -> seq scan per call. Partial since most wallets have no circle id.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS account_wallet_circle_wallet_id
        ON account_wallet (circle_wallet_id) WHERE circle_wallet_id IS NOT NULL
    `),

	// GetAllSeekerHolders (model/account_wallet_model.go, payout planning + the
	// daily free-grant path) filters `has_seeker_token = true`, unindexed ->
	// seq scan. Seeker holders are a small subset, so this partial is tiny.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS account_wallet_seeker_network
        ON account_wallet (network_id) WHERE has_seeker_token
    `),

	// referral cap-checks (model/network_referral_model.go CreateNetworkReferral,
	// model/network_referral_code_model.go ValidateReferralCode) filter
	// `referral_network_id = $1`. That column lost all coverage when the
	// composite PK was reduced to (network_id) (migration line 1749), so these
	// hot referral paths seq-scan network_referral.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_referral_referral_network_id
        ON network_referral (referral_network_id)
    `),

	// GetCircleUCByCircleUCUserId (model/circle_wallet_model.go, Circle webhook)
	// filters circle_uc by circle_uc_user_id; PK is (network_id), so it is
	// unindexed -> seq scan.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS circle_uc_circle_uc_user_id
        ON circle_uc (circle_uc_user_id)
    `),

	// the by-address auth-attempt lookback (model/auth_model_attempt.go) filters
	// `client_address_hash = $1 AND attempt_time >= X ORDER BY attempt_time
	// DESC`. The existing (client_address_hash, client_address_port,
	// attempt_time) index has the unconstrained port column between the hash and
	// the time, so it can seek the hash but cannot bound attempt_time or serve
	// the order -- it reads all history for the hash and sorts. This drops the
	// port so the range/order is index-served.
	//
	// user_auth_attempt is large: pre-create CONCURRENTLY out of band.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS user_auth_attempt_client_address_hash_attempt_time
        ON user_auth_attempt (client_address_hash, attempt_time)
    `),

	// reaper seq-scans: each of these deletes an old tail by a time column that
	// is not the leading (or any) index column, so the maintenance task scans
	// the whole growing table each run. A plain index on the time column makes
	// each an ordered range delete.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS wallet_auth_challenge_attempt_attempt_time
        ON wallet_auth_challenge_attempt (attempt_time)
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS user_auth_verify_verify_time
        ON user_auth_verify (verify_time)
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS provide_key_change_change_time
        ON provide_key_change (change_time)
    `),
	// the expired-intent cleanup filters `expires_at < $1 AND tx_signature IS
	// NULL`; the existing partial leads with payment_reference, so it scans every
	// unpaid intent. This partial leads with expires_at over the same unpaid set.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS solana_payment_intent_expires_at
        ON solana_payment_intent (expires_at) WHERE tx_signature IS NULL
    `),

	// audit stats (ComputeStats90) aggregations filter `event_type IN (...)`, but
	// event_type was in none of the _stats_ indexes, so each windowed scan heap-
	// fetched every row just to test event_type -- defeating an index-only scan
	// even though the other selected columns are already in-key. INCLUDE
	// event_type so the aggregations are index-only. This also makes the
	// audit_device_event stats index distinct from its identical PK (it was a
	// pure duplicate before). Each is dropped and recreated with the same name.
	//
	// deferred value: the /stats routes are gated, and index-only scans also
	// need the visibility map that only VACUUM sets on these never-vacuumed
	// tables -- so this pays off once stats re-enable and the audit tables are
	// vacuumed. These tables (esp. audit_contract_event) are large: DROP then
	// CREATE CONCURRENTLY out of band; the IF EXISTS/IF NOT EXISTS gates make the
	// migrations no-ops once done.
	newSqlMigration(`DROP INDEX IF EXISTS audit_provider_event_stats_device_id`),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS audit_provider_event_stats_device_id
        ON audit_provider_event (event_time, device_id, event_id) INCLUDE (event_type)
    `),
	newSqlMigration(`DROP INDEX IF EXISTS audit_extender_event_stats_extender_id`),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS audit_extender_event_stats_extender_id
        ON audit_extender_event (event_time, extender_id, event_id) INCLUDE (event_type)
    `),
	newSqlMigration(`DROP INDEX IF EXISTS audit_network_event_stats_network_id`),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS audit_network_event_stats_network_id
        ON audit_network_event (event_time, network_id, event_id) INCLUDE (event_type)
    `),
	newSqlMigration(`DROP INDEX IF EXISTS audit_device_event_stats_device_id`),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS audit_device_event_stats_device_id
        ON audit_device_event (event_time, device_id, event_id) INCLUDE (event_type)
    `),
	newSqlMigration(`DROP INDEX IF EXISTS audit_contract_event_stats`),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS audit_contract_event_stats
        ON audit_contract_event (event_time, transfer_byte_count, transfer_packets) INCLUDE (event_type)
    `),
	newSqlMigration(`DROP INDEX IF EXISTS audit_contract_event_stats_extender_id`),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS audit_contract_event_stats_extender_id
        ON audit_contract_event (event_time, extender_id, transfer_byte_count, transfer_packets) INCLUDE (event_type)
    `),

	// RemoveExpiredWalletNonces (model/auth_wallet_nonce_model.go) reaps by
	// expire_time; auth_wallet_nonce had only its PK (nonce), so the reaper
	// seq-scanned. The table is live-written by the no-auth AuthWalletNonceCreate
	// route and had no reaper task wired at all, so it grew unboundedly -- now
	// batched + scheduled, driven by this index. The nonces themselves are
	// never consumed (the route is deprecated and inert; wallet replay is
	// prevented by wallet_auth_challenge), so this reaper is the only thing
	// bounding the table.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS auth_wallet_nonce_expire_time
        ON auth_wallet_nonce (expire_time)
    `),

	// RemoveOldNetworkReliabilityWindow reaps network_connection_reliability_window
	// by bucket_number, which is the SECOND PK column (PK is (network_id,
	// bucket_number)) with no other index -> full PK scan. This indexes
	// bucket_number so the reap is an ordered range scan (paired with ORDER BY
	// bucket_number in the query).
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_connection_reliability_window_bucket_number
        ON network_connection_reliability_window (bucket_number)
    `),

	// AddProTransferBalanceToAllNetworks (model/subscription_model.go) finds the
	// active supporters: `subscription_type = 'supporter' AND start_time <= now
	// AND now < end_time`, across all networks. The composite
	// subscription_renewal index leads with network_id, so it can't seek this
	// network-less filter -> full scan. This partial indexes the supporter subset
	// by end_time (the selective in-window bound), start_time trailing for the
	// filter.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS subscription_renewal_supporter_window
        ON subscription_renewal (end_time, start_time) WHERE subscription_type = 'supporter'
    `),

	// RefreshVerifyProxyEgress (model/verify_model.go) reads `SELECT client_id,
	// client_ipv4 FROM proxy_client WHERE client_ipv4 IS NOT NULL` each refresh;
	// client_ipv4 leads no index -> full scan. This partial (covering both
	// selected columns) makes it an index-only scan of just the assigned-ipv4
	// rows.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS proxy_client_client_ipv4
        ON proxy_client (client_id, client_ipv4) WHERE client_ipv4 IS NOT NULL
    `),

	// Back out the per-table autovacuum reloptions set earlier (v420 pending_task,
	// v447-v454 the contract-chain and client-lifecycle tables) and return every
	// table to the database-default autovacuum behavior. RESET reverts each named
	// storage parameter to its cluster default; it is a no-op for a parameter that
	// is not currently set, so these are safe regardless of which of the SET
	// migrations a given database actually applied.
	newSqlMigration(`
        ALTER TABLE pending_task RESET (
            autovacuum_vacuum_scale_factor,
            autovacuum_vacuum_cost_delay,
            autovacuum_analyze_scale_factor
        )
    `),
	newSqlMigration(`
        ALTER TABLE contract_close RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_vacuum_threshold,
            autovacuum_vacuum_insert_scale_factor,
            autovacuum_vacuum_insert_threshold,
            autovacuum_analyze_scale_factor,
            autovacuum_analyze_threshold
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_contract RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_vacuum_threshold,
            autovacuum_vacuum_insert_scale_factor,
            autovacuum_vacuum_insert_threshold,
            autovacuum_analyze_scale_factor,
            autovacuum_analyze_threshold
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_vacuum_threshold,
            autovacuum_vacuum_insert_scale_factor,
            autovacuum_vacuum_insert_threshold,
            autovacuum_analyze_scale_factor,
            autovacuum_analyze_threshold
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow_sweep RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_vacuum_threshold,
            autovacuum_vacuum_insert_scale_factor,
            autovacuum_vacuum_insert_threshold,
            autovacuum_analyze_scale_factor,
            autovacuum_analyze_threshold
        )
    `),
	newSqlMigration(`
        ALTER TABLE network_client_location_reliability RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_vacuum_threshold,
            autovacuum_vacuum_insert_scale_factor,
            autovacuum_vacuum_insert_threshold,
            autovacuum_analyze_scale_factor,
            autovacuum_analyze_threshold
        )
    `),
	newSqlMigration(`
        ALTER TABLE network_client RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_analyze_scale_factor
        )
    `),
	newSqlMigration(`
        ALTER TABLE provide_key RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_analyze_scale_factor
        )
    `),
	newSqlMigration(`
        ALTER TABLE device RESET (
            autovacuum_vacuum_cost_delay,
            autovacuum_vacuum_scale_factor,
            autovacuum_analyze_scale_factor
        )
    `),

	// Denormalize transfer_contract.destination_id onto transfer_escrow_sweep so
	// the provider-payout stats (model/provider_model.go StatsProviders et al.)
	// filter and group by destination_id AND sweep_time on ONE table, instead of
	// range-scanning every sweep in the window and PK-joining transfer_contract
	// just to recover destination_id. settleEscrowInTx stamps it on new sweeps;
	// existing rows are backfilled by `bringyourctl backfill sweep-destination-id`.
	// Nullable (no default), so the ADD COLUMN is a fast metadata-only change;
	// old/orphan sweeps stay NULL and are excluded by the stats filter until
	// backfilled or reaped.
	newSqlMigration(`
        ALTER TABLE transfer_escrow_sweep ADD COLUMN destination_id uuid NULL
    `),
	// Covering index for the per-destination payout window scan: leads with
	// (destination_id, sweep_time) for the filter and carries the summed payout,
	// so the scan is index-only. transfer_escrow_sweep is large: pre-create this
	// manually with CREATE INDEX CONCURRENTLY out of band; the IF NOT EXISTS gate
	// makes this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_escrow_sweep_destination_id_sweep_time
        ON transfer_escrow_sweep (destination_id, sweep_time) INCLUDE (payout_net_revenue_nano_cents)
    `),

	// Indexed reap-eligibility for the transfer_contract retention reaper. reap_time
	// is the instant a contract becomes due for hard deletion: it is set to
	// complete_time + CompletedContractExpiration by the bounded retention worker
	// after the contract's payment completes, and to now() when an aged closed
	// straggler is marked by the retention task. The reaper then deletes
	// by an index range-scan over reap_time instead of the old un-indexable
	// anti-join full scan over the whole old-closed table that caused a prod
	// incident. Nullable (no default), so the ADD COLUMN is a fast metadata-only
	// change; existing rows are seeded by `bringyourctl db backfill-contract-reap-time`.
	newSqlMigration(`
        ALTER TABLE transfer_contract ADD COLUMN reap_time timestamp NULL
    `),
	// Partial index driving the reaper's delete pass (reap_time IS NOT NULL AND
	// reap_time < now): only due/pending contracts are indexed, so the scan is a
	// bounded range. transfer_contract is a large table: pre-create this manually
	// with CREATE INDEX CONCURRENTLY out of band; the IF NOT EXISTS gate makes this
	// migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_reap_time
        ON transfer_contract (reap_time) WHERE reap_time IS NOT NULL
    `),
	// Partial index driving the reaper's assign pass (closed contracts not yet
	// reaped, ordered by create_time), so the straggler scan is a bounded range
	// instead of an anti-join. Same pre-create-CONCURRENTLY note as above.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_reap_pending_create_time
        ON transfer_contract (create_time) WHERE reap_time IS NULL AND close_time IS NOT NULL
    `),
	// Per-request wallet lookups (MarkWalletSeekerHolder: UPDATE account_wallet
	// WHERE wallet_address = $1 AND network_id = $2) had no usable index —
	// account_wallet's other indexes lead with wallet_id or active — so every
	// call seq-scanned account_wallet. This composite matches both equality
	// predicates for an index seek. account_wallet can be large: pre-create
	// manually with CREATE INDEX CONCURRENTLY out of band; the IF NOT EXISTS gate
	// makes this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS account_wallet_wallet_address_network_id
        ON account_wallet (wallet_address, network_id)
    `),

	// Rolling incremental reliability-score maintenance
	// (UpdateClientReliabilityRunningInTx, model/network_client_reliability_model.go).
	// Instead of re-scanning the whole lookback window of the
	// ~hundreds-of-millions-row client_reliability table on every run, the score
	// computations keep a running per-(client, lookback) sum of the
	// location-INDEPENDENT reliability contributions and advance it by only the
	// blocks that entered/left the window since the last run, anchored by a
	// periodic full recompute. A drained block's client_reliability rows are
	// immutable (block finality + idempotent absolute-count drain) and
	// valid_client_count is block-local, so a block's per-client contribution is
	// deterministic; add-on-entry and subtract-on-exit therefore cancel exactly
	// (modulo float associativity, reset by the recompute). #1
	// (client_connection_reliability_score) and #3
	// (network_connection_reliability_window_score) are written from this table
	// joined to network_client_location_reliability at write time, so location
	// stays query-time (no semantic change vs the old full-window query).
	//
	// running per-client, location-independent sums; one row per (client, lookback)
	newSqlMigration(`
        CREATE TABLE client_reliability_running (
            client_id uuid NOT NULL,
            lookback_index int NOT NULL,
            network_id uuid NOT NULL,
            independent_sum double precision NOT NULL,
            reliability_sum double precision NOT NULL,

            PRIMARY KEY (client_id, lookback_index)
        )
    `),

	// per-lookback applied window bounds + recompute marker: the prior [min, max)
	// the rolling maintenance diffs against, and the block the last full recompute
	// anchored the sums at.
	newSqlMigration(`
        CREATE TABLE client_reliability_running_window (
            lookback_index int NOT NULL,
            min_block_number bigint NOT NULL,
            max_block_number bigint NOT NULL,
            last_recompute_block bigint NOT NULL,

            PRIMARY KEY (lookback_index)
        )
    `),

	// The payout planner (planPayments) re-picks sweeps whose payment was safely
	// canceled and has no Circle retry markers. Its canceled UNION arm drives
	// from the small canceled set joined to sweeps by payment_id; this partial
	// index over canceled rows makes finding those payment_ids an indexed scan
	// instead of a seq scan of account_payment. account_payment is large:
	// pre-create manually with CREATE INDEX CONCURRENTLY out of band; the IF NOT
	// EXISTS gate makes this migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS account_payment_canceled_payment_id
        ON account_payment (payment_id) WHERE canceled
    `),

	// Consecutive-error count for task reschedules, driving exponential backoff
	// (task.go). Without it every task error retried within RescheduleTimeout
	// (~2s) forever: 8k payment tasks stuck on an external 429 rate limit
	// produced ~65 error-reschedule updates/sec, churning pending_task to ~94%
	// dead tuples and degrading the poll query (observed at 39% of all db exec
	// time). The count resets naturally when the task completes (row moves to
	// finished_task and is deleted). pending_task is small, so the ADD COLUMN
	// with default is instant.
	newSqlMigration(`
        ALTER TABLE pending_task ADD COLUMN reschedule_error_count int NOT NULL DEFAULT 0
    `),

	// Deliberate, targeted re-add of eager autovacuum for pending_task only,
	// after the 2026-07-13 blanket backout of per-table autovacuum tuning
	// (v494-502). pending_task is a small (~13k live rows) queue table churned by
	// every task claim/reschedule; at default autovacuum it was measured at ~94%
	// dead tuples, which degraded the poll query (ORDER BY available_block ...
	// FOR UPDATE SKIP LOCKED) to 646ms mean = 39% of all db exec time. The
	// reschedule backoff reduces the churn, but the queue head still needs eager
	// vacuuming to keep the poll index clean. Same settings the table had before
	// the backout.
	newSqlMigration(`
        ALTER TABLE pending_task SET (
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),

	// Deliberate, targeted re-add of the per-table autovacuum tuning for the
	// high-churn large tables, after the 2026-07-13 blanket backout (v494-502).
	// Evidence from prod 2026-07-14: transfer_contract sat at 67M dead tuples
	// (the paced reap drain's wake) with autovacuum idle, because the default
	// scale factor (0.2) does not trigger until 122M dead on a 612M-row table --
	// dead-tuple debt accumulates for days while every query on the table
	// degrades. The fixed 5M-dead thresholds below (the same settings the
	// tables had before the backout) trigger vacuum at a bounded absolute debt
	// regardless of table size. Settings are identical to the historical
	// migrations that were RESET.
	newSqlMigration(`
        ALTER TABLE contract_close SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_contract SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow_sweep SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE network_client_location_reliability SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0,
            autovacuum_vacuum_threshold = 5000000,
            autovacuum_vacuum_insert_scale_factor = 0,
            autovacuum_vacuum_insert_threshold = 10000000,
            autovacuum_analyze_scale_factor = 0,
            autovacuum_analyze_threshold = 1000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE network_client SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),
	newSqlMigration(`
        ALTER TABLE provide_key SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),
	newSqlMigration(`
        ALTER TABLE device SET (
            autovacuum_vacuum_cost_delay = 0,
            autovacuum_vacuum_scale_factor = 0.01,
            autovacuum_analyze_scale_factor = 0.02
        )
    `),

	// Pace the giant-table vacuums. The fixed 5M thresholds above (restored
	// 2026-07-14) combined with cost_delay = 0 re-created the debt-clearing
	// behavior, but during the reap-drain era the cascade giants re-qualify
	// every couple of hours, and three concurrent full-speed vacuums of
	// multi-hundred-GB tables evict the buffer cache under live traffic
	// (observed: 130+ backends in BufferMapping LWLock waits). Two changes:
	// (1) the pure cascade victims (contract_close, transfer_escrow,
	// transfer_escrow_sweep) tolerate far more dead space than the
	// query-critical transfer_contract, so their trigger rises to 25M dead
	// (<1% of table) / 50M inserts; (2) all four giants get the standard
	// autovacuum cost_delay = 2ms pacing (~80MB/s) instead of unthrottled.
	// Small hot tables (pending_task, network_client, ...) keep delay 0.
	newSqlMigration(`
        ALTER TABLE contract_close SET (
            autovacuum_vacuum_cost_delay = 2,
            autovacuum_vacuum_threshold = 25000000,
            autovacuum_vacuum_insert_threshold = 50000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow SET (
            autovacuum_vacuum_cost_delay = 2,
            autovacuum_vacuum_threshold = 25000000,
            autovacuum_vacuum_insert_threshold = 50000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_escrow_sweep SET (
            autovacuum_vacuum_cost_delay = 2,
            autovacuum_vacuum_threshold = 25000000,
            autovacuum_vacuum_insert_threshold = 50000000
        )
    `),
	newSqlMigration(`
        ALTER TABLE transfer_contract SET (
            autovacuum_vacuum_cost_delay = 2
        )
    `),

	// Dedicated pair-lookup index for the contract-creation hot path (the
	// "existing open contract for this (source, destination) pair" check, ~68
	// calls/sec): equality on the pair + ORDER BY create_time LIMIT 1 walks this
	// index natively and stops at the first live entry. The previous plan went
	// through the wider open_source_id index without create_time (sort over all
	// matches), which degraded ~5x under heavy close churn as dead entries
	// accumulated between vacuum index-cleanup cycles (observed 115ms -> 597ms =
	// 76% of all db time). The partial predicate keeps the index tiny (only
	// open, non-companion contracts). transfer_contract is large: PRE-CREATE
	// MANUALLY with CREATE INDEX CONCURRENTLY out of band — a plain build here
	// takes a SHARE lock that blocks all contract writes for the scan; the
	// IF NOT EXISTS gate makes this migration a no-op once pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_pair_open_create_time
        ON transfer_contract (source_id, destination_id, create_time)
        WHERE open AND companion_contract_id IS NULL
    `),

	// Drop the never-read handler_id index from the hottest insert path.
	// Verified on prod 2026-07-15: 349 MB, idx_scan = 0 (lifetime), while
	// network_client_connection sustains hundreds of inserts/sec that each
	// maintain it. Its intended consumer (the handler-crash cleanup in
	// network_client_model.go, which deletes by handler_id via a temp-table
	// join) planned a seq scan of this <= few-million-row table anyway, so the
	// drop changes no read plan. Pre-drop manually with
	// DROP INDEX CONCURRENTLY out of band (a plain drop takes a brief ACCESS
	// EXCLUSIVE on the table and must queue behind in-flight queries); the
	// IF EXISTS gate makes this migration a no-op once pre-dropped.
	newSqlMigration(`
        DROP INDEX IF EXISTS network_client_connection_handler_id
    `),

	// The open-contract lookups for a client (`WHERE open AND (source_id = $1
	// OR destination_id = $1)`, the per-client contract-sync path at ~6 calls/s)
	// have no open-leading destination index on prod: the destination arm
	// bitmap-scans `transfer_contract_destination_id_close_time` with only
	// destination_id in the index condition, reading the client's ENTIRE
	// contract history (whales: millions of entries) and filtering `open` at
	// the heap -- measured 72ms mean for ~1.5 rows returned. This partial index
	// contains only open contracts, so the arm becomes a direct seek.
	// transfer_contract is large: pre-create manually with CREATE INDEX
	// CONCURRENTLY out of band; the IF NOT EXISTS gate makes this migration a
	// no-op once pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS transfer_contract_open_destination_partial
        ON transfer_contract (destination_id) WHERE open
    `),

	// seedphrase auth
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS network_user_auth_seedphrase (
            user_id             uuid NOT NULL PRIMARY KEY,
            seedphrase_lookup   bytea NOT NULL,
            seedphrase_hash     bytea NOT NULL,
            seedphrase_salt     bytea NOT NULL,
            create_time         timestamp NOT NULL DEFAULT now()
        )
    `),
	newSqlMigration(`
        CREATE UNIQUE INDEX IF NOT EXISTS network_user_auth_seedphrase_lookup
            ON network_user_auth_seedphrase (seedphrase_lookup)
    `),

	// network name reclaim (1-day cooldown)
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS network_name_reclaim (
            old_name         varchar(256) NOT NULL PRIMARY KEY,
            cool_down_until  timestamp NOT NULL
        )
    `),

	// network create rate limit (5 per IP per day)
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS network_create_attempt (
            network_create_attempt_id uuid NOT NULL PRIMARY KEY,
            client_address_hash       bytea NOT NULL,
            create_time               timestamp NOT NULL DEFAULT now()
        )
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_create_attempt_hash_time
            ON network_create_attempt (client_address_hash, create_time)
    `),

	// Index for bulk client deactivation via `client_id = ANY($1) AND network_id = $2`.
	// Both the synchronous batch path (RemoveNetworkClientsBatch, ≤10k ids) and the
	// background task path (RemoveNetworkClientsTask, 200k ids per invocation) use
	// this predicate. Without this index the query planner must scan for each batch;
	// at 200k IDs across 20 batches that can cause long lock times on large tables.
	// On the large existing network_client table this must be built manually with
	// CREATE INDEX CONCURRENTLY out of band — the IF NOT EXISTS gate makes this
	// migration a no-op once it is pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_network_id_client_id
        ON network_client (network_id, client_id)
    `),

	// Defuse the 2026-07-17 planner-stats landmine (monitor/SIGNALS.md 2.3/5.8): at
	// steady state only ~10-50k of 530M rows have open=true (~6e-5), so the
	// default ANALYZE sample (300 x 100 = 30k rows) can miss every one.
	// pg_stats then records n_distinct=1 / MCV {f}@1.0, the planner estimates
	// `open = true` as ~0 rows, and the pair lookups flip to walking the whole
	// open=true range of an unrelated index (O(open-set) per call) — latent at
	// 30k open, a 96-core CPU wall at 700k (observed 7-18s/call). Target 10000
	// samples 300 x 10000 = 3M rows: even at 5k open the expected sample hits
	// ~28 (P(miss) ~ 1e-12), so both values stay in the MCV list and the pair
	// indexes keep winning. Trade-off: each ANALYZE of this table now reads
	// ~3M pages instead of 30k — still concurrent (SHARE UPDATE EXCLUSIVE,
	// cost-throttled for autoanalyze), just slower. Takes effect at the next
	// ANALYZE (nightly pass or the 1M-mod reloption threshold). The ALTER is
	// an instant catalog update and idempotent: APPLY MANUALLY on prod ahead
	// of the next nightly analyze (each analyze at the default target has a
	// meaningful chance of re-arming the mine) — re-running it here is then a
	// no-op-equivalent.
	newSqlMigration(`
        ALTER TABLE transfer_contract ALTER COLUMN open SET STATISTICS 10000
    `),

	// drain-excused reconnects (CONNECTDRAIN2.md §3.1): a reconnect caused by
	// a server drain / migrate is recorded here instead of
	// `connection_new_count`, so it never enters `client_reliability_valid`
	// and cannot invalidate the block — non-invalidating by construction, no
	// change to the validity function. Metadata-only ALTER (default, no
	// rewrite).
	newSqlMigration(`
        ALTER TABLE client_reliability ADD COLUMN connection_excused_new_count bigint NOT NULL DEFAULT 0
    `),

	// block users marker (model/network_stats_model.go
	// `StampTopLevelClientContractTime`): the last time a transfer contract
	// was created with this top-level client — or one of its child clients —
	// as the paying side. The public block_users stat counts this marker, so
	// "user" means contract-creating usage: auth/connect events fire only at
	// session setup, so they miss a client in continuous use across a block
	// rollover and count connected-but-idle clients that transfer nothing.
	// Stamps are throttled to once per `clientAuthTimeRefreshMinInterval`
	// per identity. Metadata-only ALTER (nullable, no default): no rewrite.
	newSqlMigration(`
        ALTER TABLE network_client ADD COLUMN contract_time timestamp NULL
    `),

	// serves `CountTopLevelClientsWithContractSince`: the predicate matches
	// the count query exactly ($1 <= contract_time implies IS NOT NULL) so
	// the scan is a bounded ordered range. network_client is hot: pre-create
	// manually with CREATE INDEX CONCURRENTLY out of band; the IF NOT EXISTS
	// gate makes this migration a no-op once pre-created.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_client_top_level_contract_time
        ON network_client (contract_time) WHERE (active = true AND source_client_id IS NULL AND contract_time IS NOT NULL)
    `),

	// oauth 2.1 / openid connect authorization server (IDP.md).
	//
	// A registered client. `client_id` is a client id metadata document url
	// (an https url, the preferred mechanism) for cimd clients, and an opaque
	// generated id for dynamic registration and pre-registered clients.
	// cimd clients are cached rows refreshed from their document; the
	// `metadata_expire_time` is when the cached copy goes stale.
	newSqlMigration(`
        CREATE TABLE oauth_client (
            client_id varchar(1024) NOT NULL,
            client_type varchar(16) NOT NULL,
            client_name varchar(256) NULL,
            client_uri varchar(1024) NULL,
            logo_uri varchar(1024) NULL,
            application_type varchar(16) NOT NULL DEFAULT 'web',
            redirect_uris_json text NOT NULL,
            scope varchar(1024) NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            update_time timestamp NOT NULL DEFAULT now(),
            metadata_expire_time timestamp NULL,

            PRIMARY KEY (client_id)
        )
    `),

	// Single use authorization codes. Every value the token exchange must
	// check back against is bound here at mint time: the pkce challenge, the
	// redirect uri, the resource (rfc 8707), the granted scope, and the user
	// and network the consent was for. `redeem_time` makes the single use
	// rule enforceable -- a second redemption is detectable rather than
	// silently allowed, which per oauth 2.1 means the code was leaked.
	newSqlMigration(`
        CREATE TABLE oauth_authorization_code (
            code_hash bytea NOT NULL,
            client_id varchar(1024) NOT NULL,
            user_id uuid NOT NULL,
            network_id uuid NOT NULL,
            redirect_uri varchar(1024) NOT NULL,
            code_challenge varchar(128) NOT NULL,
            code_challenge_method varchar(8) NOT NULL,
            resource varchar(1024) NOT NULL,
            scope varchar(1024) NOT NULL,
            nonce varchar(256) NULL,
            principal varchar(256) NULL,
            roles_json text NULL,
            auth_time timestamp NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            expire_time timestamp NOT NULL,
            redeem_time timestamp NULL,

            PRIMARY KEY (code_hash)
        )
    `),

	// the reaper sweeps expired codes; redeemed codes are kept until expiry so
	// a replay is still detectable rather than looking like an unknown code
	newSqlMigration(`
        CREATE INDEX oauth_authorization_code_expire_time
        ON oauth_authorization_code (expire_time)
    `),

	// Opaque refresh tokens, stored hashed: the raw value exists only in the
	// response to the client. `family_id` ties a rotation chain together --
	// each use issues a new token in the same family and retires the old one.
	// Presenting a retired token is treated as theft and revokes the whole
	// family, which is why retired rows are kept until they expire instead of
	// being deleted.
	newSqlMigration(`
        CREATE TABLE oauth_refresh_token (
            token_hash bytea NOT NULL,
            family_id uuid NOT NULL,
            client_id varchar(1024) NOT NULL,
            user_id uuid NOT NULL,
            network_id uuid NOT NULL,
            resource varchar(1024) NOT NULL,
            scope varchar(1024) NOT NULL,
            principal varchar(256) NULL,
            roles_json text NULL,
            auth_time timestamp NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            expire_time timestamp NOT NULL,
            rotate_time timestamp NULL,
            revoke_time timestamp NULL,

            PRIMARY KEY (token_hash)
        )
    `),

	// revoking a family on reuse detection, and listing a user's grants
	newSqlMigration(`
        CREATE INDEX oauth_refresh_token_family_id
        ON oauth_refresh_token (family_id)
    `),

	newSqlMigration(`
        CREATE INDEX oauth_refresh_token_user_id_client_id
        ON oauth_refresh_token (user_id, client_id)
    `),

	newSqlMigration(`
        CREATE INDEX oauth_refresh_token_expire_time
        ON oauth_refresh_token (expire_time)
    `),

	// Remembered consent, so re-authorizing for scopes the user already
	// approved does not re-prompt. A request for any scope outside
	// `scope` prompts again; approving replaces the row with the union.
	newSqlMigration(`
        CREATE TABLE oauth_consent (
            user_id uuid NOT NULL,
            client_id varchar(1024) NOT NULL,
            network_id uuid NOT NULL,
            scope varchar(1024) NOT NULL,
            create_time timestamp NOT NULL DEFAULT now(),
            update_time timestamp NOT NULL DEFAULT now(),

            PRIMARY KEY (user_id, client_id)
        )
    `),

	// account-based (not IP-based) daily rate limits on sensitive account
	// actions: add/remove auth method, change/claim network name, and
	// generate/regenerate seedphrase. One shared table, keyed by (user_id,
	// action), so each action gets its own independent daily counter.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS network_user_action_attempt (
            network_user_action_attempt_id uuid NOT NULL PRIMARY KEY,
            user_id                        uuid NOT NULL,
            action                         varchar(64) NOT NULL,
            create_time                    timestamp NOT NULL DEFAULT now()
        )
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS network_user_action_attempt_user_action_time
            ON network_user_action_attempt (user_id, action, create_time)
    `),

	// a single, deployment-wide ledger for the bulk client removal API
	// (RemoveNetworkClients): each admitted request records how many client
	// ids it covered, and CheckAndRecordBulkClientRemovalQuota sums this
	// column over the trailing hour to enforce MaxBulkClientRemovalsPerHour.
	// network_id is stored for observability only -- the limit itself is
	// global, not scoped per network.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS bulk_client_removal_quota (
            bulk_client_removal_quota_id uuid NOT NULL PRIMARY KEY,
            network_id                   uuid NOT NULL,
            client_count                 int NOT NULL,
            create_time                  timestamp NOT NULL DEFAULT now()
        )
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS bulk_client_removal_quota_create_time
            ON bulk_client_removal_quota (create_time)
    `),

	// bulk_client_removal_quota moves from a rolling trailing-hour window to
	// fixed, non-overlapping hourly buckets (UTC): ReserveBulkClientRemovalSlot
	// reserves a row against a specific bucket_start (the current hour, or a
	// future one if the current hour is full), instead of every row implicitly
	// counting against whatever "now" happens to be when queried. create_time
	// remains as an audit field (when the reservation was made), separate from
	// bucket_start (which hour it counts toward). No rows exist yet in
	// practice, so the NOT NULL default here is never relied on for real data.
	newSqlMigration(`
        ALTER TABLE bulk_client_removal_quota
            ADD COLUMN IF NOT EXISTS bucket_start timestamp NOT NULL DEFAULT now()
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS bulk_client_removal_quota_bucket_start
            ON bulk_client_removal_quota (bucket_start)
    `),

	// city point coordinates from the ip mmdb, written by `CreateLocation`.
	// NULL means unknown (rows created before this column existed, or created
	// without coordinates); `FindProviders2` omits city_coordinates for those.
	newSqlMigration(`
        ALTER TABLE location
            ADD COLUMN latitude double precision NULL,
            ADD COLUMN longitude double precision NULL
    `),

	// Account-wide JWT revocation watermark. Password resets advance this
	// timestamp; API/connect reject credentials created before it.
	newSqlMigration(`
		ALTER TABLE network_user
			ADD COLUMN credential_change_time timestamp NOT NULL DEFAULT 'epoch'
	`),

	// App Store notification UUIDs and entitlement-bearing transactions are
	// separate ledgers: several notification types can legitimately reference
	// one transaction, while each transaction may grant entitlement only once.
	newSqlMigration(`
		CREATE TABLE apple_notification (
			notification_uuid uuid NOT NULL PRIMARY KEY,
			notification_type varchar(64) NOT NULL,
			subtype varchar(64) NOT NULL,
			signed_date timestamp NOT NULL,
			process_time timestamp NOT NULL DEFAULT now()
		)
	`),
	newSqlMigration(`
		CREATE TABLE apple_subscription_transaction (
			transaction_id varchar(128) NOT NULL PRIMARY KEY,
			notification_uuid uuid NOT NULL UNIQUE,
			network_id uuid NOT NULL,
			product_id varchar(128) NOT NULL,
			process_time timestamp NOT NULL DEFAULT now()
		)
	`),

	// The 2024 client_address_hash migration (network_client_connection,
	// user_auth_attempt) missed the task tables and the network-create audit
	// blob, all of which persisted the raw ip:port past the request:
	// pending_task for the life of the task, finished_task for 24h, and
	// audit_network_event.event_details permanently (no reaper). Store the
	// peppered hash + port instead (server.ClientIpHash), matching the 2024
	// columns. client_address keeps its NOT NULL shape with a '' default so
	// old binaries keep working during a rolling deploy; new code writes ''.
	// Once no pre-hash binaries remain, a follow-up migration can DROP
	// client_address from both tables, mirroring user_auth_attempt.
	newSqlMigration(`
		ALTER TABLE pending_task
			ADD COLUMN client_address_hash BYTEA NULL,
			ADD COLUMN client_address_port int NOT NULL DEFAULT 0,
			ALTER COLUMN client_address SET DEFAULT ''
	`),
	newSqlMigration(`
		ALTER TABLE finished_task
			ADD COLUMN client_address_hash BYTEA NULL,
			ADD COLUMN client_address_port int NOT NULL DEFAULT 0,
			ALTER COLUMN client_address SET DEFAULT ''
	`),
	// rewrite the raw addresses already persisted by the three call sites
	newCodeMigration("20260807_scrub_task_and_audit_client_addresses", migration_20260807_ScrubTaskAndAuditClientAddresses),

	// Ledger of Stripe invoices that have already been credited, mirroring the
	// apple_subscription_transaction shape: the insert (ON CONFLICT DO NOTHING)
	// gates the credit inside the same tx, so an at-least-once invoice.paid
	// delivery credits exactly once. Stripe was the only store path with no
	// such gate.
	newSqlMigration(`
		CREATE TABLE stripe_invoice (
			invoice_id varchar(128) NOT NULL PRIMARY KEY,
			network_id uuid NOT NULL,
			process_time timestamp NOT NULL DEFAULT now()
		)
	`),

	// On-chain Solana payments the Helius webhook could not fulfil: no open
	// intent matched (late or unknown reference) or the amount was under the
	// quote. The money moved and Helius was acked 200 (it never re-examines a
	// delivered tx), so without a row the only record was a log line. Each row
	// carries enough to repair by hand: the tx signature, the amount received,
	// the quote it was checked against when one matched, and the account keys
	// the reference was searched among when none did.
	newSqlMigration(`
		CREATE TABLE solana_unfulfilled_payment (
			tx_signature varchar(128) NOT NULL PRIMARY KEY,
			reason varchar(32) NOT NULL,
			token_amount_usd double precision NOT NULL,
			expected_amount_usd double precision NULL,
			payment_reference varchar(256) NULL,
			network_id uuid NULL,
			reference_candidates text NULL,
			transaction_time timestamp NULL,
			record_time timestamp NOT NULL DEFAULT now()
		)
	`),

	// subscription_renewal was keyed by (network_id, subscription_type,
	// end_time, start_time): a second market landing the IDENTICAL window
	// upserted onto the first market's row, overwriting (not summing) revenue
	// and keeping the first market/transaction_id -- so the second market was
	// invisible to GetActiveSubscriptionRenewalMarkets (no cancel path) and
	// uncancellable through UnsubscribeStripe. Include market in the key so
	// each store keeps its own row. Existing rows are kept: the new key is a
	// superset of the old, so no existing rows can collide, and NULL markets
	// (rows predating the column) are normalized to '' first.
	newSqlMigration(`
		UPDATE subscription_renewal SET market = '' WHERE market IS NULL;
		ALTER TABLE subscription_renewal ALTER COLUMN market SET DEFAULT '';
		ALTER TABLE subscription_renewal ALTER COLUMN market SET NOT NULL;
		ALTER TABLE subscription_renewal DROP CONSTRAINT subscription_renewal_pkey;
		ALTER TABLE subscription_renewal ADD PRIMARY KEY (network_id, subscription_type, end_time, start_time, market)
	`),

	// Audit trail for the hourly payment reconciliation task (UPGRADE.md §8).
	// Every repair the reconciler makes -- a credit for a lost webhook, an
	// entitlement ended because the store says it is already over, or an exact
	// provider-confirmed Pro-metadata restoration -- is a row here, with the
	// store evidence id it acted on. Operator visibility is the point: a spike
	// in repair counts IS the alarm that webhooks are broken. A
	// run that repairs nothing writes only a heartbeat row (store = 'all'),
	// and a store skipped for missing credentials writes a skipped_store row.
	// action: credited | ended | entitlement_repaired | skipped_store |
	// heartbeat | error.
	newSqlMigration(`
		CREATE TABLE payment_reconciliation_event (
			event_id uuid NOT NULL PRIMARY KEY,
			run_id uuid NOT NULL,
			store varchar(32) NOT NULL,
			network_id uuid NULL,
			action varchar(32) NOT NULL,
			evidence varchar(256) NULL,
			details text NULL,
			event_time timestamp NOT NULL DEFAULT now()
		)
	`),
	newSqlMigration(`
		CREATE INDEX payment_reconciliation_event_run_id ON payment_reconciliation_event (run_id)
	`),
	newSqlMigration(`
		CREATE INDEX payment_reconciliation_event_store_action_event_time
			ON payment_reconciliation_event (store, action, event_time)
	`),

	// Per-store incremental watermark for the reconciler's store-side listings
	// (e.g. Stripe invoices created since the last successful run). A sibling
	// of the event table rather than a row-kind inside it: the watermark is
	// one mutable upsert-in-place value per store, while events are an
	// append-only audit trail -- mixing them would make "the watermark" a
	// MAX() over audit rows that must then never be pruned.
	newSqlMigration(`
		CREATE TABLE payment_reconciliation_watermark (
			store varchar(32) NOT NULL PRIMARY KEY,
			watermark_time timestamp NOT NULL,
			update_time timestamp NOT NULL DEFAULT now()
		)
	`),

	// Dry-run audit support for manual reconciliation runs (bringyourctl
	// payments reconcile --dry-run). A dry run records would_credit /
	// would_end / would_repair_entitlement events -- the same evidence and
	// details the real repair would carry -- plus its own heartbeat/error rows,
	// all tagged dry_run = true.
	// The default false keeps every existing query correct: operator queries
	// over real repairs, heartbeats, and errors exclude dry runs without
	// changing.
	newSqlMigration(`
		ALTER TABLE payment_reconciliation_event
			ADD COLUMN dry_run bool NOT NULL DEFAULT false
	`),

	// Last emitted provider audit state per device, maintained by
	// SweepProviderAuditEvents (model/audit_provider_sweep_model.go). The sweep
	// diffs the live provider set (public provide key + connected connection)
	// against this table and appends real online/offline transitions to
	// audit_provider_event -- the feed ComputeStats90 aggregates. Kept separate
	// from the append-only event table so the sweep reads one small
	// current-state row per device instead of a per-device latest-event scan.
	newSqlMigration(`
		CREATE TABLE audit_provider_state (
			device_id uuid NOT NULL,
			network_id uuid NOT NULL,
			online bool NOT NULL,
			superspeed bool NOT NULL,
			country_name varchar(128) NOT NULL,
			region_name varchar(128) NOT NULL,
			city_name varchar(128) NOT NULL,
			event_time timestamp NOT NULL,

			PRIMARY KEY (device_id)
		)
	`),

	// Last emitted device audit state per client, maintained by
	// SweepDeviceAuditEvents -- the audit_provider_state analog for the
	// devices series (device connected-per-day; every connected client, not
	// just providers).
	newSqlMigration(`
		CREATE TABLE audit_device_state (
			device_id uuid NOT NULL,
			network_id uuid NOT NULL,
			online bool NOT NULL,
			event_time timestamp NOT NULL,

			PRIMARY KEY (device_id)
		)
	`),

	// Real-time Stripe refund/dispute clawback (UPGRADE.md §2 S7).
	// stripe_refund is the idempotency ledger: a refund is delivered via BOTH
	// charge.refunded and refund.created, so the clawback is keyed on the
	// refund (or dispute) id and the insert gates the clawback inside the
	// same tx -- the stripe_invoice shape, pointed the other way. network_id
	// and action record the outcome for the operator (also mirrored into
	// payment_reconciliation_event).
	newSqlMigration(`
		CREATE TABLE stripe_refund (
			refund_id varchar(128) NOT NULL PRIMARY KEY,
			charge_id varchar(128) NOT NULL,
			network_id uuid NULL,
			action varchar(32) NULL,
			process_time timestamp NOT NULL DEFAULT now()
		)
	`),

	// A refunded-but-unredeemed balance code is VOIDED by stamping
	// cancel_time: the redeem and check paths exclude cancelled codes, so a
	// code whose charge was refunded can never be redeemed afterwards. NULL =
	// live, matching the redeem_balance_id convention on the same table.
	newSqlMigration(`
		ALTER TABLE transfer_balance_code ADD COLUMN cancel_time timestamp NULL
	`),

	// provider egress locations: locations learned by an operator-run prober
	// that routes geolocation lookups through a provider's own egress rather
	// than trusting a lookup on the provider's control-connection ip, since
	// the egress is where user traffic actually exits and can differ from
	// where the provider's control connection originates (e.g. behind a VPN
	// or hosting network). Keyed by client_id, one row per provider, upserted
	// by the operator's prober. location_id is the canonical country (or
	// city, when the probe was city-confident) location row. observed_at is
	// when the probe ran, and is what freshness is judged against.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS provider_egress_location (
            client_id      uuid NOT NULL PRIMARY KEY,
            location_id    uuid NOT NULL,
            country_code   varchar(2) NOT NULL,
            asn            bigint NOT NULL DEFAULT 0,
            org            varchar(256) NOT NULL DEFAULT '',
            hosting        bool NOT NULL DEFAULT false,
            proxy          bool NOT NULL DEFAULT false,
            mobile         bool NOT NULL DEFAULT false,
            city_confident bool NOT NULL DEFAULT false,
            observed_at    timestamp NOT NULL,
            update_time    timestamp NOT NULL
        )
    `),
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS provider_egress_location_observed_at
            ON provider_egress_location (observed_at)
    `),

	// provider egress probe attempts: when the prober last *tried* a provider,
	// successful or not, and how the try failed.
	//
	// This cannot live on provider_egress_location, because the case it exists
	// to handle is precisely a provider that has no row there. A provider that
	// connects, holds a Public provide key and fails every probe (firewalled
	// egress, dead upstream) never gets an egress row, so its observed_at stays
	// NULL, so it sorts to the head of the due queue forever. Enough of them and
	// every batch the prober asks for is the same set of permanently-dead
	// providers, and no healthy provider's location is ever refreshed -- while
	// the endpoint keeps returning a full, plausible-looking batch.
	// GetProviderEgressLocationDue defers on a recent attempt as well as a fresh
	// success, which needs somewhere to record the attempt.
	//
	// Pulled forward from the larger provider-verdict model (probe_attempt_at
	// / probe_failure) because the due schedule cannot function without it.
	// Deliberately only the two columns the schedule reads, not the rest of
	// that model.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS provider_egress_probe_attempt (
            client_id     uuid NOT NULL PRIMARY KEY,
            attempt_at    timestamp NOT NULL,
            probe_failure varchar(64) NOT NULL DEFAULT '',
            update_time   timestamp NOT NULL
        )
    `),

	// serves the sweep in RemoveExpiredProviderEgressProbeAttempts. The due
	// query reaches this table by primary key through the left join, so it
	// needs no index of its own.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS provider_egress_probe_attempt_attempt_at
            ON provider_egress_probe_attempt (attempt_at)
    `),

	// serves the stale-but-probed pass of GetProviderEgressLocationDue, which
	// drives from provider_egress_location with `observed_at < $n ORDER BY
	// observed_at, client_id LIMIT $m`. With client_id in the index the
	// predicate and the whole ORDER BY -- tie-break included -- are one ordered
	// index scan that stops when the batch is full: no sort, and no heap visit
	// to resolve the tie. The pre-existing (observed_at) index alone leaves the
	// client_id tie-break to a sort.
	//
	// The other pass (never-probed) needs no new index: it is an anti-join over
	// network_client_location_reliability ordered by client_id, which the
	// existing (valid, connected, client_id) index already serves as an ordered
	// scan, and both anti-joins plus the provide_key EXISTS are primary-key
	// probes.
	//
	// This supersedes provider_egress_location_observed_at, which is now a
	// prefix of it -- including for the RemoveExpiredProviderEgressLocations
	// sweep. The redundant index is left in place deliberately: dropping it is a
	// separate decision with its own (small) risk, and this migration is meant
	// to be purely additive.
	//
	// Appended, never inserted: migrations here apply by slice index, so
	// editing or reordering an already-applied entry corrupts live databases.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS provider_egress_location_observed_at_client_id
            ON provider_egress_location (observed_at, client_id)
    `),

	// The recorded judgement for a probed egress location: `verdict` is
	// verified/unverified/suspect, `verdict_reason` the short failure class that
	// produced it (see probeverdict), and `assurance` how the probe reached the
	// provider (`direct` until multi-hop lands in P3).
	//
	// All three are additive with safe defaults, so every existing row reads as
	// an unjudged direct probe and every existing reader of
	// provider_egress_location is unaffected. Nothing writes a non-default
	// verdict until the ingest path computes one.
	//
	// Appended, never inserted: migrations here apply by slice index
	// (`for i := DbVersion(ctx); i < upTo; i++`), so editing or reordering an
	// already-applied entry corrupts live databases. IF NOT EXISTS on every
	// statement makes a re-run -- or a duplicated merge resolution -- a no-op.
	newSqlMigration(`
        ALTER TABLE provider_egress_location
            ADD COLUMN IF NOT EXISTS verdict varchar(16) NOT NULL DEFAULT 'unverified',
            ADD COLUMN IF NOT EXISTS verdict_reason varchar(64) NOT NULL DEFAULT '',
            ADD COLUMN IF NOT EXISTS assurance varchar(16) NOT NULL DEFAULT 'direct'
    `),

	// One measured throughput figure per provider, from either source (passive
	// aggregation of settled bytes, or an active sampled download) -- consumers
	// read one number and the `source` column says which produced it.
	//
	// client_id is the primary key, so a new measurement overwrites the old one
	// (mirrors provider_egress_location's own shape). This is a ranking input,
	// not a history: keeping every sample would grow without bound for a value
	// only ever read as "the current figure".
	//
	// SUPERSEDED: a later migration in this file re-keys the table on
	// (client_id, source) so each source keeps its own current figure. The
	// statement below is left exactly as applied -- see that migration for why.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS provider_bandwidth (
            client_id          uuid NOT NULL PRIMARY KEY,
            bytes_per_second   double precision NOT NULL,
            source             varchar(16) NOT NULL,
            sample_byte_count  bigint NOT NULL,
            window_start       timestamp NOT NULL,
            window_end         timestamp NOT NULL,
            update_time        timestamp NOT NULL
        )
    `),

	// serves staleness sweeps and "who needs a fresh measurement" scans, which
	// range on window_end. Lookups of a single provider's figure go through the
	// primary key and need no index of their own.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS provider_bandwidth_window_end
            ON provider_bandwidth (window_end)
    `),

	// The deployment-wide byte budget for active bandwidth probing: one row per
	// admitted reservation, counting against a fixed hourly bucket. See
	// ReserveProviderBandwidthSlot for why active probe bytes need a spend
	// limit at all -- they are real, paid contract traffic on any deployment
	// where payouts are planned, regardless of the balance code used.
	//
	// byte_count is bigint, not int: a single bucket's budget is measured in
	// hundreds of megabytes, so an int would overflow well inside the range
	// this ledger has to sum over a day. client_id is stored for observability
	// only -- the limit itself is global, not scoped per provider, so nothing
	// reads this column to make an admission decision.
	//
	// Appended, never inserted: migrations here apply by slice index
	// (`for i := DbVersion(ctx); i < upTo; i++`), so editing or reordering an
	// already-applied entry corrupts live databases. IF NOT EXISTS on every
	// statement makes a re-run -- or a duplicated merge resolution -- a no-op.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS provider_bandwidth_quota (
            provider_bandwidth_quota_id uuid NOT NULL PRIMARY KEY,
            client_id                   uuid NOT NULL,
            byte_count                  bigint NOT NULL,
            bucket_start                timestamp NOT NULL,
            create_time                 timestamp NOT NULL
        )
    `),

	// every read of this table is a range over the lookahead window
	// (`$1 <= bucket_start AND bucket_start < $2`), and the reaper deletes by
	// the same column, so bucket_start is the only index it needs.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS provider_bandwidth_quota_bucket_start
            ON provider_bandwidth_quota (bucket_start)
    `),

	// Re-key provider_bandwidth on (client_id, source).
	//
	// The active probe measures two independent targets per provider -- the
	// operator's own download endpoint and a public CDN -- and the two figures
	// are the point: a provider that prioritises one path and not the other is
	// invisible in a single number and obvious in a pair. Keyed on client_id
	// alone the two overwrite each other on every pass, so only one target can
	// be stored at all. Averaging them into the one row would lose the same
	// signal more quietly.
	//
	// The source becomes part of the key rather than each target getting its
	// own columns, because a further target then needs no migration at all:
	// 'passive', 'active-operator' and 'active-cdn' are three rows in the same
	// shape, and a fourth would be a fourth row.
	//
	// No backfill: provider_bandwidth is empty on every deployment (nothing has
	// written to it yet -- the active prober is the first writer and ships with
	// this change), so re-keying cannot orphan or collide with an existing row.
	//
	// Appended, never inserted: migrations apply by slice index
	// (`for i := DbVersion(ctx); i < upTo; i++`), so editing or reordering an
	// already-applied entry corrupts live databases. DROP CONSTRAINT IF EXISTS
	// paired with the ADD makes the whole statement idempotent -- a re-run
	// drops whatever primary key is present and re-adds this one.
	newSqlMigration(`
        ALTER TABLE provider_bandwidth
            DROP CONSTRAINT IF EXISTS provider_bandwidth_pkey,
            ADD CONSTRAINT provider_bandwidth_pkey PRIMARY KEY (client_id, source)
    `),

	// The latest egress-health run per provider: does this provider actually
	// carry traffic to the real internet, across several independent classes
	// of destination. The prober has computed this every pass since P2 and
	// only ever logged it, so the signal rolls off with the container logs.
	//
	// Keyed on client_id alone, so a run replaces the previous one -- the
	// current picture per provider, not a history, exactly as
	// provider_egress_location behaves. Trending, if it is ever wanted,
	// belongs in a separate partitioned append table rather than a second key
	// column here.
	//
	// class_results is jsonb rather than a column per class because the class
	// set is the prober's, not the schema's: adding a destination class must
	// not need a migration, and the per-class tally is read as a diagnostic
	// document ("dns=4/4 cdn=0/5 site=12/12" separates a datacenter-refusal
	// from a blackhole) rather than filtered or aggregated on in sql.
	//
	// reputation_ok/reputation_total and reputation_failed_names are stored
	// SEPARATELY from ok_count/total_count and must never be folded into them.
	// The reputation class measures whether big vendors treat the exit ip as a
	// datacenter address; nearly every honest hosted provider fails most of it
	// because it IS hosted. Summing it into the health figure would score a
	// provider that carried every byte it was asked for as partly broken. The
	// ingest endpoint rejects a 'reputation' key inside class_results for the
	// same reason.
	//
	// Appended, never inserted: migrations here apply by slice index
	// (`for i := DbVersion(ctx); i < upTo; i++`), so editing or reordering an
	// already-applied entry corrupts live databases. IF NOT EXISTS makes a
	// re-run -- or a duplicated merge resolution -- a no-op.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS provider_egress_health (
            client_id               uuid NOT NULL,
            measured_at             timestamp NOT NULL,
            ok_count                int NOT NULL,
            total_count             int NOT NULL,
            class_results           jsonb NOT NULL,
            reputation_ok           int NOT NULL,
            reputation_total        int NOT NULL,
            failed_names            text NOT NULL DEFAULT '',
            reputation_failed_names text NOT NULL DEFAULT '',

            PRIMARY KEY (client_id)
        )
    `),

	// Blackhole verdicts reported by real clients: one row per report, per
	// provider, per reporting network. A client that removes a provider for
	// carrying nothing (see connect's detectBlackhole) says so here.
	//
	// APPEND-ONLY ON PURPOSE. A reporter may say anything as often as it likes;
	// the cap is on what a reporter can COUNT FOR -- at most one verdict per
	// reporter network per provider per aggregation window -- and it is applied
	// at read time, in ProviderClientVerdictQuorumMet, never on the write path.
	// Capping the writes instead would make the table lie about what was
	// actually reported, and would put a rate-limit decision in front of the
	// one signal that says a provider is dead.
	//
	// reporter_network_id comes from the authenticated session and never from
	// the request body. It is the entire basis of the quorum: distinct networks
	// are what a griefer has to buy, and a body-supplied reporter id would cost
	// nothing at all.
	//
	// A met quorum only REPRIORITISES the provider for probing -- it never
	// demotes, excludes, or touches filter sets, scores, PassesMinimums or
	// find-providers2. See ProviderClientVerdictQuorumMet for why the trigger
	// (client verdicts) and the punishment (the prober) are separated.
	//
	// syn_sent/syn_received are accepted and validated by the endpoint but
	// deliberately not columns here: aggregation keys on receive_ack_count
	// alone, and a column nothing reads is a column that drifts.
	//
	// Appended, never inserted: migrations here apply by slice index
	// (`for i := DbVersion(ctx); i < upTo; i++`), so editing or reordering an
	// already-applied entry corrupts live databases. IF NOT EXISTS makes a
	// re-run -- or a duplicated merge resolution -- a no-op.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS provider_client_verdict (
            provider_client_id  uuid NOT NULL,
            reporter_network_id uuid NOT NULL,
            reason              text NOT NULL,
            send_ack_count      bigint NOT NULL,
            send_ack_bytes      bigint NOT NULL,
            receive_ack_count   bigint NOT NULL,
            receive_ack_bytes   bigint NOT NULL,
            window_seconds      int NOT NULL,
            create_time         timestamp NOT NULL,

            PRIMARY KEY (provider_client_id, reporter_network_id, create_time)
        )
    `),

	// serves the window read (GetProviderClientVerdictsInWindow), which is
	// `provider_client_id = $1 AND $2 <= create_time ORDER BY create_time`.
	// The primary key's leading column alone would find the provider's rows and
	// then filter and sort every verdict ever written about it -- and this table
	// is append-only and unbounded per reporter, so that set only grows. With
	// create_time second the window is an ordered range scan that stops at the
	// scan limit.
	//
	// reporter_network_id is deliberately not in the index: the read does not
	// filter on it, and the one-verdict-per-reporter cap is applied in Go, not
	// by the database.
	newSqlMigration(`
        CREATE INDEX IF NOT EXISTS provider_client_verdict_provider_create_time
            ON provider_client_verdict (provider_client_id, create_time)
    `),

	// the certificate pins this server has OBSERVED for the geolocation source
	// hosts, by connecting to each host directly -- on the server's own
	// network, no provider in the path -- and validating the chain under full
	// WebPKI. See model.GeolocationSourcePin for why a direct, verified
	// observation is the only thing that may ever write this table: a pin
	// learned through a provider tunnel would let the provider under test teach
	// the server its own forged certificate.
	//
	// One row per host, upserted: this is the current observation, not a
	// history. A rotation is recorded in the refresh job's log line (old and
	// new values), which is what was missing when the hardcoded pins went stale
	// and silently took every source out of the consensus set.
	//
	// Both spki columns are NOT NULL and never written empty. An empty pin is
	// not "no constraint", it is a pin that matches nothing, so a half-observed
	// row would fail the prober closed for that host just as surely as a wrong
	// one. The observation job leaves the previous row untouched rather than
	// writing a partial one.
	//
	// No secondary index: the primary key on host serves both access paths --
	// the per-host upsert, and the unqualified read of every row (three rows,
	// one per source host).
	//
	// Appended, never inserted: migrations here apply by slice index
	// (`for i := DbVersion(ctx); i < upTo; i++`), so editing or reordering an
	// already-applied entry corrupts live databases. IF NOT EXISTS makes a
	// re-run -- or a duplicated merge resolution -- a no-op.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS geolocation_source_pin (
            host              text NOT NULL,
            leaf_spki         text NOT NULL,
            intermediate_spki text NOT NULL,
            observed_at       timestamp NOT NULL,

            PRIMARY KEY (host)
        )
    `),

	// Backfill every location row that was created with a blank
	// `location_name`, then forbid the state structurally.
	//
	// The rows come from `AddDefaultLocations`' location-group member path,
	// which built a `Location` with only a `CountryCode` and no `Country`;
	// `CreateLocation` wrote `location_name` straight from that empty field. In
	// the first beta snapshot that exposed the bug there were 161 country rows
	// and 2 region rows (`hk`, `sg`) -- 163 of 565. A deployment can keep
	// receiving old-writer traffic while this migration is pending, though, so
	// the repair must handle every ISO country and must not assume those rows are
	// the only ones present.
	//
	// The 249-entry mapping below is GENERATED from `model.ISOCountryName` --
	// the same table `CreateLocation` now resolves through -- by probing all 676
	// two-letter codes and emitting the ones it answers for. A migration cannot
	// call Go, and 249 hand-typed names is exactly how a wrong one gets in, so
	// the SQL is machine-derived from the Go table rather than transcribed
	// alongside it. It is the full ISO table, not just the 161 codes beta
	// happens to hold, so the same migration repairs any deployment.
	//
	// Order matters twice, and neither order is cosmetic:
	//
	//  1. The backfill must precede the CHECK. Adding the constraint first fails
	//     the migration on the 163 rows it exists to prevent.
	//  2. The city `location_full_name` repair must precede the region rename,
	//     because it selects its rows by the region still being blank. Renaming
	//     first would leave the cities holding ", ," forever.
	//
	// A canonical region/city may already coexist with a later blank-name row.
	// `location_full_name` is globally unique, so blindly normalizing the later
	// row would collide with the canonical one. In that case the legacy full
	// name remains as its stable unique key; `location_name` is still repaired,
	// which is the value callers display and the value constrained below. Rows
	// without a canonical collision get the fully normalized key.
	//
	// Appended, never inserted: migrations here apply by slice index
	// (`for i := DbVersion(ctx); i < upTo; i++`), so editing or reordering an
	// already-applied entry corrupts live databases. The temp table is
	// ON COMMIT DROP and the constraint is dropped-if-exists before being added,
	// so a re-run -- or a duplicated merge resolution -- is a no-op.
	newSqlMigration(`
        CREATE TEMP TABLE iso_country_name_backfill (
            country_code char(2) PRIMARY KEY,
            country_name varchar(128) NOT NULL
        ) ON COMMIT DROP;

        INSERT INTO iso_country_name_backfill (country_code, country_name) VALUES
            ('ad', 'Andorra'),
            ('ae', 'United Arab Emirates'),
            ('af', 'Afghanistan'),
            ('ag', 'Antigua and Barbuda'),
            ('ai', 'Anguilla'),
            ('al', 'Albania'),
            ('am', 'Armenia'),
            ('ao', 'Angola'),
            ('aq', 'Antarctica'),
            ('ar', 'Argentina'),
            ('as', 'American Samoa'),
            ('at', 'Austria'),
            ('au', 'Australia'),
            ('aw', 'Aruba'),
            ('ax', 'Åland Islands'),
            ('az', 'Azerbaijan'),
            ('ba', 'Bosnia and Herzegovina'),
            ('bb', 'Barbados'),
            ('bd', 'Bangladesh'),
            ('be', 'Belgium'),
            ('bf', 'Burkina Faso'),
            ('bg', 'Bulgaria'),
            ('bh', 'Bahrain'),
            ('bi', 'Burundi'),
            ('bj', 'Benin'),
            ('bl', 'Saint Barthélemy'),
            ('bm', 'Bermuda'),
            ('bn', 'Brunei Darussalam'),
            ('bo', 'Bolivia'),
            ('bq', 'Bonaire, Sint Eustatius and Saba'),
            ('br', 'Brazil'),
            ('bs', 'Bahamas'),
            ('bt', 'Bhutan'),
            ('bv', 'Bouvet Island'),
            ('bw', 'Botswana'),
            ('by', 'Belarus'),
            ('bz', 'Belize'),
            ('ca', 'Canada'),
            ('cc', 'Cocos (Keeling) Islands'),
            ('cd', 'Congo, The Democratic Republic of the'),
            ('cf', 'Central African Republic'),
            ('cg', 'Congo'),
            ('ch', 'Switzerland'),
            ('ci', 'Côte d''Ivoire'),
            ('ck', 'Cook Islands'),
            ('cl', 'Chile'),
            ('cm', 'Cameroon'),
            ('cn', 'China'),
            ('co', 'Colombia'),
            ('cr', 'Costa Rica'),
            ('cu', 'Cuba'),
            ('cv', 'Cabo Verde'),
            ('cw', 'Curaçao'),
            ('cx', 'Christmas Island'),
            ('cy', 'Cyprus'),
            ('cz', 'Czechia'),
            ('de', 'Germany'),
            ('dj', 'Djibouti'),
            ('dk', 'Denmark'),
            ('dm', 'Dominica'),
            ('do', 'Dominican Republic'),
            ('dz', 'Algeria'),
            ('ec', 'Ecuador'),
            ('ee', 'Estonia'),
            ('eg', 'Egypt'),
            ('eh', 'Western Sahara'),
            ('er', 'Eritrea'),
            ('es', 'Spain'),
            ('et', 'Ethiopia'),
            ('fi', 'Finland'),
            ('fj', 'Fiji'),
            ('fk', 'Falkland Islands (Malvinas)'),
            ('fm', 'Micronesia, Federated States of'),
            ('fo', 'Faroe Islands'),
            ('fr', 'France'),
            ('ga', 'Gabon'),
            ('gb', 'United Kingdom'),
            ('gd', 'Grenada'),
            ('ge', 'Georgia'),
            ('gf', 'French Guiana'),
            ('gg', 'Guernsey'),
            ('gh', 'Ghana'),
            ('gi', 'Gibraltar'),
            ('gl', 'Greenland'),
            ('gm', 'Gambia'),
            ('gn', 'Guinea'),
            ('gp', 'Guadeloupe'),
            ('gq', 'Equatorial Guinea'),
            ('gr', 'Greece'),
            ('gs', 'South Georgia and the South Sandwich Islands'),
            ('gt', 'Guatemala'),
            ('gu', 'Guam'),
            ('gw', 'Guinea-Bissau'),
            ('gy', 'Guyana'),
            ('hk', 'Hong Kong'),
            ('hm', 'Heard Island and McDonald Islands'),
            ('hn', 'Honduras'),
            ('hr', 'Croatia'),
            ('ht', 'Haiti'),
            ('hu', 'Hungary'),
            ('id', 'Indonesia'),
            ('ie', 'Ireland'),
            ('il', 'Israel'),
            ('im', 'Isle of Man'),
            ('in', 'India'),
            ('io', 'British Indian Ocean Territory'),
            ('iq', 'Iraq'),
            ('ir', 'Iran'),
            ('is', 'Iceland'),
            ('it', 'Italy'),
            ('je', 'Jersey'),
            ('jm', 'Jamaica'),
            ('jo', 'Jordan'),
            ('jp', 'Japan'),
            ('ke', 'Kenya'),
            ('kg', 'Kyrgyzstan'),
            ('kh', 'Cambodia'),
            ('ki', 'Kiribati'),
            ('km', 'Comoros'),
            ('kn', 'Saint Kitts and Nevis'),
            ('kp', 'North Korea'),
            ('kr', 'South Korea'),
            ('kw', 'Kuwait'),
            ('ky', 'Cayman Islands'),
            ('kz', 'Kazakhstan'),
            ('la', 'Laos'),
            ('lb', 'Lebanon'),
            ('lc', 'Saint Lucia'),
            ('li', 'Liechtenstein'),
            ('lk', 'Sri Lanka'),
            ('lr', 'Liberia'),
            ('ls', 'Lesotho'),
            ('lt', 'Lithuania'),
            ('lu', 'Luxembourg'),
            ('lv', 'Latvia'),
            ('ly', 'Libya'),
            ('ma', 'Morocco'),
            ('mc', 'Monaco'),
            ('md', 'Moldova'),
            ('me', 'Montenegro'),
            ('mf', 'Saint Martin (French part)'),
            ('mg', 'Madagascar'),
            ('mh', 'Marshall Islands'),
            ('mk', 'North Macedonia'),
            ('ml', 'Mali'),
            ('mm', 'Myanmar'),
            ('mn', 'Mongolia'),
            ('mo', 'Macao'),
            ('mp', 'Northern Mariana Islands'),
            ('mq', 'Martinique'),
            ('mr', 'Mauritania'),
            ('ms', 'Montserrat'),
            ('mt', 'Malta'),
            ('mu', 'Mauritius'),
            ('mv', 'Maldives'),
            ('mw', 'Malawi'),
            ('mx', 'Mexico'),
            ('my', 'Malaysia'),
            ('mz', 'Mozambique'),
            ('na', 'Namibia'),
            ('nc', 'New Caledonia'),
            ('ne', 'Niger'),
            ('nf', 'Norfolk Island'),
            ('ng', 'Nigeria'),
            ('ni', 'Nicaragua'),
            ('nl', 'Netherlands'),
            ('no', 'Norway'),
            ('np', 'Nepal'),
            ('nr', 'Nauru'),
            ('nu', 'Niue'),
            ('nz', 'New Zealand'),
            ('om', 'Oman'),
            ('pa', 'Panama'),
            ('pe', 'Peru'),
            ('pf', 'French Polynesia'),
            ('pg', 'Papua New Guinea'),
            ('ph', 'Philippines'),
            ('pk', 'Pakistan'),
            ('pl', 'Poland'),
            ('pm', 'Saint Pierre and Miquelon'),
            ('pn', 'Pitcairn'),
            ('pr', 'Puerto Rico'),
            ('ps', 'Palestine, State of'),
            ('pt', 'Portugal'),
            ('pw', 'Palau'),
            ('py', 'Paraguay'),
            ('qa', 'Qatar'),
            ('re', 'Réunion'),
            ('ro', 'Romania'),
            ('rs', 'Serbia'),
            ('ru', 'Russian Federation'),
            ('rw', 'Rwanda'),
            ('sa', 'Saudi Arabia'),
            ('sb', 'Solomon Islands'),
            ('sc', 'Seychelles'),
            ('sd', 'Sudan'),
            ('se', 'Sweden'),
            ('sg', 'Singapore'),
            ('sh', 'Saint Helena, Ascension and Tristan da Cunha'),
            ('si', 'Slovenia'),
            ('sj', 'Svalbard and Jan Mayen'),
            ('sk', 'Slovakia'),
            ('sl', 'Sierra Leone'),
            ('sm', 'San Marino'),
            ('sn', 'Senegal'),
            ('so', 'Somalia'),
            ('sr', 'Suriname'),
            ('ss', 'South Sudan'),
            ('st', 'Sao Tome and Principe'),
            ('sv', 'El Salvador'),
            ('sx', 'Sint Maarten (Dutch part)'),
            ('sy', 'Syria'),
            ('sz', 'Eswatini'),
            ('tc', 'Turks and Caicos Islands'),
            ('td', 'Chad'),
            ('tf', 'French Southern Territories'),
            ('tg', 'Togo'),
            ('th', 'Thailand'),
            ('tj', 'Tajikistan'),
            ('tk', 'Tokelau'),
            ('tl', 'Timor-Leste'),
            ('tm', 'Turkmenistan'),
            ('tn', 'Tunisia'),
            ('to', 'Tonga'),
            ('tr', 'Türkiye'),
            ('tt', 'Trinidad and Tobago'),
            ('tv', 'Tuvalu'),
            ('tw', 'Taiwan'),
            ('tz', 'Tanzania'),
            ('ua', 'Ukraine'),
            ('ug', 'Uganda'),
            ('um', 'United States Minor Outlying Islands'),
            ('us', 'United States'),
            ('uy', 'Uruguay'),
            ('uz', 'Uzbekistan'),
            ('va', 'Holy See (Vatican City State)'),
            ('vc', 'Saint Vincent and the Grenadines'),
            ('ve', 'Venezuela'),
            ('vg', 'Virgin Islands, British'),
            ('vi', 'Virgin Islands, U.S.'),
            ('vn', 'Vietnam'),
            ('vu', 'Vanuatu'),
            ('wf', 'Wallis and Futuna'),
            ('ws', 'Samoa'),
            ('ye', 'Yemen'),
            ('yt', 'Mayotte'),
            ('za', 'South Africa'),
            ('zm', 'Zambia'),
            ('zw', 'Zimbabwe');

        -- The city rows under a blank region are not themselves blank, but their
        -- location_full_name carries the empty region through the same
        -- composition -- "Hong Kong, , hk". Repaired to the shape the city INSERT
        -- writes, city, region, code, using the name the region is about to get.
        -- This runs FIRST: after the rename the region is no longer blank and this
        -- statement would match nothing.
        UPDATE location AS city
        SET location_full_name =
            city.location_name || ', ' || iso.country_name || ', ' || city.country_code
        FROM location AS region
        JOIN iso_country_name_backfill AS iso
            ON iso.country_code = region.country_code
        WHERE
            city.location_type = 'city' AND
            city.region_location_id = region.location_id AND
            region.location_type = 'region' AND
            region.location_name = '' AND
            NOT EXISTS (
                SELECT 1
                FROM location AS canonical_city
                WHERE
                    canonical_city.location_id <> city.location_id AND
                    canonical_city.location_full_name =
                        city.location_name || ', ' || iso.country_name || ', ' || city.country_code
            );

        -- Blank region rows are RENAMED, not deleted: they can have city children
        -- and live references through region_location_id, so dropping them would
        -- orphan those references. They exist because the geolocation database
        -- returns no subdivision for subdivision-less countries; the only fact
        -- such a row carries is "the whole of this country", which is why it is
        -- named after its country rather than after a subdivision that was never
        -- in the source data. location_full_name is composed the way the region
        -- INSERT composes it when that value is not already owned by a canonical
        -- row.
        UPDATE location AS region
        SET
            location_name = iso.country_name,
            location_full_name = CASE
                WHEN EXISTS (
                    SELECT 1
                    FROM location AS canonical_region
                    WHERE
                        canonical_region.location_id <> region.location_id AND
                        canonical_region.location_full_name =
                            iso.country_name || ', ' || region.country_code
                ) THEN region.location_full_name
                ELSE iso.country_name || ', ' || region.country_code
            END
        FROM iso_country_name_backfill AS iso
        WHERE
            region.location_type = 'region' AND
            region.location_name = '' AND
            iso.country_code = region.country_code;

        -- Blank country rows. location_full_name is deliberately NOT touched: the
        -- country INSERT writes the bare country code into it, so these rows
        -- already hold exactly what a correctly-named country row holds. Only the
        -- name was ever missing.
        UPDATE location AS country
        SET location_name = iso.country_name
        FROM iso_country_name_backfill AS iso
        WHERE
            country.location_type = 'country' AND
            country.location_name = '' AND
            iso.country_code = country.country_code;

        DROP TABLE iso_country_name_backfill;

        -- The structural backstop. A blank name is never a real location, so it is
        -- rejected by the database rather than depending on every future caller
        -- remembering to resolve one.
        ALTER TABLE location DROP CONSTRAINT IF EXISTS location_name_not_blank;

        ALTER TABLE location
            ADD CONSTRAINT location_name_not_blank
            CHECK (location_name <> '')
    `),

	// A leaked application connection held an UPDATE transaction idle for more
	// than 80 minutes, pinning xmin and blocking handler cleanup. New sessions
	// inherit this database-level backstop; legitimate long-running statements
	// are unaffected because the timer runs only while a transaction is idle.
	newCodeMigration("20260813_set_idle_in_transaction_timeout", migrationSetIdleInTransactionTimeout),

	// pending_task has a few hundred live rows but updates its scheduling columns
	// on every claim and heartbeat. Fixed thresholds keep vacuum cadence tied to
	// churn rather than table size; the subsequent online vacuum clears the debt
	// that accumulated behind the leaked xmin horizon.
	newSqlMigration(`
		ALTER TABLE pending_task SET (
			autovacuum_vacuum_scale_factor = 0,
			autovacuum_vacuum_threshold = 50,
			autovacuum_vacuum_cost_delay = 0,
			autovacuum_analyze_scale_factor = 0,
			autovacuum_analyze_threshold = 50
		)
	`),
	newCodeMigration("20260813_vacuum_pending_task", migrationVacuumPendingTask),

	// Superseded companion lookup index: since the 2026-08-09 stats reset this
	// 99GB index served only eight scans, while the hot open branch uses the
	// narrow pair partial index and the closed branch uses destination/close_time.
	// Drop concurrently so contract writes continue throughout the removal. The
	// audit form is identical except for CONCURRENTLY, which is forbidden inside
	// the audit transaction.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_open_source_id_companion_contract_id`,
		`DROP INDEX IF EXISTS transfer_contract_open_source_id_companion_contract_id`,
	),

	// A 30-day hung-payment sweep briefly canceled Circle retries and made their
	// sweeps eligible for another payout. The age relationship fingerprints that
	// sweep, and an attached sweep proves the planner has not already reassigned
	// it. Restore only rows satisfying both; ambiguous rows remain canceled for
	// manual reconciliation rather than risking two live payments.
	newSqlMigration(`
		/* restore_canceled_circle_retries */
		UPDATE account_payment AS payment
		SET
			canceled = false,
			cancel_time = NULL
		WHERE
			payment.canceled AND
			NOT payment.completed AND
			payment.cancel_time >= payment.create_time + INTERVAL '30 days' AND
			(
				payment.circle_idempotency_key IS NOT NULL OR
				payment.payment_record IS NOT NULL OR
				payment.tx_hash IS NOT NULL
			) AND
			EXISTS (
				SELECT 1
				FROM transfer_escrow_sweep AS sweep
				WHERE sweep.payment_id = payment.payment_id
			)
	`),

	// Blackhole detection is a SEPARATE signal from egress health, not a cheaper
	// version of it.
	//
	// Egress health samples ~131 destinations across several classes and takes
	// minutes per provider, so it can only sweep the fleet slowly -- on beta a
	// provider went days between measurements. A provider that stops carrying
	// traffic is invisible for that whole window: it stays connected, keeps
	// accepting clients, and answers nothing. This table holds the cheap answer
	// to the single question "did ANY traffic get through" -- cheap enough to
	// sweep the whole fleet hourly -- so a provider that goes dark leaves the
	// public list within hours instead of within days. See
	// ProviderBlackholeCheckMaxAge for the tolerance that gives the sweep three
	// attempts at a provider before its evidence lapses.
	//
	// One row per provider, keyed on client_id like provider_egress_health: this
	// is the current picture, not a history. `failure` is a short class, the same
	// shape and width as provider_egress_probe_attempt.probe_failure, so the
	// server can reject an oversized value rather than silently truncating it.
	//
	// NOTE ON POSITION: this entry is placed before the competition control-plane
	// block rather than at the end of the list. ApplyDbMigrationsUpTo iterates
	// `for i := DbVersion(ctx); i < upTo; i += 1`, so a migration runs only when
	// its list INDEX is at or past the deployed version -- a database already
	// past this index skips it. Hence IF NOT EXISTS on both statements: they have
	// to be safe to apply out of band and safe to re-apply.
	newSqlMigration(`
        CREATE TABLE IF NOT EXISTS provider_blackhole_check (
            client_id uuid NOT NULL,
            checked_at timestamp NOT NULL,
            ok bool NOT NULL,
            failure varchar(64) NOT NULL DEFAULT '',
            update_time timestamp NOT NULL,

            PRIMARY KEY (client_id)
        );

        -- the due query orders by "checked least recently first", and the sweep
        -- has to find the oldest rows without scanning the whole table once the
        -- fleet is large
        CREATE INDEX IF NOT EXISTS provider_blackhole_check_checked_at
            ON provider_blackhole_check (checked_at ASC, client_id ASC)
    `),
	// The egress prober's own network identity, as a single row.
	//
	// The prober authenticates to the platform with a network CLIENT jwt. Until
	// now an operator minted that by hand -- create a network, POST
	// /network/auth-client, paste the by_client_jwt into the prober's
	// environment -- so a deployment that had not had that done had no egress
	// probing at all, silently. taskworker/work/prober_bootstrap_work.go does it
	// instead, and this table is what makes a job that re-runs every six hours
	// FOREVER safe: it is the only record that the account already exists.
	//
	// Looking the network up by name could not replace it. The seedphrase branch
	// of model.NetworkCreate ignores the requested name and calls
	// generateRandomNetworkName() unconditionally, so the name is not knowable in
	// advance and there is nothing to search for on the next run.
	//
	// `singleton bool PRIMARY KEY DEFAULT true CHECK (singleton)` makes "at most
	// one prober identity" a fact of the schema rather than a convention every
	// future caller has to remember: every insert names the same row and
	// therefore collides with it, which is exactly what the create-claim upsert
	// in model/prober_identity_model.go is built on. client_id is stored so each
	// re-mint re-auths the SAME client instead of accumulating one client per
	// refresh, and create_attempts bounds account creation if the create keeps
	// failing (see MaxProberBootstrapAttempts).
	//
	// NOTE ON POSITION: this entry is placed before the competition control-plane
	// block rather than at the end of the list, and on an ALREADY-DEPLOYED
	// database that means it does not run. ApplyDbMigrationsUpTo iterates
	// `for i := DbVersion(ctx); i < upTo; i += 1`, so a migration executes only
	// when its list INDEX is at or past the deployed version, and a database
	// already past this index skips it.
	//
	// Hence IF NOT EXISTS: the statement has to be safe to apply out of band and
	// safe to re-apply. `bringyourctl db audit --fix` emits CREATE TABLE for a
	// missing table and is what actually creates this one on a deployed
	// database.
	//
	// SO: after deploying this to an existing database, run
	//   bringyourctl db audit --fix
	// or prober_identity will not exist and the bootstrap task, GetProberIdentity
	// and GET /network/prober-credential all fail with
	// `relation "prober_identity" does not exist`.
	//
	// The durable fix is not to shuffle this entry: it is to resolve migrations
	// by identity rather than by list index. Until then every new table added
	// ahead of the competition block hits this.
	newSqlMigration(`
		CREATE TABLE IF NOT EXISTS prober_identity (
			singleton bool PRIMARY KEY DEFAULT true CHECK (singleton),

			network_id uuid NULL,
			user_id uuid NULL,
			network_name varchar(256) NULL,

			client_id uuid NULL,
			by_client_jwt text NULL,

			create_attempts int NOT NULL DEFAULT 0,
			create_time timestamp NULL,
			last_mint_time timestamp NULL
		)
	`),

	// Release 1.0 snapshots payout ownership per provider client. Rows are
	// append-only so a wallet rotation can never rewrite a prior epoch.
	newSqlMigration(`
		CREATE TABLE st_provider_wallet_history (
			wallet_version bigserial PRIMARY KEY,
			client_id uuid NOT NULL,
			network_id uuid NOT NULL,
			coldkey_ss58 varchar(128) NOT NULL,
			coldkey_pubkey bytea NOT NULL CHECK (octet_length(coldkey_pubkey) = 32),
			set_time timestamp NOT NULL
		);

		CREATE INDEX st_provider_wallet_history_snapshot
		ON st_provider_wallet_history (client_id, set_time DESC, wallet_version DESC);

		CREATE FUNCTION st_provider_wallet_append_only_guard()
		RETURNS trigger LANGUAGE plpgsql AS $st_provider_wallet_guard$
		BEGIN
			RAISE EXCEPTION 'st provider wallet history is append-only';
		END
		$st_provider_wallet_guard$;

		CREATE TRIGGER st_provider_wallet_append_only
		BEFORE UPDATE OR DELETE ON st_provider_wallet_history
		FOR EACH ROW EXECUTE FUNCTION st_provider_wallet_append_only_guard();
	`),

	// Release 1.0 chain history is finalized and hash-bound. A block number
	// alone cannot detect an endpoint reorg/equivocation after restart.
	newSqlMigration(`
		ALTER TABLE st_event
		ADD COLUMN block_hash varchar(80) NOT NULL DEFAULT '';

		ALTER TABLE st_chain_sync
		ADD COLUMN block_hash varchar(80) NOT NULL DEFAULT '';
	`),

	newSqlMigration(`
		CREATE TABLE st_payout_artifact (
			epoch bigint NOT NULL,
			no_id bigint NOT NULL,
			content_hash varchar(80) NOT NULL,
			content_key text NOT NULL,
			history_key text NOT NULL,
			payout_root bytea NOT NULL CHECK (octet_length(payout_root) = 32),
			create_time timestamp NOT NULL,
			PRIMARY KEY (epoch, no_id),
			UNIQUE (content_hash)
		);

		CREATE FUNCTION st_payout_artifact_immutable_guard()
		RETURNS trigger LANGUAGE plpgsql AS $st_payout_artifact_guard$
		BEGIN
			RAISE EXCEPTION 'st payout artifacts are immutable';
		END
		$st_payout_artifact_guard$;

		CREATE TRIGGER st_payout_artifact_immutable
		BEFORE UPDATE OR DELETE ON st_payout_artifact
		FOR EACH ROW EXECUTE FUNCTION st_payout_artifact_immutable_guard();
	`),
	newSqlMigration(`
		ALTER TABLE st_payout_leaf ADD COLUMN client_id uuid NULL;
		CREATE INDEX st_payout_leaf_client_epoch ON st_payout_leaf (client_id, epoch, no_id);
	`),

	// Release 1.0 chain writes are durable before signing or broadcasting.
	// The intent owns the account nonce; individual attempts record the exact
	// signed bytes so a restart can rebroadcast/reconcile without ever creating
	// a second logical operation.  Calldata is intentionally retained: the
	// server API history is the canonical audit surface from the deployment
	// boundary, and calldata contains no private key material.
	newSqlMigration(`
		CREATE TABLE st_transaction_intent (
			intent_id uuid PRIMARY KEY,
			intent_key varchar(255) NOT NULL UNIQUE,
			profile varchar(16) NOT NULL,
			deployment_id varchar(128) NOT NULL,
			chain_id bigint NOT NULL CHECK (chain_id > 0),
			from_address varchar(42) NOT NULL,
			to_address varchar(42) NOT NULL,
			calldata_hash varchar(66) NOT NULL,
			calldata bytea NOT NULL,
			nonce bigint NOT NULL CHECK (nonce >= 0),
			status varchar(16) NOT NULL CHECK (
				status IN ('prepared', 'signed', 'broadcast', 'mined', 'finalized', 'failed', 'uncertain')
			),
			current_tx_hash varchar(80) NULL,
			attempt_count int NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
			error varchar(2048) NULL,
			create_time timestamp NOT NULL,
			update_time timestamp NOT NULL,

			UNIQUE (profile, deployment_id, chain_id, from_address, nonce),
			CHECK (from_address ~ '^0x[0-9a-f]{40}$'),
			CHECK (to_address ~ '^0x[0-9a-f]{40}$'),
			CHECK (calldata_hash ~ '^0x[0-9a-f]{64}$')
		);

		CREATE INDEX st_transaction_intent_reconcile
		ON st_transaction_intent (profile, deployment_id, status, update_time);

		CREATE TABLE st_transaction_attempt (
			intent_id uuid NOT NULL REFERENCES st_transaction_intent(intent_id),
			attempt int NOT NULL CHECK (attempt > 0),
			tx_hash varchar(80) NOT NULL UNIQUE,
			raw_transaction bytea NOT NULL,
			gas_limit bigint NOT NULL CHECK (gas_limit > 0),
			gas_price varchar(80) NULL,
			gas_tip_cap varchar(80) NULL,
			gas_fee_cap varchar(80) NULL,
			status varchar(16) NOT NULL CHECK (
				status IN ('signed', 'broadcast', 'mined', 'finalized', 'failed', 'uncertain', 'replaced')
			),
			inclusion_block bigint NULL,
			inclusion_hash varchar(80) NULL,
			finalized_block bigint NULL,
			finalized_hash varchar(80) NULL,
			error varchar(2048) NULL,
			create_time timestamp NOT NULL,
			update_time timestamp NOT NULL,

			PRIMARY KEY (intent_id, attempt),
			CHECK (
				(gas_price IS NOT NULL AND gas_tip_cap IS NULL AND gas_fee_cap IS NULL) OR
				(gas_price IS NULL AND gas_tip_cap IS NOT NULL AND gas_fee_cap IS NOT NULL)
			),
			CHECK (tx_hash ~ '^0x[0-9a-f]{64}$')
		);
	`),

	// Wallet auth must never outlive its owning user. NOT VALID keeps rollout
	// safe if a legacy orphan exists, while PostgreSQL still enforces the
	// constraint for every new or changed row. Operations can validate the
	// historical rows after auditing any legacy orphan separately.
	newSqlMigration(`
		ALTER TABLE network_user_auth_wallet
		ADD CONSTRAINT network_user_auth_wallet_user_fk
		FOREIGN KEY (user_id) REFERENCES network_user(user_id)
		ON DELETE CASCADE NOT VALID;
	`),

	// Privacy-filtered webmaster aggregates. Query text reaches this table only
	// after the minimum-impression floor, PII redaction, and length cap. The
	// synthetic hash key keeps long page/query text out of a PostgreSQL btree
	// primary key while preserving idempotent overlapping imports.
	newSqlMigration(`
		CREATE TABLE web_search_analytics (
			row_key char(64) PRIMARY KEY CHECK (row_key ~ '^[0-9a-f]{64}$'),
			provider varchar(32) NOT NULL,
			site varchar(255) NOT NULL,
			period_start timestamp NOT NULL,
			period_end timestamp NOT NULL,
			search_type varchar(32) NOT NULL,
			query varchar(640) NOT NULL CHECK (query <> ''),
			path varchar(4096) NOT NULL,
			region varchar(16) NOT NULL,
			device varchar(32) NOT NULL,
			clicks double precision NOT NULL CHECK (clicks >= 0 AND clicks < 'Infinity'::double precision),
			impressions double precision NOT NULL CHECK (impressions >= 10 AND impressions < 'Infinity'::double precision),
			average_position double precision NOT NULL CHECK (average_position >= 0 AND average_position < 'Infinity'::double precision),
			update_time timestamp NOT NULL,
			CHECK (period_start < period_end)
		);

		CREATE INDEX web_search_analytics_time
		ON web_search_analytics (site, provider, period_start DESC);

		CREATE INDEX web_search_analytics_expiry
		ON web_search_analytics (period_end);

		CREATE INDEX web_search_analytics_volume
		ON web_search_analytics (impressions, period_end);

		CREATE INDEX web_search_analytics_group_volume
		ON web_search_analytics (
			provider, site, period_start, period_end, search_type,
			impressions DESC, clicks DESC
		);

		CREATE TABLE web_search_ingest_state (
			provider varchar(32) NOT NULL,
			site varchar(255) NOT NULL,
			stream varchar(32) NOT NULL,
			last_attempt timestamp,
			last_success timestamp,
			cursor_time timestamp,
			last_error varchar(64) NOT NULL DEFAULT '',
			update_time timestamp NOT NULL,
			PRIMARY KEY (provider, site, stream)
		);

		CREATE TABLE web_search_manual_import (
			provider varchar(32) NOT NULL,
			object_key text NOT NULL,
			content_sha256 char(64) NOT NULL CHECK (content_sha256 ~ '^[0-9a-f]{64}$'),
			rows_accepted int NOT NULL CHECK (rows_accepted >= 0),
			rows_rejected int NOT NULL CHECK (rows_rejected >= 0),
			process_time timestamp NOT NULL,
			PRIMARY KEY (provider, object_key, content_sha256)
		);
	`),

	// Durable sim-latency competition control plane. The queue is deliberately
	// independent of pending_task: untrusted submissions are claimed by a
	// dedicated evaluator identity, and the singleton slot below makes the FIFO
	// one-job-at-a-time invariant a database fact even during worker failover.
	newSqlMigration(`
		CREATE TABLE competition_round (
			round_id uuid PRIMARY KEY,
			competition_id varchar(128) NOT NULL,
			workload_commitment char(64) NOT NULL UNIQUE,
			seed_nonce bytea NOT NULL,
			seed_ciphertext bytea NOT NULL,
			providers_sha256 char(64) NOT NULL,
			providers_path text NOT NULL,
			policy_json jsonb NOT NULL,
			opens_at timestamp NOT NULL,
			closes_at timestamp NOT NULL,
			reveal_at timestamp NOT NULL,
			created_at timestamp NOT NULL,
			canceled boolean NOT NULL DEFAULT false,
			CONSTRAINT competition_round_times_ordered CHECK (
				opens_at < closes_at AND closes_at <= reveal_at
			),
			CONSTRAINT competition_round_commitment_format CHECK (
				workload_commitment ~ '^[0-9a-f]{64}$' AND
				providers_sha256 ~ '^[0-9a-f]{64}$' AND
				providers_path LIKE '/%'
			)
		);

		CREATE INDEX competition_round_current_idx
		ON competition_round (competition_id, opens_at DESC)
		WHERE canceled = false;

		CREATE TABLE competition_job (
			job_id uuid PRIMARY KEY,
			round_id uuid NOT NULL REFERENCES competition_round(round_id),
			patch_bytes bytea NOT NULL,
			patch_sha256 char(64) NOT NULL,
			cache_key char(64) NOT NULL UNIQUE,
			state varchar(16) NOT NULL,
			submitted_at timestamp NOT NULL,
			available_at timestamp NOT NULL,
			started_at timestamp NULL,
			completed_at timestamp NULL,
			lease_owner varchar(128) NULL,
			lease_expires_at timestamp NULL,
			attempt_count integer NOT NULL DEFAULT 0,
			score_json jsonb NULL,
			eval_error_json jsonb NULL,
			artifact_manifest_json jsonb NULL,
			artifact_manifest_sha256 char(64) NULL,
			artifact_retain_until timestamp NOT NULL,
			CONSTRAINT competition_job_state CHECK (
				state IN ('queued', 'running', 'succeeded', 'failed', 'canceled')
			),
			CONSTRAINT competition_job_patch_hash_format CHECK (
				patch_sha256 ~ '^[0-9a-f]{64}$' AND cache_key ~ '^[0-9a-f]{64}$'
			),
			CONSTRAINT competition_job_attempt_nonnegative CHECK (0 <= attempt_count),
			CONSTRAINT competition_job_terminal_shape CHECK (
				(state NOT IN ('succeeded', 'failed', 'canceled')) OR completed_at IS NOT NULL
			)
		);

		CREATE INDEX competition_job_fifo_idx
		ON competition_job (available_at, submitted_at, job_id)
		WHERE state = 'queued';

		CREATE INDEX competition_job_expired_lease_idx
		ON competition_job (lease_expires_at, submitted_at, job_id)
		WHERE state = 'running';

		CREATE TABLE competition_job_principal (
			job_id uuid NOT NULL REFERENCES competition_job(job_id) ON DELETE CASCADE,
			principal_id varchar(128) NOT NULL,
			first_seen_at timestamp NOT NULL,
			PRIMARY KEY (job_id, principal_id)
		);

		CREATE TABLE competition_worker_slot (
			slot_id smallint PRIMARY KEY,
			worker_id varchar(128) NULL,
			job_id uuid NULL REFERENCES competition_job(job_id),
			lease_expires_at timestamp NULL,
			heartbeat_at timestamp NULL,
			CONSTRAINT competition_worker_single_slot CHECK (slot_id = 1)
		);
		INSERT INTO competition_worker_slot (slot_id) VALUES (1);

		CREATE TABLE competition_evaluator_host (
			host_id varchar(128) PRIMARY KEY,
			hardware_id varchar(128) NOT NULL,
			image_digest varchar(80) NOT NULL,
			self_check_json jsonb NOT NULL,
			self_check_sha256 char(64) NOT NULL,
			eligible boolean NOT NULL,
			heartbeat_at timestamp NOT NULL,
			CONSTRAINT competition_host_self_check_hash_format CHECK (
				self_check_sha256 ~ '^[0-9a-f]{64}$'
			)
		);

		CREATE INDEX competition_evaluator_host_ready_idx
		ON competition_evaluator_host (hardware_id, image_digest, heartbeat_at DESC)
		WHERE eligible = true;

		CREATE TABLE competition_job_event (
			event_id bigserial PRIMARY KEY,
			job_id uuid NOT NULL REFERENCES competition_job(job_id),
			event_at timestamp NOT NULL,
			event_type varchar(64) NOT NULL,
			actor_id varchar(128) NOT NULL,
			payload_json jsonb NOT NULL,
			payload_sha256 char(64) NOT NULL,
			CONSTRAINT competition_event_payload_hash_format CHECK (
				payload_sha256 ~ '^[0-9a-f]{64}$'
			)
		);

		CREATE INDEX competition_job_event_order_idx
		ON competition_job_event (job_id, event_id);

		CREATE FUNCTION competition_round_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_guard$
		BEGIN
			IF OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.competition_id IS DISTINCT FROM NEW.competition_id OR
			   OLD.workload_commitment IS DISTINCT FROM NEW.workload_commitment OR
			   OLD.seed_nonce IS DISTINCT FROM NEW.seed_nonce OR
			   OLD.seed_ciphertext IS DISTINCT FROM NEW.seed_ciphertext OR
			   OLD.providers_sha256 IS DISTINCT FROM NEW.providers_sha256 OR
			   OLD.providers_path IS DISTINCT FROM NEW.providers_path OR
			   OLD.policy_json IS DISTINCT FROM NEW.policy_json OR
			   OLD.opens_at IS DISTINCT FROM NEW.opens_at OR
			   OLD.closes_at IS DISTINCT FROM NEW.closes_at OR
			   OLD.reveal_at IS DISTINCT FROM NEW.reveal_at OR
			   OLD.created_at IS DISTINCT FROM NEW.created_at OR
			   (OLD.canceled AND NOT NEW.canceled)
			THEN
				RAISE EXCEPTION 'competition round immutable fields changed';
			END IF;
			RETURN NEW;
		END
		$competition_round_guard$;

		CREATE TRIGGER competition_round_immutable
		BEFORE UPDATE ON competition_round
		FOR EACH ROW EXECUTE FUNCTION competition_round_immutable_guard();

		CREATE FUNCTION competition_job_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_job_guard$
		BEGIN
			IF OLD.job_id IS DISTINCT FROM NEW.job_id OR
			   OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.patch_bytes IS DISTINCT FROM NEW.patch_bytes OR
			   OLD.patch_sha256 IS DISTINCT FROM NEW.patch_sha256 OR
			   OLD.cache_key IS DISTINCT FROM NEW.cache_key OR
			   OLD.submitted_at IS DISTINCT FROM NEW.submitted_at OR
			   OLD.artifact_retain_until IS DISTINCT FROM NEW.artifact_retain_until OR
			   (OLD.state IN ('succeeded', 'failed', 'canceled') AND OLD.state IS DISTINCT FROM NEW.state) OR
			   (OLD.score_json IS NOT NULL AND OLD.score_json IS DISTINCT FROM NEW.score_json) OR
			   (OLD.artifact_manifest_json IS NOT NULL AND OLD.artifact_manifest_json IS DISTINCT FROM NEW.artifact_manifest_json) OR
			   (OLD.artifact_manifest_sha256 IS NOT NULL AND OLD.artifact_manifest_sha256 IS DISTINCT FROM NEW.artifact_manifest_sha256)
			THEN
				RAISE EXCEPTION 'competition job immutable fields changed';
			END IF;
			RETURN NEW;
		END
		$competition_job_guard$;

		CREATE TRIGGER competition_job_immutable
		BEFORE UPDATE ON competition_job
		FOR EACH ROW EXECUTE FUNCTION competition_job_immutable_guard();
	`),

	// Harden the competition audit boundary after the initial control-plane
	// schema. Terminal job rows and append-only audit/ACL records must remain
	// immutable even to an accidentally over-privileged application role.
	newSqlMigration(`
		CREATE OR REPLACE FUNCTION competition_job_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_job_guard$
		BEGIN
			IF (OLD.state IN ('succeeded', 'failed', 'canceled') AND OLD IS DISTINCT FROM NEW) OR
			   OLD.job_id IS DISTINCT FROM NEW.job_id OR
			   OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.patch_bytes IS DISTINCT FROM NEW.patch_bytes OR
			   OLD.patch_sha256 IS DISTINCT FROM NEW.patch_sha256 OR
			   OLD.cache_key IS DISTINCT FROM NEW.cache_key OR
			   OLD.submitted_at IS DISTINCT FROM NEW.submitted_at OR
			   OLD.artifact_retain_until IS DISTINCT FROM NEW.artifact_retain_until OR
			   NEW.attempt_count < OLD.attempt_count OR
			   (OLD.score_json IS NOT NULL AND OLD.score_json IS DISTINCT FROM NEW.score_json) OR
			   (OLD.eval_error_json IS NOT NULL AND OLD.eval_error_json IS DISTINCT FROM NEW.eval_error_json) OR
			   (OLD.artifact_manifest_json IS NOT NULL AND OLD.artifact_manifest_json IS DISTINCT FROM NEW.artifact_manifest_json) OR
			   (OLD.artifact_manifest_sha256 IS NOT NULL AND OLD.artifact_manifest_sha256 IS DISTINCT FROM NEW.artifact_manifest_sha256)
			THEN
				RAISE EXCEPTION 'competition job immutable fields changed';
			END IF;
			RETURN NEW;
		END
		$competition_job_guard$;

		CREATE FUNCTION competition_append_only_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_append_only_guard$
		BEGIN
			RAISE EXCEPTION 'competition append-only record changed';
		END
		$competition_append_only_guard$;

		CREATE TRIGGER competition_job_event_append_only
		BEFORE UPDATE OR DELETE ON competition_job_event
		FOR EACH ROW EXECUTE FUNCTION competition_append_only_guard();

		CREATE TRIGGER competition_job_principal_append_only
		BEFORE UPDATE OR DELETE ON competition_job_principal
		FOR EACH ROW EXECUTE FUNCTION competition_append_only_guard();

		CREATE FUNCTION competition_retained_record_delete_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_retained_delete_guard$
		BEGIN
			RAISE EXCEPTION 'competition retained record cannot be deleted';
		END
		$competition_retained_delete_guard$;

		CREATE TRIGGER competition_round_retained
		BEFORE DELETE ON competition_round
		FOR EACH ROW EXECUTE FUNCTION competition_retained_record_delete_guard();

		CREATE TRIGGER competition_job_retained
		BEFORE DELETE ON competition_job
		FOR EACH ROW EXECUTE FUNCTION competition_retained_record_delete_guard();
	`),

	// Each hidden seed now has a generated, immutable providers.yml artifact.
	// An installation that somehow created rounds with the pre-release schema
	// must stop for operator cleanup instead of inventing a commitment after the
	// fact.
	newSqlMigration(`
		ALTER TABLE competition_round
			ADD COLUMN IF NOT EXISTS providers_sha256 char(64),
			ADD COLUMN IF NOT EXISTS providers_path text;

		DO $competition_workload_backfill_guard$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM competition_round
				WHERE providers_sha256 IS NULL OR providers_path IS NULL
			) THEN
				RAISE EXCEPTION 'pre-release competition rounds must be removed before workload commitments are enabled';
			END IF;
		END
		$competition_workload_backfill_guard$;

		ALTER TABLE competition_round
			ALTER COLUMN providers_sha256 SET NOT NULL,
			ALTER COLUMN providers_path SET NOT NULL;

		DO $competition_workload_constraint$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM pg_constraint
				WHERE conname = 'competition_round_provider_identity_format'
				  AND conrelid = 'competition_round'::regclass
			) THEN
				ALTER TABLE competition_round
					ADD CONSTRAINT competition_round_provider_identity_format CHECK (
						providers_sha256 ~ '^[0-9a-f]{64}$' AND
						providers_path LIKE '/%'
					);
			END IF;
		END
		$competition_workload_constraint$;

		CREATE OR REPLACE FUNCTION competition_round_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_guard$
		BEGIN
			IF OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.competition_id IS DISTINCT FROM NEW.competition_id OR
			   OLD.workload_commitment IS DISTINCT FROM NEW.workload_commitment OR
			   OLD.seed_nonce IS DISTINCT FROM NEW.seed_nonce OR
			   OLD.seed_ciphertext IS DISTINCT FROM NEW.seed_ciphertext OR
			   OLD.providers_sha256 IS DISTINCT FROM NEW.providers_sha256 OR
			   OLD.providers_path IS DISTINCT FROM NEW.providers_path OR
			   OLD.policy_json IS DISTINCT FROM NEW.policy_json OR
			   OLD.opens_at IS DISTINCT FROM NEW.opens_at OR
			   OLD.closes_at IS DISTINCT FROM NEW.closes_at OR
			   OLD.reveal_at IS DISTINCT FROM NEW.reveal_at OR
			   OLD.created_at IS DISTINCT FROM NEW.created_at OR
			   (OLD.canceled AND NOT NEW.canceled)
			THEN
				RAISE EXCEPTION 'competition round immutable fields changed';
			END IF;
			RETURN NEW;
		END
		$competition_round_guard$;
	`),

	// Six-epoch batch lifecycle and immutable winner publication. Historical
	// pre-launch rounds receive their deterministic creation-order epoch so the
	// migration remains safe on staging databases; production admits at most the
	// configured six through the application and unique database identity.
	newSqlMigration(`
		ALTER TABLE competition_round
			ADD COLUMN epoch_number integer,
			ADD COLUMN finalized_at timestamp NULL,
			ADD COLUMN winner_job_id uuid NULL;

		WITH ranked AS (
			SELECT round_id,
			       row_number() OVER (
			           PARTITION BY competition_id ORDER BY created_at, round_id
			       ) AS epoch_number
			FROM competition_round
		)
		UPDATE competition_round AS round
		SET epoch_number = ranked.epoch_number
		FROM ranked
		WHERE ranked.round_id = round.round_id;

		ALTER TABLE competition_round
			ALTER COLUMN epoch_number SET NOT NULL,
			ADD CONSTRAINT competition_round_epoch_positive CHECK (epoch_number > 0),
			ADD CONSTRAINT competition_round_winner_job_fk
				FOREIGN KEY (winner_job_id) REFERENCES competition_job(job_id);

		CREATE UNIQUE INDEX competition_round_epoch_identity
		ON competition_round (competition_id, epoch_number);

		CREATE INDEX competition_round_finalize_idx
		ON competition_round (competition_id, closes_at, epoch_number)
		WHERE canceled = false AND finalized_at IS NULL;

		CREATE OR REPLACE FUNCTION competition_round_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_epoch_lifecycle_guard$
		BEGIN
			IF OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.competition_id IS DISTINCT FROM NEW.competition_id OR
			   OLD.epoch_number IS DISTINCT FROM NEW.epoch_number OR
			   OLD.workload_commitment IS DISTINCT FROM NEW.workload_commitment OR
			   OLD.seed_nonce IS DISTINCT FROM NEW.seed_nonce OR
			   OLD.seed_ciphertext IS DISTINCT FROM NEW.seed_ciphertext OR
			   OLD.providers_sha256 IS DISTINCT FROM NEW.providers_sha256 OR
			   OLD.providers_path IS DISTINCT FROM NEW.providers_path OR
			   OLD.policy_json IS DISTINCT FROM NEW.policy_json OR
			   OLD.opens_at IS DISTINCT FROM NEW.opens_at OR
			   OLD.closes_at IS DISTINCT FROM NEW.closes_at OR
			   OLD.reveal_at IS DISTINCT FROM NEW.reveal_at OR
			   OLD.created_at IS DISTINCT FROM NEW.created_at OR
			   (OLD.canceled AND NOT NEW.canceled) OR
			   (OLD.finalized_at IS NOT NULL AND (
			       OLD.finalized_at IS DISTINCT FROM NEW.finalized_at OR
			       OLD.winner_job_id IS DISTINCT FROM NEW.winner_job_id
			   )) OR
			   (NEW.finalized_at IS NULL AND NEW.winner_job_id IS NOT NULL) OR
			   (NEW.finalized_at IS NOT NULL AND NEW.finalized_at < NEW.closes_at)
			THEN
				RAISE EXCEPTION 'competition round immutable fields changed';
			END IF;
			IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM competition_job AS job
				WHERE job.job_id = NEW.winner_job_id
				  AND job.round_id = NEW.round_id
				  AND job.state = 'succeeded'
				  AND (job.score_json->>'placeable')::boolean
				  AND (job.score_json->>'takeover_eligible')::boolean
			) THEN
				RAISE EXCEPTION 'competition winner is not an eligible job in this round';
			END IF;
			RETURN NEW;
		END
		$competition_epoch_lifecycle_guard$;
	`),

	// Bind every accepted job to the exact API image that admitted it and every
	// attempt to the exact worker image that executed it. API identity is
	// immutable; worker identity may advance only while a nonterminal job is
	// retried, with every attempt also preserved in the append-only event log.
	newSqlMigration(`
		ALTER TABLE competition_job
			ADD COLUMN api_image_digest varchar(71),
			ADD COLUMN worker_image_digest varchar(71) NULL;

		DO $competition_image_identity_backfill_guard$
		BEGIN
			IF EXISTS (SELECT 1 FROM competition_job WHERE api_image_digest IS NULL) THEN
				RAISE EXCEPTION 'pre-release competition jobs must be removed before runtime image identity is enabled';
			END IF;
		END
		$competition_image_identity_backfill_guard$;

		ALTER TABLE competition_job
			ALTER COLUMN api_image_digest SET NOT NULL,
			ADD CONSTRAINT competition_job_api_image_digest_format CHECK (
				api_image_digest ~ '^sha256:[0-9a-f]{64}$'
			),
			ADD CONSTRAINT competition_job_worker_image_digest_format CHECK (
				worker_image_digest IS NULL OR worker_image_digest ~ '^sha256:[0-9a-f]{64}$'
			);

		CREATE OR REPLACE FUNCTION competition_job_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_job_image_identity_guard$
		BEGIN
			IF (OLD.state IN ('succeeded', 'failed', 'canceled') AND OLD IS DISTINCT FROM NEW) OR
			   OLD.job_id IS DISTINCT FROM NEW.job_id OR
			   OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.patch_bytes IS DISTINCT FROM NEW.patch_bytes OR
			   OLD.patch_sha256 IS DISTINCT FROM NEW.patch_sha256 OR
			   OLD.cache_key IS DISTINCT FROM NEW.cache_key OR
			   OLD.submitted_at IS DISTINCT FROM NEW.submitted_at OR
			   OLD.api_image_digest IS DISTINCT FROM NEW.api_image_digest OR
			   OLD.artifact_retain_until IS DISTINCT FROM NEW.artifact_retain_until OR
			   NEW.attempt_count < OLD.attempt_count OR
			   (OLD.score_json IS NOT NULL AND OLD.score_json IS DISTINCT FROM NEW.score_json) OR
			   (OLD.eval_error_json IS NOT NULL AND OLD.eval_error_json IS DISTINCT FROM NEW.eval_error_json) OR
			   (OLD.artifact_manifest_json IS NOT NULL AND OLD.artifact_manifest_json IS DISTINCT FROM NEW.artifact_manifest_json) OR
			   (OLD.artifact_manifest_sha256 IS NOT NULL AND OLD.artifact_manifest_sha256 IS DISTINCT FROM NEW.artifact_manifest_sha256)
			THEN
				RAISE EXCEPTION 'competition job immutable fields changed';
			END IF;
			RETURN NEW;
		END
		$competition_job_image_identity_guard$;
	`),

	// A statistically eligible score is only a candidate, never an automatic
	// winner. Operator-controlled honesty review is append-only and ordered by
	// the frozen score ranking. The database blocks winner publication while an
	// earlier candidate remains unresolved or unless the selected winner has an
	// explicit approved review record.
	newSqlMigration(`
		CREATE TABLE competition_candidate_review (
			review_id bigserial PRIMARY KEY,
			round_id uuid NOT NULL REFERENCES competition_round(round_id),
			job_id uuid NOT NULL REFERENCES competition_job(job_id),
			candidate_rank integer NOT NULL CHECK (candidate_rank > 0),
			decision varchar(16) NOT NULL CHECK (decision IN ('approved', 'rejected')),
			reviewer_id varchar(128) NOT NULL CHECK (
				reviewer_id ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$'
			),
			reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 4096),
			-- json (rather than jsonb) preserves the exact reviewed evidence bytes
			-- whose SHA-256 is recorded alongside the append-only decision.
			evidence_json json NOT NULL CHECK (json_typeof(evidence_json) = 'object'),
			evidence_sha256 varchar(64) NOT NULL CHECK (evidence_sha256 ~ '^[0-9a-f]{64}$'),
			reviewed_at timestamp NOT NULL,
			UNIQUE (round_id, job_id)
		);

		CREATE UNIQUE INDEX competition_candidate_review_one_approval
		ON competition_candidate_review (round_id)
		WHERE decision = 'approved';

		CREATE INDEX competition_candidate_review_order
		ON competition_candidate_review (round_id, candidate_rank);

		CREATE TRIGGER competition_candidate_review_append_only
		BEFORE UPDATE OR DELETE ON competition_candidate_review
		FOR EACH ROW EXECUTE FUNCTION competition_append_only_guard();

		CREATE FUNCTION competition_candidate_review_insert_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_candidate_review_gate$
		DECLARE
			epoch_round competition_round%ROWTYPE;
			expected_rank bigint;
			unresolved_better bigint;
		BEGIN
			SELECT * INTO epoch_round
			FROM competition_round
			WHERE round_id = NEW.round_id;
			IF NOT FOUND OR epoch_round.canceled OR epoch_round.finalized_at IS NOT NULL OR
			   NEW.reviewed_at < epoch_round.closes_at OR EXISTS (
				SELECT 1 FROM competition_job
				WHERE round_id = NEW.round_id AND state IN ('queued', 'running')
			) OR EXISTS (
				SELECT 1 FROM competition_candidate_review
				WHERE round_id = NEW.round_id AND decision = 'approved'
			) THEN
				RAISE EXCEPTION 'competition epoch is not ready for candidate review';
			END IF;

			WITH eligible AS (
				SELECT job_id,
				       row_number() OVER (
				           ORDER BY (score_json->>'normalized_score')::numeric DESC,
				                    (score_json->>'raw_score')::numeric ASC,
				                    submitted_at, job_id
				       ) AS candidate_rank
				FROM competition_job
				WHERE round_id = NEW.round_id AND state = 'succeeded'
				  AND score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
				  AND score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
				  AND jsonb_typeof(score_json->'gates') = 'object'
				  AND score_json->'gates' <> '{}'::jsonb
				  AND NOT EXISTS (
				      SELECT 1 FROM jsonb_each(score_json->'gates') AS gate
				      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
				  )
			)
			SELECT candidate.candidate_rank,
			       count(better.job_id) FILTER (
			           WHERE NOT EXISTS (
			               SELECT 1 FROM competition_candidate_review AS prior_review
			               WHERE prior_review.round_id = NEW.round_id
			                 AND prior_review.job_id = better.job_id
			                 AND prior_review.decision = 'rejected'
			           )
			       )
			INTO expected_rank, unresolved_better
			FROM eligible AS candidate
			LEFT JOIN eligible AS better ON better.candidate_rank < candidate.candidate_rank
			WHERE candidate.job_id = NEW.job_id
			GROUP BY candidate.candidate_rank;

			IF expected_rank IS NULL OR NEW.candidate_rank <> expected_rank THEN
				RAISE EXCEPTION 'competition review job is not an eligible ranked candidate';
			END IF;
			IF unresolved_better <> 0 THEN
				RAISE EXCEPTION 'competition review skipped a higher-ranked candidate';
			END IF;
			RETURN NEW;
		END
		$competition_candidate_review_gate$;

		CREATE TRIGGER competition_candidate_review_ordered
		BEFORE INSERT ON competition_candidate_review
		FOR EACH ROW EXECUTE FUNCTION competition_candidate_review_insert_guard();

		CREATE FUNCTION competition_round_honesty_review_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_honesty_review_gate$
		BEGIN
			IF NEW.finalized_at IS NOT NULL AND OLD.finalized_at IS NULL THEN
				IF EXISTS (
					SELECT 1 FROM competition_job
					WHERE round_id = NEW.round_id AND state IN ('queued', 'running')
				) THEN
					RAISE EXCEPTION 'competition epoch still has active evaluations';
				END IF;
				IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (
					SELECT 1 FROM competition_candidate_review
					WHERE round_id = NEW.round_id AND job_id = NEW.winner_job_id
					  AND decision = 'approved'
				) THEN
					RAISE EXCEPTION 'competition winner has not passed honesty review';
				END IF;
				IF NEW.winner_job_id IS NULL AND EXISTS (
					SELECT 1
					FROM competition_job AS candidate
					WHERE candidate.round_id = NEW.round_id AND candidate.state = 'succeeded'
					  AND candidate.score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
					  AND candidate.score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
					  AND jsonb_typeof(candidate.score_json->'gates') = 'object'
					  AND candidate.score_json->'gates' <> '{}'::jsonb
					  AND NOT EXISTS (
					      SELECT 1 FROM jsonb_each(candidate.score_json->'gates') AS gate
					      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
					  )
					  AND NOT EXISTS (
					      SELECT 1 FROM competition_candidate_review AS review
					      WHERE review.round_id = NEW.round_id
					        AND review.job_id = candidate.job_id
					        AND review.decision = 'rejected'
					  )
				) THEN
					RAISE EXCEPTION 'competition epoch has an unresolved significant candidate';
				END IF;
			END IF;
			RETURN NEW;
		END
		$competition_round_honesty_review_gate$;

		CREATE TRIGGER competition_round_honesty_reviewed
		BEFORE UPDATE OF finalized_at, winner_job_id ON competition_round
		FOR EACH ROW EXECUTE FUNCTION competition_round_honesty_review_guard();
	`),

	// These migrations were originally added after the six competition
	// migrations above had already been executed by release-1.0 testnet. Keep
	// that published 593-migration prefix immutable: moving new migrations in
	// front of an applied suffix makes the numeric audit version name different
	// SQL and can both skip new DDL and replay old DDL.
	//
	// Net-escrow reconciliation reads one fresh bounded balance page immediately
	// before correcting Redis. Without this access path, every page would scan
	// all transfer_escrow history and the cure for the stale-global-snapshot
	// incident would be slower than the old scan. Build online because escrow
	// creation and settlement are continuous production writes.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_escrow_balance_contract
		 ON transfer_escrow (balance_id, contract_id)`,
		`CREATE INDEX IF NOT EXISTS transfer_escrow_balance_contract
		 ON transfer_escrow (balance_id, contract_id)`,
	),

	// Completing a processor payment must remain a small, durable transaction.
	// The old implementation updated every transfer_contract owned by the
	// payment before committing `completed = true`; large payouts timed out and
	// could remain locally unpaid after the transfer was already on chain. The
	// queue bit and UUID keyset cursor let the retention worker perform that
	// fanout in bounded, resumable transactions. Existing rows default to not
	// pending because the pre-deploy CompletePayment path stamped them inline.
	// Recently completed rows are queued defensively: this repairs any deadline
	// inherited from the former straggler rule while preserving the full seven
	// days after completion. The explicit reap-time backfill remains the repair
	// for older history.
	newSqlMigration(`
		/* account_payment_contract_retention_queue */
		ALTER TABLE account_payment
			ADD COLUMN contract_retention_cursor uuid NULL,
			ADD COLUMN contract_retention_pending bool NOT NULL DEFAULT false;

		UPDATE account_payment
		SET contract_retention_pending = true
		WHERE
			completed AND
			complete_time >= now() - interval '7 days'
	`),

	// The queue contains only newly completed payments, but account_payment is
	// append-only and large enough that polling it should never become a table
	// scan. Build online so payout writes continue during rollout.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS account_payment_contract_retention_pending
		 ON account_payment (complete_time, payment_id)
		 WHERE contract_retention_pending`,
		`CREATE INDEX IF NOT EXISTS account_payment_contract_retention_pending
		 ON account_payment (complete_time, payment_id)
		 WHERE contract_retention_pending`,
	),

	// A payment's retention cursor reads its contract ids in UUID order. The old
	// payment_id-only index found the rows but forced a potentially huge sort for
	// every batch; this covering order makes each keyset step an index range.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_escrow_sweep_payment_contract
		 ON transfer_escrow_sweep (payment_id, contract_id)`,
		`CREATE INDEX IF NOT EXISTS transfer_escrow_sweep_payment_contract
		 ON transfer_escrow_sweep (payment_id, contract_id)`,
	),

	// One release candidate briefly placed the four migrations above before the
	// already-published competition suffix. A testnet operator reached numeric
	// version 594 after replaying the workload migration, thereby skipping the
	// first new index when the historical order was restored. Repeating this
	// online, IF NOT EXISTS migration closes that exact durable partial state for
	// every affected database without blocking live escrow writes.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_escrow_balance_contract
		 ON transfer_escrow (balance_id, contract_id)`,
		`CREATE INDEX IF NOT EXISTS transfer_escrow_balance_contract
		 ON transfer_escrow (balance_id, contract_id)`,
	),

	newSqlMigration(migrationCatalogSchemaSQL),

	newCodeMigration("20260830_install_migration_catalog", migrationInstallCatalog),

	// ReconcileNetEscrow visits the roughly 1.8M active balances in bounded
	// pages, but transfer_escrow retains more than a billion historical rows.
	// Even a structural per-balance lateral lookup is slow when each range must
	// visit settled history and then fetch balance_byte_count from the heap.
	// `outcome IS NULL` remains the authoritative open-reservation test in the
	// query; `settled = false` is only its safe necessary prefilter because the
	// settled post runs after the contract outcome is claimed. The reverse need
	// not hold when a best-effort settled post is missed.
	//
	// Keep this online: transfer_escrow receives continuous production writes,
	// and the one-time build must not block escrow creation or settlement.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_escrow_unsettled_balance_contract
		 ON transfer_escrow (balance_id, contract_id)
		 INCLUDE (balance_byte_count)
		 WHERE settled = false`,
		`CREATE INDEX IF NOT EXISTS transfer_escrow_unsettled_balance_contract
		 ON transfer_escrow (balance_id, contract_id)
		 INCLUDE (balance_byte_count)
		 WHERE settled = false`,
	),

	// Reliability running sums used to omit blocks according to one median over
	// the caller's moving lookback. When a sustained fleet drop became the new
	// median, those blocks re-entered the score denominator without re-entering
	// the already-materialized numerator. Version 1 classifies each block against
	// its own immutable trailing neighborhood. Existing rows stay at version 0,
	// causing the first current Taskworker pass to re-anchor every lookback before
	// it publishes corrected scores. The next migration couples this marker to
	// each physical write so a mixed rollout cannot let an older Taskworker
	// preserve false version-1 trust.
	newSqlMigration(`
		ALTER TABLE client_reliability_running_window
		ADD COLUMN degraded_classification_version smallint NOT NULL DEFAULT 0
	`),

	// A mixed Taskworker rollout must not let a legacy writer silently retain a
	// version-1 marker while replacing the corresponding running sums with the
	// old moving-window classification. Current writers rotate an opaque token
	// in the same UPSERT as the bounds/version. A legacy writer does not know the
	// token, so this trigger resets its row to version 0 atomically with the
	// incompatible write. The next current writer must then re-anchor that
	// lookback before it can publish version 1 again. Keep this guard after the
	// rollout so an accidental rollback remains fail-safe.
	newSqlMigration(`
		ALTER TABLE client_reliability_running_window
		ADD COLUMN degraded_classification_write_token uuid NULL;

		CREATE FUNCTION client_reliability_running_window_classification_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $client_reliability_running_window_classification_guard$
		BEGIN
			IF TG_OP = 'INSERT' THEN
				IF NEW.degraded_classification_write_token IS NULL THEN
					NEW.degraded_classification_version = 0;
				END IF;
			ELSIF NEW.degraded_classification_write_token IS NULL OR
				NEW.degraded_classification_write_token IS NOT DISTINCT FROM
					OLD.degraded_classification_write_token THEN
				NEW.degraded_classification_version = 0;
			END IF;
			RETURN NEW;
		END
		$client_reliability_running_window_classification_guard$;

		CREATE TRIGGER client_reliability_running_window_classification_guard
		BEFORE INSERT OR UPDATE ON client_reliability_running_window
		FOR EACH ROW
		EXECUTE FUNCTION client_reliability_running_window_classification_guard()
	`),

	// A certificate-authentication failure cannot be represented safely as one
	// failed destination inside ok_count/total_count: a provider that forged one
	// TLS identity could still clear the 90% score. Keep the hard integrity bit
	// beside (but outside) the score. Appended after every published migration;
	// never insert migrations into the historical slice.
	newSqlMigration(`
		ALTER TABLE provider_egress_health
		ADD COLUMN tls_authentication_failure bool NOT NULL DEFAULT false;

		CREATE INDEX provider_egress_health_tls_authentication_failed
		ON provider_egress_health (client_id)
		WHERE tls_authentication_failure = true
	`),

	// Earnings phase: a device's stored consent for one fleet-binding
	// generation (WHITEPAPER §11.4). The operator fetches the assembled
	// calldata and submits it from their own key; the server sends nothing on
	// chain. Appended after every published migration.
	newSqlMigration(`
		CREATE TABLE st_fleet_binding_signature (
			client_id uuid NOT NULL,
			network_id uuid NOT NULL,
			generation bigint NOT NULL,
			hotkey bytea NOT NULL,
			digest bytea NOT NULL,
			binding_json text NOT NULL,
			client_signature bytea NOT NULL,
			hotkey_signature bytea NULL,
			create_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (client_id, generation)
		);

		CREATE INDEX st_fleet_binding_signature_network
		ON st_fleet_binding_signature (network_id, create_time DESC)
	`),

	// Once-per-epoch earnings notification claim: the first finalize path to
	// insert the epoch row sends the email; every other path and worker sees
	// the conflict and skips.
	newSqlMigration(`
		CREATE TABLE st_epoch_notification (
			epoch bigint NOT NULL,
			notify_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (epoch)
		)
	`),
	// All-time points leaderboard (android/POINTSLEADERBOARD.md). The opt-in is
	// separate from leaderboard_public, which only controls whether the network
	// NAME shows; emoji_tag is 1-6 emoji validated by connect/emoji.
	newSqlMigration(`
		ALTER TABLE network ADD COLUMN points_leaderboard_public boolean NOT NULL DEFAULT false
	`),
	newSqlMigration(`
		ALTER TABLE network ADD COLUMN emoji_tag text NULL
	`),
	// One header row per rebuild; the newest two snapshots are retained so a
	// cursor minted just before a rebuild still resolves.
	newSqlMigration(`
		CREATE TABLE network_points_leaderboard_snapshot (
			snapshot_id uuid NOT NULL,
			create_time timestamp NOT NULL DEFAULT now(),
			latest_epoch bigint NOT NULL,
			total_ranked bigint NOT NULL,

			PRIMARY KEY (snapshot_id)
		)
	`),
	// rank_* is the competition rank (1, 2, 2, 4) shown to users; pos_* is the
	// row_number of the same ordering, a total order the keyset cursor pages on.
	newSqlMigration(`
		CREATE TABLE network_points_leaderboard (
			snapshot_id uuid NOT NULL,
			network_id uuid NOT NULL,
			total_nano_points bigint NOT NULL,
			blocks_with_points int NOT NULL,
			streak int NOT NULL,
			longest_streak int NOT NULL,
			rank_points bigint NOT NULL,
			rank_blocks bigint NOT NULL,
			rank_streak bigint NOT NULL,
			pos_points bigint NOT NULL,
			pos_blocks bigint NOT NULL,
			pos_streak bigint NOT NULL,

			PRIMARY KEY (snapshot_id, network_id)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_points_leaderboard_pos_points ON network_points_leaderboard (snapshot_id, pos_points)
	`),
	newSqlMigration(`
		CREATE INDEX network_points_leaderboard_pos_blocks ON network_points_leaderboard (snapshot_id, pos_blocks)
	`),
	newSqlMigration(`
		CREATE INDEX network_points_leaderboard_pos_streak ON network_points_leaderboard (snapshot_id, pos_streak)
	`),

	// Every ST mirror row must belong to one exact EVM chain/coordinator
	// identity. Reusing a human deployment label while replacing a failed
	// testnet coordinator previously let old open epochs and checkpoints drive
	// writes against the new contract. Preserve those historical rows under a
	// non-active legacy namespace, replace collision-prone primary keys, and
	// remove defaults so all future writers must name their deployment.
	newSqlMigration(`
		ALTER TABLE st_epoch ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_payout_leaf ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_publish ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_event ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_chain_sync ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_head_binding ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_payout_artifact ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';

		ALTER TABLE st_epoch DROP CONSTRAINT st_epoch_pkey;
		ALTER TABLE st_epoch ADD PRIMARY KEY (deployment_key, epoch);

		ALTER TABLE st_payout_leaf DROP CONSTRAINT st_payout_leaf_pkey;
		ALTER TABLE st_payout_leaf DROP CONSTRAINT st_payout_leaf_epoch_no_id_coldkey_key;
		ALTER TABLE st_payout_leaf ADD PRIMARY KEY (deployment_key, epoch, no_id, leaf_index);
		ALTER TABLE st_payout_leaf ADD UNIQUE (deployment_key, epoch, no_id, coldkey);

		ALTER TABLE st_event DROP CONSTRAINT st_event_pkey;
		ALTER TABLE st_event ADD PRIMARY KEY (deployment_key, block_number, log_index);

		ALTER TABLE st_chain_sync DROP CONSTRAINT st_chain_sync_pkey;
		ALTER TABLE st_chain_sync ADD PRIMARY KEY (deployment_key, singleton_id);

		ALTER TABLE st_head_binding DROP CONSTRAINT st_head_binding_pkey;
		ALTER TABLE st_head_binding ADD PRIMARY KEY (deployment_key, ckey);

		ALTER TABLE st_payout_artifact DROP CONSTRAINT st_payout_artifact_pkey;
		ALTER TABLE st_payout_artifact ADD PRIMARY KEY (deployment_key, epoch, no_id);

		DROP INDEX st_epoch_status;
		CREATE INDEX st_epoch_status ON st_epoch (deployment_key, status, epoch);
		DROP INDEX st_publish_epoch_kind;
		CREATE INDEX st_publish_epoch_kind ON st_publish (deployment_key, epoch, kind, create_time);
		DROP INDEX st_event_kind_block;
		CREATE INDEX st_event_kind_block ON st_event (deployment_key, kind, block_number, log_index);
		DROP INDEX st_payout_leaf_client_epoch;
		CREATE INDEX st_payout_leaf_client_epoch ON st_payout_leaf (deployment_key, client_id, epoch, no_id);

		ALTER TABLE st_epoch ALTER COLUMN deployment_key DROP DEFAULT;
		ALTER TABLE st_payout_leaf ALTER COLUMN deployment_key DROP DEFAULT;
		ALTER TABLE st_publish ALTER COLUMN deployment_key DROP DEFAULT;
		ALTER TABLE st_event ALTER COLUMN deployment_key DROP DEFAULT;
		ALTER TABLE st_chain_sync ALTER COLUMN deployment_key DROP DEFAULT;
		ALTER TABLE st_head_binding ALTER COLUMN deployment_key DROP DEFAULT;
		ALTER TABLE st_payout_artifact ALTER COLUMN deployment_key DROP DEFAULT;
	`),

	// EVM nonces belong to one chain account, not to a human profile or
	// deployment label. Persist the exact coordinator identity beside every
	// intent and split the stable logical operation from its retry generation.
	// Existing rows remain auditable under the inactive legacy namespace.
	newSqlMigration(`
		ALTER TABLE st_transaction_intent
			ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy',
			ADD COLUMN logical_key varchar(255) NULL,
			ADD COLUMN generation int NOT NULL DEFAULT 0 CHECK (generation >= 0);

		UPDATE st_transaction_intent SET logical_key = intent_key;

		ALTER TABLE st_transaction_intent
			ALTER COLUMN deployment_key DROP DEFAULT,
			ALTER COLUMN logical_key SET NOT NULL,
			ALTER COLUMN generation DROP DEFAULT;
	`),

	// Fail closed if historical labels ever allocated the same Ethereum nonce:
	// silently choosing one signed transaction would strand or double-apply a
	// custody operation. Build online so unrelated service writes continue.
	newOnlineSqlMigration(
		`CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS st_transaction_intent_chain_account_nonce
		 ON st_transaction_intent (chain_id, from_address, nonce)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS st_transaction_intent_chain_account_nonce
		 ON st_transaction_intent (chain_id, from_address, nonce)`,
	),

	newOnlineSqlMigration(
		`CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS st_transaction_intent_logical_generation
		 ON st_transaction_intent (logical_key, generation)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS st_transaction_intent_logical_generation
		 ON st_transaction_intent (logical_key, generation)`,
	),

	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS st_transaction_intent_account_reconcile
		 ON st_transaction_intent (chain_id, from_address, nonce)
		 WHERE status IN ('prepared', 'signed', 'broadcast', 'mined', 'uncertain')`,
		`CREATE INDEX IF NOT EXISTS st_transaction_intent_account_reconcile
		 ON st_transaction_intent (chain_id, from_address, nonce)
		 WHERE status IN ('prepared', 'signed', 'broadcast', 'mined', 'uncertain')`,
	),

	// A configured genesis hash distinguishes a deliberate testnet reset that
	// reuses its EVM chain id. Without this final namespace component, durable
	// nonces from the old chain would strand every transaction on the reset.
	newSqlMigration(`
		ALTER TABLE st_transaction_intent
			ADD COLUMN genesis_hash varchar(66) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_transaction_intent
			ALTER COLUMN genesis_hash DROP DEFAULT;
	`),

	newOnlineSqlMigration(
		`CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS st_transaction_intent_genesis_account_nonce
		 ON st_transaction_intent (chain_id, genesis_hash, from_address, nonce)`,
		`CREATE UNIQUE INDEX IF NOT EXISTS st_transaction_intent_genesis_account_nonce
		 ON st_transaction_intent (chain_id, genesis_hash, from_address, nonce)`,
	),

	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS st_transaction_intent_chain_account_nonce`,
		`DROP INDEX IF EXISTS st_transaction_intent_chain_account_nonce`,
	),

	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS st_transaction_intent_account_reconcile`,
		`DROP INDEX IF EXISTS st_transaction_intent_account_reconcile`,
	),

	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS st_transaction_intent_account_reconcile_v2
		 ON st_transaction_intent (chain_id, genesis_hash, from_address, nonce)
		 WHERE status IN ('prepared', 'signed', 'broadcast', 'mined', 'uncertain')`,
		`CREATE INDEX IF NOT EXISTS st_transaction_intent_account_reconcile_v2
		 ON st_transaction_intent (chain_id, genesis_hash, from_address, nonce)
		 WHERE status IN ('prepared', 'signed', 'broadcast', 'mined', 'uncertain')`,
	),

	// Separate canonical chain outcomes from local integrity failures. Only a
	// finalized revert consumes the nonce while proving the requested contract
	// transition did not occur; cancellation and external consumption are also
	// terminal nonce outcomes used by account reconciliation.
	newSqlMigration(`
		ALTER TABLE st_transaction_intent
			DROP CONSTRAINT st_transaction_intent_status_check;
		ALTER TABLE st_transaction_intent
			ADD CONSTRAINT st_transaction_intent_status_check CHECK (
				status IN (
					'prepared', 'signed', 'broadcast', 'mined', 'finalized',
					'failed', 'uncertain', 'reverted', 'invalid', 'canceled', 'superseded'
				)
			);

		ALTER TABLE st_transaction_attempt
			DROP CONSTRAINT st_transaction_attempt_status_check;
		ALTER TABLE st_transaction_attempt
			ADD CONSTRAINT st_transaction_attempt_status_check CHECK (
				status IN (
					'signed', 'broadcast', 'mined', 'finalized', 'failed',
					'uncertain', 'replaced', 'reverted', 'invalid', 'canceled', 'superseded'
				)
			);
	`),

	// A stale-deployment nonce is retired with a signed self-transaction, never
	// by replaying its obsolete coordinator calldata. Keep that cancellation in
	// the same append-only attempt history so whichever same-nonce transaction
	// becomes canonical remains independently auditable.
	newSqlMigration(`
		ALTER TABLE st_transaction_attempt
			ADD COLUMN kind varchar(16) NOT NULL DEFAULT 'execution' CHECK (
				kind IN ('execution', 'cancellation')
			);
		ALTER TABLE st_transaction_attempt ALTER COLUMN kind DROP DEFAULT;
	`),

	// The original label-scoped nonce constraint is now both redundant and
	// wrong across a deliberate same-chain-id genesis reset. The exact genesis
	// account index above is the sole durable nonce uniqueness boundary.
	newSqlMigration(`
		ALTER TABLE st_transaction_intent
			DROP CONSTRAINT IF EXISTS st_transaction_intent_profile_deployment_id_chain_id_from_a_key;
	`),

	// Earnings notifications and operator-submitted fleet-binding signatures
	// were added on the local release line before ST mirror rows became scoped
	// by the exact chain/coordinator identity. Give those two durable artifacts
	// the same boundary so a replacement testnet deployment cannot suppress an
	// epoch notification or reuse consent signed for an earlier coordinator.
	newSqlMigration(`
		ALTER TABLE st_fleet_binding_signature
			ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';
		ALTER TABLE st_epoch_notification
			ADD COLUMN deployment_key varchar(96) NOT NULL DEFAULT 'legacy';

		ALTER TABLE st_fleet_binding_signature
			DROP CONSTRAINT st_fleet_binding_signature_pkey;
		ALTER TABLE st_fleet_binding_signature
			ADD PRIMARY KEY (deployment_key, client_id, generation);
		ALTER TABLE st_epoch_notification
			DROP CONSTRAINT st_epoch_notification_pkey;
		ALTER TABLE st_epoch_notification
			ADD PRIMARY KEY (deployment_key, epoch);

		DROP INDEX st_fleet_binding_signature_network;
		CREATE INDEX st_fleet_binding_signature_network
			ON st_fleet_binding_signature (deployment_key, network_id, create_time DESC);

		ALTER TABLE st_fleet_binding_signature ALTER COLUMN deployment_key DROP DEFAULT;
		ALTER TABLE st_epoch_notification ALTER COLUMN deployment_key DROP DEFAULT;
	`),

	// A transfer contract stores only its two endpoints, while a streamed path
	// can contain intermediary providers. Persist the stream association on the
	// contract and the intermediary client/network set by stream id so every
	// contract on that stream (including reverse companion contracts) settles
	// against the same durable participant set. Endpoint participants continue
	// to come from transfer_contract itself.
	newSqlMigration(`
		ALTER TABLE transfer_contract ADD COLUMN stream_id uuid NULL;

		CREATE TABLE contract_participant (
			stream_id uuid NOT NULL,
			client_id uuid NOT NULL,
			network_id uuid NOT NULL,

			PRIMARY KEY (stream_id, client_id)
		)
	`),

	// The orphan-participant sweep probes whether any retained contract still
	// references a stream. Existing rows are all NULL at migration time, making
	// this partial index cheap to introduce on the large contract table.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_contract_stream_id
		 ON transfer_contract (stream_id) WHERE stream_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS transfer_contract_stream_id
		 ON transfer_contract (stream_id) WHERE stream_id IS NOT NULL`,
	),

	// Epoch zero is a one-time API integration round. It exercises authenticated
	// admission and polling without entering the evaluator, ranking, fee, or
	// winner paths. Committing the first production epoch logically discards it;
	// retained rows and artifacts remain immutable evidence of the staging test.
	newSqlMigration(`
		ALTER TABLE competition_round
			ADD COLUMN staging boolean NOT NULL DEFAULT false;
		ALTER TABLE competition_round
			ALTER COLUMN staging DROP DEFAULT,
			DROP CONSTRAINT competition_round_epoch_positive,
			ADD CONSTRAINT competition_round_epoch_kind CHECK (
				(staging = true AND epoch_number = 0) OR
				(staging = false AND epoch_number > 0)
			);

		CREATE FUNCTION competition_round_staging_identity_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_staging_identity_guard$
		BEGIN
			IF OLD.staging IS DISTINCT FROM NEW.staging THEN
				RAISE EXCEPTION 'competition round staging identity changed';
			END IF;
			RETURN NEW;
		END
		$competition_round_staging_identity_guard$;

		CREATE TRIGGER competition_round_staging_identity_immutable
		BEFORE UPDATE OF staging ON competition_round
		FOR EACH ROW EXECUTE FUNCTION competition_round_staging_identity_guard();

		CREATE FUNCTION competition_staging_candidate_review_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_staging_candidate_review_guard$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM competition_round
				WHERE round_id = NEW.round_id AND staging = true
			) THEN
				RAISE EXCEPTION 'competition staging round cannot enter candidate review';
			END IF;
			RETURN NEW;
		END
		$competition_staging_candidate_review_guard$;

		CREATE TRIGGER competition_staging_candidate_review_blocked
		BEFORE INSERT ON competition_candidate_review
		FOR EACH ROW EXECUTE FUNCTION competition_staging_candidate_review_guard();

		CREATE FUNCTION competition_staging_finalization_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_staging_finalization_guard$
		BEGIN
			IF NEW.staging = true AND (
				NEW.finalized_at IS DISTINCT FROM OLD.finalized_at OR
				NEW.winner_job_id IS DISTINCT FROM OLD.winner_job_id
			) THEN
				RAISE EXCEPTION 'competition staging round cannot be finalized';
			END IF;
			RETURN NEW;
		END
		$competition_staging_finalization_guard$;

		CREATE TRIGGER competition_staging_finalization_blocked
		BEFORE UPDATE OF finalized_at, winner_job_id ON competition_round
		FOR EACH ROW EXECUTE FUNCTION competition_staging_finalization_guard();
	`),

	// Keep the exact provider allocation on the same atomic row as its account
	// payment. A NULL value explicitly denotes legacy single-attribution data;
	// the subnet reader accepts that fallback only for endpoint-backed contracts
	// without the stream aggregation marker; mutable stream membership is not
	// historical evidence of a sole provider.
	// Adding a nullable column does not rewrite the existing large sweep table.
	newSqlMigration(`
		ALTER TABLE transfer_escrow_sweep
			ADD COLUMN provider_payouts jsonb NULL;
		ALTER TABLE transfer_escrow_sweep
			ADD CONSTRAINT transfer_escrow_sweep_provider_payouts_shape CHECK (
				provider_payouts IS NULL OR (
					jsonb_typeof(provider_payouts) = 'array' AND
					jsonb_array_length(provider_payouts) > 0
				)
			) NOT VALID;
	`),

	// transfer_contract.open is equivalent to this CASE predicate, but the CASE
	// is a deliberate planner boundary. If ANALYZE observes no open rows, every
	// `WHERE open` and `WHERE outcome IS NULL` partial index is recorded with
	// reltuples=0 and an unrelated global index can look free. PostgreSQL cannot
	// derive either legacy predicate from the opaque CASE, so pair-scoped
	// readers remain inside this family. The redundant NOT NULL arm separates
	// pair and payer families. create_time preserves the earliest-origin order;
	// included columns cover the other pair readers without widening the btree
	// ordering key.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_contract_unresolved_source_pair_create_time
		 ON transfer_contract (source_id, destination_id, create_time)
		 INCLUDE (contract_id, companion_contract_id, transfer_byte_count, priority)
		 WHERE (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
		   AND source_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS transfer_contract_unresolved_source_pair_create_time
		 ON transfer_contract (source_id, destination_id, create_time)
		 INCLUDE (contract_id, companion_contract_id, transfer_byte_count, priority)
		 WHERE (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
		   AND source_id IS NOT NULL`,
	),

	// The endpoint-sync query has symmetric source/destination arms. Keeping a
	// reverse-key sibling lets PostgreSQL form an exact BitmapOr even when the
	// open-value statistics and all legacy open-partial sizes are false-zero.
	// It is also an exact (reversed) pair path if it competes with the source
	// index for a two-ended lookup.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_contract_unresolved_destination_pair_create_time
		 ON transfer_contract (destination_id, source_id, create_time)
		 INCLUDE (contract_id, companion_contract_id, transfer_byte_count, priority)
		 WHERE (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
		   AND destination_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS transfer_contract_unresolved_destination_pair_create_time
		 ON transfer_contract (destination_id, source_id, create_time)
		 INCLUDE (contract_id, companion_contract_id, transfer_byte_count, priority)
		 WHERE (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
		   AND destination_id IS NOT NULL`,
	),

	// The open-byte SUM is the third hot shape affected by the same false-zero
	// plan. Its predicate discriminator makes the pair indexes ineligible, and
	// the INCLUDE column keeps the aggregate index-only after visibility permits.
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_contract_unresolved_payer_transfer_byte_count
		 ON transfer_contract (payer_network_id)
		 INCLUDE (transfer_byte_count)
		 WHERE (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
		   AND payer_network_id IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS transfer_contract_unresolved_payer_transfer_byte_count
		 ON transfer_contract (payer_network_id)
		 INCLUDE (transfer_byte_count)
		 WHERE (CASE WHEN outcome IS NULL THEN dispute = false ELSE false END)
		   AND payer_network_id IS NOT NULL`,
	),

	// The legacy target of 10000 makes every ANALYZE sample three million rows.
	// On the billion-row production table, the 2026-09-08 incident showed that
	// this could run for hours under a read stampede and still miss the clustered
	// true values. The three preceding predicate/index families make pair and
	// payer plan selection independent of the generated-open sample. Keep a
	// still-above-default target for general estimates, but restore the table's
	// fixed one-million-change autoanalyze cadence without making each pass an
	// availability event.
	newSqlMigration(`
		ALTER TABLE transfer_contract
			ALTER COLUMN open SET STATISTICS 300,
			SET (
				autovacuum_analyze_scale_factor = 0,
				autovacuum_analyze_threshold = 1000000
			)
	`),

	// ----- onboarding program (mmm/onboarding/PLAN.md) -----

	// The welcome offer: one row per network, issued once, never re-issued.
	// expires_at = issued_at + onboarding.yml offer.validity_days. The purchase
	// paths stamp redeemed_at + store; the per-store redemption handles are fixed
	// at issue time.
	newSqlMigration(`
		CREATE TABLE network_onboarding_offer (
			network_id uuid NOT NULL,
			issued_at timestamp NOT NULL,
			expires_at timestamp NOT NULL,
			issued_by varchar(16) NOT NULL,
			surface varchar(32) NOT NULL DEFAULT '',
			tier varchar(32) NOT NULL DEFAULT '',
			percent_off int NOT NULL,
			months_free int NOT NULL,
			redeemed_at timestamp NULL,
			store varchar(16) NULL,
			stripe_coupon_id varchar(64) NULL,
			apple_offer_code varchar(64) NULL,
			play_offer_tag varchar(64) NULL,

			PRIMARY KEY (network_id)
		)
	`),

	// App Store Connect one-time offer code pool: loaded from the configured batch
	// csv (and, later, from App Store Connect batch generation), one code handed
	// to each issued offer.
	newSqlMigration(`
		CREATE TABLE network_onboarding_apple_offer_code (
			code varchar(64) NOT NULL,
			expires_at timestamp NOT NULL,
			network_id uuid NULL,
			assigned_at timestamp NULL,

			PRIMARY KEY (code)
		)
	`),

	newSqlMigration(`
		CREATE INDEX network_onboarding_apple_offer_code_available
		ON network_onboarding_apple_offer_code (expires_at, code)
		WHERE network_id IS NULL
	`),

	// Product events: POST /client/events (closed schema) plus the server-written
	// attribution and outcome events. props is the closed per-name prop set.
	// RETENTION: 400 days (model.OnboardingEventRetention); rows older than that
	// are pruned by the nightly results job.
	newSqlMigration(`
		CREATE TABLE network_onboarding_event (
			event_id uuid NOT NULL,
			network_id uuid NOT NULL,
			name varchar(64) NOT NULL,
			at timestamp NOT NULL,
			received_at timestamp NOT NULL,
			platform varchar(16) NOT NULL DEFAULT '',
			app_version varchar(64) NOT NULL DEFAULT '',
			locale varchar(32) NOT NULL DEFAULT '',
			tier varchar(32) NOT NULL DEFAULT '',
			path varchar(8) NOT NULL DEFAULT '',
			experiment varchar(64) NOT NULL DEFAULT '',
			variant varchar(64) NOT NULL DEFAULT '',
			session varchar(64) NOT NULL DEFAULT '',
			props jsonb NULL,

			PRIMARY KEY (event_id)
		)
	`),

	newSqlMigration(`
		CREATE INDEX network_onboarding_event_network_id_at
		ON network_onboarding_event (network_id, at)
	`),

	newSqlMigration(`
		CREATE INDEX network_onboarding_event_name_at
		ON network_onboarding_event (name, at)
	`),

	// The regional price tier a subscription row was sold at (pro.yml
	// pro.price_tiers name), recorded by every purchase path from now on.
	newSqlMigration(`
		ALTER TABLE subscription_renewal ADD COLUMN price_tier varchar(32) NULL
	`),

	// The Stripe customer's billing country (upper-case ISO alpha-2), cached from
	// the card's billing details so the plan response resolves the price tier
	// without a Stripe API call.
	newSqlMigration(`
		ALTER TABLE stripe_customer ADD COLUMN billing_country varchar(2) NULL
	`),

	// ----- onboarding campaign (mmm/onboarding/PLAN.md "THE EMAIL SEQUENCE") -----
	// One row per network: which path it is on (A saw the in-app offer, B did
	// not), whether it can receive email at all, the local time zone and locale
	// used to place and render the sends, the email.sequence experiment variant,
	// when each step went out, what is scheduled next, and why it stopped.
	newSqlMigration(`
		CREATE TABLE network_onboarding (
			network_id uuid NOT NULL,
			created_at timestamp NOT NULL,
			path varchar(1) NOT NULL DEFAULT '',
			email bool NOT NULL,
			time_zone varchar(64) NOT NULL DEFAULT '',
			platform varchar(16) NOT NULL DEFAULT '',
			locale varchar(32) NOT NULL DEFAULT '',
			country varchar(2) NOT NULL DEFAULT '',
			experiment_id varchar(64) NOT NULL DEFAULT '',
			email_variant varchar(64) NOT NULL DEFAULT '',
			e1_sent_at timestamp NULL,
			e2_sent_at timestamp NULL,
			e3_sent_at timestamp NULL,
			e4_sent_at timestamp NULL,
			e5_sent_at timestamp NULL,
			last_step varchar(8) NOT NULL DEFAULT '',
			next_step varchar(8) NOT NULL DEFAULT '',
			next_send_at timestamp NULL,
			exit_reason varchar(32) NOT NULL DEFAULT '',
			exited_at timestamp NULL,
			bounced bool NOT NULL DEFAULT false,
			complained bool NOT NULL DEFAULT false,
			complained_step varchar(8) NOT NULL DEFAULT '',
			send_failures int NOT NULL DEFAULT 0,
			last_send_error varchar(256) NOT NULL DEFAULT '',
			PRIMARY KEY (network_id)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_onboarding_next_send_at
		ON network_onboarding (next_send_at)
		WHERE next_send_at IS NOT NULL
	`),
	// One row per campaign email sent through Brevo, keyed by Brevo's message id
	// so the transactional webhook events (delivered/opened/click/bounce/
	// complaint) can be attributed to the network and step.
	newSqlMigration(`
		CREATE TABLE network_onboarding_email (
			message_id varchar(256) NOT NULL,
			network_id uuid NOT NULL,
			step varchar(8) NOT NULL,
			template varchar(32) NOT NULL,
			variant varchar(32) NOT NULL,
			experiment varchar(64) NOT NULL DEFAULT '',
			experiment_variant varchar(64) NOT NULL DEFAULT '',
			template_id int NOT NULL,
			locale varchar(32) NOT NULL DEFAULT '',
			sent_at timestamp NOT NULL,
			PRIMARY KEY (message_id)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_onboarding_email_network_id_sent_at
		ON network_onboarding_email (network_id, sent_at)
	`),
	// onboarding results (PLAN.md "OPTIMIZATION LOOP" §3): the nightly aggregate
	// per (cohort day, experiment, variant, surface, platform, tier, path).
	// Counts are networks. matured_days is the cohort's age at computation.
	newSqlMigration(`
		CREATE TABLE onboarding_results_daily (
			cohort_day timestamp NOT NULL,
			experiment varchar(64) NOT NULL,
			variant varchar(64) NOT NULL,
			surface varchar(64) NOT NULL,
			platform varchar(32) NOT NULL,
			tier varchar(32) NOT NULL,
			path varchar(16) NOT NULL,
			exposures int NOT NULL DEFAULT 0,
			sent int NOT NULL DEFAULT 0,
			delivered int NOT NULL DEFAULT 0,
			opened int NOT NULL DEFAULT 0,
			clicked int NOT NULL DEFAULT 0,
			landing_clicked int NOT NULL DEFAULT 0,
			app_open_48h int NOT NULL DEFAULT 0,
			connect_7d int NOT NULL DEFAULT 0,
			widget_7d int NOT NULL DEFAULT 0,
			feedback_7d int NOT NULL DEFAULT 0,
			pro_start_14d int NOT NULL DEFAULT 0,
			trial_to_paid_35d int NOT NULL DEFAULT 0,
			refund_60d int NOT NULL DEFAULT 0,
			retention_d7 int NOT NULL DEFAULT 0,
			retention_d30 int NOT NULL DEFAULT 0,
			unsubscribe int NOT NULL DEFAULT 0,
			complaint int NOT NULL DEFAULT 0,
			matured_days int NOT NULL DEFAULT 0,
			computed_at timestamp NOT NULL,
			PRIMARY KEY (cohort_day, experiment, variant, surface, platform, tier, path)
		)
	`),
	// experiment-state overlay (§5): a paused variant is served control without
	// editing the registry. Written by the guardrail check and bringyourctl.
	newSqlMigration(`
		CREATE TABLE network_onboarding_experiment_state (
			experiment_id varchar(64) NOT NULL,
			variant varchar(64) NOT NULL,
			status varchar(16) NOT NULL,
			reason varchar(256) NOT NULL DEFAULT '',
			updated_at timestamp NOT NULL,
			PRIMARY KEY (experiment_id, variant)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_onboarding_created_at
		ON network_onboarding (created_at)
	`),

	// Preserve operator-signed key history independently of mutable Redis
	// projection and retire current access atomically with client deletion.
	newSqlMigration(clientKeyHistorySchemaSQL),

	// Staging is an independently numbered, repeatable pre-production era. Its
	// jobs traverse the real evaluator and become public after close and drain,
	// but can never enter honesty review, select a winner, or consume one of the
	// six production epoch identities. The existing epoch-zero row remains the
	// first immutable staging record.
	newSqlMigration(`
		DROP TRIGGER competition_staging_finalization_blocked ON competition_round;
		DROP FUNCTION competition_staging_finalization_guard();

		ALTER TABLE competition_round
			DROP CONSTRAINT competition_round_epoch_kind,
			ADD CONSTRAINT competition_round_epoch_kind CHECK (
				(staging = true AND epoch_number >= 0) OR
				(staging = false AND epoch_number > 0)
			);

		DROP INDEX competition_round_epoch_identity;
		CREATE UNIQUE INDEX competition_round_epoch_identity
		ON competition_round (competition_id, staging, epoch_number);

		CREATE UNIQUE INDEX competition_round_one_active_staging
		ON competition_round (competition_id)
		WHERE staging = true AND canceled = false AND finalized_at IS NULL;

		CREATE OR REPLACE FUNCTION competition_round_honesty_review_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_honesty_review_gate$
		BEGIN
			IF NEW.finalized_at IS NOT NULL AND OLD.finalized_at IS NULL THEN
				IF EXISTS (
					SELECT 1 FROM competition_job
					WHERE round_id = NEW.round_id AND state IN ('queued', 'running')
				) THEN
					RAISE EXCEPTION 'competition epoch still has active evaluations';
				END IF;
				IF NEW.staging = true THEN
					IF NEW.winner_job_id IS NOT NULL THEN
						RAISE EXCEPTION 'competition staging round cannot select a winner';
					END IF;
					RETURN NEW;
				END IF;
				IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (
					SELECT 1 FROM competition_candidate_review
					WHERE round_id = NEW.round_id AND job_id = NEW.winner_job_id
					  AND decision = 'approved'
				) THEN
					RAISE EXCEPTION 'competition winner has not passed honesty review';
				END IF;
				IF NEW.winner_job_id IS NULL AND EXISTS (
					SELECT 1
					FROM competition_job AS candidate
					WHERE candidate.round_id = NEW.round_id AND candidate.state = 'succeeded'
					  AND candidate.score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
					  AND candidate.score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
					  AND jsonb_typeof(candidate.score_json->'gates') = 'object'
					  AND candidate.score_json->'gates' <> '{}'::jsonb
					  AND NOT EXISTS (
					      SELECT 1 FROM jsonb_each(candidate.score_json->'gates') AS gate
					      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
					  )
					  AND NOT EXISTS (
					      SELECT 1 FROM competition_candidate_review AS review
					      WHERE review.round_id = NEW.round_id
					        AND review.job_id = candidate.job_id
					        AND review.decision = 'rejected'
					  )
				) THEN
					RAISE EXCEPTION 'competition epoch has an unresolved significant candidate';
				END IF;
			END IF;
			RETURN NEW;
		END
		$competition_round_honesty_review_gate$;
	`),

	// Closing a staging admission early must not rewrite its published schedule
	// or workload commitment. This one-way marker is serialized with admission;
	// queued work remains eligible and finalization may occur after the marker.
	newSqlMigration(`
		ALTER TABLE competition_round
			ADD COLUMN admission_closed_at timestamp NULL,
			ADD CONSTRAINT competition_round_admission_closed_kind CHECK (
				admission_closed_at IS NULL OR (
					staging = true AND
					opens_at <= admission_closed_at AND
					admission_closed_at <= closes_at
				)
			);

		CREATE OR REPLACE FUNCTION competition_round_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_epoch_lifecycle_guard$
		BEGIN
			IF OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.competition_id IS DISTINCT FROM NEW.competition_id OR
			   OLD.epoch_number IS DISTINCT FROM NEW.epoch_number OR
			   OLD.workload_commitment IS DISTINCT FROM NEW.workload_commitment OR
			   OLD.seed_nonce IS DISTINCT FROM NEW.seed_nonce OR
			   OLD.seed_ciphertext IS DISTINCT FROM NEW.seed_ciphertext OR
			   OLD.providers_sha256 IS DISTINCT FROM NEW.providers_sha256 OR
			   OLD.providers_path IS DISTINCT FROM NEW.providers_path OR
			   OLD.policy_json IS DISTINCT FROM NEW.policy_json OR
			   OLD.opens_at IS DISTINCT FROM NEW.opens_at OR
			   OLD.closes_at IS DISTINCT FROM NEW.closes_at OR
			   OLD.reveal_at IS DISTINCT FROM NEW.reveal_at OR
			   OLD.created_at IS DISTINCT FROM NEW.created_at OR
			   (OLD.admission_closed_at IS NOT NULL AND
			       OLD.admission_closed_at IS DISTINCT FROM NEW.admission_closed_at) OR
			   (OLD.canceled AND NOT NEW.canceled) OR
			   (OLD.finalized_at IS NOT NULL AND (
			       OLD.finalized_at IS DISTINCT FROM NEW.finalized_at OR
			       OLD.winner_job_id IS DISTINCT FROM NEW.winner_job_id
			   )) OR
			   (NEW.finalized_at IS NULL AND NEW.winner_job_id IS NOT NULL) OR
			   (NEW.finalized_at IS NOT NULL AND
			       NEW.finalized_at < COALESCE(NEW.admission_closed_at, NEW.closes_at))
			THEN
				RAISE EXCEPTION 'competition round immutable fields changed';
			END IF;
			IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM competition_job AS job
				WHERE job.job_id = NEW.winner_job_id
				  AND job.round_id = NEW.round_id
				  AND job.state = 'succeeded'
				  AND (job.score_json->>'placeable')::boolean
				  AND (job.score_json->>'takeover_eligible')::boolean
			) THEN
				RAISE EXCEPTION 'competition winner is not an eligible job in this round';
			END IF;
			RETURN NEW;
		END
		$competition_epoch_lifecycle_guard$;
	`),

	// A zero blocks/streak value is meaningful only after at least one finalized
	// ST epoch was available to the rebuild. Keep that availability on the
	// snapshot so API clients never render missing chain history as real zeroes.
	newSqlMigration(`
		ALTER TABLE network_points_leaderboard_snapshot
		ADD COLUMN epoch_metrics_available boolean NOT NULL DEFAULT false
	`),

	// One privacy-safe row per onboarding email send cohort and bounded
	// dimension tuple. Counts are distinct networks, not events. A recurring
	// task refreshes recent send days so late Brevo events and downstream app
	// engagement mature in place; Grafana exports only step/outcome totals.
	newSqlMigration(`
		CREATE TABLE onboarding_email_tracker_daily (
			send_day timestamp NOT NULL,
			step varchar(8) NOT NULL,
			template varchar(32) NOT NULL,
			variant varchar(32) NOT NULL,
			experiment varchar(64) NOT NULL DEFAULT '',
			experiment_variant varchar(64) NOT NULL DEFAULT '',
			platform varchar(16) NOT NULL DEFAULT '',
			path varchar(8) NOT NULL DEFAULT '',
			sent bigint NOT NULL DEFAULT 0,
			delivered bigint NOT NULL DEFAULT 0,
			opened bigint NOT NULL DEFAULT 0,
			clicked bigint NOT NULL DEFAULT 0,
			landing_clicked bigint NOT NULL DEFAULT 0,
			app_opened bigint NOT NULL DEFAULT 0,
			connected bigint NOT NULL DEFAULT 0,
			widget_added bigint NOT NULL DEFAULT 0,
			feedback_submitted bigint NOT NULL DEFAULT 0,
			pro_started bigint NOT NULL DEFAULT 0,
			engaged bigint NOT NULL DEFAULT 0,
			bounced bigint NOT NULL DEFAULT 0,
			unsubscribed bigint NOT NULL DEFAULT 0,
			complained bigint NOT NULL DEFAULT 0,
			attribution_ambiguous bigint NOT NULL DEFAULT 0,
			computed_at timestamp NOT NULL,
			CHECK (step IN ('e1', 'e2', 'e3', 'e4', 'e5')),
			CHECK (
				sent >= 0 AND delivered >= 0 AND opened >= 0 AND clicked >= 0 AND
				landing_clicked >= 0 AND app_opened >= 0 AND connected >= 0 AND
				widget_added >= 0 AND feedback_submitted >= 0 AND pro_started >= 0 AND
				engaged >= 0 AND bounced >= 0 AND unsubscribed >= 0 AND
				complained >= 0 AND attribution_ambiguous >= 0
			),
			PRIMARY KEY (
				send_day, step, template, variant, experiment,
				experiment_variant, platform, path
			)
		)
	`),
	newOnlineSqlMigration(`
		CREATE INDEX CONCURRENTLY network_onboarding_email_sent_at
		ON network_onboarding_email (sent_at, network_id, step)
	`, `
		CREATE INDEX network_onboarding_email_sent_at
		ON network_onboarding_email (sent_at, network_id, step)
	`),

	// The provider full-probe scheduler takes a bounded stale-health head in
	// measured-at order and merges it with the independently indexed stale-
	// location head in Go. Keep the complete cutoff/order key in one index so
	// that urgent health selection does not restore the fleet-wide sort the
	// split scheduler was designed to avoid. Appended after every published
	// migration; never insert this into the historical slice.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_egress_health_measured_at_client_id
	`, `
		CREATE INDEX CONCURRENTLY provider_egress_health_measured_at_client_id
		ON provider_egress_health (measured_at, client_id)
	`, `
		DROP INDEX IF EXISTS provider_egress_health_measured_at_client_id;
		CREATE INDEX provider_egress_health_measured_at_client_id
		ON provider_egress_health (measured_at, client_id)
	`),
	// IPv6 dual-stack (connect/IPV6.md A3, A8). ip_version is the family the
	// connection was observed to arrive on (4 or 6; 0 on rows written before
	// this migration). ip_family_intent is the family a family-pinned platform
	// transport declared it intends to prove (4 or 6; 0 is a legacy,
	// family-agnostic transport, which the reliability aggregation counts as
	// v4). A declared intent proves its family only when the observed family
	// agrees; the row keeps both so the rule is applied at aggregation time.
	newSqlMigration(`
		ALTER TABLE network_client_connection
		ADD COLUMN ip_version smallint NOT NULL DEFAULT 0
	`),
	newSqlMigration(`
		ALTER TABLE network_client_connection
		ADD COLUMN ip_family_intent smallint NOT NULL DEFAULT 0
	`),
	// The per-client aggregate of the rule above: which families this client
	// has proven with a currently connected connection. Both false on rows
	// written before this migration, which the score export reads as v4-only.
	newSqlMigration(`
		ALTER TABLE network_client_location_reliability
		ADD COLUMN ipv4_proven bool NOT NULL DEFAULT false
	`),
	newSqlMigration(`
		ALTER TABLE network_client_location_reliability
		ADD COLUMN ipv6_proven bool NOT NULL DEFAULT false
	`),

	// Extender directory (connect/EXTENDER.md C1). One row per activated
	// extender identity key, one address row per family it was probed on, and
	// one publish row per signed record or revocation waiting for the gossip
	// service to drain it.
	newSqlMigration(`
		CREATE TABLE network_extender (
			extender_id uuid NOT NULL,
			network_id uuid NOT NULL,
			client_id uuid NOT NULL,
			public_key bytea NOT NULL UNIQUE,
			create_time timestamp NOT NULL,
			tcp_port int NOT NULL DEFAULT 443,
			udp_port int NOT NULL DEFAULT 443,
			dns_port int NOT NULL DEFAULT 53,
			dns_tld varchar NOT NULL DEFAULT 'ur.xyz.',
			country_code varchar NOT NULL DEFAULT '',
			active bool NOT NULL DEFAULT false,
			revoke_time timestamp NULL,
			record_issue_time timestamp NULL,

			PRIMARY KEY (extender_id)
		)
	`),
	newSqlMigration(`
		CREATE TABLE network_extender_address (
			extender_id uuid NOT NULL,
			ip_version smallint NOT NULL,
			ip inet NOT NULL,
			carriers varchar NOT NULL,
			activate_time timestamp NOT NULL,
			last_probe_time timestamp NULL,
			last_probe_success_time timestamp NULL,
			consecutive_probe_failures int NOT NULL DEFAULT 0,
			active bool NOT NULL DEFAULT true,
			last_publish_time timestamp NULL,

			PRIMARY KEY (extender_id, ip_version)
		);
		CREATE INDEX network_extender_address_active_last_publish_time
		ON network_extender_address (active, last_publish_time)
	`),
	newSqlMigration(`
		CREATE TABLE network_extender_publish (
			publish_id uuid NOT NULL,
			extender_id uuid NOT NULL,
			kind smallint NOT NULL,
			message bytea NOT NULL,
			create_time timestamp NOT NULL,
			published_time timestamp NULL,

			PRIMARY KEY (publish_id)
		);
		CREATE INDEX network_extender_publish_published_time_create_time
		ON network_extender_publish (published_time, create_time)
	`),

	// Contract parties (connect/EXTENDER.md J1, J2). extender_id is the active
	// extender whose address the connection arrived from, or null when the
	// caller address matched none, which is the common case. The index is the
	// per-endpoint read the contract insert does: the distinct extenders of a
	// client's currently connected connections.
	newSqlMigration(`
		ALTER TABLE network_client_connection
		ADD COLUMN extender_id uuid NULL
	`),
	newSqlMigration(`
		CREATE INDEX network_client_connection_client_id_connected_extender_id
		ON network_client_connection (client_id, connected, extender_id)
	`),

	// The extender parties of one contract, zero to many per side. client_id
	// and network_id are the extender's provider client and network, copied so
	// settlement pays the participant set without joining the directory. The
	// rows are deleted with the contract.
	newSqlMigration(`
		CREATE TABLE contract_extender (
			contract_id uuid NOT NULL,
			extender_id uuid NOT NULL,
			party varchar(16) NOT NULL,
			client_id uuid NOT NULL,
			network_id uuid NOT NULL,

			PRIMARY KEY (contract_id, extender_id, party)
		)
	`),

	// The dns carrier ports one address answered on (connect/EXTENDER.md L2),
	// comma separated and ascending, which is the order a client dials them
	// in. Empty when the dns carrier was not offered, which is also what every
	// address activated before this column carries.
	newSqlMigration(`
		ALTER TABLE network_extender_address
		ADD COLUMN dns_ports varchar NOT NULL DEFAULT ''
	`),

	// The location the extender was last activated from
	// (connect/EXTENDER.md M1), resolved from the activating address the same
	// way a connection's is and stored beside country_code so the map and the
	// by-country gauge read a named location rather than a bare code. All four
	// are nullable: a country-only lookup has no city and no region, a lookup
	// that fails has none of them, and an activation must never fail to store
	// for either reason. Rows written before these columns carry null until
	// their next activation, which the 24 hour re-activation guarantees within
	// a day.
	newSqlMigration(`
		ALTER TABLE network_extender
		ADD COLUMN location_id uuid NULL
	`),
	newSqlMigration(`
		ALTER TABLE network_extender
		ADD COLUMN city_location_id uuid NULL
	`),
	newSqlMigration(`
		ALTER TABLE network_extender
		ADD COLUMN region_location_id uuid NULL
	`),
	newSqlMigration(`
		ALTER TABLE network_extender
		ADD COLUMN country_location_id uuid NULL
	`),

	// The creation time of a contract's extender parties
	// (connect/EXTENDER.md M3). The insert copies the contract's own
	// create_time into every party row (contractExtenderInsertSql), so the
	// hourly counts bucket a contract and its parties at the same instant; the
	// default covers a row inserted without a value. The index makes the
	// hourly count of contracts with an extender party a range scan of this
	// small table rather than an existence probe per contract.
	newSqlMigration(`
		ALTER TABLE contract_extender
		ADD COLUMN create_time timestamp NOT NULL DEFAULT now()
	`),
	newSqlMigration(`
		CREATE INDEX contract_extender_create_time_contract_id
		ON contract_extender (create_time, contract_id)
	`),
	// The wallet-challenge attempt limiter no longer counts per source port --
	// a limit that a client could evade by reconnecting was no limit at all --
	// so it now counts on (client_address_hash, attempt_time). The existing
	// index leads with (client_address_hash, client_address_port, ...), which
	// leaves attempt_time non-contiguous for that query and degrades it to a
	// scan of every attempt ever recorded for the address. CONCURRENTLY
	// because the limiter writes this table on every wallet-challenge request.
	newOnlineSqlMigration(`
		CREATE INDEX CONCURRENTLY wallet_auth_challenge_attempt_client_address_hash_attempt_time
		ON wallet_auth_challenge_attempt (client_address_hash, attempt_time)
	`, `
		CREATE INDEX wallet_auth_challenge_attempt_client_address_hash_attempt_time
		ON wallet_auth_challenge_attempt (client_address_hash, attempt_time)
	`),

	// One exact scorer-owned control is frozen on the first complete measured
	// attempt in each competition round. Later jobs authenticate these bytes and
	// skip incumbent execution, so absolute candidate latency is comparable
	// across the epoch. Append after every published migration; never move this
	// into the historical competition block above.
	newSqlMigration(`
		CREATE TABLE competition_round_baseline (
			round_id uuid PRIMARY KEY REFERENCES competition_round(round_id),
			baseline_json bytea NOT NULL CHECK (
				octet_length(baseline_json) BETWEEN 1 AND 1048576
			),
			baseline_sha256 char(64) NOT NULL CHECK (
				baseline_sha256 ~ '^[0-9a-f]{64}$'
			),
			source_job_id uuid NOT NULL REFERENCES competition_job(job_id),
			source_attempt integer NOT NULL CHECK (source_attempt > 0),
			source_artifact_manifest_sha256 char(64) NOT NULL CHECK (
				source_artifact_manifest_sha256 ~ '^[0-9a-f]{64}$'
			),
			base_sha char(40) NOT NULL CHECK (base_sha ~ '^[0-9a-f]{40}$'),
			providers_sha256 char(64) NOT NULL CHECK (providers_sha256 ~ '^[0-9a-f]{64}$'),
			evaluator_image_digest varchar(71) NOT NULL CHECK (
				evaluator_image_digest ~ '^sha256:[0-9a-f]{64}$'
			),
			scorer_version varchar(64) NOT NULL,
			hardware_id varchar(128) NOT NULL,
			host_qualification_sha256 char(64) NOT NULL CHECK (
				host_qualification_sha256 ~ '^[0-9a-f]{64}$'
			),
			created_at timestamp NOT NULL
		);

		CREATE FUNCTION competition_round_baseline_insert_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_baseline_insert_guard$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM competition_job
				WHERE job_id = NEW.source_job_id AND round_id = NEW.round_id
				  AND attempt_count >= NEW.source_attempt
			) THEN
				RAISE EXCEPTION 'competition round baseline source does not belong to its round attempt';
			END IF;
			RETURN NEW;
		END
		$competition_round_baseline_insert_guard$;

		CREATE TRIGGER competition_round_baseline_source_guard
		BEFORE INSERT ON competition_round_baseline
		FOR EACH ROW EXECUTE FUNCTION competition_round_baseline_insert_guard();

		CREATE TRIGGER competition_round_baseline_append_only
		BEFORE UPDATE OR DELETE ON competition_round_baseline
		FOR EACH ROW EXECUTE FUNCTION competition_append_only_guard();
	`),

	// A shared baseline makes normalized score a display transformation of the
	// same control for every job. Make the database honesty-review order state
	// the actual competition rule directly: lowest absolute candidate latency,
	// then deterministic admission identity.
	newSqlMigration(`
		CREATE OR REPLACE FUNCTION competition_candidate_review_insert_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_candidate_review_gate$
		DECLARE
			epoch_round competition_round%ROWTYPE;
			expected_rank bigint;
			unresolved_better bigint;
		BEGIN
			SELECT * INTO epoch_round
			FROM competition_round
			WHERE round_id = NEW.round_id;
			IF NOT FOUND OR epoch_round.canceled OR epoch_round.finalized_at IS NOT NULL OR
			   NEW.reviewed_at < epoch_round.closes_at OR EXISTS (
				SELECT 1 FROM competition_job
				WHERE round_id = NEW.round_id AND state IN ('queued', 'running')
			) OR EXISTS (
				SELECT 1 FROM competition_candidate_review
				WHERE round_id = NEW.round_id AND decision = 'approved'
			) THEN
				RAISE EXCEPTION 'competition epoch is not ready for candidate review';
			END IF;

			WITH eligible AS (
				SELECT job_id,
				       row_number() OVER (
				           ORDER BY (score_json->>'raw_score')::numeric ASC,
				                    submitted_at, job_id
				       ) AS candidate_rank
				FROM competition_job
				WHERE round_id = NEW.round_id AND state = 'succeeded'
				  AND score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
				  AND score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
				  AND jsonb_typeof(score_json->'gates') = 'object'
				  AND score_json->'gates' <> '{}'::jsonb
				  AND NOT EXISTS (
				      SELECT 1 FROM jsonb_each(score_json->'gates') AS gate
				      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
				  )
			)
			SELECT candidate.candidate_rank,
			       count(better.job_id) FILTER (
			           WHERE NOT EXISTS (
			               SELECT 1 FROM competition_candidate_review AS prior_review
			               WHERE prior_review.round_id = NEW.round_id
			                 AND prior_review.job_id = better.job_id
			                 AND prior_review.decision = 'rejected'
			           )
			       )
			INTO expected_rank, unresolved_better
			FROM eligible AS candidate
			LEFT JOIN eligible AS better ON better.candidate_rank < candidate.candidate_rank
			WHERE candidate.job_id = NEW.job_id
			GROUP BY candidate.candidate_rank;

			IF expected_rank IS NULL OR NEW.candidate_rank <> expected_rank THEN
				RAISE EXCEPTION 'competition review job is not an eligible ranked candidate';
			END IF;
			IF unresolved_better <> 0 THEN
				RAISE EXCEPTION 'competition review skipped a higher-ranked candidate';
			END IF;
			RETURN NEW;
		END
		$competition_candidate_review_gate$;
	`),

	// Baseline presence is the immutable ranking-policy discriminator. Preserve
	// legacy normalized ordering and prevent a shared control from being added
	// retroactively to scored legacy history or a terminal round.
	newSqlMigration(`
		CREATE OR REPLACE FUNCTION competition_round_baseline_insert_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_baseline_insert_guard$
		BEGIN
			IF EXISTS (
				SELECT 1 FROM competition_round
				WHERE round_id = NEW.round_id AND (canceled OR finalized_at IS NOT NULL)
			) THEN
				RAISE EXCEPTION 'competition round baseline cannot be attached after finalization or cancellation';
			END IF;
			IF NOT EXISTS (
				SELECT 1 FROM competition_round_baseline WHERE round_id = NEW.round_id
			) AND EXISTS (
				SELECT 1 FROM competition_job WHERE round_id = NEW.round_id AND state = 'succeeded'
			) THEN
				RAISE EXCEPTION 'competition round baseline cannot replace legacy ranking policy';
			END IF;
			IF NOT EXISTS (
				SELECT 1 FROM competition_job
				WHERE job_id = NEW.source_job_id AND round_id = NEW.round_id
				  AND state = 'running' AND attempt_count >= NEW.source_attempt
			) THEN
				RAISE EXCEPTION 'competition round baseline source does not belong to its round attempt';
			END IF;
			RETURN NEW;
		END
		$competition_round_baseline_insert_guard$;

		CREATE OR REPLACE FUNCTION competition_candidate_review_insert_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_candidate_review_gate$
		DECLARE
			epoch_round competition_round%ROWTYPE;
			expected_rank bigint;
			unresolved_better bigint;
		BEGIN
			SELECT * INTO epoch_round
			FROM competition_round
			WHERE round_id = NEW.round_id;
			IF NOT FOUND OR epoch_round.canceled OR epoch_round.finalized_at IS NOT NULL OR
			   NEW.reviewed_at < epoch_round.closes_at OR EXISTS (
				SELECT 1 FROM competition_job
				WHERE round_id = NEW.round_id AND state IN ('queued', 'running')
			) OR EXISTS (
				SELECT 1 FROM competition_candidate_review
				WHERE round_id = NEW.round_id AND decision = 'approved'
			) THEN
				RAISE EXCEPTION 'competition epoch is not ready for candidate review';
			END IF;

			WITH eligible AS (
				SELECT job_id,
				       row_number() OVER (
				           ORDER BY CASE WHEN NOT EXISTS (
				                        SELECT 1 FROM competition_round_baseline WHERE round_id = NEW.round_id
				                    ) THEN (score_json->>'normalized_score')::numeric END DESC,
				                    (score_json->>'raw_score')::numeric ASC,
				                    submitted_at, job_id
				       ) AS candidate_rank
				FROM competition_job
				WHERE round_id = NEW.round_id AND state = 'succeeded'
				  AND score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
				  AND score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
				  AND jsonb_typeof(score_json->'gates') = 'object'
				  AND score_json->'gates' <> '{}'::jsonb
				  AND NOT EXISTS (
				      SELECT 1 FROM jsonb_each(score_json->'gates') AS gate
				      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
				  )
			)
			SELECT candidate.candidate_rank,
			       count(better.job_id) FILTER (
			           WHERE NOT EXISTS (
				               SELECT 1 FROM competition_candidate_review AS prior_review
				               WHERE prior_review.round_id = NEW.round_id
				                 AND prior_review.job_id = better.job_id
				                 AND prior_review.decision = 'rejected'
			           )
			       )
			INTO expected_rank, unresolved_better
			FROM eligible AS candidate
			LEFT JOIN eligible AS better ON better.candidate_rank < candidate.candidate_rank
			WHERE candidate.job_id = NEW.job_id
			GROUP BY candidate.candidate_rank;

			IF expected_rank IS NULL OR NEW.candidate_rank <> expected_rank THEN
				RAISE EXCEPTION 'competition review job is not an eligible ranked candidate';
			END IF;
			IF unresolved_better <> 0 THEN
				RAISE EXCEPTION 'competition review skipped a higher-ranked candidate';
			END IF;
			RETURN NEW;
		END
		$competition_candidate_review_gate$;
	`),

	// Keep these published entries at their original indices even when a
	// feature consumer is removed; activation history and later identities remain.
	// The latency attestations providers make to extenders
	// (connect/DESIGNNOTES4.md §3): one row per attestation the operator
	// verified, keyed so a replayed report is a no-op. The create_time index
	// is the retention sweep; the (extender_id, create_time) index is the per
	// extender read.
	newSqlMigration(`
		CREATE TABLE network_extender_latency (
			latency_id uuid NOT NULL,
			extender_id uuid NOT NULL,
			client_id uuid NOT NULL,
			probe_nonce bytea NOT NULL,
			rtt_ms int NOT NULL,
			probe_time timestamp NOT NULL,
			create_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (latency_id),
			UNIQUE (extender_id, client_id, probe_nonce)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_extender_latency_create_time
		ON network_extender_latency (create_time)
	`),
	newSqlMigration(`
		CREATE INDEX network_extender_latency_extender_id_create_time
		ON network_extender_latency (extender_id, create_time)
	`),

	// The location an extender activated from, one row per activation
	// (connect/EXTENDER.md M1), kept the way a provider's connection keeps
	// its own: the privacy-preserving address hash and the city, region and
	// country the activating address resolved to. The columns on
	// network_extender are the latest activation; this is the history, which
	// is what a provider latency attestation is later placed against.
	newSqlMigration(`
		CREATE TABLE network_extender_activation (
			activation_id uuid NOT NULL,
			extender_id uuid NOT NULL,
			activate_time timestamp NOT NULL,
			ip_version int NOT NULL,
			client_address_hash bytea NULL,
			country_code varchar NOT NULL DEFAULT '',
			location_id uuid NULL,
			city_location_id uuid NULL,
			region_location_id uuid NULL,
			country_location_id uuid NULL,

			PRIMARY KEY (activation_id)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_extender_activation_extender_id_activate_time
		ON network_extender_activation (extender_id, activate_time)
	`),

	// Staging names its best statistically eligible submission automatically,
	// without honesty review or promotion. Keep the staging review block and
	// production approval gate; finalized history is never rewritten.
	newSqlMigration(`
		CREATE OR REPLACE FUNCTION competition_round_honesty_review_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_honesty_review_gate$
		DECLARE
			expected_staging_winner uuid;
		BEGIN
			IF NEW.finalized_at IS NOT NULL AND OLD.finalized_at IS NULL THEN
				IF EXISTS (
					SELECT 1 FROM competition_job
					WHERE round_id = NEW.round_id AND state IN ('queued', 'running')
				) THEN
					RAISE EXCEPTION 'competition epoch still has active evaluations';
				END IF;
				IF NEW.staging = true THEN
					SELECT job_id INTO expected_staging_winner
					FROM competition_job
					WHERE round_id = NEW.round_id AND state = 'succeeded'
					  AND score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
					  AND score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
					  AND jsonb_typeof(score_json->'gates') = 'object'
					  AND score_json->'gates' <> '{}'::jsonb
					  AND NOT EXISTS (
					      SELECT 1 FROM jsonb_each(score_json->'gates') AS gate
					      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
					  )
					ORDER BY CASE WHEN NOT EXISTS (
					             SELECT 1 FROM competition_round_baseline WHERE round_id = NEW.round_id
					         ) THEN (score_json->>'normalized_score')::numeric END DESC,
					         (score_json->>'raw_score')::numeric ASC, submitted_at, job_id
					LIMIT 1;
					IF NEW.winner_job_id IS DISTINCT FROM expected_staging_winner THEN
						RAISE EXCEPTION 'competition staging winner is not the highest-ranked eligible job';
					END IF;
					RETURN NEW;
				END IF;
				IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (
					SELECT 1 FROM competition_candidate_review
					WHERE round_id = NEW.round_id AND job_id = NEW.winner_job_id
					  AND decision = 'approved'
				) THEN
					RAISE EXCEPTION 'competition winner has not passed honesty review';
				END IF;
				IF NEW.winner_job_id IS NULL AND EXISTS (
					SELECT 1
					FROM competition_job AS candidate
					WHERE candidate.round_id = NEW.round_id AND candidate.state = 'succeeded'
					  AND candidate.score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
					  AND candidate.score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
					  AND jsonb_typeof(candidate.score_json->'gates') = 'object'
					  AND candidate.score_json->'gates' <> '{}'::jsonb
					  AND NOT EXISTS (
					      SELECT 1 FROM jsonb_each(candidate.score_json->'gates') AS gate
					      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
					  )
					  AND NOT EXISTS (
					      SELECT 1 FROM competition_candidate_review AS review
					      WHERE review.round_id = NEW.round_id
					        AND review.job_id = candidate.job_id
					        AND review.decision = 'rejected'
					  )
				) THEN
					RAISE EXCEPTION 'competition epoch has an unresolved significant candidate';
				END IF;
			END IF;
			RETURN NEW;
		END
		$competition_round_honesty_review_gate$;
	`),

	// The points leaderboard's seven-day operator blocks are independent of ST
	// epochs and of the time a payout is posted. A payment can include paid
	// traffic from several Sunday-to-Sunday blocks, so retain each payment's
	// qualifying paid-sweep block once instead of rescanning the large
	// transfer_escrow_sweep table on every hourly leaderboard rebuild.
	newSqlMigration(`
		CREATE TABLE account_payment_block (
			payment_id uuid NOT NULL,
			block_number bigint NOT NULL CHECK (block_number > 0),
			PRIMARY KEY (payment_id, block_number)
		)
	`),
	newSqlMigration(`
		ALTER TABLE account_payment
		ADD COLUMN block_rollup_complete boolean NOT NULL DEFAULT false
	`),
	newSqlMigration(`
		ALTER TABLE account_payment
		ADD COLUMN block_rollup_cursor uuid NULL
	`),
	newSqlMigration(`
		CREATE INDEX account_payment_block_number_payment
		ON account_payment_block (block_number, payment_id)
	`),
	newSqlMigration(`
		CREATE INDEX account_payment_block_rollup_pending
		ON account_payment (create_time, payment_id)
		WHERE NOT block_rollup_complete
	`),
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS account_point_payment_rollup
		 ON account_point (account_payment_id)
		 WHERE account_payment_id IS NOT NULL AND point_value > 0`,
		`CREATE INDEX IF NOT EXISTS account_point_payment_rollup
		 ON account_point (account_payment_id)
		 WHERE account_payment_id IS NOT NULL AND point_value > 0`,
	),
	// Staging exercises winner publication even when noise defeats significance.
	// Production's honesty and statistical gates retain their published policy.
	newSqlMigration(`
		-- staging_best_safe_winner_v691
		CREATE OR REPLACE FUNCTION competition_round_honesty_review_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_round_honesty_review_gate$
		DECLARE
			expected_staging_winner uuid;
		BEGIN
			IF NEW.finalized_at IS NOT NULL AND OLD.finalized_at IS NULL THEN
				IF EXISTS (
					SELECT 1 FROM competition_job
					WHERE round_id = NEW.round_id AND state IN ('queued', 'running')
				) THEN
					RAISE EXCEPTION 'competition epoch still has active evaluations';
				END IF;
				IF NEW.staging = true THEN
					SELECT job_id INTO expected_staging_winner
					FROM competition_job
					WHERE round_id = NEW.round_id AND state = 'succeeded'
					  AND score_json @> '{"placeable":true}'::jsonb
					  AND jsonb_typeof(score_json->'gates') = 'object'
					  AND score_json->'gates' <> '{}'::jsonb
					  AND NOT EXISTS (
					      SELECT 1 FROM jsonb_each(score_json->'gates') AS gate
					      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
					  )
					ORDER BY CASE WHEN NOT EXISTS (
					             SELECT 1 FROM competition_round_baseline WHERE round_id = NEW.round_id
					         ) THEN (score_json->>'normalized_score')::numeric END DESC,
					         (score_json->>'raw_score')::numeric ASC, submitted_at, job_id
					LIMIT 1;
					IF NEW.winner_job_id IS DISTINCT FROM expected_staging_winner THEN
						RAISE EXCEPTION 'competition staging winner is not the highest-ranked eligible job';
					END IF;
					RETURN NEW;
				END IF;
				IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (
					SELECT 1 FROM competition_candidate_review
					WHERE round_id = NEW.round_id AND job_id = NEW.winner_job_id
					  AND decision = 'approved'
				) THEN
					RAISE EXCEPTION 'competition winner has not passed honesty review';
				END IF;
				IF NEW.winner_job_id IS NULL AND EXISTS (
					SELECT 1
					FROM competition_job AS candidate
					WHERE candidate.round_id = NEW.round_id AND candidate.state = 'succeeded'
					  AND candidate.score_json @> '{"placeable":true,"takeover_eligible":true}'::jsonb
					  AND candidate.score_json @> '{"significance":{"statistically_significant":true,"recommended_next_epoch_takeover_margin_supported":true}}'::jsonb
					  AND jsonb_typeof(candidate.score_json->'gates') = 'object'
					  AND candidate.score_json->'gates' <> '{}'::jsonb
					  AND NOT EXISTS (
					      SELECT 1 FROM jsonb_each(candidate.score_json->'gates') AS gate
					      WHERE NOT COALESCE((gate.value->>'passed')::boolean, false)
					  )
					  AND NOT EXISTS (
					      SELECT 1 FROM competition_candidate_review AS review
					      WHERE review.round_id = NEW.round_id
					        AND review.job_id = candidate.job_id
					        AND review.decision = 'rejected'
					  )
				) THEN
					RAISE EXCEPTION 'competition epoch has an unresolved significant candidate';
				END IF;
			END IF;
			RETURN NEW;
		END
		$competition_round_honesty_review_gate$;
	`),

	// The canonical place key (connect/GEOMAP.md §4.2, D7): the GeoNames id
	// GeoLite2 gives the city, subdivision or country a row stands for.
	// CreateLocation and the seeder match on it before the name, so a renamed
	// place keeps its row. It is NULL on rows that predate it (the old city
	// list, the older ip databases) until a seeded or looked-up place of the
	// same name fills it in, and stays NULL on the region named for a country
	// GeoLite2 gives no subdivision, which stands for no GeoNames place. Adding
	// a nullable column rewrites nothing.
	newSqlMigration(`
		ALTER TABLE location
		ADD COLUMN geoname_id bigint NULL
	`),
	// A GeoNames id names one place, so it is unique where set. Build online:
	// CreateLocation inserts on the connect-announce path, and a plain build
	// would hold those inserts for the scan of every location row. The drop
	// clears the invalid index an interrupted concurrent build leaves behind.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS location_geoname_id
	`, `
		CREATE UNIQUE INDEX CONCURRENTLY location_geoname_id
		ON location (geoname_id)
		WHERE geoname_id IS NOT NULL
	`, `
		DROP INDEX IF EXISTS location_geoname_id;
		CREATE UNIQUE INDEX location_geoname_id
		ON location (geoname_id)
		WHERE geoname_id IS NOT NULL
	`),

	// Pings as their pinger reports them (connect/GEOMAP.md §2.5, §2.6): one
	// row per attested probe of a target extender, by a provider (pinger_kind
	// 1, pinger_id its client id) or by an extender (pinger_kind 2, pinger_id
	// its extender id). cosign is the operator's own verdict, recomputed at
	// ingest under the stored keys rather than taken from the report: 1 when
	// the target's co-signature verifies, 2 when the pinger says the target
	// refused (cosign_reason is the reason it says the target gave), 0 when no
	// verdict arrived. Only a co-signed row is a measurement (D8); the others
	// are the pinger's claims, read in aggregate (§5.5). Both signatures are
	// kept so a row can be re-verified and a dispute shown rather than
	// argued. Rows live one day and are swept hourly (§5.7).
	newSqlMigration(`
		CREATE TABLE network_ping (
			ping_id uuid NOT NULL,
			pinger_kind smallint NOT NULL,
			pinger_id uuid NOT NULL,
			target_extender_id uuid NOT NULL,
			probe_nonce bytea NOT NULL,
			rtt_ms int NOT NULL,
			probe_time timestamp NOT NULL,
			cosign smallint NOT NULL,
			cosign_reason smallint NOT NULL DEFAULT 0,
			pinger_signature bytea NOT NULL,
			cosignature bytea NULL,
			create_time timestamp NOT NULL DEFAULT now(),

			PRIMARY KEY (ping_id)
		)
	`),
	// One row per target, pinger and nonce. The nonce is the target's, fresh
	// per probe, so a report posted twice is a no-op at the insert rather
	// than a second sample, which is what makes a replay count as rejected.
	newSqlMigration(`
		CREATE UNIQUE INDEX network_ping_target_pinger_nonce
		ON network_ping (target_extender_id, pinger_kind, pinger_id, probe_nonce)
	`),
	// The retention sweep.
	newSqlMigration(`
		CREATE INDEX network_ping_create_time
		ON network_ping (create_time)
	`),
	// The per target read: what was measured of one extender in the window,
	// and how often it refused.
	newSqlMigration(`
		CREATE INDEX network_ping_target_extender_id_create_time
		ON network_ping (target_extender_id, create_time)
	`),
	// The per pinger read: what one source measured in the window, which is
	// what its reputation is scored on (§5.5).
	newSqlMigration(`
		CREATE INDEX network_ping_pinger_kind_pinger_id_create_time
		ON network_ping (pinger_kind, pinger_id, create_time)
	`),

	// The genesis accuracy radius (connect/GEOMAP.md §5.1): GeoLite2's radius,
	// in km, around the coordinates it gives the address a connection's
	// location was looked up from -- a few km for a well placed residential
	// prefix, 1000 for an address it can place only in its country. It is how
	// strongly the derive phase anchors a node to its genesis. NULL when the
	// location came from the egress probe or from an override that names no
	// radius, and on every row written before this column; adding a nullable
	// column with no default rewrites nothing.
	newSqlMigration(`
		ALTER TABLE network_client_location
		ADD COLUMN accuracy_km real NULL
	`),
	// The same radius for the address an extender activated from, kept on
	// its activation history row, which is the extender's genesis (§5.1).
	newSqlMigration(`
		ALTER TABLE network_extender_activation
		ADD COLUMN accuracy_km real NULL
	`),

	// The relay depth of a ping (connect/GEOMAP.md §2.9, D22): 0 for a direct
	// probe, else the number of NLayer relays it crossed to reach the chain
	// end its target names. The pinger reports it outside its signature --
	// the probe response carries it, and the claim does not -- so nothing
	// checks it, and nothing needs to: a relayed ping is shown on the
	// dashboard and counted as co-signature evidence but is never a solver
	// term, since a relayed round trip overstates the distance to the chain
	// end by the detour through the front, and a pinger that hid a relay
	// could only put a longer round trip in front of the solver. The table is
	// new and empty, so the constant default rewrites nothing.
	newSqlMigration(`
		ALTER TABLE network_ping
		ADD COLUMN hop_count smallint NOT NULL DEFAULT 0
	`),

	// Derived locations (connect/GEOMAP.md §5.4, §5.7, §6): where the derive
	// phase placed a provider (node_kind 1, node_id its client id) or an
	// extender (node_kind 2, node_id its extender id) from the pings it
	// co-signed, one row per node, rewritten whole by each derivation. The row
	// keeps the genesis it was solved from and the radius it was anchored with,
	// the correction as a latitude and longitude delta, the point, the pings and
	// peers behind it, its residual and the node's reputation as a source
	// (§5.5), and the place the point maps to, with whether that place lies
	// outside the genesis region or country. A node the derivation does not
	// publish has no row and keeps its genesis; a row is swept a day after its
	// update_time, so its presence is its freshness. The table holds at most one
	// row per node that pinged in the last day, so the sweep and the dashboard
	// counts scan it whole and it needs no index beyond its key.
	newSqlMigration(`
		CREATE TABLE derived_location (
			node_kind smallint NOT NULL,
			node_id uuid NOT NULL,
			genesis_latitude double precision NOT NULL,
			genesis_longitude double precision NOT NULL,
			genesis_accuracy_km real NOT NULL,
			delta_latitude double precision NOT NULL,
			delta_longitude double precision NOT NULL,
			latitude double precision NOT NULL,
			longitude double precision NOT NULL,
			ping_count int NOT NULL,
			peer_count int NOT NULL,
			residual_km real NOT NULL,
			reputation real NOT NULL,
			crossed_region bool NOT NULL,
			crossed_country bool NOT NULL,
			location_id uuid NOT NULL,
			city_location_id uuid NOT NULL,
			region_location_id uuid NOT NULL,
			country_location_id uuid NOT NULL,
			update_time timestamp NOT NULL,

			PRIMARY KEY (node_kind, node_id)
		)
	`),

	// The genesis of a connection's location (connect/GEOMAP.md §5.1, §6): the
	// location the connection's own address lookup resolved to, stored beside
	// the location the connection is published at. Once a derived location is
	// published the two differ, and the derive phase must still read the
	// lookup as the provider's genesis, never the derived location it wrote,
	// or each derivation would anchor to the one before it. NULL for a location
	// the egress probe placed and on every row written before this column;
	// adding a nullable column with no default rewrites nothing.
	newSqlMigration(`
		ALTER TABLE network_client_location
		ADD COLUMN genesis_location_id uuid NULL
	`),

	// The egress index (connect/GEOMAP.md §10.4, D23), written per provider by
	// the reliability rollup from its latest egress health run, and read by the
	// client-score job in place of the net-type score: the weighted, capped
	// count of the run's scored loads that failed every retry, and 0 when
	// there is no usable run, which egress_quality then marks. NULL is a row
	// the new rollup has not written yet -- every row before this column, or
	// one an older binary inserted -- and the client-score job ranks such a
	// row exactly as before, on max_net_type_score and
	// max_net_type_score_speed. Adding a nullable column with no default
	// rewrites nothing.
	newSqlMigration(`
		ALTER TABLE network_client_location_reliability
		ADD COLUMN egress_index smallint NULL
	`),
	// Whether that run passes the 90 % rule over all its scored loads: true or
	// false when the run is evidence, NULL when there is none, which puts a
	// provider past the exclusions and the reliability minimums in the online
	// bucket.
	newSqlMigration(`
		ALTER TABLE network_client_location_reliability
		ADD COLUMN egress_quality bool NULL
	`),
	// The newer of the provider's health run and location probe, whatever its
	// age, so a reader can tell stale evidence from none; NULL when there has
	// been neither.
	newSqlMigration(`
		ALTER TABLE network_client_location_reliability
		ADD COLUMN egress_evidence_time timestamp NULL
	`),

	// A failed blackhole check is a failure, not a verdict (connect/GEOMAP.md
	// §11.3, D24): a provider is dark only after consecutive failed checks
	// spanning a minimum time. The row carries the run: how many measured
	// checks in a row have failed, when the first of them started, and when
	// the provider is next due, which is a backoff step after a failure and
	// the ordinary due age after a pass. Every existing row starts a new run
	// at 0 -- the single-check verdicts before this were the false dark of
	// §11.2 -- and a NULL next_due_at is due its old checked_at-based age.
	// Adding a column with a constant default, or a nullable one, rewrites
	// nothing.
	newSqlMigration(`
		ALTER TABLE provider_blackhole_check
		ADD COLUMN consecutive_failures int NOT NULL DEFAULT 0
	`),
	newSqlMigration(`
		ALTER TABLE provider_blackhole_check
		ADD COLUMN first_failed_at timestamp NULL
	`),
	newSqlMigration(`
		ALTER TABLE provider_blackhole_check
		ADD COLUMN next_due_at timestamp NULL
	`),

	// What a health run could not score (connect/GEOMAP.md §11.3): the loads
	// whose tunnel was gone and could not be re-created (out of ok_count and
	// total_count, counted and named apart), the canaries loaded from a place
	// their site is marked incompatible with, the classes too thin for the
	// provider's place to fill their sample, and the failed loads the server
	// itself left out of the counts -- a site on probation, or one marked
	// incompatible with the provider's place (§11.4). Defaults describe a run
	// with none of these, which is every run before this column.
	newSqlMigration(`
		ALTER TABLE provider_egress_health
		ADD COLUMN not_measured_count int NOT NULL DEFAULT 0,
		ADD COLUMN not_measured_names text NOT NULL DEFAULT '',
		ADD COLUMN canary_passed_names text NOT NULL DEFAULT '',
		ADD COLUMN canary_failed_names text NOT NULL DEFAULT '',
		ADD COLUMN short_classes text NOT NULL DEFAULT '',
		ADD COLUMN unscored_failed_names text NOT NULL DEFAULT ''
	`),

	// The egress destination pool as data (connect/GEOMAP.md §11.4): every site
	// the prober may load, active or candidate, with its load contract in the
	// prober's own wire shape (egresshealth.Destination: expect, status,
	// max_bytes, headers, verify -- the body check DoH and portal entries
	// cannot run without), its category and region for representative
	// promotion, and the places it is known not to work from. Seeded on first
	// use from the prober's built-in table and extended from egress-sites.yml;
	// RefreshEgressDestinations retires, promotes, marks and judges it daily.
	// active and probation are the pool state: active and scored, active on
	// probation (served and recorded, never scored), or a candidate.
	// failure_share, sample_count, judged_time and above_retire_since are the
	// last judgement, which the §2.19b monitor reads. The table holds a few
	// hundred rows and is read whole.
	newSqlMigration(`
		CREATE TABLE provider_egress_destination (
			name varchar(128) NOT NULL,
			class varchar(32) NOT NULL,
			url varchar(2048) NOT NULL,
			expect varchar(16) NOT NULL DEFAULT 'body',
			status int NOT NULL DEFAULT 0,
			max_bytes int NOT NULL DEFAULT 0,
			headers jsonb NOT NULL DEFAULT '{}',
			verify jsonb NOT NULL DEFAULT '{}',
			category varchar(32) NOT NULL DEFAULT '',
			region varchar(64) NOT NULL DEFAULT '',
			incompatible jsonb NOT NULL DEFAULT '[]',
			source varchar(16) NOT NULL DEFAULT 'builtin',
			revision int NOT NULL DEFAULT 0,
			active bool NOT NULL DEFAULT false,
			probation bool NOT NULL DEFAULT false,
			added_time timestamp NOT NULL,
			promoted_time timestamp NULL,
			retired_time timestamp NULL,
			retire_reason varchar(256) NOT NULL DEFAULT '',
			retire_count int NOT NULL DEFAULT 0,
			failure_share real NULL,
			sample_count int NOT NULL DEFAULT 0,
			judged_time timestamp NULL,
			above_retire_since timestamp NULL,
			update_time timestamp NOT NULL,

			PRIMARY KEY (name)
		)
	`),

	// Per-site load outcomes by day and by the exit's published place
	// (connect/GEOMAP.md §11.4), written by the probe task from each run it
	// submits. A run reports only the sites that failed, and a site is drawn
	// in about one run in four, so the share of runs a site failed is not its
	// failure share; the task, which holds every load of the run, records each
	// load instead. healthy counts are loads on exits that passed nine in ten
	// of the run's other scored sites, which is what the refresh judges sites
	// by. The per-site, per-place concentration lives here rather than in
	// metric labels, since sites times places is unbounded; the refresh sweeps
	// rows past its retention.
	newSqlMigration(`
		CREATE TABLE provider_egress_site_tally (
			tally_day date NOT NULL,
			name varchar(128) NOT NULL,
			country_code varchar(2) NOT NULL DEFAULT '',
			region varchar(128) NOT NULL DEFAULT '',
			load_count int NOT NULL DEFAULT 0,
			failure_count int NOT NULL DEFAULT 0,
			healthy_load_count int NOT NULL DEFAULT 0,
			healthy_failure_count int NOT NULL DEFAULT 0,
			canary_load_count int NOT NULL DEFAULT 0,
			canary_pass_count int NOT NULL DEFAULT 0,
			update_time timestamp NOT NULL,

			PRIMARY KEY (tally_day, name, country_code, region)
		)
	`),

	// Per-place run outcomes by day, beside the site tally: how many runs the
	// place's exits submitted, how many of them were healthy, and how many
	// warm-ups the operator's /ip echo never answered -- what the §2.19b
	// country-unreachable finding needs besides the sites.
	newSqlMigration(`
		CREATE TABLE provider_egress_place_tally (
			tally_day date NOT NULL,
			country_code varchar(2) NOT NULL DEFAULT '',
			region varchar(128) NOT NULL DEFAULT '',
			run_count int NOT NULL DEFAULT 0,
			healthy_run_count int NOT NULL DEFAULT 0,
			echo_failure_count int NOT NULL DEFAULT 0,
			update_time timestamp NOT NULL,

			PRIMARY KEY (tally_day, country_code, region)
		)
	`),

	// Pings partitioned by day (connect/GEOMAP.md §5.7, D26). At fleet scale
	// network_ping takes hundreds of millions of rows a day and keeps about a
	// day of them: a sweep deleting rows would leave the dead tuples, vacuum
	// debt and index bloat that row retention left on client_reliability, at a
	// far higher rate, where dropping a whole day's partition is a catalog
	// change that hands its space back at once. So the table becomes
	// range-partitioned by create_time into utc days, each partition named for
	// its day (network_ping_p20260924 holds 2026-09-24), and the sweep drops
	// whole days past the retention and never deletes a row.
	//
	// A partitioned table's unique key must carry its partition column, so the
	// replay key gains create_time, and ping_id stops being a key: the natural
	// key identifies a row, the id is still minted per ping, and nothing reads
	// by it alone. With create_time in the key a copy stored at another instant
	// no longer conflicts, so the ingest looks the target, pinger and nonce up
	// across its replay window before it stores (AddReportedNetworkPings). The
	// target and pinger read indexes carry over; the create_time index served
	// only the row sweep and goes with it.
	//
	// The old table and its indexes are renamed network_ping_legacy first and
	// the new table is created under the name, so every name on it is the
	// plain one; the not null constraints are named because postgres 18
	// catalogues them and would otherwise suffix the new table's while the old
	// still holds the plain names. Partitions are made for yesterday, today and
	// the next two days, which the sweep then keeps, and for every day the old
	// table holds a row in, so the copy keeps every row; a day already past the
	// retention goes whole at the next sweep. The following migration drops the
	// old table.
	newSqlMigration(`
		ALTER TABLE network_ping RENAME TO network_ping_legacy;
		ALTER INDEX network_ping_pkey RENAME TO network_ping_legacy_pkey;
		ALTER INDEX network_ping_target_pinger_nonce RENAME TO network_ping_legacy_target_pinger_nonce;
		ALTER INDEX network_ping_create_time RENAME TO network_ping_legacy_create_time;
		ALTER INDEX network_ping_target_extender_id_create_time RENAME TO network_ping_legacy_target_extender_id_create_time;
		ALTER INDEX network_ping_pinger_kind_pinger_id_create_time RENAME TO network_ping_legacy_pinger_kind_pinger_id_create_time;

		CREATE TABLE network_ping (
			ping_id uuid CONSTRAINT network_ping_ping_id_not_null NOT NULL,
			pinger_kind smallint CONSTRAINT network_ping_pinger_kind_not_null NOT NULL,
			pinger_id uuid CONSTRAINT network_ping_pinger_id_not_null NOT NULL,
			target_extender_id uuid CONSTRAINT network_ping_target_extender_id_not_null NOT NULL,
			probe_nonce bytea CONSTRAINT network_ping_probe_nonce_not_null NOT NULL,
			rtt_ms int CONSTRAINT network_ping_rtt_ms_not_null NOT NULL,
			probe_time timestamp CONSTRAINT network_ping_probe_time_not_null NOT NULL,
			cosign smallint CONSTRAINT network_ping_cosign_not_null NOT NULL,
			cosign_reason smallint CONSTRAINT network_ping_cosign_reason_not_null NOT NULL DEFAULT 0,
			pinger_signature bytea CONSTRAINT network_ping_pinger_signature_not_null NOT NULL,
			cosignature bytea NULL,
			create_time timestamp CONSTRAINT network_ping_create_time_not_null NOT NULL DEFAULT now(),
			hop_count smallint CONSTRAINT network_ping_hop_count_not_null NOT NULL DEFAULT 0
		) PARTITION BY RANGE (create_time);

		CREATE UNIQUE INDEX network_ping_target_pinger_nonce
		ON network_ping (target_extender_id, pinger_kind, pinger_id, probe_nonce, create_time);
		CREATE INDEX network_ping_target_extender_id_create_time
		ON network_ping (target_extender_id, create_time);
		CREATE INDEX network_ping_pinger_kind_pinger_id_create_time
		ON network_ping (pinger_kind, pinger_id, create_time);

		DO $network_ping_partitions$
		DECLARE
			partition_day timestamp;
		BEGIN
			FOR partition_day IN
				SELECT calendar.day
				FROM generate_series(
					date_trunc('day', now() AT TIME ZONE 'utc') - interval '1 day',
					date_trunc('day', now() AT TIME ZONE 'utc') + interval '2 days',
					interval '1 day'
				) AS calendar(day)
				UNION
				SELECT date_trunc('day', network_ping_legacy.create_time)
				FROM network_ping_legacy
			LOOP
				EXECUTE format(
					'CREATE TABLE %I PARTITION OF network_ping FOR VALUES FROM (%L) TO (%L)',
					'network_ping_p' || to_char(partition_day, 'YYYYMMDD'),
					to_char(partition_day, 'YYYY-MM-DD'),
					to_char(partition_day + interval '1 day', 'YYYY-MM-DD')
				);
			END LOOP;
		END
		$network_ping_partitions$;

		INSERT INTO network_ping (
			ping_id,
			pinger_kind,
			pinger_id,
			target_extender_id,
			probe_nonce,
			rtt_ms,
			probe_time,
			cosign,
			cosign_reason,
			pinger_signature,
			cosignature,
			create_time,
			hop_count
		)
		SELECT
			ping_id,
			pinger_kind,
			pinger_id,
			target_extender_id,
			probe_nonce,
			rtt_ms,
			probe_time,
			cosign,
			cosign_reason,
			pinger_signature,
			cosignature,
			create_time,
			hop_count
		FROM network_ping_legacy
	`),
	// The table the day partitions replaced (the migration above), now that
	// every row of it is in them.
	newSqlMigration(`
		DROP TABLE network_ping_legacy
	`),

	// The fleet's ping tally by hour (connect/GEOMAP.md §2.7, §5.7): what the
	// dashboard's day of pings and the §2.19c signal read instead of the rows.
	// At the target a day's partition of network_ping is 275 GiB, and counting
	// it on every dashboard refresh read it whole; the ingest adds each stored
	// batch here in the same transaction as its rows, so the counts are exact
	// and cost a few thousand rows to read. A row is one hour, pinger kind,
	// relay, verdict and reason, split over shards by the pinger id -- every
	// report of the fleet adds to the same few rows of the hour, which one row
	// each would serialize on its lock -- with the round trips the signal
	// watches: zero, and beyond half the planet at the solver's 100 km per ms,
	// 200 ms. It stays small, tens of thousands of rows a day, so the sweep
	// deletes whole days of it behind the ping days it drops. The backfill
	// counts what network_ping holds with the sixteen shards and 200 ms the
	// ingest's defaults use.
	newSqlMigration(`
		CREATE TABLE network_ping_hour_tally (
			hour timestamp NOT NULL,
			shard smallint NOT NULL,
			pinger_kind smallint NOT NULL,
			relayed boolean NOT NULL,
			cosign smallint NOT NULL,
			cosign_reason smallint NOT NULL,
			ping_count bigint NOT NULL,
			zero_rtt_count bigint NOT NULL,
			beyond_half_planet_count bigint NOT NULL,

			PRIMARY KEY (hour, shard, pinger_kind, relayed, cosign, cosign_reason)
		);

		INSERT INTO network_ping_hour_tally (
			hour,
			shard,
			pinger_kind,
			relayed,
			cosign,
			cosign_reason,
			ping_count,
			zero_rtt_count,
			beyond_half_planet_count
		)
		SELECT
			date_trunc('hour', create_time),
			get_byte(uuid_send(pinger_id), 15) % 16,
			pinger_kind,
			0 < hop_count,
			cosign,
			cosign_reason,
			count(*),
			count(*) FILTER (WHERE rtt_ms = 0),
			count(*) FILTER (WHERE 200 < rtt_ms)
		FROM network_ping
		GROUP BY 1, 2, 3, 4, 5, 6
	`),

	// The distinct pingers of each day (connect/GEOMAP.md §2.7): one row per
	// day, pinger kind and pinger, added at ingest in the ping's transaction
	// and skipped when present, so a day's pingers are an index-only count
	// where the dashboard counted them over a day of rows. A couple of million
	// rows a day at the target, so it is partitioned by day like network_ping,
	// on the same days, and dropped a day at a time with it.
	newSqlMigration(`
		CREATE TABLE network_ping_pinger_day (
			day date NOT NULL,
			pinger_kind smallint NOT NULL,
			pinger_id uuid NOT NULL,

			PRIMARY KEY (day, pinger_kind, pinger_id)
		) PARTITION BY RANGE (day);

		DO $network_ping_pinger_day_partitions$
		DECLARE
			partition_day timestamp;
		BEGIN
			FOR partition_day IN
				SELECT calendar.day
				FROM generate_series(
					date_trunc('day', now() AT TIME ZONE 'utc') - interval '1 day',
					date_trunc('day', now() AT TIME ZONE 'utc') + interval '2 days',
					interval '1 day'
				) AS calendar(day)
				UNION
				SELECT date_trunc('day', network_ping.create_time)
				FROM network_ping
			LOOP
				EXECUTE format(
					'CREATE TABLE %I PARTITION OF network_ping_pinger_day FOR VALUES FROM (%L) TO (%L)',
					'network_ping_pinger_day_p' || to_char(partition_day, 'YYYYMMDD'),
					to_char(partition_day, 'YYYY-MM-DD'),
					to_char(partition_day + interval '1 day', 'YYYY-MM-DD')
				);
			END LOOP;
		END
		$network_ping_pinger_day_partitions$;

		INSERT INTO network_ping_pinger_day (day, pinger_kind, pinger_id)
		SELECT DISTINCT create_time::date, pinger_kind, pinger_id
		FROM network_ping
	`),

	// The distinct targets of each day, the extenders that took a ping
	// (connect/GEOMAP.md §2.7), kept like the pingers above: about a million
	// rows a day at the target, partitioned by day, dropped with the pings.
	newSqlMigration(`
		CREATE TABLE network_ping_target_day (
			day date NOT NULL,
			target_extender_id uuid NOT NULL,

			PRIMARY KEY (day, target_extender_id)
		) PARTITION BY RANGE (day);

		DO $network_ping_target_day_partitions$
		DECLARE
			partition_day timestamp;
		BEGIN
			FOR partition_day IN
				SELECT calendar.day
				FROM generate_series(
					date_trunc('day', now() AT TIME ZONE 'utc') - interval '1 day',
					date_trunc('day', now() AT TIME ZONE 'utc') + interval '2 days',
					interval '1 day'
				) AS calendar(day)
				UNION
				SELECT date_trunc('day', network_ping.create_time)
				FROM network_ping
			LOOP
				EXECUTE format(
					'CREATE TABLE %I PARTITION OF network_ping_target_day FOR VALUES FROM (%L) TO (%L)',
					'network_ping_target_day_p' || to_char(partition_day, 'YYYYMMDD'),
					to_char(partition_day, 'YYYY-MM-DD'),
					to_char(partition_day + interval '1 day', 'YYYY-MM-DD')
				);
			END LOOP;
		END
		$network_ping_target_day_partitions$;

		INSERT INTO network_ping_target_day (day, target_extender_id)
		SELECT DISTINCT create_time::date, target_extender_id
		FROM network_ping
	`),

	// The pings each target extender took per hour and pinger kind, and how
	// many of them the pinger says were refused (connect/GEOMAP.md §2.7): what
	// the per-extender counters read for each closed hour, where they scanned
	// the hour's whole day partition of rows. Tens of millions of rows a day at
	// the target, so partitioned by day and dropped with the ping days.
	newSqlMigration(`
		CREATE TABLE network_ping_target_hour_tally (
			hour timestamp NOT NULL,
			target_extender_id uuid NOT NULL,
			pinger_kind smallint NOT NULL,
			ping_count bigint NOT NULL,
			rejection_count bigint NOT NULL,

			PRIMARY KEY (hour, target_extender_id, pinger_kind)
		) PARTITION BY RANGE (hour);

		DO $network_ping_target_hour_tally_partitions$
		DECLARE
			partition_day timestamp;
		BEGIN
			FOR partition_day IN
				SELECT calendar.day
				FROM generate_series(
					date_trunc('day', now() AT TIME ZONE 'utc') - interval '1 day',
					date_trunc('day', now() AT TIME ZONE 'utc') + interval '2 days',
					interval '1 day'
				) AS calendar(day)
				UNION
				SELECT date_trunc('day', network_ping.create_time)
				FROM network_ping
			LOOP
				EXECUTE format(
					'CREATE TABLE %I PARTITION OF network_ping_target_hour_tally FOR VALUES FROM (%L) TO (%L)',
					'network_ping_target_hour_tally_p' || to_char(partition_day, 'YYYYMMDD'),
					to_char(partition_day, 'YYYY-MM-DD'),
					to_char(partition_day + interval '1 day', 'YYYY-MM-DD')
				);
			END LOOP;
		END
		$network_ping_target_hour_tally_partitions$;

		INSERT INTO network_ping_target_hour_tally (
			hour,
			target_extender_id,
			pinger_kind,
			ping_count,
			rejection_count
		)
		SELECT
			date_trunc('hour', create_time),
			target_extender_id,
			pinger_kind,
			count(*),
			count(*) FILTER (WHERE cosign = 2)
		FROM network_ping
		GROUP BY 1, 2, 3
	`),

	// The earlier staging winner migration updated the honesty-review guard,
	// but the separate lifecycle guard still required takeover_eligible. Keep
	// that production requirement while allowing a placeable staging winner.
	newSqlMigration(`
		-- staging_best_safe_winner_immutable_guard_v720
		CREATE OR REPLACE FUNCTION competition_round_immutable_guard()
		RETURNS trigger
		LANGUAGE plpgsql
		AS $competition_epoch_lifecycle_guard$
		BEGIN
			IF OLD.round_id IS DISTINCT FROM NEW.round_id OR
			   OLD.competition_id IS DISTINCT FROM NEW.competition_id OR
			   OLD.epoch_number IS DISTINCT FROM NEW.epoch_number OR
			   OLD.workload_commitment IS DISTINCT FROM NEW.workload_commitment OR
			   OLD.seed_nonce IS DISTINCT FROM NEW.seed_nonce OR
			   OLD.seed_ciphertext IS DISTINCT FROM NEW.seed_ciphertext OR
			   OLD.providers_sha256 IS DISTINCT FROM NEW.providers_sha256 OR
			   OLD.providers_path IS DISTINCT FROM NEW.providers_path OR
			   OLD.policy_json IS DISTINCT FROM NEW.policy_json OR
			   OLD.opens_at IS DISTINCT FROM NEW.opens_at OR
			   OLD.closes_at IS DISTINCT FROM NEW.closes_at OR
			   OLD.reveal_at IS DISTINCT FROM NEW.reveal_at OR
			   OLD.created_at IS DISTINCT FROM NEW.created_at OR
			   (OLD.admission_closed_at IS NOT NULL AND
			       OLD.admission_closed_at IS DISTINCT FROM NEW.admission_closed_at) OR
			   (OLD.canceled AND NOT NEW.canceled) OR
			   (OLD.finalized_at IS NOT NULL AND (
			       OLD.finalized_at IS DISTINCT FROM NEW.finalized_at OR
			       OLD.winner_job_id IS DISTINCT FROM NEW.winner_job_id
			   )) OR
			   (NEW.finalized_at IS NULL AND NEW.winner_job_id IS NOT NULL) OR
			   (NEW.finalized_at IS NOT NULL AND
			       NEW.finalized_at < COALESCE(NEW.admission_closed_at, NEW.closes_at))
			THEN
				RAISE EXCEPTION 'competition round immutable fields changed';
			END IF;
			IF NEW.winner_job_id IS NOT NULL AND NOT EXISTS (
				SELECT 1 FROM competition_job AS job
				WHERE job.job_id = NEW.winner_job_id
				  AND job.round_id = NEW.round_id
				  AND job.state = 'succeeded'
				  AND (job.score_json->>'placeable')::boolean
				  AND (NEW.staging OR (job.score_json->>'takeover_eligible')::boolean)
			) THEN
				RAISE EXCEPTION 'competition winner is not an eligible job in this round';
			END IF;
			RETURN NEW;
		END
		$competition_epoch_lifecycle_guard$;
	`),

	// An explicit, append-only operator approval lets Apex exercise its real
	// approved-winner path in staging without weakening production candidate
	// review or changing an already-finalized staging winner.
	newSqlMigration(`
		CREATE TABLE competition_staging_winner_approval (
			round_id uuid PRIMARY KEY REFERENCES competition_round(round_id),
			job_id uuid NOT NULL REFERENCES competition_job(job_id),
			reviewer_id varchar(128) NOT NULL CHECK (
				reviewer_id ~ '^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$'
			),
			reason text NOT NULL CHECK (octet_length(reason) BETWEEN 1 AND 4096),
			evidence_json json NOT NULL CHECK (json_typeof(evidence_json) = 'object'),
			evidence_sha256 varchar(64) NOT NULL CHECK (evidence_sha256 ~ '^[0-9a-f]{64}$'),
			reviewed_at timestamp NOT NULL
		);
		CREATE TRIGGER competition_staging_winner_approval_append_only
		BEFORE UPDATE OR DELETE ON competition_staging_winner_approval
		FOR EACH ROW EXECUTE FUNCTION competition_append_only_guard();
		CREATE FUNCTION competition_staging_winner_approval_guard()
		RETURNS trigger LANGUAGE plpgsql AS $staging_winner_approval_guard$
		BEGIN
			IF NOT EXISTS (
				SELECT 1 FROM competition_round AS round
				JOIN competition_job AS job ON job.job_id = NEW.job_id
				WHERE round.round_id = NEW.round_id AND round.staging = true
				  AND round.canceled = false AND round.finalized_at IS NOT NULL
				  AND round.winner_job_id = NEW.job_id AND job.round_id = NEW.round_id
				  AND job.state = 'succeeded'
			) THEN
				RAISE EXCEPTION 'staging approval requires the finalized winning job';
			END IF;
			RETURN NEW;
		END
		$staging_winner_approval_guard$;
		CREATE TRIGGER competition_staging_winner_approval_insert_guard
		BEFORE INSERT ON competition_staging_winner_approval
		FOR EACH ROW EXECUTE FUNCTION competition_staging_winner_approval_guard();
	`),

	// Explicit ARIN exceptions follow connection location refreshes into the
	// existing provider rollup. No IP address or inferred hosting flag is stored.
	newSqlMigration(`
		ALTER TABLE network_client_location
			ADD COLUMN arin_risk boolean NOT NULL DEFAULT false,
			ADD COLUMN arin_non_quality boolean NOT NULL DEFAULT false;
		ALTER TABLE network_client_location_reliability
			ADD COLUMN arin_risk boolean NOT NULL DEFAULT false,
			ADD COLUMN arin_non_quality boolean NOT NULL DEFAULT false;
	`),

	// Accepted probe runs are immutable and idempotent. Quota progress belongs
	// to durable rolling four-hour progress, separate from the eight-hour serving window.
	newSqlMigration(`
		CREATE TABLE provider_egress_health_history (
			run_id uuid PRIMARY KEY,
			client_id uuid NOT NULL,
			measured_at timestamp NOT NULL,
			ok_count integer NOT NULL CHECK (ok_count >= 0),
			total_count integer NOT NULL CHECK (total_count >= ok_count),
			class_results jsonb NOT NULL,
			tls_authentication_failure boolean NOT NULL,
			cycle_started_at timestamp NULL
		);
		CREATE INDEX provider_egress_health_history_client_time
			ON provider_egress_health_history (client_id, measured_at);
		CREATE INDEX provider_egress_health_history_time
			ON provider_egress_health_history (measured_at);
		CREATE TABLE provider_egress_probe_cycle (
			client_id uuid PRIMARY KEY,
			cycle_started_at timestamp NOT NULL,
			success_count integer NOT NULL DEFAULT 0 CHECK (success_count >= 0),
			error_count integer NOT NULL DEFAULT 0 CHECK (error_count >= 0),
			latest_result_at timestamp NULL,
			next_attempt_at timestamp NOT NULL
		);
		CREATE INDEX provider_egress_probe_cycle_next_attempt
			ON provider_egress_probe_cycle (next_attempt_at, client_id);
	`),

	// A delayed security event must not be hidden by a newer unmeasured report.
	// URL-specific recovery requires newer authenticated TLS evidence, even when
	// quality fails; equal-time security findings win. Legacy unknown targets stay.
	newSqlMigration(`
		ALTER TABLE provider_egress_health ADD COLUMN security_measured_at timestamp;
		UPDATE provider_egress_health SET security_measured_at = measured_at
			WHERE tls_authentication_failure OR ok_count > 0;
	`),

	// Admission maintains this scheduling hint once per rollup. The claim
	// rechecks authoritative gates while its head index skips ineligible rows.
	newSqlMigration(`
		ALTER TABLE provider_egress_probe_cycle ADD COLUMN eligible boolean NOT NULL DEFAULT false;
		CREATE INDEX provider_egress_probe_cycle_eligible_next_attempt
			ON provider_egress_probe_cycle (next_attempt_at, client_id) WHERE eligible;
	`),

	// Rolling quota reads at most ten accepted individual URL successes. Grouped
	// legacy reports remain audit evidence but cannot satisfy this URL target.
	newSqlMigration(`
		ALTER TABLE provider_egress_health_history ADD COLUMN url_probe boolean NOT NULL DEFAULT false;
		UPDATE provider_egress_health_history SET url_probe=true
			WHERE cycle_started_at IS NOT NULL AND total_count=1;
		CREATE INDEX provider_egress_health_history_url_success
			ON provider_egress_health_history(client_id, measured_at DESC)
			WHERE url_probe AND ok_count=1;
		ALTER TABLE provider_egress_probe_cycle ADD COLUMN outcome_count bigint NOT NULL DEFAULT 0;
		UPDATE provider_egress_probe_cycle AS cycle SET outcome_count=history.outcomes
		FROM (SELECT client_id,COUNT(*) AS outcomes FROM provider_egress_health_history
			WHERE url_probe GROUP BY client_id) AS history
		WHERE cycle.client_id=history.client_id;
	`),

	// Certificate findings are recovered only by a newer authenticated response
	// from the exact affected URL. Legacy aggregate findings retain quarantine
	// until their target can be reconstructed from trustworthy historical data.
	newSqlMigration(`
		CREATE TABLE provider_egress_url_security (
			client_id uuid NOT NULL,
			url_key varchar(64) NOT NULL,
			destination jsonb NOT NULL,
			measured_at timestamp NOT NULL,
			tls_failure boolean NOT NULL,
			PRIMARY KEY (client_id,url_key)
		);
		CREATE INDEX provider_egress_url_security_unresolved
			ON provider_egress_url_security(client_id,url_key) WHERE tls_failure;
		ALTER TABLE provider_egress_health ADD COLUMN legacy_tls_authentication_failure boolean NOT NULL DEFAULT false;
		UPDATE provider_egress_health SET legacy_tls_authentication_failure=tls_authentication_failure;
		ALTER TABLE provider_egress_health_history ADD COLUMN url_probe_evidence jsonb;
	`),

	// Stable logical routing lets an empty shard seek only its own due heads.
	// Existing receipt tokens, pacing deadlines, and counts do not change.
	newSqlMigration(`
		ALTER TABLE provider_egress_probe_cycle ADD COLUMN slot_id smallint
			GENERATED ALWAYS AS (((hashtext(client_id::text)%1024)+1024)%1024) STORED;
		CREATE INDEX provider_egress_probe_cycle_slot_next_attempt
			ON provider_egress_probe_cycle(slot_id,next_attempt_at,client_id) WHERE eligible;
	`),

	// Version zero retains legacy history without asserting the real-content,
	// redirect, timing, and wire-throughput contract of URL policy version one.
	newSqlMigration(`
		ALTER TABLE provider_egress_health_history
			ADD COLUMN url_probe_policy_version integer NOT NULL DEFAULT 0;
		DROP INDEX provider_egress_health_history_url_success;
		CREATE INDEX provider_egress_health_history_url_success
			ON provider_egress_health_history(client_id, measured_at DESC)
			WHERE url_probe AND url_probe_policy_version=1 AND ok_count=1;
	`),

	// A false exception bit is not proof a connected address was classified.
	// Connect stamps successful lookups against the actual loaded MMDB epoch;
	// legacy rows and explicit lookup overrides remain visibly unclassified.
	newSqlMigration(`
		ALTER TABLE network_client_location
			ADD COLUMN arin_lookup_at timestamp,
			ADD COLUMN arin_database_build_epoch bigint NOT NULL DEFAULT 0;
	`),

	// Complete exclusions include disconnected history, but default-false rows
	// need not be read on every publication. Build the sparse covering index
	// online; a retry first removes residue from an interrupted concurrent build.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS network_client_location_reliability_arin_exceptions
	`, `
		CREATE INDEX CONCURRENTLY network_client_location_reliability_arin_exceptions
		ON network_client_location_reliability (client_id)
		INCLUDE (arin_risk, arin_non_quality)
		WHERE arin_risk OR arin_non_quality
	`, `
		DROP INDEX IF EXISTS network_client_location_reliability_arin_exceptions;
		CREATE INDEX network_client_location_reliability_arin_exceptions
		ON network_client_location_reliability (client_id)
		INCLUDE (arin_risk, arin_non_quality)
		WHERE arin_risk OR arin_non_quality
	`),

	// Durable issued claims distinguish completed URL turns from retries and
	// abandoned leases. Four-hour priority is enabled only after writer warmup.
	newSqlMigration(`
		ALTER TABLE provider_egress_probe_cycle
			ADD COLUMN claim_ordinal bigint NOT NULL DEFAULT 0 CHECK (claim_ordinal >= 0),
			ADD COLUMN completed_run_count bigint NOT NULL DEFAULT 0 CHECK (completed_run_count >= 0),
			ADD COLUMN completed_next_expiry_at timestamp,
			ADD COLUMN completed_priority_ready boolean NOT NULL DEFAULT false;
		CREATE TABLE provider_url_probe_run (
			client_id uuid NOT NULL,
			claim_ordinal bigint NOT NULL CHECK (claim_ordinal > 0),
			claimed_at timestamp NOT NULL,
			reported_completed_at timestamp,
			completed_at timestamp,
			received_at timestamp,
			probe_failure varchar(64) NOT NULL DEFAULT '',
			counted boolean NOT NULL DEFAULT false,
			PRIMARY KEY (client_id, claim_ordinal),
			CHECK ((completed_at IS NULL) = (received_at IS NULL)),
			CHECK (completed_at IS NULL OR (claimed_at <= completed_at AND completed_at <= received_at)),
			CHECK (NOT counted OR completed_at IS NOT NULL)
		);
		CREATE INDEX provider_url_probe_run_active
			ON provider_url_probe_run(client_id, completed_at, claim_ordinal) WHERE counted;
		CREATE INDEX provider_url_probe_run_retention
			ON provider_url_probe_run(claimed_at, client_id, claim_ordinal) WHERE NOT counted;
		CREATE FUNCTION provider_url_probe_ready_invalidate() RETURNS trigger LANGUAGE plpgsql AS $ready$
		BEGIN
			IF NEW.next_attempt_at IS DISTINCT FROM OLD.next_attempt_at OR NOT NEW.eligible THEN
				NEW.completed_priority_ready := false;
			END IF;
			RETURN NEW;
		END
		$ready$;
		CREATE TRIGGER provider_url_probe_ready_invalidate
			BEFORE UPDATE OF next_attempt_at, eligible ON provider_egress_probe_cycle
			FOR EACH ROW EXECUTE FUNCTION provider_url_probe_ready_invalidate();
	`),

	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_completed_ready
	`, `
		CREATE INDEX CONCURRENTLY provider_probe_cycle_completed_ready
			ON provider_egress_probe_cycle(completed_run_count,next_attempt_at,client_id) WHERE eligible AND completed_priority_ready
	`, `
		DROP INDEX IF EXISTS provider_probe_cycle_completed_ready;
		CREATE INDEX provider_probe_cycle_completed_ready
			ON provider_egress_probe_cycle(completed_run_count,next_attempt_at,client_id) WHERE eligible AND completed_priority_ready
	`),

	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_slot_completed_ready
	`, `
		CREATE INDEX CONCURRENTLY provider_probe_cycle_slot_completed_ready
			ON provider_egress_probe_cycle(slot_id,completed_run_count,next_attempt_at,client_id) WHERE eligible AND completed_priority_ready
	`, `
		DROP INDEX IF EXISTS provider_probe_cycle_slot_completed_ready;
		CREATE INDEX provider_probe_cycle_slot_completed_ready
			ON provider_egress_probe_cycle(slot_id,completed_run_count,next_attempt_at,client_id) WHERE eligible AND completed_priority_ready
	`),

	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_completed_waiting
	`, `
		CREATE INDEX CONCURRENTLY provider_probe_cycle_completed_waiting
			ON provider_egress_probe_cycle(next_attempt_at,client_id) WHERE eligible AND NOT completed_priority_ready
	`, `
		DROP INDEX IF EXISTS provider_probe_cycle_completed_waiting;
		CREATE INDEX provider_probe_cycle_completed_waiting
			ON provider_egress_probe_cycle(next_attempt_at,client_id) WHERE eligible AND NOT completed_priority_ready
	`),

	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_slot_completed_waiting
	`, `
		CREATE INDEX CONCURRENTLY provider_probe_cycle_slot_completed_waiting
			ON provider_egress_probe_cycle(slot_id,next_attempt_at,client_id) WHERE eligible AND NOT completed_priority_ready
	`, `
		DROP INDEX IF EXISTS provider_probe_cycle_slot_completed_waiting;
		CREATE INDEX provider_probe_cycle_slot_completed_waiting
			ON provider_egress_probe_cycle(slot_id,next_attempt_at,client_id) WHERE eligible AND NOT completed_priority_ready
	`),

	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_completed_expiry
	`, `
		CREATE INDEX CONCURRENTLY provider_probe_cycle_completed_expiry
			ON provider_egress_probe_cycle(completed_next_expiry_at,client_id) WHERE completed_next_expiry_at IS NOT NULL
	`, `
		DROP INDEX IF EXISTS provider_probe_cycle_completed_expiry;
		CREATE INDEX provider_probe_cycle_completed_expiry
			ON provider_egress_probe_cycle(completed_next_expiry_at,client_id) WHERE completed_next_expiry_at IS NOT NULL
	`),

	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_slot_completed_expiry
	`, `
		CREATE INDEX CONCURRENTLY provider_probe_cycle_slot_completed_expiry
			ON provider_egress_probe_cycle(slot_id,completed_next_expiry_at,client_id) WHERE completed_next_expiry_at IS NOT NULL
	`, `
		DROP INDEX IF EXISTS provider_probe_cycle_slot_completed_expiry;
		CREATE INDEX provider_probe_cycle_slot_completed_expiry
			ON provider_egress_probe_cycle(slot_id,completed_next_expiry_at,client_id) WHERE completed_next_expiry_at IS NOT NULL
	`),

	// Install before enabling ordered grant paging. The active-only index
	// matches the payer, expiry cutoff and complete allocation order, allowing
	// a funded page to stop without reading every eligible grant. Keep mutable
	// balance amounts out of INCLUDE so every reservation update does not add
	// covering-index work. Concurrent builds may await old backup snapshots;
	// see docs/operations/grant-index-rollout.md for the deployment boundary.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS transfer_balance_active_network_end_start_id
	`, `
		CREATE INDEX CONCURRENTLY transfer_balance_active_network_end_start_id
		ON transfer_balance (network_id, end_time, start_time, balance_id)
		WHERE active
	`, `
		DROP INDEX IF EXISTS transfer_balance_active_network_end_start_id;
		CREATE INDEX transfer_balance_active_network_end_start_id
		ON transfer_balance (network_id, end_time, start_time, balance_id)
		WHERE active
	`),

	// Observed invalid minutes must not become missing-neutral client history.
	// Old running writers do not maintain this count; their next checkpoint
	// invalidates its version so a new writer re-anchors before using it.
	newSqlMigration(`
		ALTER TABLE client_reliability_running
			ADD COLUMN observed_row_count bigint NOT NULL DEFAULT 0 CHECK (observed_row_count >= 0);
		ALTER TABLE client_reliability_running_window
			ADD COLUMN observation_version smallint NOT NULL DEFAULT 0,
			ADD COLUMN observation_write_token uuid;
		CREATE FUNCTION client_reliability_running_window_observation_guard() RETURNS trigger LANGUAGE plpgsql AS $observations$
		BEGIN
			IF TG_OP = 'INSERT' THEN
				IF NEW.observation_write_token IS NULL THEN
					NEW.observation_version := 0;
				END IF;
			ELSIF NEW.observation_write_token IS NULL OR
				NEW.observation_write_token IS NOT DISTINCT FROM OLD.observation_write_token THEN
				NEW.observation_version := 0;
			END IF;
			RETURN NEW;
		END
		$observations$;
		CREATE TRIGGER client_reliability_running_window_observation_guard
			BEFORE INSERT OR UPDATE ON client_reliability_running_window
			FOR EACH ROW EXECUTE FUNCTION client_reliability_running_window_observation_guard();
	`),

	// The rolling quota counts accepted measured URL success and failure. Keep
	// the old success index for its diagnostic projection and rolling upgrades;
	// this exact predicate bounds quota lookups without scanning local/legacy
	// reports. Install before readers switch to the total measured-run target.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS provider_egress_health_history_url_run
	`, `
		CREATE INDEX CONCURRENTLY provider_egress_health_history_url_run
			ON provider_egress_health_history(client_id, measured_at DESC)
			WHERE url_probe AND url_probe_policy_version=1 AND total_count=1 AND (ok_count=0 OR ok_count=1)
	`, `
		DROP INDEX IF EXISTS provider_egress_health_history_url_run;
		CREATE INDEX provider_egress_health_history_url_run
			ON provider_egress_health_history(client_id, measured_at DESC)
			WHERE url_probe AND url_probe_policy_version=1 AND total_count=1 AND (ok_count=0 OR ok_count=1)
	`),
	// Main's published catalog ends at version 741. The mainnet hardening
	// series follows intact at 742–749; existing catalog identities stay fixed.
	// Subnet usage is independent of escrow/payment. NULL denotes legacy
	// direction or usage that cannot be reconstructed safely after the fact.
	newSqlMigration(`
		ALTER TABLE transfer_contract
			ADD COLUMN usage_origin_is_source boolean NULL,
			ADD COLUMN usage_unverified boolean NOT NULL DEFAULT false,
			ADD COLUMN provider_usage jsonb NULL;
		ALTER TABLE transfer_contract
			ADD CONSTRAINT transfer_contract_provider_usage_shape CHECK (
				provider_usage IS NULL OR jsonb_typeof(provider_usage) = 'object'
			) NOT VALID;
	`),
	newOnlineSqlMigration(
		`CREATE INDEX CONCURRENTLY IF NOT EXISTS transfer_contract_closed_usage
		 ON transfer_contract (close_time, contract_id) WHERE outcome IS NOT NULL`,
		`CREATE INDEX IF NOT EXISTS transfer_contract_closed_usage
		 ON transfer_contract (close_time, contract_id) WHERE outcome IS NOT NULL`,
	),
	// Policy changes start a fresh signed segment without rewriting history.
	newSqlMigration(clientKeyPolicyHistorySchemaSql),
	// Mixed-version writers must not create new missing usage or rewrite credit.
	newSqlMigration(contractUsageGuardSchemaSql),
	// Billing cleanup retains original usage atomically, without historical backfill.
	newSqlMigration(providerUsageArchiveSchemaSql),
	// Commit cache ordering fences with every reservation transition.
	newSqlMigration(netEscrowRevisionSchemaSql),
	// A missing terminal close time is retained debt, not an empty usage epoch.
	// Keep its existence probe off the ordinary open/canceled contract history.
	// Retry an interrupted online build rather than preserving an invalid index.
	newRestartableOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_usage_missing_time`,
		`CREATE INDEX CONCURRENTLY transfer_contract_usage_missing_time
		 ON transfer_contract (contract_id) WHERE close_time IS NULL AND
		 outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')`,
		`DROP INDEX IF EXISTS transfer_contract_usage_missing_time;
		 CREATE INDEX transfer_contract_usage_missing_time
		 ON transfer_contract (contract_id) WHERE close_time IS NULL AND
		 outcome IN ('settled','dispute_resolved_to_source','dispute_resolved_to_destination')`,
	),
	// Persist the server-issued identity atomically with resumable registration.
	newSqlMigration(clientRegistrationSchemaSql),
	// Positive subscriber evidence is absent on old writers and legacy rows.
	// The rollup and Quality request guard exclude those rows until reclassified.
	newSqlMigration(`
		ALTER TABLE network_client_location
			ADD COLUMN arin_quality_verified boolean NOT NULL DEFAULT false;
	`),
	// Old upserts omit the positive fact on conflict and would retain a previous
	// true value. Fence every write, including schema-750 writers and no-op updates.
	newSqlMigration(subscriberQualityWriteGuardSchemaSql),
	// Private probe passes own their disposable network and balance atomically.
	newSqlMigration(proberShardSchemaSql),
	// Keep reservation-revision work proportional to the changed contracts,
	// even when the unsettled partial index has stale false-zero statistics.
	newSqlMigration(netEscrowContractsRevisionPointLookupSql),
	// Cache exact admission snapshots at the guarded durable revision.
	newSqlMigration(netEscrowAdmissionSnapshotSchemaSql),
	// Reader compatibility only; approximate admission remains disabled.
	newSqlMigration(redisContractAdmissionSchemaSql),
	// Corrections retain their original earning window across safe re-planning.
	newSqlMigration(providerPaymentBonusSchemaSql),
	// The earning asset boundary is prepared explicitly and cannot drift with a file edit.
	newSqlMigration(providerPayoutBoundarySchemaSql),
	// Independent settlement records keep shared grant writes out of contract closure.
	newSqlMigration(transferDebitJournalSchemaSql),
	// acceptance-test balance drains (model/test_balance_drain_model.go). Each
	// row is the audit record of one drain; rows are never deleted. The partial
	// index keeps the in-window lookup an index probe.
	newSqlMigration(`
        CREATE TABLE test_balance_drain (
            drain_id uuid NOT NULL,
            network_id uuid NOT NULL,
            start_time timestamp NOT NULL,
            end_time timestamp NOT NULL,
            restore_time timestamp NULL,
            drained_balance_byte_count bigint NOT NULL,

            PRIMARY KEY (drain_id)
        )
    `),
	newSqlMigration(`
        CREATE INDEX test_balance_drain_network_id_end_time ON test_balance_drain (network_id, end_time) WHERE restore_time IS NULL
    `),

	// Memo-less USDC payments on Solana. Each quote gets a unique amount (the
	// price plus a sub-cent suffix of 1 to 9999 micro-USDC), so a transfer of
	// exactly that amount identifies its intent without the reference.
	//
	// expected_amount_micro is the exact quote in micro-USDC; NULL for intents
	// quoted without a suffix, which only ever match by reference.
	//
	// solana_payment_amount_reservation holds each amount for its intent until
	// reserved_until (the intent's expiry plus a hold), so an amount is never
	// quoted to a second buyer while a late payment of the first quote could
	// still arrive -- swept intents are deleted, but their reservation stays.
	//
	// sender_account and match_note give support what it needs to credit a
	// memo-less payment by hand when it could not be matched unambiguously.
	newSqlMigration(`
		ALTER TABLE solana_payment_intent
			ADD COLUMN expected_amount_micro bigint NULL;

		CREATE INDEX solana_payment_intent_expected_amount_micro
			ON solana_payment_intent (expected_amount_micro, expires_at)
			WHERE expected_amount_micro IS NOT NULL;

		CREATE TABLE solana_payment_amount_reservation (
			amount_micro bigint NOT NULL PRIMARY KEY,
			payment_reference text NOT NULL,
			reserved_until timestamp NOT NULL
		);

		ALTER TABLE solana_unfulfilled_payment
			ADD COLUMN sender_account varchar(64) NULL,
			ADD COLUMN match_note text NULL;
	`),
	// Caller operation IDs retain one exact customer transfer challenge request.
	// Append after the complete published asynchronous-debit/Solana prefix.
	newSqlMigration(circleTransferRequestSchemaSql),
	// Unmarked contracts retain reservations until one bounded worker settles them.
	newSqlMigration(legacySettlementIntentSchemaSql),
	// One durable receipt per logical close report, scoped to its contract.
	newSqlMigration(contractCloseReportSchemaSql),
	// App Store offer-code bindings (model/apple_offer_code_binding_model.go):
	// an offer-code redemption carries no appAccountToken, so the verify
	// endpoint binds its subscription to the network that was issued the
	// welcome offer code, once. Renewals resolve through the same row.
	newSqlMigration(`
		CREATE TABLE apple_offer_code_binding (
			original_transaction_id varchar(128) NOT NULL,
			network_id uuid NOT NULL,
			transaction_id varchar(128) NOT NULL,
			offer_identifier varchar(128) NOT NULL,
			bound_at timestamp NOT NULL,

			PRIMARY KEY (original_transaction_id)
		)
	`),
	// Google Play purchase bindings (model/play_purchase_binding_model.go): a
	// purchase made outside the app's billing flow (a Play Store promo code
	// redemption) carries no obfuscated account id, so the verify endpoint
	// binds its token to the network that was issued the welcome offer, once.
	// Linked tokens of the same subscription resolve through the same root.
	newSqlMigration(`
		CREATE TABLE play_purchase_binding (
			purchase_token text NOT NULL,
			root_purchase_token text NOT NULL,
			network_id uuid NOT NULL,
			offer varchar(256) NOT NULL,
			bound_at timestamp NOT NULL,

			PRIMARY KEY (purchase_token)
		)
	`),
	// Optional original evidence is appended after the complete published prefix.
	// Existing v764 receipts keep their schema, custody and rolling-writer role.
	newSqlMigration(contractCloseReportEvidenceSchemaSql),
	newSqlMigration(contractCloseOriginalSchemaSql),
	newSqlMigration(contractCloseInventorySchemaSql),
	newSqlMigration(verifyOriginalSchemaSql),
	newSqlMigration(providerWorkOriginalSchemaSql),
	newSqlMigration(walletMappingConsentSchemaSql),
	newSqlMigration(verifyOriginalRequestSchemaSql),
	newSqlMigration(providerWorkOwnerSchemaSql),
	newSqlMigration(verifyRequestClosureSchemaSql),
	newSqlMigration(providerWorkSessionSchemaSql),
	newSqlMigration(stOperatorGasSchemaSql),
	newSqlMigration(providerWorkOpenSchemaSql),
	newSqlMigration(verifyOriginalRequestJsonRepairSql),
	newSqlMigration(stNativeFeeSettlementSchemaSql),
	// The recurring grant that wrote a balance (model.GrantKind: free, pro,
	// referral), so the balance summary can leave out a grant in its grace once the
	// next grant of its kind has started. Nullable without a default, so adding it
	// rewrites no rows, and nothing is backfilled: older rows, and rows from
	// binaries that predate it during a rollout, stay NULL and the summary
	// recognizes those grants by their exact window. The lock timeout keeps the
	// ALTER from waiting behind a long lock holder (the nightly pg_dump holds its
	// share lock for hours) with every balance query queued behind it; a migrate
	// that times out is re-run.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE transfer_balance ADD COLUMN grant_kind varchar(32) NULL;
	`),
	newSqlMigration(providerWorkSessionContentionRepairSql),
	// Account messages commit with the state change that owes them, and a task
	// delivers them after the commit (db_account_message_outbox.go). A new table:
	// nothing is rewritten, and old binaries never read it.
	newSqlMigration(accountMessageOutboxSchemaSql),
	// The search update log is read in commit order
	// (search.SearchUpdatePosition): each record carries the transaction that
	// wrote it, and a poll reads a transaction's records once it has finished.
	// Read by update id alone, a record that committed after a later record had
	// been read went unread. The constant default leaves the existing rows
	// unrewritten, at 0, the oldest; new rows, from new and old binaries alike,
	// take their transaction's id. The lock timeout keeps the ALTER from
	// queueing every search write behind a long lock holder; a migrate that
	// times out is re-run.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE search_value_update
			ADD COLUMN xid xid8 NOT NULL DEFAULT '0',
			ALTER COLUMN xid SET DEFAULT pg_current_xact_id();
	`),
	// The poll reads a realm's records in (xid, update id) order.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS search_value_update_realm_xid_update_id
	`, `
		CREATE INDEX CONCURRENTLY search_value_update_realm_xid_update_id
		ON search_value_update (realm, xid, update_id)
	`, `
		DROP INDEX IF EXISTS search_value_update_realm_xid_update_id;
		CREATE INDEX search_value_update_realm_xid_update_id
		ON search_value_update (realm, xid, update_id)
	`),
	// Network wallet consent chains and the settled earning wallet of each
	// published release epoch (db_network_wallet_mapping_consent.go). New
	// tables: nothing is rewritten, and old binaries never read them.
	newSqlMigration(networkWalletMappingConsentSchemaSql),
	// Egress URL probe priority for intent providers in their qualification
	// grace (model/provider_intent_model.go): one row per provider while its
	// attempt is pending, read by primary key from the URL probe admission. A
	// new table: nothing is rewritten. It must exist before a binary that reads
	// it serves.
	newSqlMigration(`
		CREATE TABLE provider_intent_probe_priority (
			client_id uuid NOT NULL PRIMARY KEY,
			priority_since timestamp NOT NULL,
			update_time timestamp NOT NULL
		)
	`),
	// Provider installs: top-level clients created with provide intent
	// (POST /network/auth-client provide_intent). Like proxy_device_config, the
	// row is the client's category for its life: never a network peer and not
	// counted by the peer valve or the top-level client cap
	// (model/peer_model.go). A new table: nothing is rewritten. It must exist
	// before a binary that reads it serves.
	newSqlMigration(`
		CREATE TABLE network_client_provider_intent (
			client_id uuid NOT NULL PRIMARY KEY,
			create_time timestamp NOT NULL
		)
	`),
	// 789: global hotkey wallet consent chains and the networks that submitted
	// them, per-network hotkey delegations and the hotkey mode of settled
	// earning wallets (db_hotkey_wallet_mapping_consent.go). New tables plus
	// nullable columns and a widened mode check on st_payout_wallet_resolution:
	// existing rows are validated, not rewritten, and old binaries keep writing
	// valid rows.
	newSqlMigration(hotkeyWalletMappingConsentSchemaSql),
	// 790: only new writers assign an absolute contract deadline. No default or
	// backfill: old contracts and rolling old writers retain their quiet expiry.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE transfer_contract ADD COLUMN expiration_time timestamp NULL;
	`),
	// 791: nullable per-intent scheduling key; no default and no table rewrite.
	newSqlMigration(legacySettlementPayerSchemaSql),
	// 792: seek past a whole payer without scanning its contract prefix.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS legacy_settlement_intent_payer_due
	`, `
		CREATE INDEX CONCURRENTLY legacy_settlement_intent_payer_due
		ON legacy_settlement_intent (shard, payer_network_id, next_attempt_time, contract_id)
		WHERE payer_network_id IS NOT NULL
	`, `
		DROP INDEX IF EXISTS legacy_settlement_intent_payer_due;
		CREATE INDEX legacy_settlement_intent_payer_due
		ON legacy_settlement_intent (shard, payer_network_id, next_attempt_time, contract_id)
		WHERE payer_network_id IS NOT NULL
	`),
	// 793: registration discovers only the still-unassigned bounded prefix.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS legacy_settlement_intent_payer_missing
	`, `
		CREATE INDEX CONCURRENTLY legacy_settlement_intent_payer_missing
		ON legacy_settlement_intent (shard, contract_id) WHERE payer_network_id IS NULL
	`, `
		DROP INDEX IF EXISTS legacy_settlement_intent_payer_missing;
		CREATE INDEX legacy_settlement_intent_payer_missing
		ON legacy_settlement_intent (shard, contract_id) WHERE payer_network_id IS NULL
	`),
	// 794: the tiered extender directory (connect/EXTENDER.md R). The tier an
	// extender is signed into and the one place a canary is published, both
	// on the extender row with defaults an old binary never reads; the
	// release ledger of the gated tier (R3: requests per identity and
	// vantage, releases per record and country); and the block reports the
	// per-country blocked state is derived from (R4). New columns with
	// defaults and new tables: nothing is rewritten.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE network_extender ADD COLUMN directory_tier smallint NOT NULL DEFAULT 0;
		ALTER TABLE network_extender ADD COLUMN canary_channel varchar NULL;

		CREATE TABLE network_extender_release_request (
			request_id uuid NOT NULL PRIMARY KEY,
			identity bytea NOT NULL,
			vantage varchar NOT NULL,
			request_time timestamp NOT NULL
		);
		CREATE INDEX network_extender_release_request_identity_request_time
		ON network_extender_release_request (identity, request_time);
		CREATE INDEX network_extender_release_request_vantage_request_time
		ON network_extender_release_request (vantage, request_time);

		CREATE TABLE network_extender_release (
			release_id uuid NOT NULL PRIMARY KEY,
			extender_id uuid NOT NULL,
			identity bytea NOT NULL,
			country_code varchar NOT NULL,
			epoch bigint NOT NULL,
			release_time timestamp NOT NULL
		);
		CREATE INDEX network_extender_release_extender_id_country_code_release_time
		ON network_extender_release (extender_id, country_code, release_time);
		CREATE INDEX network_extender_release_release_time
		ON network_extender_release (release_time);

		CREATE TABLE network_extender_block_report (
			report_id uuid NOT NULL PRIMARY KEY,
			extender_id uuid NOT NULL,
			client_id uuid NOT NULL,
			country_code varchar NOT NULL,
			report_time timestamp NOT NULL
		);
		CREATE INDEX network_extender_block_report_extender_id_country_code_report_time
		ON network_extender_block_report (extender_id, country_code, report_time);
		CREATE INDEX network_extender_block_report_report_time
		ON network_extender_block_report (report_time);
	`),
	newSqlMigration(`
		-- Atomic releases read prior disclosures by identity and epoch.
		CREATE INDEX network_extender_release_identity_epoch
		ON network_extender_release (identity, epoch, extender_id)
	`),
	// 796: retain run-once requests that commit after an execution was claimed.
	newSqlMigration(taskRunOnceGenerationSchemaSql),
	// 797: the Embed plan's per-network top-level client limit
	// (model/network_client_limit_model.go, EMBED1.md). An absent row is the
	// default LimitTopLevelClientIdsPerNetwork; ops sets a row for a network on
	// an Embed plan with `bringyourctl network client-limit`. Only the
	// AuthNetworkClient create cap reads it; the peer valve keeps the constant.
	// A new table: nothing is rewritten. It must exist before a binary that
	// reads it serves.
	newSqlMigration(`
		CREATE TABLE network_top_level_client_limit (
			network_id uuid NOT NULL PRIMARY KEY,
			top_level_client_limit integer NOT NULL,
			update_time timestamp NOT NULL
		)
	`),
	// 798: per-client data caps and usage (model/network_client_data_cap_model.go,
	// EMBED1.md). network_client_data_cap holds a top-level client's optional
	// monthly and running-total limits, its running total, and the capped
	// markers the escrow admission snapshot reads through the partial indexes.
	// network_client_data_usage is the monthly usage of every top-level client,
	// rolled up from redis by the RollupClientDataUsage task;
	// network_client_data_usage_drain makes each drained (block, shard) apply
	// exactly once and network_client_data_usage_rollup bounds the drain scan.
	// New tables: nothing is rewritten. They must exist before a binary that
	// reads them serves.
	newSqlMigration(`
		CREATE TABLE network_client_data_cap (
			client_id uuid NOT NULL PRIMARY KEY,
			network_id uuid NOT NULL,
			monthly_byte_limit bigint NULL,
			total_byte_limit bigint NULL,
			total_period_start timestamp NOT NULL,
			total_used_byte_count bigint NOT NULL DEFAULT 0,
			monthly_capped_period_start timestamp NULL,
			total_capped boolean NOT NULL DEFAULT false,
			create_time timestamp NOT NULL,
			update_time timestamp NOT NULL
		);
		CREATE INDEX network_client_data_cap_network_id_client_id
		ON network_client_data_cap (network_id, client_id)
		WHERE monthly_byte_limit IS NOT NULL OR total_byte_limit IS NOT NULL;
		CREATE INDEX network_client_data_cap_total_capped
		ON network_client_data_cap (client_id) WHERE total_capped;
		CREATE INDEX network_client_data_cap_monthly_capped
		ON network_client_data_cap (monthly_capped_period_start)
		WHERE monthly_capped_period_start IS NOT NULL;
		CREATE INDEX network_client_data_cap_monthly_paused
		ON network_client_data_cap (client_id) WHERE monthly_byte_limit = 0;

		CREATE TABLE network_client_data_usage (
			client_id uuid NOT NULL,
			period_start timestamp NOT NULL,
			network_id uuid NOT NULL,
			used_byte_count bigint NOT NULL,
			update_time timestamp NOT NULL,
			PRIMARY KEY (client_id, period_start)
		);
		CREATE INDEX network_client_data_usage_period_start
		ON network_client_data_usage (period_start);

		CREATE TABLE network_client_data_usage_drain (
			block_number bigint NOT NULL,
			shard integer NOT NULL,
			drain_time timestamp NOT NULL,
			PRIMARY KEY (block_number, shard)
		);
		CREATE INDEX network_client_data_usage_drain_drain_time
		ON network_client_data_usage_drain (drain_time);

		CREATE TABLE network_client_data_usage_rollup (
			singleton_id smallint NOT NULL PRIMARY KEY,
			max_drained_block bigint NOT NULL,
			update_time timestamp NOT NULL
		);
	`),
	// 799: services contact-sales leads (model/services_lead_model.go). A new
	// table: nothing is rewritten. It must exist before a binary that writes it
	// serves.
	newSqlMigration(`
		CREATE TABLE services_lead (
			lead_id uuid NOT NULL PRIMARY KEY,
			create_time timestamp NOT NULL,
			name varchar(256) NOT NULL,
			email varchar(256) NOT NULL,
			company varchar(256) NOT NULL,
			monthly_active_users bigint NOT NULL,
			monthly_data_budget_byte_count bigint NOT NULL,
			message text NOT NULL,
			notify_time timestamp NULL
		);
		CREATE INDEX services_lead_create_time ON services_lead (create_time);
	`),
	// 800: per-client ACL groups (model/network_client_acl_group_model.go). A
	// row exists only for a non-default group: no row means "default". An
	// "isolated" client never appears in the network's peer list, receives none
	// and does not count toward the peer valve. A new table: nothing is
	// rewritten. It must exist before a binary that reads it serves, since the
	// peer profile and the peer valve query it.
	newSqlMigration(`
		CREATE TABLE network_client_acl_group (
			client_id uuid NOT NULL PRIMARY KEY,
			network_id uuid NOT NULL,
			acl_group varchar(32) NOT NULL,
			update_time timestamp NOT NULL
		);
		CREATE INDEX network_client_acl_group_network_id
		ON network_client_acl_group (network_id, client_id);
	`),
	// 801: per-network Embed enablement (model/network_embed_model.go). A row
	// marks the network as Embed-enabled: ops writes it once a sales contract is
	// signed, and the data-cap and ACL-group APIs refuse every other network. A
	// new table: nothing is rewritten. It must exist before a binary that reads
	// it serves, since those routes check it first.
	newSqlMigration(`
		CREATE TABLE network_embed (
			network_id uuid NOT NULL PRIMARY KEY,
			enable_time timestamp NOT NULL
		);
	`),
	// 802: a disable keeps the network_embed row and sets disable_time, so a
	// network that was ever Embed-enabled stays known (AUTHZ1.md, decision 2).
	// Its client tokens, handed to a third party's users, stay refused on the
	// admin routes after a disable, while the Embed APIs follow the current
	// flag (disable_time IS NULL). A nullable column: no row is rewritten. It
	// must exist before a binary that reads it serves, since the Embed APIs and
	// the client token gate read it.
	newSqlMigration(`
		ALTER TABLE network_embed ADD COLUMN disable_time timestamp NULL;
	`),
	// 803: retained source identity classifies historical inferred payer hints.
	// This additive owner release must be deployed before combined dispatch.
	newSqlMigration(ContractCloseOwnerSchemaSql),
	// 804: source clients have an independent bounded due-order lane.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS legacy_settlement_intent_source_due
	`, `
		CREATE INDEX CONCURRENTLY legacy_settlement_intent_source_due
		ON legacy_settlement_intent(shard,source_client_id,next_attempt_time,contract_id)
		WHERE payer_network_id IS NULL AND source_client_id IS NOT NULL
	`, `DROP INDEX IF EXISTS legacy_settlement_intent_source_due; `+ContractCloseSourceDueIndexSql),
	// 805: enroll all unresolved owners, including old non-NULL payer hints.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS legacy_settlement_intent_owner_missing
	`, `
		CREATE INDEX CONCURRENTLY legacy_settlement_intent_owner_missing
		ON legacy_settlement_intent(shard,contract_id) WHERE source_client_id IS NULL
	`, `DROP INDEX IF EXISTS legacy_settlement_intent_owner_missing; `+ContractCloseOwnerMissingIndexSql),
	newSqlMigration(sessionSchemaSql),
	newRestartableOnlineSqlMigration(`DROP INDEX CONCURRENTLY IF EXISTS network_client_session_active`,
		`CREATE INDEX CONCURRENTLY network_client_session_active ON network_client(network_id,session_id,client_id) WHERE active AND session_id IS NOT NULL`, sessionClientIndexSql),
	newRestartableOnlineSqlMigration(`DROP INDEX CONCURRENTLY IF EXISTS auth_code_origin_session`,
		`CREATE INDEX CONCURRENTLY auth_code_origin_session ON auth_code(network_id,origin_session_id) WHERE active AND origin_session_id IS NOT NULL`, sessionAuthCodeIndexSql),
	// 809: function fairness seeks never filter a different function's backlog.
	newRestartableOnlineSqlMigration(`DROP INDEX CONCURRENTLY IF EXISTS pending_task_function_poll_order`,
		`CREATE INDEX CONCURRENTLY pending_task_function_poll_order ON pending_task
		(regexp_replace(function_name, '/v[0-9]+', '', 'g'), available_block, run_priority DESC, run_max_time_seconds DESC, task_id)`,
		`DROP INDEX IF EXISTS pending_task_function_poll_order; `+TaskClaimFunctionIndexSql),
	// 810: the audit's NULL-outcome arm also seeks its recorded close day.
	// Keep the contract-id-only unsettled index for its independent readers.
	newRestartableOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_audit_closed_null_day`,
		`CREATE INDEX CONCURRENTLY transfer_contract_audit_closed_null_day
		 ON transfer_contract (close_time, contract_id)
		 WHERE outcome IS NULL AND close_time IS NOT NULL`,
		`DROP INDEX IF EXISTS transfer_contract_audit_closed_null_day;
		 CREATE INDEX transfer_contract_audit_closed_null_day
		 ON transfer_contract (close_time, contract_id)
		 WHERE outcome IS NULL AND close_time IS NOT NULL`,
	).withIndexCompletion(810, "transfer_contract", "transfer_contract_audit_closed_null_day",
		"CREATE INDEX transfer_contract_audit_closed_null_day ON public.transfer_contract USING btree (close_time, contract_id) WHERE ((outcome IS NULL) AND (close_time IS NOT NULL))",
		"((outcome IS NULL) AND (close_time IS NOT NULL))"),
	// 811: a recurring grant and its task receipt commit together. Retain these
	// small receipts after balances expire so a delayed replay cannot mint again.
	// Apply before deploying taskworkers that pass a grant run identity.
	newSqlMigration(`
		CREATE TABLE transfer_balance_grant_run (
			run_id uuid NOT NULL,
			grant_kind varchar(32) NOT NULL,
			start_time timestamp NOT NULL,
			end_time timestamp NOT NULL,
			PRIMARY KEY (run_id, grant_kind)
		);
	`),
	// 812: terminal expiration can retain existing excluded proof without
	// rewriting it or manufacturing a new legacy exclusion at settlement.
	newSqlMigration(contractDeadlineUsageGuardSchemaSql),
	// 813: id-less checkpoints retain a conservative lower bound. Apply before
	// deploying close-report writers; existing aggregates are not rewritten.
	newSqlMigration(`ALTER TABLE contract_close
		ADD COLUMN legacy_checkpoint_byte_count bigint,
		ADD COLUMN identified_checkpoint_byte_count bigint`),
	// 814: durable payout planning (db_payment_plan_assignment.go). New tables
	// and a guard on transfer_escrow_sweep.payment_id updates; nothing is
	// rewritten. Apply before deploying taskworkers that stage plan sweeps.
	newSqlMigration(paymentPlanAssignmentSchemaSql),
	// 815: committed payout reliability windows (db_payment_plan_reliability.go).
	// New tables; nothing is rewritten. Apply before deploying taskworkers that
	// commit reliability scores before the plan transaction.
	newSqlMigration(paymentPlanReliabilitySchemaSql),

	// The index drops below remove indexes that no current reader uses, to cut
	// write amplification on the saturated Main primary. Each was audited on
	// 2026-10-11 against pg_stat_user_indexes (counters cumulative since the
	// 2026-08-24 18:24 UTC stats reset, last_idx_scan per index) and every query
	// in this repository, including the weekly orphan sweep, the payout plan,
	// maintenance and admin commands. Every insert and every non-HOT update of a
	// matching row still writes each of them.
	//
	// DROP INDEX CONCURRENTLY waits for every transaction that holds a lock on
	// the table, including a running pg_dump. Run these after such a
	// transaction ends, or pre-drop out of band with the same statement; IF
	// EXISTS then makes the migration a no-op. An interrupted drop leaves an
	// invalid index that the same statement removes when it is rerun.

	// 816: transfer_escrow_sweep_destination_id_sweep_time (24 GB on Main) served
	// the provider-payout stats that filtered sweeps by destination_id and
	// sweep_time. b12af6b3 moved those stats to provider_payouts, and the index
	// has not been scanned since 2026-09-07 23:24 UTC, through four Sunday
	// payouts and the October month boundary. Only the one-time
	// `bringyourctl db backfill-sweep-destination-id` still filtered on the
	// column, and it now scans the table instead. Apply outside the Sunday
	// 10:00 UTC payout, whose bulk payment_id update holds the sweep table.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS transfer_escrow_sweep_destination_id_sweep_time`,
		`DROP INDEX IF EXISTS transfer_escrow_sweep_destination_id_sweep_time`,
	),
	// 817: transfer_contract_pair_open_create_time (13 GB) served pair lookups
	// written as `open AND companion_contract_id IS NULL`. 20a9414e moved every
	// pair reader to the opaque unresolved CASE predicate, which this partial
	// index cannot match, and the unresolved pair indexes now serve them. Not
	// scanned since 2026-09-08 12:49 UTC. Dropping it also removes one of the
	// three priority rebuilds, each of which scans the whole contract heap.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_pair_open_create_time`,
		`DROP INDEX IF EXISTS transfer_contract_pair_open_create_time`,
	),
	// 818: transfer_contract_open_destination_partial (6 GB) served the
	// destination arm of `open AND (source_id = $1 OR destination_id = $1)`.
	// That reader now uses the unresolved CASE predicate (and has no production
	// caller), and the open-contract stats order by create_time through
	// transfer_contract_open_partial_create_time. Not scanned since 2026-09-27
	// 01:21 UTC. Dropping it also removes a whole-heap priority rebuild.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS transfer_contract_open_destination_partial`,
		`DROP INDEX IF EXISTS transfer_contract_open_destination_partial`,
	),
	// 819: pending_task_has_reschedule_error (3 GB) indexes a boolean ahead of
	// task_id. Every task insert and every claim or release writes it; those
	// updates move available_block, so they are never HOT.
	// Its only reader, task.ListRescheduledTasks, is called from tests alone; the
	// queue metrics count reschedule errors in a whole-table aggregate. Its 268
	// scans since 2026-08-24 came from manual queries.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS pending_task_has_reschedule_error`,
		`DROP INDEX IF EXISTS pending_task_has_reschedule_error`,
	),

	// 820: open connections keyed by handler, for handler retirement
	// (model/network_client_handler_retirement.go). Its discovery looked for
	// the clients of open rows whose handler row is gone by reading every open
	// row through network_client_connection_connected_client_id and probing the
	// handler table for each; with few orphans its LIMIT never ended the scan
	// early. On Main (2026-10-12, about 88k open rows of 3.3M) that averaged
	// 3.2M buffer hits and 9.8 s per pass, about one pass a minute (5,153
	// calls, max 448 s), and 1-15 s per pass in that day's slow log. Discovery
	// now skips from one handler id to the next through this index and reads
	// only the rows of absent handlers. Each connection adds one entry when it
	// opens; closing it writes none, and vacuum removes the closed entry.
	// Building it reads the 6.5 GB heap twice and waits for older snapshots,
	// without blocking writes. A completed build is kept, so it may be
	// pre-created out of band with the same statement. Services built with
	// this migration fail startup readiness until it is applied, so the new
	// discovery never runs without the index.
	newRestartableOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS network_client_connection_connected_handler_id`,
		`CREATE INDEX CONCURRENTLY network_client_connection_connected_handler_id
		 ON network_client_connection (handler_id) WHERE connected`,
		`DROP INDEX IF EXISTS network_client_connection_connected_handler_id;
		 CREATE INDEX network_client_connection_connected_handler_id
		 ON network_client_connection (handler_id) WHERE connected`,
	).withIndexCompletion(820, "network_client_connection", "network_client_connection_connected_handler_id",
		"CREATE INDEX network_client_connection_connected_handler_id ON public.network_client_connection USING btree (handler_id) WHERE connected",
		"connected"),

	// 821: settlement v2 ledger records and vault2 mirror (st_ledger_v2_schema.go).
	// New tables only. Apply before deploying a server with v2 addresses.
	newSqlMigration(stLedgerV2SchemaSql),
	// 822: settlement v2 ledger inputs at a million providers
	// (VERSION2-FINAL.md §8.2). st_verified_wallet_consent holds each
	// generation of a retained consent chain that verified completely through
	// some head, so epoch wallet selection verifies a chain once per head
	// (model/st_wallet_consent_verified.go). A column a kind does not carry
	// is zero; epochs and blocks are uint64 stored by bit pattern.
	// st_fleet_bound_sync is the next block the FleetBound scan has mirrored
	// into st_event, which bounds the head-exclusion candidates
	// (controller/st_head_exclusion.go). New tables: nothing is rewritten,
	// and v1 settlement reads neither.
	newSqlMigration(`
		CREATE TABLE st_verified_wallet_consent (
			scope_hash bytea NOT NULL CHECK (octet_length(scope_hash) = 32),
			kind varchar(16) NOT NULL CHECK (kind IN ('provider', 'network', 'delegation', 'hotkey')),
			owner bytea NOT NULL CHECK (octet_length(owner) IN (16, 32)),
			generation bigint NOT NULL CHECK (generation BETWEEN 1 AND 4096),
			original_hash bytea NOT NULL CHECK (octet_length(original_hash) = 32),
			from_epoch bigint NOT NULL,
			through_epoch bigint NOT NULL,
			wallet bytea NOT NULL CHECK (octet_length(wallet) = 32),
			network_id bytea NOT NULL CHECK (octet_length(network_id) = 16),
			consent_head_hash bytea NOT NULL CHECK (octet_length(consent_head_hash) = 32),
			consent_generation bigint NOT NULL,
			prospective_signer bytea NOT NULL CHECK (octet_length(prospective_signer) = 20),
			prospective_block bigint NOT NULL,
			prospective_epoch bigint NOT NULL,
			expires_at bigint NOT NULL,
			PRIMARY KEY (scope_hash, kind, owner, generation)
		);
		CREATE TABLE st_fleet_bound_sync (
			deployment_key varchar(96) NOT NULL PRIMARY KEY,
			next_block bigint NOT NULL
		);
	`),

	// 823: the price of each credited App Store transaction, in milliunits of
	// its ISO 4217 currency. Net revenue is USD and only a USD price converts,
	// so a credit in another currency records the paid marker and its price is
	// kept here. Rows credited earlier stay NULL: their price survives only as
	// the net revenue it was misread into, and their currency is unknown.
	// Nullable columns without a default rewrite nothing. Apply before
	// deploying the api and taskworker that write them.
	newSqlMigration(`
		ALTER TABLE apple_subscription_transaction
			ADD COLUMN price_milliunits bigint NULL,
			ADD COLUMN currency varchar(3) NULL
	`),

	// The index drops below were audited on 2026-10-12 like 816-819: Main's
	// pg_stat_user_indexes (counters since the 2026-08-24 18:24 UTC reset,
	// kept across the clean 2026-10-01 restart) and every query in this
	// repository. They reclaim about 25 GB of Main's nearly full disk and a
	// write on every insert into their tables. Apply them outside a running
	// pg_dump, as DROP INDEX CONCURRENTLY waits for every lock on the table.

	// 824: provider_work_session_event_transaction (13.3 GB on Main, 0 scans)
	// serves only providerWorkSignSessionEventsInTx, which runs only when the
	// optional provider_work_session.json signer is deployed, and it is not.
	// Every connection open and retirement appends an event that writes it. A
	// vault-loaded signer refuses to sign while the index is missing. Before
	// deploying that signer, add a migration that builds the index again
	// concurrently and supersedes this one in the migration signal, which pages
	// on a copy built by hand.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS provider_work_session_event_transaction`,
		`DROP INDEX IF EXISTS provider_work_session_event_transaction`,
	),
	// 825: contract_close_report_evidence_contract (11.1 GB, 14,162 scans)
	// duplicates contract_close_original_census (768, 3.3 billion scans). The
	// only contract-keyed reader, the ST epoch original-close census, filters
	// by contract_id and orders by client_id, report_id, which the census
	// index matches exactly; every other reader seeks the primary key. Nothing
	// orders evidence by party or accepted_at.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS contract_close_report_evidence_contract`,
		`DROP INDEX IF EXISTS contract_close_report_evidence_contract`,
	),
	// 826: provider_probe_cycle_completed_waiting (0.23 GB, 0 scans) serves
	// only the completed-run priority scans, which run only when the egress
	// rule url_completed_run_priority_since is set, and it is not. If it is
	// set later, the eligible next-attempt indexes (725, 728) serve the same
	// reads.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_completed_waiting`,
		`DROP INDEX IF EXISTS provider_probe_cycle_completed_waiting`,
	),
	// 827: provider_probe_cycle_slot_completed_waiting (0.33 GB, 1 scan) is the
	// per-slot form of 826, with the same single gated reader.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS provider_probe_cycle_slot_completed_waiting`,
		`DROP INDEX IF EXISTS provider_probe_cycle_slot_completed_waiting`,
	),

	// 828: autovacuum's end-of-vacuum truncation holds AccessExclusiveLock on
	// the table while it drops the cut pages from all of shared_buffers (256 GB
	// on Main), so every connect, disconnect and handler heartbeat queues
	// behind it. On 2026-10-12 it parked 361 backends for up to 4 s on
	// network_client_connection (18:33Z, then 18:59Z, 19:04Z and 19:06Z).
	// Space freed by the retention deletes is reused in place instead, whatever
	// the server-wide vacuum_truncate setting. The option takes
	// ShareUpdateExclusiveLock, which blocks no reader or writer.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE network_client_connection SET (vacuum_truncate = false);
		ALTER TABLE network_client_handler SET (vacuum_truncate = false);
	`),
	// 829: devices by network, for the probe-shard reap. ReapProberShard
	// deletes a probe network's devices while it holds the endpoint fence
	// (advisory 776) of every client in that network. Without this index the
	// delete read the whole 11 GB device table: 8,759 calls averaging 8.5 s,
	// max 389 s on Main by 2026-10-12, with 25,408 probe shards draining.
	// Building it reads the heap twice and waits for older snapshots, without
	// blocking writes. Other device deletes already go by device_id.
	newRestartableOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS device_network_id`,
		`CREATE INDEX CONCURRENTLY device_network_id ON device (network_id)`,
		`DROP INDEX IF EXISTS device_network_id;
		 CREATE INDEX device_network_id ON device (network_id)`,
	),

	// 830: audit_device_event by device, for the public devices series
	// (model/audit_model.go computeStatsDevice). The hourly export read every
	// retained event through the time-leading stats index, grouped them all by
	// device and day, and streamed one row per device-day to the taskworker. On
	// Main (read 2026-10-13, 87.6M events since 2026-08-10) that one statement
	// averaged 427 s over 93 runs (221-526 s), wrote 7.5 GB of temp files per
	// run and returned 37M rows, and the export reached its 600 s max time.
	// The series is now computed one chunk of devices at a time, each chunk
	// one statement over a bounded range of this index that sorts and hashes
	// in memory and returns only span counts. The index covers every column
	// those statements read. Building it reads the 9 GB heap twice and waits
	// for older snapshots, including a running pg_dump's, without blocking the
	// device sweep's inserts. A completed build is kept, so it may be
	// pre-created out of band with the same statement. Services built with
	// this migration fail startup readiness until it is applied.
	newRestartableOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS audit_device_event_device_id_event_time`,
		`CREATE INDEX CONCURRENTLY audit_device_event_device_id_event_time
		 ON audit_device_event (device_id, event_time, event_id) INCLUDE (event_type)`,
		`DROP INDEX IF EXISTS audit_device_event_device_id_event_time;
		 CREATE INDEX audit_device_event_device_id_event_time
		 ON audit_device_event (device_id, event_time, event_id) INCLUDE (event_type)`,
	).withIndexCompletion(830, "audit_device_event", "audit_device_event_device_id_event_time",
		"CREATE INDEX audit_device_event_device_id_event_time ON public.audit_device_event USING btree (device_id, event_time, event_id) INCLUDE (event_type)",
		""),
	// 831: the time-leading stats index (7.4 GB on Main) has no reader left; it
	// served only the devices series. The primary key keeps the same time order
	// for retention and backfill. Like 824-827, apply it outside a running
	// pg_dump.
	newOnlineSqlMigration(
		`DROP INDEX CONCURRENTLY IF EXISTS audit_device_event_stats_device_id`,
		`DROP INDEX IF EXISTS audit_device_event_stats_device_id`,
	),
	// 832: settlement v2 activation (SV-9). st_ledger_v2_activation holds the
	// configured pool's registration in vault2.pools as the server first
	// observed it, with the vault2 and STSettlement2 it was configured with
	// (model/st_ledger_v2_activation.go). Registration is permanent on chain,
	// so the row is never updated. Once it exists, the st subsystem of its
	// deployment runs only while st.yml names that pair
	// (controller/st_ledger_v2_activation.go). A new table: nothing is
	// rewritten. Apply before deploying a server with v2 addresses; a
	// deployment without them reads the table only if it exists.
	newSqlMigration(`
		CREATE TABLE st_ledger_v2_activation (
			deployment_key varchar(96) NOT NULL PRIMARY KEY,
			no_id bigint NOT NULL CHECK (no_id > 0),
			first_epoch bigint NOT NULL CHECK (first_epoch > 0),
			vault_v2_address varchar(42) NOT NULL,
			settlement_v2_address varchar(42) NOT NULL,
			create_time timestamp NOT NULL
		);
	`),

	// 833: lag.dev guest networks, tracks, tickets and results
	// (lag.dev/PLAN.md A1, A2, A5-A7). New tables only: nothing existing is
	// read, locked or rewritten.
	//
	// lag_guest marks a guest network created for lag.dev and holds its
	// expiry. The lag sweep removes the network once it passes (A2), and only
	// marked networks ever expire. lag_track is one track a visitor ran, with
	// its client fields, looked up when it was issued, and the count of
	// tickets reissued in it, which caps how often its dots reconnect;
	// lag_ticket is one admitted session, kept until its report can no longer
	// arrive (ticket_retention); lag_result is one report, one session's
	// minute of pings, which is one minute per dot per track unless the dot
	// reconnected (decision 17), with its load and the statistics derived
	// when it was stored. No table holds a client address, a prefix of one or
	// a hash of one (amendment 9): lag_track keeps only the network and the
	// city-level place GeoLite2 gives for the address the track was issued
	// to, with that city's coordinates when it names one, and lag_result only
	// which family the browser reached the extender on. A track from an agent
	// browser or a hosting network is flagged automated, with which of the two
	// it was, and nothing more: never the address or the agent's name
	// (amendment 12). A track's source is the client that ran it: lag.dev in
	// a browser (web), or the lagdev command line or MCP server (cli, mcp),
	// whose tracks still count in the stats. A result's session and window
	// start times are the extender's clock and its created_at is the
	// report's arrival on the operator's, so an extender's offset can be
	// estimated. Tracks and results are kept for result_retention (lag.yml,
	// 7 days).
	newSqlMigration(`
		CREATE TABLE lag_guest (
			network_id uuid NOT NULL PRIMARY KEY,
			user_id uuid NOT NULL,
			created_at timestamp NOT NULL,
			expires_at timestamp NOT NULL
		);
		CREATE INDEX lag_guest_expires_at ON lag_guest (expires_at, network_id);

		CREATE TABLE lag_track (
			track_id uuid NOT NULL PRIMARY KEY,
			network_id uuid NOT NULL,
			client_id uuid NOT NULL,
			started_at timestamp NOT NULL,
			reissue_count int NOT NULL DEFAULT 0,
			client_asn bigint NULL,
			client_asn_org varchar(256) NULL,
			client_country_code varchar(2) NULL,
			client_region varchar(256) NULL,
			client_city varchar(256) NULL,
			client_latitude double precision NULL,
			client_longitude double precision NULL,
			automated boolean NOT NULL DEFAULT false,
			automated_reason varchar(32) NULL,
			source varchar(8) NOT NULL DEFAULT 'web'
		);
		CREATE INDEX lag_track_started_at ON lag_track (started_at, track_id);

		CREATE TABLE lag_ticket (
			ticket_id uuid NOT NULL PRIMARY KEY,
			track_id uuid NOT NULL,
			position smallint NOT NULL,
			client_id uuid NOT NULL,
			network_id uuid NOT NULL,
			extender_id uuid NOT NULL,
			issued_at timestamp NOT NULL,
			expires_at timestamp NOT NULL
		);
		CREATE INDEX lag_ticket_track_id_position ON lag_ticket (track_id, position);
		CREATE INDEX lag_ticket_issued_at ON lag_ticket (issued_at, ticket_id);

		CREATE TABLE lag_result (
			lag_result_id uuid NOT NULL PRIMARY KEY,
			track_id uuid NOT NULL,
			track_position smallint NOT NULL,
			ticket_id uuid NOT NULL,
			extender_id uuid NOT NULL,
			extender_ip_family smallint NOT NULL,
			session_start_time timestamp NOT NULL,
			window_start_time timestamp NOT NULL,
			ping_offset_ms int[] NOT NULL,
			ping_micros int[] NOT NULL,
			download_start_ms int NOT NULL,
			download_ms int NOT NULL,
			upload_start_ms int NOT NULL,
			upload_ms int NOT NULL,
			interval_ms int NOT NULL,
			download_received_bytes bigint[] NOT NULL,
			download_sent_bytes bigint[] NOT NULL,
			upload_bytes bigint[] NOT NULL,
			download_streams int NOT NULL,
			upload_streams int NOT NULL,
			upload_verified bool NOT NULL,
			end_reason varchar(32) NOT NULL,
			own_load_latency_p50_ms real NULL,
			own_load_latency_p95_ms real NULL,
			outside_load_latency_p50_ms real NULL,
			outside_load_latency_p95_ms real NULL,
			download_p50_mbps real NULL,
			download_p95_mbps real NULL,
			upload_p50_mbps real NULL,
			upload_p95_mbps real NULL,
			lost_count int NOT NULL,
			created_at timestamp NOT NULL,
			CONSTRAINT lag_result_ticket_id UNIQUE (ticket_id)
		);
		CREATE INDEX lag_result_track_id_position ON lag_result (track_id, track_position);
		CREATE INDEX lag_result_created_at ON lag_result (created_at, lag_result_id);
	`),

	// 834: lag.dev measurement certificates (lag.dev/PLAN.md C5-C10, A8-A10).
	// An open tier extender's certificate request and where it stands, and the
	// certificates the CA issued for it, renewals, withdrawals and revocations
	// included. measurement_ever_issued is set before an order is placed and
	// never cleared, because the CA logs a certificate to certificate
	// transparency during issuance; the constraint keeps every writer from
	// moving such an extender into the gated tier or a canary channel unless
	// an operator accepted the exposure (A9). New columns with defaults and
	// new tables: nothing is rewritten, and every existing row satisfies the
	// constraint. The tables are small, one row per extender and one per
	// certificate (about six a year per extender).
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE network_extender
			ADD COLUMN measurement_ever_issued bool NOT NULL DEFAULT false,
			ADD COLUMN measurement_exposure_accepted bool NOT NULL DEFAULT false;
		ALTER TABLE network_extender
			ADD CONSTRAINT network_extender_measurement_exposure CHECK (
				NOT measurement_ever_issued OR
				measurement_exposure_accepted OR
				(directory_tier = 0 AND canary_channel IS NULL)
			);

		CREATE TABLE network_extender_measurement (
			extender_id uuid NOT NULL PRIMARY KEY,
			csr bytea NULL,
			public_key bytea NULL,
			names varchar NOT NULL DEFAULT '',
			state varchar(16) NOT NULL,
			reason varchar NOT NULL DEFAULT '',
			request_time timestamp NOT NULL,
			pending_time timestamp NULL,
			retry_time timestamp NULL,
			failure_count int NOT NULL DEFAULT 0,
			update_time timestamp NOT NULL
		);
		CREATE INDEX network_extender_measurement_pending_time
		ON network_extender_measurement (pending_time, extender_id)
		WHERE state = 'pending';

		CREATE TABLE network_extender_measurement_cert (
			cert_id uuid NOT NULL PRIMARY KEY,
			extender_id uuid NOT NULL,
			names varchar NOT NULL,
			csr bytea NOT NULL,
			public_key bytea NOT NULL,
			chain_pem text NOT NULL,
			serial_hex varchar NOT NULL,
			not_before timestamp NOT NULL,
			not_after timestamp NOT NULL,
			issue_time timestamp NOT NULL,
			cap_counted bool NOT NULL,
			renew_time timestamp NOT NULL,
			renew_failure_count int NOT NULL DEFAULT 0,
			renewed_time timestamp NULL,
			withdraw_time timestamp NULL,
			withdraw_reason varchar NOT NULL DEFAULT '',
			revoke_time timestamp NULL,
			revoke_retry_time timestamp NULL,
			revoke_failure_count int NOT NULL DEFAULT 0
		);
		CREATE INDEX network_extender_measurement_cert_extender_id_issue_time
		ON network_extender_measurement_cert (extender_id, issue_time);
		CREATE INDEX network_extender_measurement_cert_names_not_after
		ON network_extender_measurement_cert (names, not_after);
		CREATE INDEX network_extender_measurement_cert_counted_issue_time
		ON network_extender_measurement_cert (issue_time)
		WHERE cap_counted;
		CREATE INDEX network_extender_measurement_cert_live_not_after
		ON network_extender_measurement_cert (not_after)
		WHERE withdraw_time IS NULL;
		CREATE INDEX network_extender_measurement_cert_withdrawn_unrevoked
		ON network_extender_measurement_cert (withdraw_time)
		WHERE withdraw_time IS NOT NULL AND revoke_time IS NULL;
	`),

	// 835: when the measurement dns reconcile published each certificate's
	// name (lag.dev/PLAN.md C8, A4). The lag.dev sample offers an extender
	// only once its name resolves on every authoritative server: a resolver
	// asked for a name before it exists caches that it does not. A nullable
	// column on a small table: nothing is rewritten.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE network_extender_measurement_cert
			ADD COLUMN publish_time timestamp NULL;
	`),

	// 836: the FP2 modern provider gate's evidence (FP2FIX.md, 2026-10-14,
	// option 4: probe-verified, shadow first). One row per provider with
	// what the URL prober last observed of its end of a real session:
	// end-to-end post-quantum encryption and resizable transfer windows,
	// when that was measured, when it first was, and how many runs advanced
	// it (model.RecordProviderModernEvidence). The passes that decide the
	// buckets read it by client id. A new table, with no index past its key
	// so every newer observation can update its row in place: nothing
	// existing is read, locked or rewritten, provider_egress_health_history
	// included. A server built with it requires it, so it must be applied
	// before any such server runs against a database.
	newSqlMigration(`
		CREATE TABLE provider_modern_evidence (
			client_id uuid NOT NULL PRIMARY KEY,
			post_quantum bool NOT NULL,
			key_exchange varchar(64) NOT NULL DEFAULT '',
			window_resizable bool NOT NULL,
			max_receive_window_byte_count bigint NOT NULL DEFAULT 0,
			measured_at timestamp NOT NULL,
			first_measured_at timestamp NOT NULL,
			run_count int NOT NULL DEFAULT 1
		);
	`),

	// 837: the dual-database ARIN canary's rollup slots (arindbctl/ARINDB.md).
	// The rollup carries the latest and the old database's facts with their
	// epochs. Additive with constant defaults that read as unavailable, never
	// clean. Only network_client_location_reliability is locked.
	newSqlMigration(arinDatabaseCanaryRollupSchemaSql),

	// 838: the dual-database ARIN canary's connection slots. Connect stamps each
	// connection with the facts of the latest and the old database; the old
	// slot has its own write guard so a writer predating it cannot keep an
	// earlier positive. Only network_client_location is locked, so this never
	// waits on the rollup while it holds the location rows.
	newSqlMigration(arinDatabaseCanaryLocationSchemaSql),

	// 839: when A8 first handed each measurement certificate to its extender
	// (lag.dev/PLAN.md A8, A4, C10). The dns reconcile publishes a new name
	// within a minute or two of its issuance, but the extender installs the
	// chain only when its next A8 poll reads it, up to half an hour later,
	// and its name answers without it until then. The lag.dev sample and the
	// records' MeasurementId wait for this time. No existing column records a
	// delivery. A nullable column on a small table: nothing is rewritten.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE network_extender_measurement_cert
			ADD COLUMN deliver_time timestamp NULL;
	`),

	// 840: retain original registration authority for idempotent session replay.
	// No historical binding is inferred or backfilled from mutable client rows.
	newSqlMigration(clientRegistrationSessionSchemaSql),

	// 841: immutable seed-window recovery metadata; signed receipt bytes stay
	// unchanged. The existing original-transition trigger protects the column.
	newSqlMigration(verifyOriginalWindowSchemaSql),

	// 842: opt-in v2 seals, append-only reward revisions and fenced source automation.
	newSqlMigration(competitionAutomationMigration),

	// 843: independently scoped holds and explicit immutable integrity incidents.
	newSqlMigration(competitionAutomationIncidentMigration),

	// 844: independently fence source activation, review identity and cursor publication.
	newSqlMigration(competitionAutomationGuardMigration),

	// 845: retain safely abandoned unpublished source attempts and enforce review/revision consistency.
	newSqlMigration(competitionAutomationFallbackMigration),

	// 846: bind pre-admission source qualification to its reserved round identity.
	newSqlMigration(competitionAutomationTargetMigration),

	// 847: isolate explicit fee-free shadow staging automation without rewriting historical rounds.
	newSqlMigration(competitionAutomationStagingMigration),

	// 848: account_feedback is keyed only by feedback_id, so every read by
	// network scans the whole table: NetworkHasFeedback in the onboarding
	// campaign (15,804 calls at 9 ms each from the 2026-08-24 stats reset to
	// 2026-10-12), the results job's first feedback, and the onboarding email
	// tracker's feedback match, which since 89aa5103 reads the table once per
	// rebuild rather than once per send. About 18 feedback rows are written a
	// day, so the index adds no meaningful write load.
	newRestartableOnlineSqlMigration(`
		DROP INDEX CONCURRENTLY IF EXISTS account_feedback_network_id_feedback_time
	`, `
		CREATE INDEX CONCURRENTLY account_feedback_network_id_feedback_time
		ON account_feedback (network_id, feedback_time)
	`, `
		DROP INDEX IF EXISTS account_feedback_network_id_feedback_time;
		CREATE INDEX account_feedback_network_id_feedback_time
		ON account_feedback (network_id, feedback_time)
	`),

	// 849: an account may hold one sign-in wallet per chain (a Solana and a
	// Bittensor wallet), so network_user_auth_wallet is keyed by
	// (user_id, blockchain) instead of user_id. The new key cannot fail on
	// existing rows: the old one allowed at most one row per user. The key is
	// byte exact; model.addWalletAuthInTx classifies the chain and refuses a
	// second wallet of one chain. The foreign key and
	// UNIQUE (wallet_address, blockchain) are unchanged, and no table
	// references this key. Swapping it takes an exclusive lock on a small
	// table (one row per wallet user) while its index is rebuilt.
	//
	// Deploy ordering: it must be applied in the same cutover that replaces
	// every api server. A server built before it upserts with
	// ON CONFLICT (user_id), which no constraint matches once it applies
	// (SQLSTATE 42P10), so every wallet link and wallet network-create on
	// such a server fails; stop them all before it applies. A server built
	// with it needs it too: on the old key a second chain's wallet fails the
	// insert. Rolling back to a server built before it is unsafe once any
	// account holds two wallet rows: that server's RemoveAuth deletes every
	// wallet row of the user, so removing one chain's wallet removes both
	// and can leave a wallet-only account with no sign-in method.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE network_user_auth_wallet
			DROP CONSTRAINT network_user_auth_wallet_pkey,
			ADD CONSTRAINT network_user_auth_wallet_pkey PRIMARY KEY (user_id, blockchain);
	`),

	// 850: explicit staging source uses ten repositories; production keeps its historical eleven.
	newSqlMigration(competitionAutomationStagingSourceGraphMigration),

	// 851: explicit runtime-blob consumers independently authenticate retained source envelopes.
	newSqlMigration(competitionAutomationRuntimeBlobMigration),

	// 852: the app version each device last connected with, from the connect
	// auth's app_version (model.SetDeviceClientVersion). Nullable columns
	// only, so applying it is a catalog change and old servers ignore them.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE device
			ADD COLUMN client_version varchar(64) NULL,
			ADD COLUMN client_version_time timestamp NULL;
	`),

	// 853 (PROVISIONAL: the number is this branch's next one and must be
	// renumbered when the branch merges after other migrations): the crypto
	// payment rail (mmm/ZCASH.md, mmm/ZCASH-CONTRACT.md §3.1). Invoices
	// for Zcash, Monero and USDC on Solana (crypto_payment_intent), their
	// re-quote history, the on-chain receipts the scanner records, the pool of
	// pre-derived receive addresses, and the scanner's per-coin cursor. New
	// tables only, plus one catalog change: solana_payment_intent.network_id
	// becomes nullable, because a USDC data code bought without a network has
	// none until the code is redeemed. Dropping NOT NULL rewrites nothing and
	// holds the table's exclusive lock only for the catalog update.
	//
	// The intent keeps every status token it handed out (a reused open invoice
	// hands a new one to each caller): the first in status_token_hash, the
	// rest in extra_status_token_hashes. balance_id is the transfer balance a
	// credit granted (the Pro balance of a plan, the data balance of a pack),
	// so a refund or an orphaned payment ends exactly that one. voided_at
	// closes an open invoice by hand (bringyourctl crypto void): a payment
	// that still arrives goes to review instead of being credited.
	//
	// A receipt is keyed by its transaction and the receiving address's index
	// within the wallet: a Monero subaddress ("<major>.<minor>"), or a Zcash
	// diversifier index (a transparent output, never counted, by its output
	// index, "t:<vout>"). The Zcash pool is data, not part of the key: zecd
	// can report a mempool receipt as orchard and the mined one as ironwood.
	// Receipts are matched to invoices by address_index, because zecd reports
	// the single receiver that was paid, not the unified address handed out.
	// first_seen_height is the wallet's height when a receipt was first seen:
	// a mempool receipt the daemon stops reporting counts as dropped only once
	// the wallet is the final depth past it.
	//
	// refunded_at makes the operator refund one-shot. credit_failure_count
	// counts credits of the invoice that failed in a row: past a few, its
	// receipts go to review (credit_failed) instead of being retried every
	// scan.
	//
	// Deploy ordering: the tables are new and nothing built before 853 reads
	// them, so applying it is safe under old servers. The one change to an
	// existing table is the hazard. A server built before 853 scans
	// solana_payment_intent.network_id into a non-null id, so once a row with
	// a NULL network exists (a USDC data code bought without a network,
	// through /pay/data/crypto-intent), that server's Helius webhook and
	// Solana reconciler fail on it. Such rows are made only while
	// crypto_pay.yml lets usdc_solana deliver codes (code_delivery), which
	// config/main keeps false until every api server and taskworker runs a
	// build with 853. Rolling back to a build before 853 is unsafe while any
	// such row is open or unexpired: the old webhook's reference matching
	// reads every open intent of a payment's references, and its memoless
	// matching every unexpired intent of the payment's amount, and both fail
	// on a NULL network. Before such a rollback, switch code_delivery off,
	// delete the open USDC code intents (network_id IS NULL AND tx_signature
	// IS NULL), and let the credited ones expire (an hour); after that only a
	// lookup of one of their own references fails.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';

		CREATE TABLE crypto_payment_intent (
			intent_id uuid NOT NULL PRIMARY KEY,
			status_token_hash bytea NOT NULL,
			extra_status_token_hashes bytea[] NOT NULL DEFAULT '{}',
			asset varchar(16) NOT NULL,
			delivery varchar(16) NOT NULL,
			network_id uuid NULL,
			item varchar(32) NOT NULL,
			tier varchar(32) NULL,
			offer_applied bool NOT NULL DEFAULT false,
			price_usd_nano_cents bigint NOT NULL,
			regular_price_usd_nano_cents bigint NOT NULL,
			email varchar(256) NULL,
			address text NOT NULL,
			address_index bigint NULL,
			solana_reference text NULL,
			amount_atomic bigint NOT NULL,
			rate_usd double precision NOT NULL,
			rate_sources jsonb NULL,
			quoted_at timestamp NOT NULL,
			expires_at timestamp NOT NULL,
			create_time timestamp NOT NULL DEFAULT now(),
			credited_at timestamp NULL,
			credited_usd_nano_cents bigint NULL,
			balance_id uuid NULL,
			balance_code_id uuid NULL,
			voided_at timestamp NULL,
			refunded_at timestamp NULL,
			credit_failure_count int NOT NULL DEFAULT 0,
			unlinked_at timestamp NULL
		);
		CREATE UNIQUE INDEX crypto_payment_intent_address
		ON crypto_payment_intent (asset, address)
		WHERE solana_reference IS NULL;
		CREATE UNIQUE INDEX crypto_payment_intent_solana_reference
		ON crypto_payment_intent (solana_reference)
		WHERE solana_reference IS NOT NULL;
		CREATE INDEX crypto_payment_intent_open
		ON crypto_payment_intent (network_id, asset, item, expires_at)
		WHERE credited_at IS NULL;
		CREATE INDEX crypto_payment_intent_asset_open
		ON crypto_payment_intent (asset, expires_at)
		WHERE credited_at IS NULL;
		CREATE INDEX crypto_payment_intent_unlink
		ON crypto_payment_intent (credited_at)
		WHERE credited_at IS NOT NULL AND unlinked_at IS NULL;
		CREATE INDEX crypto_payment_intent_unlink_uncredited
		ON crypto_payment_intent (create_time)
		WHERE credited_at IS NULL AND unlinked_at IS NULL;
		CREATE UNIQUE INDEX crypto_payment_intent_address_index
		ON crypto_payment_intent (asset, address_index)
		WHERE address_index IS NOT NULL;

		CREATE TABLE crypto_payment_quote (
			intent_id uuid NOT NULL,
			quoted_at timestamp NOT NULL,
			amount_atomic bigint NOT NULL,
			rate_usd double precision NOT NULL,
			rate_sources jsonb NULL,
			expires_at timestamp NOT NULL,
			PRIMARY KEY (intent_id, quoted_at)
		);

		CREATE TABLE crypto_payment_receipt (
			asset varchar(16) NOT NULL,
			tx_id varchar(128) NOT NULL,
			output_key varchar(64) NOT NULL,
			intent_id uuid NULL,
			address text NULL,
			address_index bigint NULL,
			pool varchar(32) NULL,
			amount_atomic bigint NOT NULL,
			block_height bigint NULL,
			confirmations int NOT NULL DEFAULT 0,
			first_seen_at timestamp NOT NULL,
			first_seen_height bigint NULL,
			first_seen_rate_usd double precision NULL,
			confirmed_at timestamp NULL,
			final_at timestamp NULL,
			usd_value_nano_cents bigint NULL,
			state varchar(16) NOT NULL,
			review_reason varchar(32) NULL,
			update_time timestamp NOT NULL DEFAULT now(),
			PRIMARY KEY (asset, tx_id, output_key)
		);
		CREATE INDEX crypto_payment_receipt_intent
		ON crypto_payment_receipt (intent_id);
		CREATE INDEX crypto_payment_receipt_open
		ON crypto_payment_receipt (asset, state)
		WHERE state IN ('seen', 'confirmed', 'review');
		CREATE INDEX crypto_payment_receipt_block_height
		ON crypto_payment_receipt (asset, block_height);

		CREATE TABLE crypto_payment_address (
			asset varchar(16) NOT NULL,
			address_index bigint NOT NULL,
			address text NOT NULL,
			create_time timestamp NOT NULL DEFAULT now(),
			allocated_at timestamp NULL,
			intent_id uuid NULL,
			PRIMARY KEY (asset, address_index),
			UNIQUE (asset, address)
		);
		CREATE INDEX crypto_payment_address_free
		ON crypto_payment_address (asset, address_index)
		WHERE allocated_at IS NULL;

		CREATE TABLE crypto_scan_cursor (
			asset varchar(16) NOT NULL PRIMARY KEY,
			height bigint NOT NULL DEFAULT 0,
			block_hash text NULL,
			wallet_height bigint NULL,
			node_height bigint NULL,
			network_height bigint NULL,
			last_success_at timestamp NULL,
			last_error text NULL,
			update_time timestamp NOT NULL DEFAULT now()
		);

		ALTER TABLE solana_payment_intent ALTER COLUMN network_id DROP NOT NULL;
	`),

	// st_client_key_history.registration is the exact payload of the row's
	// evidence, so readers derive it from evidence and the copy is removed in
	// three steps: this makes the column optional while every deployed writer
	// still fills it; writers then stop filling it once no deployed reader
	// names it; and a later migration drops it once no deployed writer does.
	// The lock_timeout keeps this catalog change from queueing hot key reads
	// behind a long transaction.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE st_client_key_history ALTER COLUMN registration DROP NOT NULL;
	`),

	// Prospectively bind automatic closing reviews and source to the elected winner.
	newSqlMigration(competitionWinnerReviewMigration()),

	// The smallest contract id of a millisecond (CONTRACT-PARTITION.md;
	// see contractIdFloorSql).
	newSqlMigration(contractIdFloorSql),

	// Close evidence retention (CONTRACT-PARTITION.md): the evidence guard
	// admits deleting a row older than the 13-week contract horizon from a
	// transaction that opts in. Update, truncate and newer rows stay refused.
	newSqlMigration(contractCloseReportEvidenceRetentionGuardSql),

	// Both production and staging use only the ten live source repositories.
	newSqlMigration(competitionSourceRetirementMigration()),

	// Preserve an explicitly scheduled source opening independently of the supervisor.
	newSqlMigration(competitionScheduledOpeningMigration()),

	// Raw bloat measurements (PARTITION-MAINTENANCE-PLAN.md A4; see
	// dbBloatMeasurementTableSql): the weekly measurement records how much of
	// each relation a rewrite would return, so the monitor's bloat signal and
	// its thresholds can be checked against them. The measurement deletes rows
	// after 90 days. A new table needs no lock_timeout.
	newSqlMigration(dbBloatMeasurementTableSql),

	// Close evidence partitions (PARTITION-MAINTENANCE-PLAN.md C5): the
	// evidence guard also admits a move, the delete half of a row whose
	// identical copy already sits in the partition it moves to (see
	// contractCloseReportEvidenceMoveGuardSql). Retention keeps the 91-day
	// rule; update and truncate stay refused.
	newSqlMigration(contractCloseReportEvidenceMoveGuardSql),

	// st_provider_usage_archive partitioned by contract week, so its one-year
	// retention drops whole weeks (PARTITION-MAINTENANCE-PLAN.md C6). The
	// archive guard refuses a row whose contract is gone, so this is not a
	// plain copy: one transaction fences writers, copies into a staged table
	// that gets its guard after the copy, checks the copy week by week and
	// swaps the names (see providerUsageArchivePartitionSql).
	providerUsageArchivePartitionMigration,

	// Retired hosted identities are hard deleted a day after their
	// deactivation (PARTITION-MAINTENANCE-PLAN.md Part D;
	// db_identity_retention.go). The reap pages the retired children by
	// deactivation time through this partial index, which holds only retired
	// children. Building it reads the 455 GB heap twice and waits for older
	// snapshots, without blocking writes. It is enrolled in completion
	// recovery (db_identity_retention.go): a completed build is kept, so it may
	// be pre-created out of band with the same statement, and an interrupted
	// build's leftover is dropped and rebuilt.
	newRestartableOnlineSqlMigration(
		retiredChildNetworkClientIndexRecoverySql,
		retiredChildNetworkClientIndexSql,
		retiredChildNetworkClientIndexAuditSql,
	),

	// Key history retention for clients that are gone (Part D;
	// db_identity_retention.go): a table of when each client with key history
	// went, written by the network_client delete trigger, and a history guard
	// that admits the retention task's deletes of clients gone more than 91
	// days. Update and truncate stay refused. The truncate trigger is the only
	// table lock, held briefly on st_client_key_history.
	newSqlMigration(clientKeyHistoryRetentionSchemaSql),

	// A running task's heartbeat now writes only claim_time between lease
	// extensions (task.refreshTaskTimestampLeasesInTx). No index covers it, so
	// the update is HOT when the row's page has room for the new version.
	// Fillfactor 50 keeps half of each page for those versions. The queue holds
	// a few thousand live rows, so halving the rows per page costs megabytes;
	// a row keeps its args and JWT JSON inline up to the 2 kB TOAST threshold,
	// and half a page fits two such versions where 70 would fit one. Every
	// later insert honors the setting, so the table converges as its rows turn
	// over, without a rewrite. See taskHeartbeatFillfactorSql.
	newSqlMigration(taskHeartbeatFillfactorSql),

	// provider_work_session_event moves to weekly observed_at partitions kept
	// 13 weeks (PARTITION-MAINTENANCE-PLAN.md C4), cut over by an owner-run
	// command (MigrateProviderWorkSessionEventsToPartitions). This publishes
	// what is correct on the plain and the partitioned table alike: the retire
	// lookup bounded below by its connection id's mint time, so it prunes to
	// the weeks since; the receipt's reference to its event enforced by a
	// trigger, which stays when the cutover drops the receipt foreign key; and
	// the drop guard that only the retention task's guarded drop passes. It
	// replaces functions and adds a trigger to the receipt table, so it takes
	// no lock on the event table (db_provider_work_session_partition.go).
	newSqlMigration(providerWorkSessionPartitionSchemaSql),

	// finished_task moves to daily partitions by run end time
	// (PARTITION-MAINTENANCE-PLAN.md C3), and a partitioned table's unique
	// keys must include its partition key, so the primary key becomes
	// (task_id, run_end_time). Build its index online first; a retry removes
	// residue from an interrupted concurrent build.
	finishedTaskIdentityIndexMigration,

	// The primary key takes over that index, catalog work only. A task id
	// stays unique without it: the completion move is the only writer and
	// refuses an id that already finished (task/task_run_once.go). The
	// lock_timeout keeps this change from queueing completions behind a long
	// transaction.
	finishedTaskPrimaryKeyMigration,

	// The failed Posts that a Post retry may still run. Before a day's
	// partition drops, they leave through their finished owners, and the
	// drop's fence reads this index (task/finished_task_partition.go). Failed
	// Posts are rare, so the index stays small; built online.
	finishedTaskPostRetryIndexMigration,

	// user_auth_attempt is retired (PARTITION-MAINTENANCE-PLAN.md Part B): auth
	// attempts are counted in Redis (model/auth_model_attempt.go), and its last
	// reader, the RemoveExpiredAuthAttempts drain, is deleted and reaped as a
	// removed task target. No foreign key or view depends on the table. A
	// taskworker built before this that still runs the drain fails that run
	// until it is replaced; nothing else reads the table. The drop holds the
	// unused table's exclusive lock only.
	userAuthAttemptDropMigration,

	// network_client_handler holds one row per connect handler process, a few
	// dozen, and each heartbeats every 5 s. The heartbeat rewrites
	// heartbeat_time, which this index keys, so every heartbeat was a non-HOT
	// update that added an index entry. Its readers filter heartbeat_time over
	// the whole table (the stale-handler scan and fresh count in
	// network_client_handler_liveness.go, the provider liveness lease read and
	// the monitor's handler counts), which a sequential scan of a few dozen
	// rows answers; every other reader probes the primary key. Without the
	// index the heartbeat is HOT.
	handlerHeartbeatIndexDropMigration,

	// transfer_balance is updated in place on the debit path: each transfer
	// debit flush applies a balance's pending debits in one UPDATE of
	// balance_byte_count (model/subscription_transfer_debit.go), as often as
	// every 2 s for a busy balance. While a balance stays active that changes
	// no indexed column, so the update is HOT when its page has room; on a
	// full page it writes an entry in every index instead. 85 rather than 90:
	// the daily grants are inserted together, so one page holds many balances
	// debited at the same time, and their dead versions are pruned only once
	// older snapshots end. It costs about 18% more pages, on the pages it
	// applies to: those written from now on, and every page at the next
	// compaction. Storage parameters take ShareUpdateExclusiveLock, which
	// blocks no reader or writer.
	transferBalanceFillfactorMigration,

	// device rows are rewritten in place: a re-auth whose device_spec changed
	// (authNetworkClientWithParentState, which no longer rewrites an unchanged
	// spec), a rename, and the app version a connect reports
	// (SetDeviceClientVersion). None of those columns is indexed, so each is a
	// HOT update when its page has room. 90 is enough because a device is
	// rewritten rarely once those writes skip unchanged values. It applies to
	// pages written from now on, and to every page at the next compaction.
	deviceFillfactorMigration,

	// RollupSearchProviderStats rolls the open hour up every minute, so a row
	// of a provider matched through the hour is rewritten up to 60 times.
	// UpsertSearchProviderStats now skips a row whose count is unchanged, and
	// the columns it rewrites (period_end, match_count) are not indexed, so a
	// rewrite is HOT when the page has room. The hour's rows are inserted
	// together, one page holds many of them, and each keeps rewriting through
	// its hour, hence 70. It applies to pages written from now on, and to
	// every page at the next compaction.
	searchProviderStatsFillfactorMigration,

	// A transfer debit journal row is inserted, marked applied once its debit
	// commits, and deleted after its Redis release, seconds later
	// (model/subscription_transfer_debit.go). transfer_debit_journal_age keyed
	// applied, so marking a row applied was a non-HOT update. Its readers, the
	// flush's oldest-age gauge and the monitor's per-shard ages, take the
	// oldest row of a shard in one state: keyed (shard, create_time) they read
	// that shard's rows oldest first until one matches. That is a few rows
	// while the journal holds its usual few seconds of debits; during a
	// backlog the applied age reads the shard's pending rows. The flush itself
	// reads by balance (the primary key and transfer_debit_journal_shard).
	// This builds the new index; the next migration drops the old one.
	transferDebitJournalShardTimeIndexMigration,

	// The age index keyed by applied, replaced by the one above, which the
	// previous migration built before this drop runs. Without it no index of
	// the journal keys applied, so marking a row applied is HOT.
	transferDebitJournalAgeIndexDropMigration,

	// Room on each page for the applied version of every row inserted there:
	// a page holds the debits of a few seconds, and each is rewritten once as
	// applied before it is deleted. The journal holds few live rows, so the
	// space costs nothing that matters.
	transferDebitJournalFillfactorMigration,

	// provider_egress_probe_cycle_next_attempt (next_attempt_at, client_id)
	// predates the eligible flag. Every reader that orders or bounds
	// next_attempt_at also requires eligible: the URL due claim, its promotion,
	// pending and renewal repair heads (provider_url_probe_due.go,
	// provider_url_probe_completed_priority.go,
	// provider_url_probe_renewal_compat.go) read the eligible partial index
	// with one shard and the slot partial index with several, and the
	// monitor's freshness sample reads the slot index. So no query reads this
	// index, while every write of next_attempt_at, for eligible and retired
	// providers alike, added an entry to it. The slot and non-slot partial
	// pairs both stay, since one shard reads the non-slot indexes and several
	// shards the slot ones. The completed-priority pair stays too: it is
	// nearly empty outside priority mode, so it costs almost nothing.
	probeCycleNextAttemptIndexDropMigration,

	// Each reliability pass upserts every client score of each lookback with
	// the pass's window (UpdateClientReliabilityScores), so max_block_number
	// changes on every row every pass, and
	// client_connection_reliability_score_lookback_max_block keyed it: every
	// rewrite was non-HOT. Its readers all read whole lookbacks: the pass's
	// stale-row delete (lookback_index = $1 AND max_block_number <> $2, which
	// no btree condition serves), the monitor's drift and checks aggregates
	// over lookback 2, and nothing narrower. A sequential scan of this small
	// table serves them as well, and a three-valued (lookback_index) index
	// would not, so the index is dropped rather than narrowed. Every other
	// reader probes the primary key (client_id, lookback_index) or reads the
	// whole table, as the provider count filter does.
	clientScoreWindowIndexDropMigration,

	// A pass rewrites every row in place, so each page needs room for a new
	// version of every row on it: half the page, once the previous pass's
	// versions are pruned. Applies to pages written from now on, and to every
	// page at the next compaction.
	clientScoreFillfactorMigration,

	// network_client_location_reliability holds one row per client seen in
	// the last 30 days (132 GB before the 2026-10-23 VACUUM FULL). The
	// location pass now rewrites a client's row only when a value changed,
	// and its indexed update_block_number once a day
	// (UpdateClientLocationReliabilitiesInTx), so most rewrites change
	// unindexed values (egress evidence, speed, latency, net type scores) and
	// are HOT when the page has room. 85 leaves that room on each page for
	// the rows of its clients that are still connecting. It applies to pages
	// written from now on, and to every page at the next compaction.
	locationReliabilityFillfactorMigration,

	// network_client_connection holds about 90k open rows and 3.2M closed ones
	// waiting out the 8 hours before the reaper deletes them. Every open-row
	// reader filters a literal connected (or connected = true), yet four of
	// its indexes keyed connected for every row, and the disconnect that flips
	// it was a non-HOT update writing six index entries. Two partial indexes
	// of open rows and one of closed rows replace them, all three built
	// before the full indexes are dropped. A disconnect then writes three
	// index entries, and the open-row indexes stay the size of the open set.
	//
	// Open rows by client, and their extenders: the contract insert's
	// endpoint extenders (client_id = $1 AND connected AND extender_id IS NOT
	// NULL), the provider work session and handler retirement reads by client,
	// the eligibility, prober shard, reliability, sweep, auth and monitor
	// joins and EXISTS probes on client_id AND connected, and the scans of all
	// open rows in client order.
	connectionOpenClientIndexMigration,

	// Open rows by address: IsIpNetworkExit (IsIpConnectedToNetwork when this
	// was written), the ipinfo answer of whether the caller's address has an
	// open connection (client_address_hash = $1 AND connected).
	connectionOpenAddressIndexMigration,

	// Closed rows by disconnect time: the reaper's oldest closed rows
	// (connected = false AND disconnect_time < $1) and the location pass's
	// recently closed connections (connected = false AND disconnect_time in a
	// window, newest first). A disconnect adds the closed version here.
	connectionClosedDisconnectIndexMigration,

	// The full indexes the partial ones replace, dropped once those exist.
	// (connected, client_id): its open-row reads by client are served by
	// network_client_connection_connected_client_id_extender_id.
	connectionConnectedClientIndexDropMigration,

	// (client_id, connected, extender_id): the same reads, open rows only.
	connectionClientExtenderIndexDropMigration,

	// (client_address_hash, connected): served by
	// network_client_connection_connected_client_address_hash.
	connectionAddressIndexDropMigration,

	// (connected, disconnect_time): its closed-row reads are served by
	// network_client_connection_closed_disconnect_time. Reads of all a
	// client's rows keep network_client_connection_client_id_connect_time,
	// and handler reads network_client_connection_connected_handler_id.
	connectionDisconnectTimeIndexDropMigration,

	// Bound the cleanup horizon (PARTITION-MAINTENANCE-PLAN.md A6): every
	// transaction of the application's sessions ends at 15 minutes, as a
	// default of each pool's own role in this database. New sessions pick it
	// up as the pools recycle; a maintenance operation that runs longer lifts
	// it for its own session (WithoutTransactionTimeout).
	newCodeMigration(ApplicationTransactionTimeoutMigrationId, migrationSetApplicationTransactionTimeout),

	// Retire the legacy settlement queue (PARTITION-MAINTENANCE-PLAN.md, Part
	// B): refuse while any intent remains, then drop the outcome guard on
	// transfer_contract, its function, and the queue's contract key. The empty
	// table stays until a later release, because the previous release still
	// reads it (see legacySettlementIntentRetirementSql).
	newSqlMigration(legacySettlementIntentRetirementSql),

	// Add the explicitly selected mini/xhigh reviewer prospectively. Existing
	// Sol/max policy records keep their original provider and review digests.
	newSqlMigration(competitionWinnerReviewProviderMigration()),

	// Only an explicitly broad evaluated-round policy permits a reviewed change
	// in a locked dependency repository; legacy approval remains server-only.
	newSqlMigration(competitionRepositoryPatchMigration()),

	// The Snow three-model union is a new policy, never a relabeling of any
	// retained Sol/mini review. Each member's complete findings stay attributed.
	newSqlMigration(competitionSnowWinnerReviewMigration()),

	// 894: the capabilities a provider declares in its provide beyond its keys
	// (connect `Provide.post_quantum_encryption`), one row for each client
	// whose latest provide with a Public or Network key declared one
	// (SetProvideWithCapabilities). FindProviders2 reads it for a request that
	// requires post-quantum encryption. A new table needs no lock_timeout, and
	// the release running when it applies never reads or writes it.
	newSqlMigration(`
		CREATE TABLE provide_capability (
			client_id uuid NOT NULL,
			post_quantum_encryption bool NOT NULL,
			change_time timestamp NOT NULL,

			PRIMARY KEY (client_id)
		)
	`),

	// The failed-renewal ledger of Stripe subscription invoices
	// (db_stripe_invoice_payment_failure.go): the payment-failed notices each
	// invoice owes, and the in-app past-due notice. A new table: nothing is
	// rewritten, and older binaries never read it.
	newSqlMigration(stripeInvoicePaymentFailureSchemaSql),

	// Retain report ordering through the admission/settlement commit boundary.
	// The constant default leaves older rows and rolling writers without proof;
	// their existing insert/update shapes remain valid, without a table rewrite.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE contract_close
			ADD COLUMN settlement_completion smallint NOT NULL DEFAULT 0,
			ADD COLUMN settlement_completion_checkpoint_byte_count bigint
	`),

	// Add Qwen/Gemma prospectively while preserving the original Snow union's
	// tuples, eighteen-finding authority and every published migration identity.
	newSqlMigration(competitionSnowTwoMemberWinnerReviewMigration()),

	// The SN top board's chain-side census (LEADERTOP.md §5.7, §6.1, §6.2,
	// sn_chain_schema.go): the live fleet binding versions and their sync
	// checkpoint, the per-tempo on-chain incentive snapshots, and the
	// validator's signed head summaries. New tables only; apply before
	// deploying the taskworker and api that fill them.
	newSqlMigration(snChainSchemaSql),

	// The SN Top board (LEADERTOP.md §8, owner decision 2026-10-29): the
	// indexed trail hop table, the per-tempo snapshots, each unit's EMA state
	// and 90 days of daily history (sn_top_schema.go). New tables only; apply
	// before deploying the api and taskworker that write them.
	newSqlMigration(snTopSchemaSql),

	// A prospective operator-approved instrument overlay retains independent
	// product winner review and all historical source/round authority.
	newSqlMigration(competitionTrustedInstrumentMigration()),
	// Authenticate the exact replica independently of the estimate's cadence.
	newSqlMigration(snTopReplicaSchemaSql),

	// 902: the verify cohort's durable census (model/verify_cohort_rotation.go):
	// every provider a deployment ever admitted, which the validator keeps
	// scoring forever, so stale members can rotate out of the lifetime set
	// without the census ever being re-admitted after a Redis data loss. A
	// new table; apply before deploying the api and taskworker that write it.
	newSqlMigration(verifyCohortCensusSchemaSql),

	// Bound operator-only immutable score history reads by one exact round.
	newSqlMigration(competitionSubmissionMetricsMigrationSql),

	// The key history guard keeps a gone client's history 30 days, not 91
	// (db_identity_retention.go, owner 2026-11-01): the retention follows the
	// contract horizon reaper's horizon, and the guard's floor now sits below
	// it. Function definitions only: no table is locked or scanned, and the
	// running release, which deletes past 91 days, stays within the new guard.
	newSqlMigration(clientKeyHistoryRetentionFloorSql),

	// The campaigns' consent evidence and marketing suppression
	// (mmm/onboarding/REVIEW.md finding 12, mmm/reengagement/PLAN.md "Server"
	// 6 and 9): how the product-updates preference was set (the sign-up
	// switch, the server's default for clients that never showed it,
	// settings, an unsubscribe, an opt-in) and when, and a suppression every
	// campaign respects (a bounce or complaint on any program, a
	// re-engagement sunset). Constant defaults: no table rewrite. Apply
	// before deploying the api and taskworker that write them.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE account_preferences
			ADD COLUMN product_updates_source varchar(32) NOT NULL DEFAULT '',
			ADD COLUMN product_updates_source_time timestamp NULL,
			ADD COLUMN marketing_suppressed_at timestamp NULL,
			ADD COLUMN marketing_suppressed_reason varchar(32) NOT NULL DEFAULT ''
	`),

	// The re-engagement program's state, one row per network
	// (mmm/reengagement/PLAN.md): the current or last episode (stream, start,
	// steps), the fix list (a reported problem waiting for its fix), the
	// quiet and keep windows. A new episode reuses the row. New tables only.
	newSqlMigration(`
		CREATE TABLE network_reengagement (
			network_id uuid NOT NULL,
			stream varchar(32) NOT NULL,
			episode int NOT NULL DEFAULT 1,
			started_at timestamp NOT NULL,
			last_connect_at timestamp NULL,
			platform varchar(16) NOT NULL DEFAULT '',
			locale varchar(32) NOT NULL DEFAULT '',
			time_zone varchar(64) NOT NULL DEFAULT '',
			country varchar(2) NOT NULL DEFAULT '',
			experiment_id varchar(64) NOT NULL DEFAULT '',
			variant varchar(64) NOT NULL DEFAULT '',
			last_step varchar(8) NOT NULL DEFAULT '',
			next_step varchar(8) NOT NULL DEFAULT '',
			next_send_at timestamp NULL,
			last_sent_at timestamp NULL,
			reason varchar(32) NOT NULL DEFAULT '',
			reason_at timestamp NULL,
			fix_reason varchar(32) NOT NULL DEFAULT '',
			fix_reason_at timestamp NULL,
			fix_platform varchar(16) NOT NULL DEFAULT '',
			fix_sent_at timestamp NULL,
			quiet_until timestamp NULL,
			keep_until timestamp NULL,
			exit_reason varchar(32) NOT NULL DEFAULT '',
			exited_at timestamp NULL,
			send_failures int NOT NULL DEFAULT 0,
			last_send_error varchar(256) NOT NULL DEFAULT '',
			PRIMARY KEY (network_id)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_reengagement_fix_pending
		ON network_reengagement (fix_reason_at)
		WHERE fix_reason_at IS NOT NULL AND fix_sent_at IS NULL
	`),
	// One row per re-engagement email sent through Brevo, keyed by Brevo's
	// message id, so the transactional webhook events can be attributed (the
	// onboarding sends have their own table, network_onboarding_email).
	newSqlMigration(`
		CREATE TABLE network_reengagement_email (
			message_id varchar(256) NOT NULL,
			network_id uuid NOT NULL,
			step varchar(8) NOT NULL,
			template varchar(32) NOT NULL,
			variant varchar(32) NOT NULL,
			experiment varchar(64) NOT NULL DEFAULT '',
			experiment_variant varchar(64) NOT NULL DEFAULT '',
			template_id int NOT NULL DEFAULT 0,
			locale varchar(32) NOT NULL DEFAULT '',
			sent_at timestamp NOT NULL,
			PRIMARY KEY (message_id)
		)
	`),
	newSqlMigration(`
		CREATE INDEX network_reengagement_email_network_sent
		ON network_reengagement_email (network_id, sent_at)
	`),

	// The index diet (owner decision 2026-11-01; db_index_diet_migrations.go).
	// Each index below was audited against pg_stat_user_indexes, whose
	// counters run from the 2026-10-23 20:08 UTC stats reset (8.2 days of full
	// traffic, through two Sunday payouts, an epoch close and the November
	// month boundary), and against every query in this repository and its
	// siblings. The operator drops each one first, by hand, with the same
	// DROP INDEX CONCURRENTLY IF EXISTS on a direct session, outside the dump,
	// payout and maintenance windows, and only while no vacuum runs on its
	// table. The migration then records the drop, so the schema audit never
	// recreates the index, and is a no-op; an interrupted drop leaves an
	// invalid index that the same statement removes. No version is written
	// down: each is the migration's position wherever a merge places it, and
	// the monitor and the tests read it through IndexDietMigrationVersion.

	// transfer_contract_reap_pending_create_time (91.6 GB on Main, v493)
	// served only the straggler stamp, whose 300-day horizon matches no
	// contract before 2027-03-28: 314 scans and no tuples since the reset. The
	// stamp now reads a contract id range of the primary key
	// (assignStragglerReapTimeSQL). A build without that falls back to
	// transfer_contract_create_time over the same empty range, so
	// transfer_contract_create_time stays until every running build has the
	// rewritten stamp; its own drop below waits for that. Every close, and
	// every later non-HOT update of an unreaped closed contract, writes one
	// index entry fewer, and each vacuum of the contract table reads 92 GB
	// fewer.
	reapPendingIndexDropMigration,

	// transfer_contract_stream_id (13.7 GB, v629) has had no scan since
	// the reset. Its only reader is the orphan sweep's contract_participant
	// parent probe, and contract_participant is empty: only multi-hop
	// contracts (with intermediaries) write it. The sweep's participant step
	// now runs only while an index leading with stream_id exists
	// (contractParticipantSweepAdmissionSql); without this one it keeps
	// participant rows unexamined instead of reading the contract heap once
	// per row. Drop it only while contract_participant is empty, and give the
	// participant step a parent probe that does not read transfer_contract by
	// stream_id before multi-hop contracts launch. A contract's late stream
	// write (SetContractStream) can then be a HOT update.
	streamIndexDropMigration,

	// transfer_escrow_sweep_payment_id (7.6 GB, v62). Every reader that
	// keys sweeps by payment_id also has transfer_escrow_sweep_payment_contract
	// (payment_id, contract_id, v597), which leads with the same key: payment
	// attribution, the sweep EXISTS checks, the weekly plan's unpaid arm
	// (already on it) and canceled arm, and the contract partition's week
	// blocker. Each insert of a sweep, and each payment assignment, writes one
	// index entry fewer. Drop it outside the Sunday 10:00 UTC payout, whose
	// bulk payment_id update holds the sweep table, and only while no
	// autovacuum runs on transfer_escrow_sweep: a waiting drop cancels a
	// normal autovacuum.
	sweepPaymentIndexDropMigration,

	// Close evidence retention at the contract horizon (owner, 2026-11-01;
	// db_contract_close_evidence_horizon.go): the evidence guard admits the
	// retention delete of a report accepted more than 35 days ago, the
	// shortest horizon, in place of 91. It replaces the guard's function body
	// only: no table lock, no scan. Every delete the running release makes
	// (91 days) stays admitted, and the release that follows the horizon keeps
	// 91 days until it finds this body installed (closeEvidenceGuardFloor), so
	// it applies before or after the deploy.
	newSqlMigration(contractCloseReportEvidenceHorizonGuardSql),

	// Provider work session events at the contract horizon (C4,
	// db_provider_work_session_partition.go): the drop guard admits a leaf
	// whose upper bound is 35 days past, the shortest horizon, in place of 13
	// weeks; the family's fence keeps a leaf inside the current horizon. It
	// replaces the guard's function body only: no table lock. Every drop the
	// running release makes (13 weeks) stays admitted.
	newSqlMigration(providerWorkSessionEventHorizonDropGuardSql),

	// The country a store sold each subscription row in: the App Store
	// storefront or the Google Play region, recorded beside the price tier from
	// now on (subscription_renewal_country_schema.go). The re-engagement
	// program reads it as the network's country when the network has no
	// onboarding row (mmm/reengagement/PLAN.md "Server" 10). Rows credited
	// earlier stay NULL. A nullable column without a default: no table
	// rewrite. Apply before deploying the api and taskworker that write it.
	newSqlMigration(subscriptionRenewalCountrySchemaSql),

	// purchase_started_7d on the onboarding results
	// (onboarding_results_purchase_started_schema.go): the networks with a
	// purchase.started in the 7 days after their cohort time, the in-app
	// offer's leading metric, which both arms can reach. Constant default: no
	// table rewrite. Apply before deploying the api and taskworker that read
	// and write it; the next nightly rollup fills it for its whole window.
	newSqlMigration(onboardingResultsPurchaseStartedSql),

	// The re-engagement results (mmm/reengagement/PLAN.md "MEASUREMENT"):
	// the nightly per-cohort-day episode counts the experiment readout reads
	// (reengagement_results_schema.go). A new table; apply before deploying
	// the taskworker that writes it and the api that reads it.
	newSqlMigration(reengagementResultsDailySchemaSql),

	// The re-engagement program's win-back offers (network_winback_offer_schema.go,
	// mmm/reengagement/PLAN.md "THE STORES" 6): one row per offer, the
	// network's offers in time order through its index. A new table: nothing
	// is rewritten, and older binaries never read it. Apply before deploying
	// the api and taskworker that write it.
	newSqlMigration(networkWinbackOfferSchemaSql),

	// Which run of the extender process sent each activation
	// (connect/EXTENDER.md G3, extender_activation_run_schema.go), so a
	// restart shows as a new run among an extender's activations rather than
	// being inferred from its platform connections. Three nullable columns on
	// the activation history: a catalog change only, and the running release,
	// which names its columns, writes and reads on. Apply before deploying the
	// api and taskworker that write and count them.
	newSqlMigration(extenderActivationRunSchemaSql),

	// lag.dev's measurement api probes (lag.dev/PLAN.md A4,
	// network_extender_measurement_probe_schema.go): the latest probe of each
	// published family of each extender the sample serves, which the
	// taskworker writes every two minutes and the sample reads to leave out an
	// extender whose api its probes cannot reach. A new table; apply before
	// deploying the taskworker that writes it and the api that reads it.
	newSqlMigration(networkExtenderMeasurementProbeSchemaSql),

	// The camouflage key an extender's activation posts, and the network that
	// posted it (connect/EXTENDER.md P6, phase 14b): two nullable columns,
	// db_extender_camouflage_key.go.
	extenderCamouflageKeyMigration,

	// Audited single-use evaluator recovery; legacy cycle-zero writers remain
	// compatible. Deploy compatible API/worker before authorizing any cycle.
	competitionJobReevaluationMigration,

	// The usage archive's export ledger
	// (db_provider_usage_archive_export.go): one row per verified copy of a
	// week of st_provider_usage_archive stored off the primary, which the
	// exporter writes and the week's early drop stamps. A new table: nothing
	// is rewritten, and older binaries never read it. Apply before the
	// exporter registers copies; the taskworker that drops weeks early reads
	// it only while the export control is on.
	providerUsageArchiveExportLedgerMigration,

	// The demand deposit's durable state (sn/demand, st_demand_schema.go): the
	// funder's state and events, the last verified price sheet and each settlement
	// v2 epoch's usage statement. New tables, and the usage statement is written at
	// zero price too. Apply before deploying the taskworker that writes them.
	newSqlMigration(stDemandSchemaSql),

	// Claiming a Top 200 spot from one tap (sn_fleet_auto_schema.go,
	// model/sn_fleet_auto.go). New tables only: nothing is rewritten, and no
	// earlier release reads them. Apply before deploying the api and taskworker
	// that use them. They stay empty while binding is closed.
	snFleetAutoSchemaMigration,

	// The unresolved predicate's selectivity for the planner
	// (db_transfer_contract_unresolved_statistics.go, CPUOPT4 Part D #1): an
	// expression statistics object on transfer_contract's opaque unresolved
	// CASE, so the payer open-sum and the payer-due read keep their partial
	// index once the open set drains. A catalog change only: no rewrite, no
	// sample. It takes SHARE UPDATE EXCLUSIVE for at most five seconds and runs
	// as a no-op when the operator created the object first. Any release can
	// run before or after it.
	transferContractUnresolvedPredicateStatisticsMigration,

	// Independent prospective finalization control. The original four-kind hold
	// journal and old binaries remain compatible; no hold is activated by DDL.
	newSqlMigration(competitionFinalizationHoldMigrationSql),

	// Prospective epoch-two executor custody follows the complete published
	// origin prefix; singleton execution is unchanged until future opt-in.
	newSqlMigration(competitionDistributedEvaluationMigrationSql),

	// Optional addendum encoding is compatible with the previous release; new
	// code requires it only after checking historical exact review replay.
	newSqlMigration(competitionProductionBenefitReviewMigration()),

	// Explicitly approved post-close recovery leaves intake and sealed outcomes
	// immutable; no new grant is possible without claim and finalization holds.
	competitionReevaluationPostCloseMigration,
	// Coverage custody is additive and follows every published migration.
	// The integration owner keeps this unpublished suffix after origin's head.
	newSqlMigration(competitionWorkCoverageMigration),

	// Intake purpose never impersonates grading activation. Preserve legacy
	// guard branches and append only after every published predecessor.
	newSqlMigration(CompetitionIntakeFirstMigrationSql()),

	// Unique-exit hosted proxies (HOSTED-PROXY-UNIQUE-EXIT.md,
	// db_proxy_unique_exit_schema.go). All additive: three nullable or
	// constant-default columns on provider_egress_location (a catalog change, no
	// rewrite) and two new empty tables with their indexes. No earlier release
	// reads or writes any of them. Apply before deploying the api, alt, proxy and
	// taskworker that use them.
	newSqlMigration(proxyUniqueExitEgressKeyColumnsSql),
	newSqlMigration(proxyUniqueExitTableSql),
	newSqlMigration(proxyUniqueExitNetworkIndexSql),
	newSqlMigration(proxyExitAssignmentTableSql),
	newSqlMigration(proxyExitAssignmentNetworkEgressKeyLiveIndexSql),
	newSqlMigration(proxyExitAssignmentProxyLiveIndexSql),
	newSqlMigration(proxyExitAssignmentProviderLiveIndexSql),
	newSqlMigration(proxyExitAssignmentAssignedAtLiveIndexSql),
	newSqlMigration(proxyExitAssignmentProxyReleasedIndexSql),
	newSqlMigration(proxyExitAssignmentNetworkReleasedIndexSql),
	newSqlMigration(proxyExitAssignmentReleasedAtIndexSql),

	// A prospective typed operator-stop exception adds an independent guard;
	// previous recovery classes and published migration bytes stay unchanged.
	competitionOperatorInterruptionMigration,

	// The stored judgement of each exact-URL TLS finding (D1,
	// db_provider_egress_tls_verdict.go). Two additive columns, a constant
	// default and a NULL, under a five-second lock bound; every current
	// exclusion is kept until the judge reads it. Apply before deploying the
	// api, alt, taskworker and proxy that use it.
	providerEgressTlsVerdictMigration,

	// Prospective one-shot model findings remain pending until a separate human
	// capability imports their exact timely completion. Existing rows stay intact.
	newSqlMigration(competitionReviewHandoffMigration()),

	// The catalog source and probation state of each URL outcome (D3), and
	// the country sites' graduation state and pair tally
	// (db_provider_egress_url_source.go). Two new tables, then two
	// constant-default columns on the partitioned history under a
	// five-second lock bound; every stored outcome reads as the scored general
	// outcome it was counted as. Apply before deploying the api, alt,
	// taskworker and proxy that use it.
	providerEgressUrlSourceMigration,

	// The zero-carry verdicts (db_provider_zero_carry.go,
	// model/provider_zero_carry.go): one new empty table, under a five-second
	// lock bound, created only when absent. Nothing existing is locked or
	// rewritten. Apply before deploying the api, alt, proxy and taskworker
	// that read it. The judge's URL condition reads the columns the migration
	// before it adds (url_probation, url_source).
	providerZeroCarryMigration,

	// A separately pinned operator amendment records the epoch-one official
	// review without rewriting frozen Snow policies, clocks or scoring evidence.
	newSqlMigration(competitionOfficialReviewMigration()),

	// Corrected executor identities are separately audited before any customer
	// or R9 admission clock; frozen round/source policy bytes remain untouched.
	newSqlMigration(CompetitionExecutorControlAmendmentMigrationSql()),

	// Pay with Gamma (gamma_pay_schema.go, mmm/BTCPAY.md §18): seven new empty
	// tables. Nothing existing is locked or rewritten. Apply before deploying
	// the api and the taskworker that use them.
	newSqlMigration(gammaPaySchemaSql),

	// One approved host-admission replacement; original clocks stay append-only.
	newSqlMigration(CompetitionExecutorQualificationRecoveryMigrationSql()),

	// Explicit operator admission over exact failed retained evidence; no resampling.
	newSqlMigration(CompetitionExecutorAdmissionExceptionMigrationSql()),

	// The distribution each network's onboarding platform came with
	// (db_network_onboarding_distribution.go, mmm/ONBOARDING-RETENTION.md P6):
	// what the app reported in X-UR-ClientInfo at sign-up or when its device
	// authenticated, which tells the App Store Mac from the direct-download
	// Mac. A constant default: a catalog change, no table rewrite, under a
	// five-second lock bound. Old binaries name their columns, so they neither
	// read nor write it. Apply before deploying the api, alt and taskworker
	// that use it.
	newSqlMigration(networkOnboardingDistributionSql),

	// The Bitcoin block scanner's kept chain (db_crypto_scan_chain.go,
	// mmm/BTCPAY.md §16.7): one nullable jsonb column on crypto_scan_cursor, a
	// catalog change only, under a five-second lock bound. Only the Bitcoin
	// reader uses it. Apply before deploying the taskworker that scans Bitcoin.
	cryptoScanChainMigration,

	// Per-cycle Pro grants (db_pro_grant_cycle.go, PRO-GRANT-CYCLE.md): a
	// nullable column on subscription_renewal and one new empty table, under
	// a five-second lock bound. Nothing existing is rewritten. Apply before
	// deploying the api, alt and taskworker that write paid_end_time.
	proGrantCycleMigration,

	// Claims use the same authenticated whole-host admission projection as
	// readiness, including separately approved exact retained exceptions.
	newSqlMigration(CompetitionExecutorAdmissionClaimMigrationSql()),

	// The HTTP/3 place evidence (db_provider_egress_h3_place.go,
	// model/provider_egress_h3_place.go): one new empty table, under a
	// five-second lock bound, created only when absent. Nothing existing is
	// locked or rewritten. Apply before deploying the taskworker, api and alt
	// that use it.
	providerEgressH3PlaceMigration,

	// The IPv6 place evidence (db_provider_egress_ipv6_place.go,
	// model/provider_egress_ipv6_place.go): one new empty table, under a
	// five-second lock bound, created only when absent. Nothing existing is
	// locked or rewritten. Apply before deploying the taskworker, api and alt
	// that use it.
	providerEgressIpv6PlaceMigration,

	// Capture the flag (ctf_schema.go, model/ctf_model.go, sn
	// CAPTURETHEFLAG.md): the presence samples, the census and every later
	// step's records, for the census, the driver and the api alike. Sixteen
	// new empty tables and their indexes, each created only when absent under a
	// five-second lock bound. Nothing existing is locked or rewritten. Apply
	// before deploying the taskworker and api that use them; they stay empty
	// while ctf.yml leaves capture the flag off.
	ctfSchemaMigration,

	// The refusals of each target's ping hour that are evidence against the
	// target (network_ping_target_evidence_schema.go): one nullable bigint on
	// network_ping_target_hour_tally and its day partitions, added only when
	// absent, under a five-second lock bound. A catalog change only: nothing
	// is rewritten or scanned, and every row stored before it reads null, its
	// evidence unknown. The running release names its columns and writes on.
	// Apply before deploying the api and alt that write it and the taskworker
	// that reads it.
	newSqlMigration(networkPingTargetEvidenceSchemaSql),

	// The carrier ports of each extender address
	// (network_extender_address_ports_schema.go, connect/EXTENDER.md S10): two
	// nullable columns on network_extender_address with no default, a catalog
	// change only, under a two-second lock bound. The running release names
	// its columns and reads on, and an address written before or by it reads
	// null, the extender's ports. Apply before deploying the api, alt and
	// taskworker that use them.
	newSqlMigration(networkExtenderAddressPortsSchemaSql),

	// The network each capture the flag award was won for (ctf_schema.go,
	// ctfAwardNetworkSql): one nullable uuid on ctf_award, backfilled where
	// the census or network_client knows the network, and its index, under a
	// five-second lock bound. ctf_award is empty until capture the flag is
	// live. Apply before deploying the taskworker and api that use it.
	ctfAwardNetworkMigration,

	// The SN25 extender pool (db_st_ledger_v2_extenders.go, sn WHITEPAPER.md
	// §8.6): the verified amendments file, each epoch's extender census, the
	// shadow reports of the epochs before E_x, the platform endpoint registry
	// and six nullable columns on st_ledger_v2_epoch_rows, each created only
	// when absent, under a five-second lock bound. Nothing existing is
	// rewritten. Apply before deploying the taskworker and api that read them.
	stLedgerV2ExtenderMigration,

	// The Solana receiver sweep's cursor (solana_receiver_sweep_schema.go,
	// controller/solana_receiver_sweep.go): one new empty table, under a
	// five-second lock bound, created only when absent. Nothing existing is
	// locked or rewritten. Apply before deploying the taskworker that runs
	// the payment reconcile.
	solanaReceiverSweepCursorMigration,

	// Capability-aware FindProviders2's URL evidence
	// (db_provider_egress_fp2_evidence.go, FP2-PROTOCOL.md §4.1, §12.3): two
	// constant-default smallint columns on the partitioned URL history, the
	// failed later legs judged the provider's and the post-quantum outcome,
	// added only when absent under a five-second lock bound. A catalog change
	// only: nothing is rewritten or scanned, and every outcome stored before
	// it reads 0. Apply before deploying the taskworker, api and alt that use
	// them.
	providerEgressFp2EvidenceMigration,

	// The store notification flow (store_notification_flow_schema.go,
	// controller/store_notification_flow.go): one new table with a row per
	// store, under a five-second lock bound, created only when absent.
	// Nothing existing is locked or rewritten. Apply with the api and alt
	// that write it.
	storeNotificationFlowMigration,

	// The sweep of every address a per-address coin's invoices were ever
	// given (crypto_address_sweep_schema.go, controller/crypto_pay_sweep.go):
	// two new empty tables, each created only when absent, under a
	// five-second lock bound. Nothing existing is locked or rewritten. Apply
	// before deploying the taskworker that runs the scans.
	cryptoAddressSweepMigration,

	// The Shopify orders paid with Solana Pay (solana_shopify_order_schema.go,
	// controller/solana_shopify_order.go): one new empty table, created only
	// when absent, under a five-second lock bound. Nothing existing is locked
	// or rewritten. Apply before deploying the api and alt (the Helius
	// webhook) and the taskworker (the Solana reconcile) that use it.
	solanaShopifyOrderPaymentMigration,

	// The durable per-network mail context (network_mail_context_schema.go,
	// controller/mail_context.go): one new empty table, created only when
	// absent, under a five-second lock bound. Nothing existing is locked or
	// rewritten. Apply before deploying the api and alt that write it and the
	// taskworker that reads it.
	networkMailContextMigration,

	// Explicit distributed terminal-infrastructure recovery preserves original
	// admission/failure and requires all-host closure before a new cycle queues.
	newSqlMigration(CompetitionDistributedReevaluationMigrationSql()),

	// The gift of privacy's Pro gift codes (gift_schema.go,
	// mmm/GIFTOFPRIVACY.md §10.6): four columns on transfer_balance_code (kind
	// with a constant default, three nullable), each added only when absent,
	// and the gift_order, gift_order_recipient and gift_order_pdf tables,
	// new and empty, under a five-second lock bound. A catalog change only:
	// nothing is rewritten or scanned, and every code before it reads kind
	// 'data'. Apply before deploying the api, alt and taskworker that use
	// them.
	giftSchemaMigration,

	// What refunds, disputes and orphaned crypto payments did to a gift
	// order's codes (gift_refund_schema.go, model/gift_refund_model.go): the
	// gift_code_void and gift_order_refund tables, new and empty, each with
	// its index, under a five-second lock bound. Nothing existing is touched.
	// Apply before deploying the api, alt and taskworker that use them.
	giftRefundSchemaMigration,

	// A separately qualified operator may grant one unchanged-patch retry,
	// preserving the original paid admission, source, terminal and full audit.
	newSqlMigration(CompetitionOperatorRequestedPatchRetryMigrationSql()),

	// The bytes served per operator block of GET /account/epochs
	// (operator_block_traffic_schema.go, model/operator_block_traffic.go): the
	// operator_block_traffic and operator_block_network_traffic tables, new
	// and empty, each created only when absent, under a five-second lock
	// bound. Nothing existing is locked, scanned or rewritten. Apply before
	// deploying the taskworker that advances the rollup and the api and alt
	// that read it.
	operatorBlockTrafficMigration,

	// The operator blocks the daily points award recorded expired
	// (operator_block_points_expired_schema.go,
	// model/operator_block_points.go): one new empty table, created only when
	// absent, under a five-second lock bound. Nothing existing is locked or
	// rewritten. Apply before deploying the taskworker and bringyourctl that
	// write and read it, and the api and alt whose GET /account/epochs reads
	// it.
	operatorBlockPointsExpiredMigration,

	// Gift orders paid with Gamma (gift_gamma_schema.go,
	// controller/gift_gamma_controller.go): gift_order.gamma_intent_id,
	// nullable with no default and unique, each added only when absent, under
	// a five-second lock bound. A catalog change and an index over gift_order;
	// nothing is rewritten. Deploy order: apply this on Main, deploy the
	// taskworker (the Gamma biller's gift credit and the gift retention),
	// then the api and alt (POST /pay/gift/gamma-intent): an older biller
	// would charge a gift intent and fail its credit, a final-sale payment
	// left uncredited until the new taskworker retries it from review. Never
	// roll the taskworker back past that build once a Gamma gift is sold.
	giftGammaSchemaMigration,

	// The early drop of provider_work_session_event_legacy (owner, 2026-11-15;
	// DBDISK-STABILIZE I4; db_provider_work_session_partition.go): the journal's
	// drop guard also admits the legacy partition an hour after its upper bound,
	// the cutover week, for the owner-run `bringyourctl model migrate
	// provider-work-session-partition --drop-legacy`. It replaces the guard's
	// function body only: no table lock, and every drop the running release
	// makes stays admitted, so it applies before or after any deploy. No
	// service reads it; the drop runs only after it is applied.
	newSqlMigration(providerWorkSessionEventLegacyDropGuardSql),

	// The provider work session journal for provider clients only (owner,
	// 2026-11-16; DBDISK-STABILIZE S4; db_provider_work_session_providers.go):
	// provider_work_session_append appends a client's admit only while it
	// holds a friends and family or public provide key, and a retire when its
	// connection's admit is in the journal, or as before for a provider. It
	// replaces the function's body only, under a five-second lock bound: no
	// table lock or rewrite. The running release's connection trigger performs
	// the append and ignores its result, so it applies before or after any
	// deploy; the saving starts when it is applied.
	newSqlMigration(providerWorkSessionProviderAppendSql),

	// The retention of the provider work session heads (owner, 2026-11-16;
	// DBDISK-STABILIZE S4; db_provider_work_session_head_retention.go): the
	// head guard also admits a delete from the retention's transaction, which
	// opts in with urnetwork.provider_work_session_head_retention, of a head
	// whose client has no event left in the journal and no receipt. It
	// replaces the guard's function body only, under a five-second lock
	// bound: no table lock, and every update the running release makes stays
	// admitted, so it applies before or after any deploy. Apply it before
	// deploying the taskworker that deletes heads; an older guard refuses
	// them, and the retention's head pass then stops on its error.
	newSqlMigration(providerWorkSessionHeadRetentionGuardSql),

	// The key history guard's floor from 30 days to 7 (owner, 2026-11-16,
	// PARTITION-CANDIDATES.md §8.4; db_identity_retention.go): it replaces the
	// floor function's body only, under a five-second lock bound, so no table
	// is locked, scanned or rewritten. It only widens what the guard admits:
	// a running taskworker keeps deleting at its own, longer horizon, and the
	// taskworker that deletes at 7 days needs it, since its batch repeats the
	// floor on the database clock. Apply before or after any deploy. The
	// monitor pins the new body from this version on.
	newSqlMigration(clientKeyHistoryRetentionSevenDayFloorSql),

	// The device day rollup (owner, 2026-11-16, PARTITION-CANDIDATES.md §7.3;
	// audit_device_day_schema.go, model/audit_device_day.go): one new empty
	// table, created only when absent, under a five-second lock bound. Nothing
	// existing is locked, scanned or rewritten. Apply before deploying the
	// taskworker whose device sweep keeps today's row and whose stats export
	// reads the rows; an older taskworker never touches it.
	auditDeviceDayMigration,

	// The drop guard of transfer_debit_journal's daily partitions (owner,
	// 2026-11-16, PARTITION-CANDIDATES.md §6.3;
	// db_transfer_debit_journal_partition.go): a new function only, under a
	// five-second lock bound, so no table is locked, scanned or rewritten.
	// Nothing calls it before the owner-run cutover (bringyourctl model
	// migrate debit-journal-partition), so it applies before or after any
	// deploy; the cutover's prepare refuses without it. The monitor pins its
	// body and the journal's custody in both layouts from this version on.
	transferDebitJournalDropGuardMigration,

	// The redundant UNIQUE (registration_hash) of st_client_key_history
	// (owner, 2026-11-16, PARTITION-CANDIDATES.md §8.5;
	// db_client_key_history_unique_drop.go): 20.6 GiB, never scanned, and
	// redundant with the primary key, since the hashed registration bytes
	// encode the key's client, domain and generation. No reader, writer, ON
	// CONFLICT target or monitor contract uses it. The operator drops it first
	// on Main with ALTER TABLE ... DROP CONSTRAINT in a vacuum gap under a
	// short lock timeout; this records the drop, and is a catalog read once
	// the constraint is gone, so db migrate takes no lock on the table. Merge
	// it only after the operator's drop: merged first, the next db migrate
	// would take the table's ACCESS EXCLUSIVE lock itself.
	newSqlMigration(clientKeyHistoryRegistrationHashUniqueDropSql),

	// One separately approved job may receive a second recovery without replacing
	// its original immutable audit or changing any other job's one-cycle limit.
	newSqlMigration(CompetitionSecondRecoveryMigrationSql()),

	// transfer_contract_create_time (301.6 GB, v373) served the reads of
	// a create_time window of contracts: the public contract stats' live
	// bucket count and hour fill, the degradation check's count of new
	// contracts, the monitor's per-minute count and stale contract probe, and
	// the straggler stamp's fallback. Each now bounds contract_id by its
	// window's id range (model.ContractIdCreateTimeRange) and reads a range
	// of the primary key. Drop it only once every running build has those
	// reads, and pg_stat_statements has shown no call of the old statements
	// for 7 days that include a Sunday payout and an epoch close. Ad hoc reads
	// of transfer_contract by create_time need the same contract_id bound;
	// without it they read the whole heap. Without this index the planner
	// estimates a create_time range from the column's histogram, which
	// autoanalyze refreshes about every 17 minutes on Main, instead of
	// probing the index for the newest value.
	createTimeIndexDropMigration,

	// transfer_contract_open_payer_network_id_transfer_byte_count (36.7
	// GB, v377) served only the prober shard cleanup's payer scan
	// (model/prober_shard_model.go), which walked both values of open for the
	// shard payer: 177k scans since the reset, about 5.5M tuples a call. That
	// scan now reads the unresolved-payer and dispute partial indexes
	// (04d883882), which plan the same contracts without this index. Drop it
	// only once every running build has that rewrite and the index's idx_scan
	// has stopped growing.
	openPayerIndexDropMigration,

	// The lingering origins' side table (OPEN-SOURCE-ID-RETIRE.md §2, owner
	// 2026-11-16; contract_origin_linger_schema.go): contract_origin_linger
	// and its prune time index, the one-row contract_origin_linger_state and
	// the capture function, each created only when absent, under a
	// five-second lock bound. Nothing existing is locked, scanned or
	// rewritten. The trigger on transfer_contract is created here only on a
	// database with no contract; on Main the operator creates it after this
	// migration, by hand in a vacuum gap (ContractOriginLingerOperatorSql),
	// since CREATE TRIGGER queues every writer behind its table lock. The
	// running release never reads either table, so it applies before or after
	// any deploy; a release with the side table reads keeps its previous
	// statements until the state row's complete time, 75 minutes after the
	// trigger.
	contractOriginLingerMigration,

	// The relay chunks of an epoch's extender component
	// (db_st_ledger_v2_extender_relay.go; owner 2026-11-16, half of the
	// extender pool by relay bytes): one nullable text[] column on
	// st_ledger_v2_epoch_rows, added only when absent under a five-second
	// lock bound. Nothing existing is rewritten; a running release inserts
	// its epoch rows without the column, which leaves it null, so it applies
	// before or after any deploy.
	stLedgerV2ExtenderRelayMigration,

	// Epoch two substitutes a separately pinned official Astra reviewer only;
	// genuine prereview timestamps and all normal downstream gates are retained.
	newSqlMigration(competitionOfficialReviewEpochTwoMigration()),

	// The record of UNIQUE (event_id)'s drop from audit_device_event
	// (audit_device_event_unique_record.go): a no-op on Main, where the
	// owner-run prepare of the partition cutover dropped it, and the drop
	// under a five-second lock bound elsewhere. Merge only after that prepare.
	auditDeviceEventUniqueRecordMigration,

	// The record that an account was deleted (model/deleted_network_model.go)
	// and the App Store subscriptions moved from a deleted account to the
	// account its owner restores them from (model/apple_subscription_move_model.go;
	// owner 2026-11-17, "Restore moves it."): two new tables, nothing existing
	// locked beyond a read or rewritten. The third statement records, once, the
	// accounts deleted before the first: every network an App Store record
	// (the credit ledger, about 300 rows on Main, or an App Store renewal, about
	// 7,000 renewals of every market) names whose row is gone, as the deleted
	// network cleanup finds them (FindDeletedNetworkIds). Apply before
	// deploying the api, alt and taskworker that read them; a running release
	// reads neither table.
	newSqlMigration(deletedNetworkSchemaSql),
	newSqlMigration(appleSubscriptionMoveSchemaSql),
	newSqlMigration(DeletedNetworkBackfillSql),

	// The verify cohort v2's rolling census (verify_cohort_rolling_schema.go,
	// sn VERIFY-COHORT-V2.md): the validator's reported census on each head
	// summary, each cohort member's last epoch, and the epoch the rolling
	// census started from. Additive: nullable columns and a new table. Apply
	// before deploying the api, alt and taskworker that write them; the
	// running release names its own columns and writes on.
	newSqlMigration(verifyCohortRollingSchemaSql),

	// The lag.dev drift test (lag.dev/DRIFTTEST.md E1, P2-P6, K3, R1, V4;
	// model/lag_drift_model.go). Each run is a lag_track of kind drift, with
	// its drift test and run number (E1); every other track is kind lag. The
	// three columns are added under a five-second lock bound with a constant
	// default or none, so lag_track is not rewritten, and the running release,
	// which names its columns, inserts lag tracks as before.
	//
	// lag_drift_test is one token: its SHA-256, never the token (K5); the
	// peppered hash of the visitor's /29 (/56) and its family, the hash only
	// while a run can still start (K3: deleted when the token closes or
	// expires); the origins it narrows the network's list to (P3); and the
	// verdict over its window, replaced after each completed run (P4, V7).
	// lag_drift_run is one run: its track, its state (P6), the browser's stop
	// and the one the reports support (V10), whether it started from the
	// token's address, and the extenders it was ticketed with and where they
	// were placed (E2), so a verdict can be reproduced. An operator can
	// revoke one token (revoke_time). lag_drift_network is a network's
	// allowed parent origins (P3) and its drift switch, both set with
	// `bringyourctl network drift-test`. No table holds an address, a prefix
	// or a hash of one beyond the token's own client_ip_hash. Tests and runs
	// are kept 7 days, like lag results (decision 11, R1). New tables only,
	// created when absent: nothing existing is read or locked but lag_track's
	// catalog entry.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE lag_track
			ADD COLUMN IF NOT EXISTS kind varchar(8) NOT NULL DEFAULT 'lag',
			ADD COLUMN IF NOT EXISTS drift_test_id uuid NULL,
			ADD COLUMN IF NOT EXISTS drift_run smallint NULL;

		CREATE TABLE IF NOT EXISTS lag_drift_test (
			drift_test_id uuid NOT NULL PRIMARY KEY,
			network_id uuid NOT NULL,
			token_hash bytea NOT NULL,
			client_ip_hash bytea NULL,
			client_ip_family smallint NOT NULL,
			parent_origins varchar(256)[] NULL,
			confidence double precision NOT NULL,
			reference varchar(128) NULL,
			created_at timestamp NOT NULL,
			expires_at timestamp NOT NULL,
			first_started_at timestamp NULL,
			retest_until timestamp NULL,
			run_count smallint NOT NULL DEFAULT 0,
			updated_at timestamp NOT NULL,
			failed_at timestamp NULL,
			revoke_time timestamp NULL,
			result_json jsonb NULL,
			result_at timestamp NULL,
			CONSTRAINT lag_drift_test_token_hash UNIQUE (token_hash)
		);
		CREATE INDEX IF NOT EXISTS lag_drift_test_network_id_created_at
		ON lag_drift_test (network_id, created_at);
		CREATE INDEX IF NOT EXISTS lag_drift_test_created_at
		ON lag_drift_test (created_at, drift_test_id);
		CREATE INDEX IF NOT EXISTS lag_drift_test_client_ip_hash_created_at
		ON lag_drift_test (created_at)
		WHERE client_ip_hash IS NOT NULL;

		CREATE TABLE IF NOT EXISTS lag_drift_run (
			drift_test_id uuid NOT NULL,
			run smallint NOT NULL,
			track_id uuid NOT NULL,
			state varchar(16) NOT NULL,
			started_at timestamp NOT NULL,
			finished_at timestamp NULL,
			completed_at timestamp NULL,
			stop varchar(16) NULL,
			ip_family smallint NOT NULL,
			client_ip_matches bool NULL,
			ip_country_code varchar(2) NULL,
			ip_country_name varchar(256) NULL,
			extenders_json jsonb NOT NULL,
			outcome varchar(32) NULL,
			supported_stop varchar(16) NULL,
			answered smallint NULL,
			usable smallint NULL,
			measured_ms int NULL,
			PRIMARY KEY (drift_test_id, run),
			CONSTRAINT lag_drift_run_track_id UNIQUE (track_id)
		);
		CREATE INDEX IF NOT EXISTS lag_drift_run_open_started_at
		ON lag_drift_run (started_at)
		WHERE state <> 'complete';

		CREATE TABLE IF NOT EXISTS lag_drift_network (
			network_id uuid NOT NULL PRIMARY KEY,
			parent_origins varchar(256)[] NULL,
			disable_time timestamp NULL,
			update_time timestamp NOT NULL
		);
	`),

	// The drift model's calibration (lag.dev/DRIFTTEST.md V3, V4, K2, Q12;
	// model/lag_drift_calibration_model.go). One row a week: κ and σ₀ fitted
	// over the last 7 days of lag tracks, the relay threshold behind
	// relay_suspected, the tracks and observations the fit kept, and in
	// summary_json the aggregates they come from: by continent, histograms of
	// the standardized residuals and of the last-mile offset by network type,
	// and the relay thresholds by continent and network type. Only
	// aggregates: no track, visitor, address or place is kept, and a group too
	// small to be anyone's is left out, so nothing per visitor outlives the
	// lag retention (R1). The drift test reads the latest row not withdrawn,
	// and records its id with each verdict, so a withdrawn calibration stays
	// for the verdicts that name it. A new table only, created when absent:
	// nothing existing is read or locked.
	newSqlMigration(`
		CREATE TABLE IF NOT EXISTS lag_drift_calibration (
			calibration_id uuid NOT NULL PRIMARY KEY,
			calibrated_at timestamp NOT NULL,
			window_start timestamp NOT NULL,
			window_end timestamp NOT NULL,
			fit_tracks int NOT NULL,
			fit_observations int NOT NULL,
			kappa double precision NOT NULL,
			sigma0_ms double precision NOT NULL,
			relay_threshold_ms double precision NOT NULL,
			summary_json jsonb NOT NULL,
			withdrawn_at timestamp NULL
		);
		CREATE INDEX IF NOT EXISTS lag_drift_calibration_calibrated_at
		ON lag_drift_calibration (calibrated_at, calibration_id)
		WHERE withdrawn_at IS NULL;
	`),

	// The country of a drift test's client_ip (lag.dev/DRIFTTEST.md K3, review
	// F-10), looked up in GeoLite2 at allocation and kept with the token, the
	// country every run is judged against, never a start address's. A
	// country is no address: the visitor's address stays only as the peppered
	// hash of its /29 (/56). Two nullable columns on a small table, added only
	// when absent under a five-second lock bound: nothing is rewritten, and a
	// test allocated before it has none, which judges as an unknown country.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE lag_drift_test
			ADD COLUMN IF NOT EXISTS client_ip_country_code varchar(2) NULL,
			ADD COLUMN IF NOT EXISTS client_ip_country_name varchar(256) NULL;
	`),

	// A drift run's k and k_early (lag.dev/DRIFTTEST.md V11), from V11's
	// table for client_ip's continent at the token's confidence, as it stood
	// at the run's start, which its stop check and verdict are judged at.
	// Two nullable columns on a table kept 7 days, added only when absent
	// under a five-second lock bound: nothing is rewritten, and a run started
	// before them has none and is judged at the textbook k, as it started.
	newSqlMigration(`
		SET LOCAL lock_timeout = '5s';
		ALTER TABLE lag_drift_run
			ADD COLUMN IF NOT EXISTS k double precision NULL,
			ADD COLUMN IF NOT EXISTS k_early double precision NULL;
	`),

	// Accept truthful epoch-two Astra 6.2 Max provenance without relabeling
	// historical reviews or changing the full-request operator grant.
	newSqlMigration(competitionOfficialReviewEpochTwoAstra62Migration()),

	// Preserve the original failed attempt while allowing the exact retained
	// Sille storage interruption to receive one controlled recovery.
	newSqlMigration(CompetitionSilleStorageRecoveryMigrationSql()),

	newSqlMigration(competitionEpochThreeSourceRecoveryMigration()),

	// Bind an independently approved runtime correction to epoch three
	// without changing its original intake or grading policy.
	newSqlMigration(competitionEpochThreeRuntimeCorrectionSql()),

	// Record the exact epoch-three builder correction without claiming a
	// replacement agent executable where that executable did not change.
	newSqlMigration(competitionEpochThreeExecutorBuilderCorrectionSql()),
	newSqlMigration(competitionEpochThreeGoofeAdmissionSql()),
	newSqlMigration(competitionEpochThreeGoofeArchiveBindingCorrectionSql()),

	// The per client and day record of probed exits that differ from every
	// network their provider connects from: a new table, which no running
	// release reads or writes.
	newSqlMigration(providerEgressExitDaySchemaSql),

	// What decided each purchase's price tier, on the crypto, Gamma and
	// Solana Pay intents (price_tier_evidence_schema.go): one nullable jsonb
	// column on each, which no running release reads or writes.
	newSqlMigration(priceTierEvidenceSchemaSql),

	// Close evidence retention at its own window (owner, 2026-11-23: 7 days;
	// db_contract_close_evidence_horizon.go): the evidence guard admits the
	// retention delete of a report accepted more than 7 days ago, in place of
	// 35. It replaces the guard's function body only: no table lock, no scan.
	// Every delete a running release makes stays admitted, and a release from
	// before it reads the new body as 91 days and deletes less, so it applies
	// before or after the deploy.
	newSqlMigration(contractCloseReportEvidenceWindowGuardSql),

	// The referral terms (network_referral_terms_schema.go): which links
	// existed when a referral began to need app use and a limited period, the
	// referred networks' first link and qualification, and their app use per
	// day. A column with a constant default and two new tables; the running
	// release writes network_referral without naming the column.
	newSqlMigration(networkReferralTermsSchemaSql),

	// The fleet's URL outcomes by bucket of measured time
	// (db_provider_egress_url_fleet_bucket.go,
	// model/provider_egress_url_overload.go): one new empty table, under a
	// five-second lock bound, created only when absent. Nothing existing is
	// locked or rewritten, and the running release never reads it. Apply
	// before deploying: every URL window of a release with it reads it.
	providerEgressUrlFleetBucketMigration,

	// The settled earning wallets by coldkey within an epoch, smallest client
	// first (db_network_wallet_mapping_consent.go): each v2 earnings read of a
	// recorded amount probes its coldkey's smallest client instead of sorting
	// every resolution of its epochs. Online, with a recovery drop of an
	// interrupted build. Apply before deploying the reader that probes it.
	stPayoutWalletResolutionColdkeyIndexMigration,

	// A network's unreleased unique-exit assignments
	// (db_proxy_unique_exit_schema.go): the allocator's read of a network's
	// live exits probes it instead of walking every unreleased assignment.
	// Online, with a recovery drop of an interrupted build, over a table of
	// about 48 MB. Apply before or after the deploy.
	proxyExitAssignmentNetworkLiveIndexMigration,

	newSqlMigration(competitionEpochThreeFinaleSql),
	newSqlMigration(competitionEpochThreeFinaleReviewMigration()),

	// Discounted gift packs' redeem rule (gift_discount_redeem_rule_schema.go):
	// gift_order.discount_redeem_rule, added only when absent with a constant
	// default (no rewrite), under a five-second lock bound. Apply before
	// deploying the api and alt that sell and redeem gifts; every order
	// stored before reads as sold without the rule.
	giftDiscountRedeemRuleSchemaMigration,

	// The decision metrics of two onboarding experiments
	// (onboarding_results_decision_metrics_schema.go): pro_start_d1_14d,
	// email_sequence_2's pre-registered metric, and connect_d7_21d,
	// offer_never_connected_1's. Constant defaults: no table rewrite. Apply
	// before deploying the api and taskworker that read and write them; the
	// next nightly rollup fills them for its whole window.
	newSqlMigration(onboardingResultsDecisionMetricsSql),

	// The decision metrics of two re-engagement tests
	// (reengagement_results_decision_metrics_schema.go): reactivation_14d,
	// reengage_never_1's, and trial_to_paid_35d, reengage_trial_1's. Constant
	// defaults: no table rewrite. Apply before deploying the api and
	// taskworker that read and write them; the next nightly rollup fills them
	// for its whole window.
	newSqlMigration(reengagementResultsDecisionMetricsSql),

	// The residential exit lock (db_proxy_residential_lock_schema.go,
	// HOSTED-PROXY-RESIDENTIAL-LOCK.md): the class of each provider's probed
	// egress address beside its keyed hash, and the class a unique-exit proxy
	// requires. Columns with constant defaults under a two-second lock bound;
	// nothing is rewritten, and the running release never reads them. Apply
	// before or after the deploy.
	newSqlMigration(proxyResidentialLockEgressClassColumnsSql),
	newSqlMigration(proxyResidentialLockUniqueExitClassColumnSql),

	// Where a sign-up came from (network_acquisition_schema.go,
	// model/network_acquisition_model.go): one new empty table, created only
	// when absent, under a five-second lock bound. Nothing existing is locked
	// or rewritten, and the running release never reads it. Apply before
	// deploying the api that writes it at network create.
	networkAcquisitionMigration,

	// The answer a campaign email's feedback link carried, with the feedback
	// it led to (account_feedback_email_reason_schema.go,
	// model/account_feedback_model.go): one nullable column with no default,
	// added only when absent under a five-second lock bound. No row is
	// rewritten, and the running release never reads it. Apply before
	// deploying the api that writes it.
	accountFeedbackEmailReasonSchemaMigration,

	// The WireGuard peers of hosted proxies that have a shared secret
	// (proxy_client_wg_peer_schema.go,
	// model/network_client_proxy_wg_peer_model.go): one new empty table,
	// created only when absent, under a five-second lock bound. Its foreign
	// key to proxy_client scans nothing, and the running release never reads
	// it. Apply before deploying the proxy hosts and the api that use it.
	proxyClientWgPeerMigration,

	// Pro (Founder) (network_founder_schema.go, model/network_founder_model.go;
	// owner, 2026-11-24): the table, created only when absent, which no
	// running release reads or writes; then the cutoff, which fills it once
	// with the networks paying for Pro and those in a free trial at
	// NetworkFounderCutoffTime, 2026-12-06 00:00 UTC (owner, 2026-12-03). The
	// fill reads the renewals as of that time whenever it runs, and its guard
	// fails the migration before that time on a database with Pro customers,
	// so apply it after the cutoff, then deploy the api and taskworker that
	// read the table. It reads only the supporter renewals open at the cutoff.
	newSqlMigration(networkFounderSchemaSql),
	newSqlMigration(NetworkFounderCutoffSql),

	// transfer_contract's escrow revision trigger bounds its escrow read by
	// the ids of the contracts it reads escrow for, planned with them known
	// (db_net_escrow_revision_bounds.go), so a contract insert or outcome
	// claim opens and locks the transfer_escrow partition of its own day
	// instead of every one (incident 2026-12-01). CREATE OR REPLACE FUNCTION
	// only: no scan, no rewrite, a catalog lock held for the statement.
	// Apply before or after the deploy; every release runs the triggers it
	// installs.
	newSqlMigration(netEscrowContractsBoundedRevisionSql),

	// The product-updates email of a network with no email login
	// (product_updates_email_schema.go): the address with its consent
	// evidence and its double opt-in. A new table only; the running release
	// never reads it. Apply before deploying the api and taskworker that
	// write it.
	newSqlMigration(productUpdatesEmailSchemaSql),

	// The Embed monthly data grant (network_embed_grant_schema.go,
	// model/network_embed_grant_model.go, EMBED1.md §6): one new empty table,
	// created only when absent, under a five-second lock bound. Nothing
	// existing is locked or rewritten, and the running release never reads
	// it. Apply before deploying the taskworker and bringyourctl that use it.
	networkEmbedGrantMigration,

	// The mobile carrier filter (db_provider_carrier_schema.go,
	// model/provider_carrier_model.go): three constant-default columns on
	// provider_egress_location under a two-second lock bound, a catalog change
	// that rewrites no row, then a partial index of the mobile rows built
	// online. The running release never reads either. Apply before deploying
	// the api that writes and reads them; the nightly's migrate does.
	newSqlMigration(providerCarrierEgressColumnsSql),
	providerCarrierEgressMobileIndexMigration,

	// Self-serve Embed (embed_request_schema.go,
	// model/network_embed_request_model.go, EMBED1.md §7): two new empty
	// tables with their indexes, created only when absent, under a five-second
	// lock bound. Nothing existing is locked or rewritten, and the running
	// release never reads them. Apply before deploying the api and
	// bringyourctl that use them; the nightly's migrate does.
	newSqlMigration(embedRequestSchemaSql),

	// The history of self-serve Embed requests (embed_request_history_schema.go):
	// a declined network may request again after the cooldown, and the
	// request it replaces is kept. One new empty table with its index,
	// created only when absent, under a five-second lock bound; the running
	// release never reads it. Apply before deploying the api that writes it.
	newSqlMigration(embedRequestHistorySchemaSql),

	// Network bans (network_ban_schema.go, model/network_ban_model.go): one
	// new empty table, created only when absent, under a five-second lock
	// bound. Nothing existing is locked or rewritten, and the running release
	// never reads it. Apply before deploying the api, proxy and taskworker
	// that read and write it; the nightly's migrate does.
	newSqlMigration(networkBanSchemaSql),

	// One-click unsubscribe (email_unsubscribe_schema.go,
	// model/email_unsubscribe_model.go, controller/email_unsubscribe.go): one
	// new empty table, created only when absent, under a five-second lock
	// bound. Nothing existing is locked or rewritten, and the running release
	// never reads it. Apply before deploying the api and taskworker that read
	// and write it; the nightly's migrate does.
	newSqlMigration(emailUnsubscribeSchemaSql),

	// The post-quantum server keys of the fronts (platform_auth_schema.go,
	// model/platform_auth_model.go, connect PLATFORM-AUTH.md): one new empty
	// table and its two indexes, created only when absent, under a
	// five-second lock bound. Nothing existing is locked or rewritten, and the
	// running release never reads it. Apply before deploying the connect,
	// taskworker and platformauth that use it; the nightly's migrate does.
	newSqlMigration(platformAuthServerKeySchemaSql),

	// Confidential oauth clients (oauth_client_secret_schema.go): one nullable
	// column on oauth_client, added only when absent under a five-second lock
	// bound. Nothing is rewritten, and the running release never reads it.
	// Apply before deploying the api that reads and writes it; the nightly's
	// migrate does.
	newSqlMigration(oauthClientSecretSchemaSql),

	// The weekly pay-in sweep (payin_sweep_schema.go,
	// model/payin_sweep_model.go, controller/payin_sweep.go): two new empty
	// tables and the ledger's index, created only when absent, under a
	// five-second lock bound. Nothing existing is locked or rewritten, and the
	// running release never reads them. Apply before deploying the taskworker
	// that reads and writes them; the nightly's migrate does.
	newSqlMigration(payinSweepSchemaSql),

	// The monitor's write heartbeat (monitor_heartbeat_schema.go, monitor
	// SIGNALS.md §2.2b): one new empty table, created only when absent, under
	// a five-second lock bound. Nothing existing is locked or rewritten, and
	// no service reads or writes it. Apply before starting a continuous
	// monitor watcher that runs pg-freeze; the nightly's migrate does.
	newSqlMigration(monitorHeartbeatSchemaSql),
	// Durable idempotency records (http_idempotency_schema.go,
	// router/idempotency_store.go): one new empty table and its expiry index,
	// created only when absent, under a five-second lock bound. Nothing
	// existing is locked or rewritten, and the running release never reads
	// it. Apply before deploying the api that writes it; the nightly's migrate
	// does.
	newSqlMigration(httpIdempotencySchemaSql),
	// One open purchase per account and item (purchase_reuse_schema.go): a
	// nullable column on the Gamma intents and on the crypto invoices, and a
	// unique partial index on each that no row matches yet, created only when
	// absent under a five-second lock bound. Nothing is rewritten, and the
	// running release neither reads nor writes the column. Apply before
	// deploying the api that sets it; the nightly's migrate does.
	newSqlMigration(purchaseReuseSchemaSql),

	// What a client's row keeps of its connections, which are deleted as they
	// close (network_client_connect_facts_schema.go, owner 2026-12-10): a
	// device's latest price tier and whether a client ever connected, two
	// nullable columns with no default on network_client, added only when
	// absent under a two-second lock bound. No row is rewritten, and the
	// running release, which names the columns it writes, leaves them NULL.
	// Apply before deploying the connect, api, taskworker and monitor that
	// write and read them.
	networkClientConnectFactsSchemaMigration,

	// The attempts of the account action budgets keyed by an address hash are
	// removed once past their window (account_action_address_retention_schema.go,
	// owner 2026-12-10). The sweep reads them by time through this partial
	// index, built CONCURRENTLY; a rerun drops an interrupted build first. The
	// running release neither reads nor needs it. Apply before deploying the
	// taskworker that sweeps by it.
	accountActionAddressIndexMigration,

	// The mail programs keep the policy's outcomes for a reader's country and
	// its price tier, never the country or a time zone
	// (mail_policy_outcomes_schema.go, owner 2026-12-10: "Rule outcomes only").
	// Adds the nullable outcome columns under a two-second lock bound, fills
	// them from the countries kept so far, and removes every time zone and
	// every country but a no-marketing network's, in bounded batches. The
	// running release names its columns and runs beside it. Apply before
	// deploying the api and taskworker that write and read the outcomes; once
	// deployed, `bringyourctl db replace-kept-places` removes the rest.
	mailPolicyOutcomesMigration,

	// A purchase keeps the outcomes its country resolves to (the price tier,
	// the mail policy's outcomes and the mail language), never the country
	// (purchase_outcomes_schema.go, owner 2026-12-10: "Rule outcomes only").
	// Adds the nullable columns to stripe_customer and subscription_renewal
	// under a two-second lock bound; no row is rewritten. The running release
	// names its columns and still reads and writes the countries, which the
	// nightly onboarding results job fills the outcomes from and, two days
	// after this migration, removes. Apply before deploying the api and
	// taskworker that write and read the outcomes; once deployed, `bringyourctl
	// db replace-kept-places` fills and removes at once.
	purchaseOutcomesMigration,

	// A device's unique exit keeps no place of its caller
	// (unique_exit_place_schema.go, owner 2026-12-10: a client that does not
	// provide keeps no location). Adds proxy_unique_exit.specs_in_exit_country
	// in the catalog under a two-second lock bound; no row is rewritten, as
	// the running release would move a rewritten row's exit. Apply before
	// deploying the api and taskworker that read it; once deployed,
	// `bringyourctl db replace-kept-places` rewrites the rows that kept a
	// country their live exit is not in to best available, and leaves those
	// whose exit is in it.
	uniqueExitPlaceMigration,

	// The gated tier's ledger keeps a client's rows without a country and a
	// country's counts without a client (extender_ledger_split_schema.go, owner
	// 2026-12-11). Adds network_extender_release.counted and
	// network_extender_block_report.counted in the catalog and the new count
	// tables network_extender_release_country and
	// network_extender_block_country, under a two-second lock bound; no row is
	// rewritten. The running release names its columns and still writes and
	// counts the rows that keep a country, which the release after counts too
	// and replaces, by the hourly extender sweep from two days after this
	// migration. Apply before deploying the api and taskworker that write and
	// count the split rows; once deployed, `bringyourctl db replace-kept-places`
	// replaces at once.
	extenderLedgerSplitMigration,

	// Crypto payments unlinked with a refund hash
	// (crypto_payment_refund_schema.go, model/crypto_payment_refund_model.go;
	// owner, 2026-12-10): four nullable columns with no default on
	// crypto_payment_intent and solana_payment_intent, added only when
	// absent, which rewrite no row, and three partial indexes on those two
	// small tables, under a five-second lock bound. The running release
	// never reads them. Apply before deploying the api and taskworker that
	// read and write them; the nightly's migrate does.
	newSqlMigration(cryptoPaymentRefundSchemaSql),

	// SSO sign-ins keyed by the provider's subject (sso_provider_sub_schema.go,
	// model/auth_sso_subject.go): one nullable column with no default on
	// network_user_auth_sso, added only when absent, which rewrites no row,
	// and a partial index over the rows that keep a subject, under a
	// five-second lock bound. The running release never reads it. Apply before
	// deploying the api that reads and writes it; the nightly's migrate does.
	newSqlMigration(ssoProviderSubSchemaSql),

	// The OpenVPN profiles of hosted proxies
	// (proxy_client_openvpn_profile_schema.go): one new empty table and its two
	// indexes, created only when absent, under a five-second lock bound. The
	// foreign key takes a short lock on proxy_client and scans nothing. The
	// running release never reads it. Apply before deploying the api and the
	// proxy that read and write it; the nightly's migrate does.
	newSqlMigration(proxyClientOpenVpnProfileSchemaSql),

	// The verify trails and original transitions are kept 30 days
	// (verify_retention_schema.go, owner 2026-12-12: "30 days"). Builds
	// verify_original_request_trail CONCURRENTLY, so the retention's deletes
	// of transitions find the request index rows that name them; an
	// interrupted build is dropped and built again by the rerun. The running
	// release neither reads nor needs it.
	verifyOriginalRequestTrailIndexMigration,

	// The verify trails by their create time, built CONCURRENTLY, which the
	// retention reads its oldest trails by and the proof index reads its
	// window by (verify_retention_schema.go). An interrupted build is dropped
	// and built again by the rerun. The running release reads its window
	// without it, as before.
	verifyTrailCreateTimeIndexMigration,

	// The guards that keep the verify trails, the original transitions and
	// their request indexes append-only now admit the retention's deletes
	// alone: a DELETE in a transaction that sets urnetwork.verify_retention,
	// of a row older than 30 days; every UPDATE and TRUNCATE is still refused
	// (verify_retention_schema.go). New triggers and one new function, under a
	// five-second lock bound; no row is read or rewritten. The running release
	// never deletes. Apply before deploying the taskworker that deletes.
	newSqlMigration(verifyRetentionSchemaSql),

	// The provider list's hourly transfer rollup
	// (provider_transfer_rollup_schema.go, model/provider_transfer_rollup.go):
	// three new empty tables and two indexes on them, created only when
	// absent, under a five-second lock bound. Nothing existing is locked, read
	// or rewritten, and the running release never reads them; the taskworker
	// fills them, the backfill included. Apply before deploying the taskworker
	// and the api that use them; the nightly's migrate does.
	newSqlMigration(providerTransferRollupSchemaSql),

	// An extender's history matched to its readers (extender_history_schema.go,
	// owner 2026-12-12): network_extender.accuracy_km, a nullable column with no
	// default added in the catalog under a two-second lock bound, then filled
	// from each extender's latest activation in its own transaction; no other
	// row is rewritten. The running release names its columns and leaves the
	// new one null. Apply before deploying the api and taskworker that write
	// and read it; once deployed, `bringyourctl db replace-kept-places` clears
	// the address hashes and places the activation history kept, which the
	// hourly extender sweep does from two days after this migration.
	extenderHistoryMigration,

	// The unused record of probed exits that differed from a provider's
	// networks, unread and unwritten since 2026-11-21
	// (provider_egress_exit_day_schema.go, owner 2026-12-12): dropped under a
	// two-second lock bound. The running release never touches it.
	newSqlMigration(providerEgressExitDayDropSql),

	// A Top 200 member keeps no prefix hash (sn_fleet_auto_prefix_schema.go,
	// owner 2026-12-12): sn_fleet_auto_member.prefix_hash made nullable in the
	// catalog and every stored hash overwritten with zero bytes, under a
	// two-second lock bound, on a table of a few thousand rows. The running
	// release reads the column as 32 bytes and never uses it. Apply before
	// deploying the taskworker that stops writing it; once deployed,
	// `bringyourctl db replace-kept-places` sets it null, which the Top 200
	// retention does from two days after this migration.
	newSqlMigration(snFleetAutoPrefixSql),

	// The unique-exit key's cutover (db_proxy_unique_exit_schema.go,
	// model/proxy_unique_exit_model.go; provider sweep Q5):
	// provider_egress_location.egress_key_alt, a probe's address under a
	// cutover's second secret. Nullable with no default, added only when
	// absent, under a two-second lock bound; no row is rewritten. Apply
	// before deploying the api, taskworker and proxy that read and write it.
	newSqlMigration(proxyUniqueExitEgressKeyAltColumnSql),

	// The egress hash key of each scoring window
	// (db_verify_egress_epoch_key_schema.go,
	// model/verify_egress_epoch_key_model.go; provider sweep Q5): a new
	// UNLOGGED table, created only when absent; nothing existing is locked or
	// rewritten. Apply before deploying the api, connect and taskworker that
	// read it: the taskworker's trail sweep deletes from it whatever
	// verify.yml says, and every reader stays off it until
	// egress_epoch_keys_from_epoch is set.
	newSqlMigration(verifyEgressEpochKeyTableSql),

	// The extender ids each payout hold's network had while the hold named it
	// (st_payout_hold_extender_schema.go, owner decision 56, 2026-12-12): one
	// new empty table, created only when absent, under a five-second lock
	// bound. Nothing existing is locked, read or rewritten, and the running
	// release never reads it. Apply before deploying the taskworker and the
	// api that use it.
	newSqlMigration(stPayoutHoldExtenderSchemaSql),

	// Registration v2 (db_client_key_registration_v2.go): two nullable
	// columns on st_client_key_head, a catalog change under a five-second lock
	// bound, and the head and history guards replaced. Nothing existing is
	// rewritten. The release that ships with it reads and writes the columns,
	// so apply it before that deploy; the nightly's migrate does.
	newSqlMigration(clientKeyRegistrationV2SchemaSql),

	// The gated release's epoch keys (extender_release_epoch_key_schema.go,
	// model/extender_release_epoch_key.go; owner, 2026-12-12): an unlogged
	// table of one random key for each release epoch, which names a device's
	// counts in Redis and is deleted a day after its epoch, under a two-second
	// lock bound. The running release never reads it. Apply before deploying
	// the api and taskworker that read it; the database archive leaves its rows
	// out.
	newSqlMigration(extenderReleaseEpochKeySchemaSql),

	// A provider's held unique-exit assignments (db_proxy_unique_exit_schema.go;
	// owner, 2026-12-13: a held strict exit keeps its slot for a day): every
	// count of a provider's slots reads its held exits through it. Online, with
	// a recovery drop of an interrupted build, over a table of about 48 MB. The
	// running release never reads it; apply it before deploying the api, proxy
	// and taskworker whose slot counts do.
	proxyExitAssignmentProviderHeldIndexMigration,

	// The provider list's day rows keep a tenth of each page free, not half
	// (provider_transfer_rollup_schema.go): provider_transfer_day's fillfactor
	// from 50 to 90, a catalog change under a five-second lock bound that
	// rewrites nothing. Later rows fill the pages already written to 90%, so
	// the table stops growing until its rows outgrow them. The running release
	// does not depend on it; apply it before, or with, the deploy whose
	// taskworker keeps two days of the rollup instead of nine.
	newSqlMigration(providerTransferDayFillfactorSql),

	// network_client keeps a tenth of each page free and vacuums at a pace of
	// its own (network_client_storage_schema.go; owner, 2026-12-14):
	// fillfactor 90, so connect's write of has_connected and price_tier stays
	// on its page (HOT) instead of adding an entry to each of the table's 12
	// indexes, and an autovacuum cost delay and limit of its own, so a pass
	// ends within about an hour instead of running back to back. Table
	// settings only, nothing rewritten, each try under a five-second lock
	// bound, four tries; a routine autovacuum of the table yields to it. The
	// running release does not depend on it; apply it before, or with, the
	// next deploy.
	newSqlMigration(networkClientStorageSql),

	// The refresh family an authorization code's exchange issued
	// (oauth_code_refresh_family_schema.go, owner 2026-12-12): a code used
	// twice, by a presentation that proves its verifier but is not an exact
	// resend, revokes that family. One nullable column on
	// oauth_authorization_code, added only when absent under a five-second
	// lock bound; no row is rewritten, and the running release neither reads
	// nor writes it. Apply before deploying the api that records and revokes
	// it; the nightly's migrate does.
	newSqlMigration(oauthCodeRefreshFamilySchemaSql),

	// The address a password reset code was sent to, kept as a keyed hash
	// while the code lives (user_auth_reset_address_schema.go, owner
	// 2026-12-12). Adds the nullable user_auth_reset.user_auth_hash in the
	// catalog and a partial index that no row matches yet, under a two-second
	// lock bound; no row is rewritten. The running release neither reads nor
	// writes the column, and its codes keep no address. Apply before deploying
	// the api and taskworker that set and clear it; the nightly's migrate does.
	newSqlMigration(userAuthResetAddressSchemaSql),

	// An x402 settle transaction's renewal, once, whichever network it was
	// granted to (x402_settle_transaction_schema.go): a unique partial index
	// of the x402 renewals by their transaction, built online. The grant
	// reads it under the transaction's lock. Main's x402 renewals are read
	// for a transaction granted to two networks before it is applied: the
	// build fails on one.
	x402SettleTransactionIndexMigration,

	// The OpenVPN profiles a hosted proxy's revoke revoked
	// (proxy_client_openvpn_profile_revoke_schema.go; owner 2026-12-15), so a
	// repeated revoke answers as the first did: one new empty table and its
	// index, created only when absent, under a five-second lock bound. The
	// foreign key takes a short lock on proxy_client and scans nothing. The
	// running release never reads it. Apply before deploying the api that
	// writes it; the nightly's migrate does.
	newSqlMigration(proxyClientOpenVpnProfileRevokeSchemaSql),

	// The Embed terms acceptance keeps no address
	// (embed_terms_acceptance_address_schema.go; owner 2026-10-13 and
	// 2026-12-16): clears every stored client_ip and installs a trigger that
	// blanks it on every insert and update, so the running release, which
	// still sends the address, stores none either. A table of one row per
	// acceptance, under a five-second lock bound. Apply before, or with, the
	// api that stops sending it; the nightly's migrate does.
	newSqlMigration(embedTermsAcceptanceAddressSchemaSql),

	// The index diet (db_index_diet_migrations.go): transfer_escrow_balance_contract
	// (v594), the full (balance_id, contract_id) index of transfer_escrow, 11
	// to 16 GB a day on Main and read by no insert, settle or reconcile plan:
	// every reader by balance reads unsettled escrows through
	// transfer_escrow_unsettled_balance_contract, readers by contract use the
	// primary key, and the balance move's use count, its last reader, counts
	// unsettled escrows (model TestTransferEscrowIndexesAllUsed). Main's
	// transfer_escrow is partitioned, so the operator dropped it first with
	// bringyourctl db drop-escrow-balance-index (owner 2026-12-16, "Tonight in
	// a quiet minute"); this records the drop, so the schema audit never
	// recreates it, and is a no-op there. Merged only after that drop: on a
	// partitioned table that still had it, the concurrent drop would fail.
	escrowBalanceIndexDropMigration,

	// The side tables of a HOT contract close (contract_hot_close_schema.go,
	// docs/HOT-CONTRACT-CLOSE.md phase 1; owner 2026-12-17 "Full redesign"):
	// the open set, the close set partitioned by close time with its DEFAULT
	// partition, the one-row state and the capture function, each created
	// only when absent under a five-second lock bound. New tables only:
	// nothing existing is locked, scanned or rewritten. No trigger is created
	// on any database; the operator creates the three triggers on Main with
	// the state row (server.ContractHotCloseOperatorSql), an owner-gated step.
	// Until then nothing writes or reads the tables, and every reader keeps its
	// previous statement.
	contractHotCloseMigration,

	// The usage archive's capture keeps only snapshots that can credit: a
	// settled contract whose snapshot is exactly zero-byte, with no expiry, no
	// exclusion and no provider-work reservation, leaves no copy when it is
	// deleted (db_provider_usage_archive.go; owner 2026-12-17, zero-usage
	// contracts are dropped at close; docs/DB-GROWTH-1217.md L4). CREATE OR
	// REPLACE FUNCTION under the same name: no table is locked or rewritten,
	// and the trigger on transfer_contract and its partitions keeps calling it.
	newSqlMigration(providerUsageArchiveZeroByteSkipSql),

	// What a wallet challenge was issued for, and to which network
	// (wallet_auth_challenge_binding_schema.go): a payout wallet set takes only
	// a challenge issued to its network for that purpose. Two nullable columns
	// on a table of five-minute rows, added only when absent under a five-second
	// lock bound; nothing is rewritten.
	newSqlMigration(walletAuthChallengeBindingSchemaSql),

	// The partial index of the paid sweeps (db_sweep_payment_paid_index.go;
	// DB-GROWTH-1217 L7, owner 2026-12-17 "Prep now, drop after epoch 10"):
	// (payment_id, contract_id) WHERE payment_id IS NOT NULL serves every
	// reader of transfer_escrow_sweep_payment_contract, so the operator can
	// later drop that full index of NULL entries. On a partitioned table the
	// shell goes ON ONLY the parent and a leaf is built concurrently on each
	// partition (newContractIndexMigration). On Main the operator built it
	// first (bringyourctl db prepare-sweep-payment-index), so here it reads
	// the catalog, finds the shell valid and every partition attached, and
	// takes no lock. Merged only after that prepare finished on Main.
	sweepPaymentPaidIndexMigration,

	// The index diet (db_index_diet_migrations.go):
	// transfer_escrow_sweep_payment_contract (v597), the full (payment_id,
	// contract_id) index of transfer_escrow_sweep, about 6 GiB a day on Main
	// and almost all of it entries for unpaid sweeps, which no reader looks
	// for: every reader by payment plans on the partial index of the paid
	// sweeps (the migration above; model
	// TestSweepPaymentReadersPlanOnThePaidIndex). Main's transfer_escrow_sweep
	// is partitioned, so the operator dropped it first with bringyourctl db
	// drop-sweep-payment-index once the partial index was valid on every
	// partition (owner 2026-12-19, "Yes, drop it today"); this records the
	// drop, so the schema audit never recreates it, and is a no-op there.
	// Merged only after that drop: on a partitioned table that still had it,
	// the concurrent drop would fail.
	sweepPaymentContractIndexDropMigration,

	// A parent's active children, by the parent
	// (db_network_client_active_child_index.go): the descendant walk reads
	// only its parents' active children instead of their devices' history.
	// Built CONCURRENTLY over network_client, about 95 GiB of heap on Main
	// (2026-12-18), which the build reads twice; an interrupted build is
	// dropped and built again by the rerun, and one built out of band with
	// the same statement is kept. The release that ships with it reads
	// children through it, so apply it before that deploy; the nightly's
	// migrate does.
	activeChildNetworkClientIndexMigration,

	// Network ban warnings (network_ban_warning_schema.go,
	// model/network_ban_warning_model.go): one new empty table, created only
	// when absent, under a five-second lock bound. Nothing existing is locked
	// or rewritten, and the running release never reads it. Apply before
	// deploying the api and proxy that read and write it; the nightly's
	// migrate does.
	newSqlMigration(networkBanWarningSchemaSql),

	// Agents as customers (agent_accounts_schema.go; sidecar DESIGN-MCP.md
	// §51.5, §51.8, §51.12; CO-148, CO-150): an agent's own sign-up, agent
	// keys' policies, the clients they open, per-key day usage, every x402
	// purchase by its settle transaction and x402 Team periods. New tables
	// only, under a five-second lock bound; the running release writes none.
	newSqlMigration(agentAccountsSchemaSql),

	// The latency split's stored share (client_reliability_latency_share_schema.go,
	// model/subnet_latency_split_drain.go): one nullable column without a default
	// on client_reliability, a catalog change only, under a five-second lock
	// bound. The running release never reads it. Apply before deploying the
	// taskworker that writes and reads it.
	newSqlMigration(clientReliabilityLatencyShareSchemaSql),

	// The daily free grant's progress (transfer_balance_grant_progress_schema.go,
	// model/free_grant_day_model.go): one new empty table, created only when
	// absent, under a five-second lock bound. Nothing existing is locked or
	// rewritten, and the running release never reads it. Apply before deploying
	// the taskworker that grants the day in batches.
	newSqlMigration(transferBalanceGrantProgressSchemaSql),

	// A Gamma purchase made while another one is being charged
	// (gamma_second_purchase_schema.go): what it waits for, and the lifetime it
	// gets after. Two nullable columns without a default, a catalog change only,
	// under a five-second lock bound. The running release never reads them.
	// Apply before deploying the api and the taskworker that write them.
	newSqlMigration(gammaSecondPurchaseSchemaSql),

	// The Google Play purchases moved from an account that is gone to the account
	// their owner restores them from (play_purchase_move_schema.go): one new table,
	// and the deletion records of accounts that only a Play renewal still names. A
	// running release reads neither. Apply before deploying the api and the
	// taskworker that read the table.
	newSqlMigration(playPurchaseMoveSchemaSql),

	// The ids of the merged location rows, each with the row it was merged into
	// (location_merge_schema.go): one new empty table, created only when absent,
	// under a five-second lock bound. Nothing existing is locked or rewritten. The
	// running taskworker merges no locations until it is replaced. Apply before
	// deploying the api and the taskworker that read and write it.
	newSqlMigration(locationMergeSchemaSql),

	// The day a guest account with a store plan was last used (guest_use_day_schema.go):
	// one new, empty table. A running release does not read it. Apply before deploying
	// the taskworker, the api and connect, which use it.
	newSqlMigration(guestUseDaySchemaSql),
	// The provider work session journal, written only for its signer
	// (db_provider_work_session_opt_in.go): the journal's trigger appends only in
	// a transaction that opts in. It replaces one function's body under a
	// five-second lock bound, with no table lock; the running release opts in for
	// every connection it writes and keeps its journal. The monitor pins the
	// body, so update it first.
	newSqlMigration(providerWorkSessionMutationOptInSql),

	// The evidence of the country sites on trial, each load paired with its own
	// turn's general load, and the comparison each site's trial began under
	// (db_provider_egress_country_trial.go).
	providerEgressCountryTrialMigration,

	// The providers held in reserve for the countries with too few
	// (provider_country_reserve_schema.go): one new, empty table. A running release
	// does not read it. Apply before deploying the taskworker, the api and connect.
	newSqlMigration(providerCountryReserveSchemaSql),

	// The last destination catalog that loaded (provider_egress_catalog_schema.go),
	// served while a deployment's qualityprobe.yml is missing or refused: one new
	// empty table of at most one row, created only when absent, under a five-second
	// lock bound. Nothing existing is locked or rewritten, and the running release
	// never reads it. Apply before deploying the api and the taskworker that keep
	// the catalog.
	newSqlMigration(providerEgressCatalogSchemaSql),

	// The providers whose pings contradict the country they are listed in
	// (provider_country_verdict_schema.go): one new, empty table. A running release
	// does not read it. Apply before deploying the taskworker, the api and connect.
	newSqlMigration(providerCountryVerdictSchemaSql),

	// The real country of a provider (provider_real_country_schema.go): nullable
	// columns without a default on two tables, one table a migration, so nothing is
	// rewritten and no migration waits for a table while it holds another. A running
	// release reads neither. Apply before deploying the api, connect and the
	// taskworker.
	newSqlMigration(connectionRealCountrySchemaSql),
	newSqlMigration(rollupRealCountrySchemaSql),

	// Which tables hold contracts, so that a backup can write them into a file of
	// their own (backup_contract_table_schema.go): one new view over the catalog.
	// Nothing existing is locked or read. Apply before the backup that
	// reads it.
	newSqlMigration(backupContractTableSchemaSql),

	// What a backup can take out of its own copy before it writes a file, the
	// rows outside the contracts that say which provider somebody uses
	// (backup_copy_schema.go): a function that returns the statements as text.
	// Apply before the backup that reads it.
	newSqlMigration(backupCopySchemaSql),

	// No planner statistics for the key columns of verify_egress_epoch_key and
	// extender_release_epoch_key (key_column_statistics_schema.go): a statistics
	// target of zero and no statistics row. Catalog changes under a two-second
	// lock bound, beside the tables' reads and writes. The running release does
	// not depend on it; apply it before, or with, the next deploy.
	newSqlMigration(keyColumnStatisticsSql),

	// A deleted contract leaves no copy of its usage once every SN epoch that
	// could read it is recorded (db_provider_usage_final.go): replaces the
	// capture's body under its name; the triggers on transfer_contract and its
	// partitions keep calling it. A deleting transaction says what is final; the
	// running release says nothing and keeps copying as before. CREATE OR REPLACE
	// FUNCTION locks no table and rewrites nothing.
	newSqlMigration(providerUsageFinalSkipSql),

	// The weekly settlement's answers about a contract's user, given at its close,
	// and the payer networks a close leaves out of the pool
	// (contract_usage_answer_schema.go): a nullable column without a default,
	// under bounded locks that are tried again (db_contract_column_add.go), and a
	// new table of at most one row, one table a migration. Nothing is rewritten, and a running release reads and
	// writes neither. Apply before deploying the api, connect and the taskworker.
	newContractColumnAddMigration(contractUsageAnswerMigrationId, contractUsageAnswerColumn, ""),
	newSqlMigration(stMeasurementNetworksSchemaSql),

	// The keys that seal and mark the user side of a contract, in an unlogged
	// table, and the switches of the parts of a contract that name its user
	// (contract_user_key_schema.go): two new tables, empty, one a migration.
	// Nothing existing is locked, and a running release reads neither. Apply
	// before deploying the api, connect and the taskworker.
	newSqlMigration(contractUserKeySchemaSql),
	newSqlMigration(contractUserCutSchemaSql),

	// The return list holds the networks and the payer of its contracts itself,
	// captured from the row before the write that closes it
	// (contract_unlink_at_close_schema.go): three nullable columns on
	// contract_origin_linger, under bounded locks that are tried again
	// (db_contract_column_add.go), and its capture's body. Apply before deploying the api, connect and the taskworker.
	newContractColumnAddMigration(contractOriginLingerNamesMigrationId, contractOriginLingerNamesColumns, contractOriginLingerCaptureNamesSql),

	// How a backup takes the users of open contracts out of its own copy before
	// it writes the contracts file (backup_contract_user_schema.go): the
	// unlink's switch, two nullable columns on contract_user_cut, and a function
	// that returns the statements as text. Apply before deploying the api,
	// connect and the taskworker, and before the backup that reads it.
	newSqlMigration(backupContractUserSchemaSql),

	// The country and contact email of a self-serve Embed request
	// (embed_request_contact_schema.go): two columns with a constant default on
	// the request and on its history, a catalog change only, under a five-second
	// lock bound. The running release names its columns and never reads these.
	// Apply before deploying the api, the taskworker and bringyourctl that do.
	newSqlMigration(embedRequestContactSchemaSql),
}

// The deleted_network backfill (the migration above): every network an App
// Store record names whose row is gone, recorded once with source backfill.
// Exported for its database test (model/deleted_network_model_db_test.go).
const DeletedNetworkBackfillSql = `
		INSERT INTO deleted_network (network_id, delete_time, source)
		SELECT gone.network_id, now() AT TIME ZONE 'utc', 'backfill'
		FROM (
			SELECT network_id FROM apple_subscription_transaction
			UNION
			SELECT network_id FROM subscription_renewal WHERE market = 'apple'
		) gone
		WHERE gone.network_id <> '00000000-0000-0000-0000-000000000000'
		  AND NOT EXISTS (
			SELECT 1 FROM network WHERE network.network_id = gone.network_id
		  )
		ON CONFLICT (network_id) DO NOTHING
	`
