package monitor

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/urnetwork/server"
)

const extenderMigrationMonitorLastVersion = 674

// The version that retires each extender artifact a later migration
// supersedes. The signal stops requiring an artifact at its removal, so its
// column is not judged from then on.
var extenderMigrationMonitorRemovedArtifacts = map[int]int{
	// the full connection extender index, replaced by the open-row
	// network_client_connection_connected_client_id_extender_id
	666: server.WritePathMigrationVersion(server.WritePathConnectionClientExtenderIndexDrop),
}

// The monitor's other unit tests pin the version catalog. This regression
// executes its actual SQL, in production's batches, against the published
// migration stream and damaged schemas; a catalog entry backed by a constant
// true cannot satisfy these controls.
func TestPublishedMigrationMonitorExtenderArtifacts(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		if head := server.RegisteredMigrationCount(); head < extenderMigrationMonitorLastVersion {
			t.Fatalf("extender migration test requires head %d or newer, got %d", extenderMigrationMonitorLastVersion, head)
		}
		for version := 661; version <= extenderMigrationMonitorLastVersion; version++ {
			server.ApplyDbMigrationsUpTo(ctx, version)
			server.MaintenanceDb(ctx, func(conn server.PgConn) {
				tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				checkPublishedMigrationMonitor(t, ctx, tx, version, nil)
			}, server.OptReadOnly(), server.OptNoRetry())
		}

		// a pending build links groups after these that the monitor has no contract of
		server.ApplyDbMigrationsUpTo(ctx, server.RegisteredMigrationCount())
		// A missing relation also removes every artifact appended to that relation.
		for _, fault := range []struct {
			name    string
			sql     string
			missing []int
		}{
			{name: "directory missing", sql: `ALTER TABLE network_extender RENAME TO missing_network_extender`, missing: []int{662, 669, 670, 671, 672, 794, 834, 921, server.ExtenderHistorySchemaVersion()}},
			{name: "directory column missing", sql: `ALTER TABLE network_extender DROP COLUMN network_id`, missing: []int{662}},
			{name: "public key uniqueness missing", sql: `ALTER TABLE network_extender DROP CONSTRAINT network_extender_public_key_key`, missing: []int{662}},
			{name: "address table missing", sql: `ALTER TABLE network_extender_address RENAME TO missing_network_extender_address`, missing: []int{663, 668, server.NetworkExtenderAddressPortsSchemaMigrationVersion()}},
			{name: "address family has wrong type", sql: `ALTER TABLE network_extender_address ALTER COLUMN ip_version TYPE integer`, missing: []int{663}},
			{name: "address publish index reordered", sql: `
				DROP INDEX network_extender_address_active_last_publish_time;
				CREATE INDEX network_extender_address_active_last_publish_time
				ON network_extender_address (last_publish_time, active)
			`, missing: []int{663}},
			{name: "publish table missing", sql: `ALTER TABLE network_extender_publish RENAME TO missing_network_extender_publish`, missing: []int{664}},
			{name: "publish index missing", sql: `DROP INDEX network_extender_publish_published_time_create_time`, missing: []int{664}},
			{name: "publish index partial", sql: `
				DROP INDEX network_extender_publish_published_time_create_time;
				CREATE INDEX network_extender_publish_published_time_create_time
				ON network_extender_publish (published_time, create_time) WHERE published_time IS NULL
			`, missing: []int{664}},
			// the column drop takes the open-row extender index with it
			{name: "connection extender missing", sql: `ALTER TABLE network_client_connection DROP COLUMN extender_id`, missing: []int{665, server.WritePathMigrationVersion(server.WritePathConnectionOpenClientIndex)}},
			{name: "connection extender required", sql: `ALTER TABLE network_client_connection ALTER COLUMN extender_id SET NOT NULL`, missing: []int{665}},
			{name: "connection extender default changed", sql: `
				ALTER TABLE network_client_connection ALTER COLUMN extender_id
				SET DEFAULT '00000000-0000-0000-0000-000000000000'::uuid
			`, missing: []int{665}},
			{name: "dropped full connection index rebuilt", sql: `
				CREATE INDEX network_client_connection_client_id_connected_extender_id
				ON network_client_connection (client_id, connected, extender_id)
			`, missing: []int{server.WritePathMigrationVersion(server.WritePathConnectionClientExtenderIndexDrop)}},
			{name: "contract participants missing", sql: `ALTER TABLE contract_extender RENAME TO missing_contract_extender`, missing: []int{667, 673, 674}},
			{name: "contract party width changed", sql: `ALTER TABLE contract_extender ALTER COLUMN party TYPE varchar(32)`, missing: []int{667}},
			{name: "contract primary key changed", sql: `
				ALTER TABLE contract_extender DROP CONSTRAINT contract_extender_pkey;
				ALTER TABLE contract_extender ADD PRIMARY KEY (contract_id, extender_id)
			`, missing: []int{667}},
			{name: "dns ports missing", sql: `ALTER TABLE network_extender_address DROP COLUMN dns_ports`, missing: []int{668}},
			{name: "dns ports wrong type", sql: `ALTER TABLE network_extender_address ALTER COLUMN dns_ports TYPE text`, missing: []int{668}},
			{name: "dns ports nullable", sql: `ALTER TABLE network_extender_address ALTER COLUMN dns_ports DROP NOT NULL`, missing: []int{668}},
			{name: "dns ports default changed", sql: `ALTER TABLE network_extender_address ALTER COLUMN dns_ports SET DEFAULT '53'`, missing: []int{668}},
			{name: "location missing", sql: `ALTER TABLE network_extender DROP COLUMN location_id`, missing: []int{669}},
			{name: "location wrong type", sql: `ALTER TABLE network_extender ALTER COLUMN location_id TYPE text`, missing: []int{669}},
			{name: "location required", sql: `ALTER TABLE network_extender ALTER COLUMN location_id SET NOT NULL`, missing: []int{669}},
			{name: "location default changed", sql: `ALTER TABLE network_extender ALTER COLUMN location_id SET DEFAULT '00000000-0000-0000-0000-000000000000'::uuid`, missing: []int{669}},
			{name: "city location missing", sql: `ALTER TABLE network_extender DROP COLUMN city_location_id`, missing: []int{670}},
			{name: "city location wrong type", sql: `ALTER TABLE network_extender ALTER COLUMN city_location_id TYPE text`, missing: []int{670}},
			{name: "city location required", sql: `ALTER TABLE network_extender ALTER COLUMN city_location_id SET NOT NULL`, missing: []int{670}},
			{name: "city location default changed", sql: `ALTER TABLE network_extender ALTER COLUMN city_location_id SET DEFAULT '00000000-0000-0000-0000-000000000000'::uuid`, missing: []int{670}},
			{name: "region location missing", sql: `ALTER TABLE network_extender DROP COLUMN region_location_id`, missing: []int{671}},
			{name: "region location wrong type", sql: `ALTER TABLE network_extender ALTER COLUMN region_location_id TYPE text`, missing: []int{671}},
			{name: "region location required", sql: `ALTER TABLE network_extender ALTER COLUMN region_location_id SET NOT NULL`, missing: []int{671}},
			{name: "region location default changed", sql: `ALTER TABLE network_extender ALTER COLUMN region_location_id SET DEFAULT '00000000-0000-0000-0000-000000000000'::uuid`, missing: []int{671}},
			{name: "country location missing", sql: `ALTER TABLE network_extender DROP COLUMN country_location_id`, missing: []int{672}},
			{name: "country location wrong type", sql: `ALTER TABLE network_extender ALTER COLUMN country_location_id TYPE text`, missing: []int{672}},
			{name: "country location required", sql: `ALTER TABLE network_extender ALTER COLUMN country_location_id SET NOT NULL`, missing: []int{672}},
			{name: "country location default changed", sql: `ALTER TABLE network_extender ALTER COLUMN country_location_id SET DEFAULT '00000000-0000-0000-0000-000000000000'::uuid`, missing: []int{672}},
			{name: "contract create time missing", sql: `ALTER TABLE contract_extender DROP COLUMN create_time`, missing: []int{673, 674}},
			{name: "contract create time wrong type", sql: `ALTER TABLE contract_extender ALTER COLUMN create_time TYPE timestamp with time zone`, missing: []int{673}},
			{name: "contract create time nullable", sql: `ALTER TABLE contract_extender ALTER COLUMN create_time DROP NOT NULL`, missing: []int{673}},
			{name: "contract create time default missing", sql: `ALTER TABLE contract_extender ALTER COLUMN create_time DROP DEFAULT`, missing: []int{673}},
			{name: "contract create time default changed", sql: `ALTER TABLE contract_extender ALTER COLUMN create_time SET DEFAULT '2000-01-01'::timestamp`, missing: []int{673}},
			{name: "contract create time index missing", sql: `DROP INDEX contract_extender_create_time_contract_id`, missing: []int{674}},
			{name: "contract create time index reordered", sql: `
				DROP INDEX contract_extender_create_time_contract_id;
				CREATE INDEX contract_extender_create_time_contract_id
				ON contract_extender (contract_id, create_time)
			`, missing: []int{674}},
			{name: "contract create time index partial", sql: `
				DROP INDEX contract_extender_create_time_contract_id;
				CREATE INDEX contract_extender_create_time_contract_id
				ON contract_extender (create_time, contract_id) WHERE party = 'synthetic'
			`, missing: []int{674}},
		} {
			t.Logf("schema fault: %s", fault.name)
			server.MaintenanceDb(ctx, func(conn server.PgConn) {
				tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead})
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback(ctx)
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					t.Fatalf("apply %s: %v", fault.name, err)
				}
				checkPublishedMigrationMonitor(t, ctx, tx, server.RegisteredMigrationCount(), fault.missing)
			}, server.OptReadWrite(), server.OptNoRetry())
		}

		// Every schema fault above is rolled back, including dependent indexes.
		server.MaintenanceTx(ctx, func(tx server.PgTx) {
			checkPublishedMigrationMonitor(t, ctx, tx, server.RegisteredMigrationCount(), nil)
		}, server.OptReadOnly(), server.OptNoRetry())
	})
}

// Checks every extender artifact and the exact dependent-fault set at this head,
// returning the live artifact row for additional version-specific assertions.
func checkPublishedMigrationMonitor(t testing.TB, ctx context.Context, tx server.PgTx, version int, missing []int) Row {
	t.Helper()
	source := &publishedMigrationMonitorSource{snMainnetMigrationTxSource: snMainnetMigrationTxSource{tx: tx}}
	alerts, err := NewMigrationsSignal().Run(ctx, SignalSettings{
		Environment: "local",
		Source:      source,
		Hosts:       []HostSettings{{Name: "disposable-pg", Roles: []string{"pg-primary"}}},
	})
	if err != nil {
		t.Fatalf("version %d migration monitor: %v", version, err)
	}
	lastArtifactColumn := extenderMigrationMonitorLastVersion - 589
	if len(source.artifacts) <= lastArtifactColumn || source.artifacts[0] != fmt.Sprint(version) {
		t.Fatalf("migration artifact row = %v, want version %d and columns through %d", source.artifacts, version, lastArtifactColumn)
	}
	for artifactVersion := 662; artifactVersion <= extenderMigrationMonitorLastVersion; artifactVersion++ {
		if removedVersion, removed := extenderMigrationMonitorRemovedArtifacts[artifactVersion]; removed && removedVersion <= version {
			continue
		}
		wantPresent := artifactVersion <= version
		for _, absent := range missing {
			if artifactVersion == absent {
				wantPresent = false
			}
		}
		if got := source.artifacts[artifactVersion-589]; got != publishedMigrationMonitorPresence(wantPresent) {
			t.Fatalf("version %d artifact v%d presence = %q, want %t", version, artifactVersion, got, wantPresent)
		}
	}
	wantAlerts := 0
	if version < server.MigrationCount() {
		wantAlerts++
	}
	if len(missing) > 0 {
		wantAlerts++
	}
	if len(alerts) != wantAlerts {
		t.Fatalf("version %d alerts = %s, want %d", version, alerts.ToMarkdown(), wantAlerts)
	}
	for _, alert := range alerts {
		switch alert.Class {
		case "migration-behind":
			if version >= server.MigrationCount() {
				t.Fatalf("coherent head reported behind: %s", alert.Markdown())
			}
		case "migration-schema-drift":
			if len(missing) == 0 || !strings.Contains(alert.Observed, " missing=") {
				t.Fatalf("unexpected drift: %s", alert.Markdown())
			}
			_, observed, _ := strings.Cut(alert.Observed, " missing=")
			if len(strings.Split(observed, ",")) != len(missing) {
				t.Fatalf("extra or missing schema faults: %s", alert.Markdown())
			}
			for _, absent := range missing {
				if !strings.Contains(observed+",", fmt.Sprintf("@v%d,", absent)) {
					t.Fatalf("missing v%d fault in %s", absent, alert.Markdown())
				}
			}
		default:
			t.Fatalf("unexpected migration alert: %s", alert.Markdown())
		}
	}
	return source.artifacts
}

// An artifact's presence as the census renders it.
func publishedMigrationMonitorPresence(present bool) string {
	if present {
		return "t"
	}
	return "f"
}

// Runs the signal's census, in production's batches, on the transaction that
// holds the schema under test, and keeps the artifact row it returned.
//
// The whole census is one statement of over 4 MB. A backend that plans it holds
// about 11 GB and answers no process signal for over a minute, which every DROP
// DATABASE of the server then waits for (2026-12-22, two of these tests on a
// shared PostgreSQL: drops of 60 to 119 s). A census without the marker of a
// batched one is refused.
type publishedMigrationMonitorSource struct {
	snMainnetMigrationTxSource
	artifacts Row
}

// Runs the monitor's query in the test's transaction and keeps the census row it answers. The whole census as one
// statement is refused.
func (self *publishedMigrationMonitorSource) PostgreSQL(ctx context.Context, query string) ([]Row, error) {
	census := strings.Contains(query, "FROM migration_audit")
	if census && migrationCensusFromContext(ctx) == nil {
		return nil, fmt.Errorf("the whole migration census is not sent as one statement")
	}
	rows, err := self.snMainnetMigrationTxSource.PostgreSQL(ctx, query)
	if err == nil && census && len(rows) == 1 {
		self.artifacts = rows[0]
	}
	return rows, err
}

func (*publishedMigrationMonitorSource) Redis(context.Context, HostSettings, int, ...string) (string, error) {
	return "", fmt.Errorf("migration monitor unexpectedly queried Redis")
}

func (*publishedMigrationMonitorSource) Host(context.Context, HostSettings, string) (string, error) {
	return "", fmt.Errorf("migration monitor unexpectedly queried a remote host")
}
