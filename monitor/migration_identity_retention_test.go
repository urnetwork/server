package monitor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Pure: each contract sits at the version of its migration's content and
// pins the published shapes, not only their names.
func TestIdentityRetentionMigrationContracts(t *testing.T) {
	for _, test := range []struct {
		contract snMainnetMigrationContract
		version  int
		pins     []string
	}{
		{
			contract: retiredChildNetworkClientIndexMigrationContract(),
			version:  server.RetiredChildNetworkClientIndexMigrationVersion(),
			pins: []string{
				"CREATE INDEX network_client_retired_child_deactivate_time ON public.network_client USING btree (deactivate_time, client_id) WHERE ((NOT active) AND (source_client_id IS NOT NULL))",
			},
		},
		{
			contract: clientKeyHistoryRetentionMigrationContract(),
			version:  server.ClientKeyHistoryRetentionMigrationVersion(),
			pins: []string{
				"st_client_key_history_truncate_guard",
				"st_client_key_gone_gone_time",
				strings.ReplaceAll(server.ClientKeyHistoryGuardBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyRetireDeletedClientBodySql(), "'", "''"),
			},
		},
		{
			contract: clientKeyHistoryRetentionFloorMigrationContract(),
			version:  server.ClientKeyHistoryRetentionFloorMigrationVersion(),
			pins: []string{
				"st_client_key_history_truncate_guard",
				"st_client_key_gone_gone_time",
				"public.st_client_key_history_retention_floor()",
				strings.ReplaceAll(server.ClientKeyHistoryFloorGuardBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyHistoryRetentionFloorBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyRetireDeletedClientBodySql(), "'", "''"),
			},
		},
		{
			contract: clientKeyHistoryRetentionSevenDayFloorMigrationContract(),
			version:  server.ClientKeyHistoryRetentionSevenDayFloorMigrationVersion(),
			pins: []string{
				"st_client_key_history_truncate_guard",
				"st_client_key_gone_gone_time",
				"public.st_client_key_history_retention_floor()",
				strings.ReplaceAll(server.ClientKeyHistoryFloorGuardBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyHistoryRetentionSevenDayFloorBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyRetireDeletedClientBodySql(), "'", "''"),
			},
		},
		{
			contract: clientKeyRegistrationV2MigrationContract(),
			version:  server.ClientKeyRegistrationV2MigrationVersion(),
			pins: []string{
				"st_client_key_history_truncate_guard",
				"st_client_key_gone_gone_time",
				"public.st_client_key_history_retention_floor()",
				"('v2_generation','bigint','YES',NULL),('v2_time','timestamp without time zone','YES',NULL)",
				strings.ReplaceAll(server.ClientKeyRegistrationV2HistoryGuardBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyRegistrationV2HeadGuardBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyHistoryRetentionSevenDayFloorBodySql(), "'", "''"),
				strings.ReplaceAll(server.ClientKeyRetireDeletedClientBodySql(), "'", "''"),
			},
		},
		{
			contract: clientKeyHistoryRegistrationHashUniqueDropMigrationContract(),
			version:  server.ClientKeyHistoryRegistrationHashUniqueDropMigrationVersion(),
			pins: []string{
				"constraint_name = 'st_client_key_history_registration_hash_key'",
				"index_name = 'st_client_key_history_registration_hash_key'",
			},
		},
	} {
		artifact := test.contract.artifact
		if artifact.requiredVersion != test.version || artifact.rowColumn != test.version-589 {
			t.Fatalf("%s at version %d column %d, want version %d", artifact.name, artifact.requiredVersion, artifact.rowColumn, test.version)
		}
		if migrationCurrentSuffixTestContract(t, test.version).query != test.contract.query {
			t.Fatalf("%s is not the suffix contract of its version", artifact.name)
		}
		for _, pin := range test.pins {
			if !strings.Contains(test.contract.query, pin) {
				t.Fatalf("%s does not pin %q", artifact.name, pin)
			}
		}
	}
}

// Pure: the floor replaces the guard body the retention contract pins, so the
// retention contract ends at the floor's version and the floor's contract
// keeps everything else it required, on the new body only.
func TestClientKeyHistoryRetentionFloorSupersedesTheRetentionContract(t *testing.T) {
	floor := server.ClientKeyHistoryRetentionFloorMigrationVersion()
	if removed := clientKeyHistoryRetentionMigrationContract().artifact.removedVersion; removed != floor {
		t.Fatalf("the retention contract ends at %d, want the floor's %d", removed, floor)
	}
	if !strings.Contains(clientKeyHistoryRetentionArtifactQuery(), clientKeyGoneArtifactQuery()) || !strings.Contains(clientKeyHistoryRetentionFloorArtifactQuery(), clientKeyGoneArtifactQuery()) {
		t.Fatal("the floor contract does not keep the record of when a client went")
	}
	if strings.Contains(clientKeyHistoryRetentionFloorArtifactQuery(), strings.ReplaceAll(server.ClientKeyHistoryGuardBodySql(), "'", "''")) {
		t.Fatal("the floor contract still accepts the 91-day guard body")
	}
}

// Pure: the 7-day floor replaces the floor body the 30-day floor's contract
// pins, so that contract ends at the 7-day floor's version, and the 7-day
// floor's contract keeps everything else it required, on the 7-day body only.
func TestClientKeyHistoryRetentionSevenDayFloorSupersedesTheFloorContract(t *testing.T) {
	sevenDay := server.ClientKeyHistoryRetentionSevenDayFloorMigrationVersion()
	if removed := clientKeyHistoryRetentionFloorMigrationContract().artifact.removedVersion; removed != sevenDay {
		t.Fatalf("the 30-day floor contract ends at %d, want the 7-day floor's %d", removed, sevenDay)
	}
	if removed := clientKeyHistoryRetentionSevenDayFloorMigrationContract().artifact.removedVersion; removed != server.ClientKeyRegistrationV2MigrationVersion() {
		t.Fatalf("the 7-day floor contract ends at %d, want registration v2's %d", removed, server.ClientKeyRegistrationV2MigrationVersion())
	}
	if strings.Replace(clientKeyHistoryRetentionFloorArtifactQuery(), strings.ReplaceAll(server.ClientKeyHistoryRetentionFloorBodySql(), "'", "''"), strings.ReplaceAll(server.ClientKeyHistoryRetentionSevenDayFloorBodySql(), "'", "''"), 1) != clientKeyHistoryRetentionSevenDayFloorArtifactQuery() {
		t.Fatal("the 7-day floor contract changes more than the floor body")
	}
	if strings.Contains(clientKeyHistoryRetentionSevenDayFloorArtifactQuery(), strings.ReplaceAll(server.ClientKeyHistoryRetentionFloorBodySql(), "'", "''")) {
		t.Fatal("the 7-day floor contract still accepts the 30-day floor body")
	}
}

// Pure: registration v2 replaces the history guard body the 7-day floor's
// contract pins, so that contract ends at registration v2's version, and
// registration v2's contract keeps everything else it required, on the new
// guard body only, with the head's v2 columns and guard.
func TestClientKeyRegistrationV2SupersedesTheSevenDayFloorContract(t *testing.T) {
	if removed := clientKeyRegistrationV2MigrationContract().artifact.removedVersion; removed != 0 {
		t.Fatalf("the registration v2 contract ends at %d", removed)
	}
	sevenDay := clientKeyHistoryRetentionSevenDayFloorArtifactQuery()
	floorBody := strings.ReplaceAll(server.ClientKeyHistoryFloorGuardBodySql(), "'", "''")
	v2Body := strings.ReplaceAll(server.ClientKeyRegistrationV2HistoryGuardBodySql(), "'", "''")
	if !strings.HasPrefix(clientKeyRegistrationV2ArtifactQuery(), strings.TrimSuffix(strings.ReplaceAll(sevenDay, floorBody, v2Body), ")")) {
		t.Fatal("the registration v2 contract changes more of the 7-day floor's custody than its guard body")
	}
	if strings.Contains(clientKeyRegistrationV2ArtifactQuery(), floorBody) {
		t.Fatal("the registration v2 contract still accepts the 7-day floor's guard body")
	}
	// the purge's opt-in and floor, and the head's kept first v2 generation
	for _, pin := range []string{"urnetwork.client_key_history_v1_purge", "interval '22 days'", "OLD.generation < st_client_key_head.v2_generation"} {
		if !strings.Contains(server.ClientKeyRegistrationV2HistoryGuardBodySql(), pin) {
			t.Fatalf("the registration v2 history guard does not hold %q", pin)
		}
	}
	for _, pin := range []string{"NOT OLD.is_current AND (NEW.is_current OR NEW.generation <> OLD.generation)", "OLD.v2_generation IS NOT NULL AND (NEW.v2_generation IS DISTINCT FROM OLD.v2_generation"} {
		if !strings.Contains(server.ClientKeyRegistrationV2HeadGuardBodySql(), pin) {
			t.Fatalf("the registration v2 head guard does not hold %q", pin)
		}
	}
}

// Pure: contracts merged out of version order still emit their queries in
// version order, the order of their row columns, and the merged list itself
// is left as it was.
func TestMigrationCurrentSuffixContractsEmitInVersionOrder(t *testing.T) {
	merged := []snMainnetMigrationContract{
		migrationCurrentSuffix(902, "later", "(902)"),
		migrationCurrentSuffix(900, "earlier", "(900)"),
		migrationCurrentSuffix(901, "middle", "(901)"),
	}
	ordered := migrationCurrentSuffixContractsInVersionOrder(merged)
	for index, want := range []int{900, 901, 902} {
		if contract := ordered[index]; contract.artifact.requiredVersion != want || contract.artifact.rowColumn != want-589 || contract.query != fmt.Sprintf("(%d)", want) {
			t.Fatalf("position %d holds %+v, want version %d", index, contract.artifact, want)
		}
	}
	if merged[0].artifact.requiredVersion != 902 {
		t.Fatal("ordering rewrote the merged list")
	}
	// Check the actual registered prefix and the pending contracts from
	// their own registrations. A missing registration must remain visible.
	contracts := migrationCurrentSuffixContracts()
	registered := server.RegisteredMigrationCount()
	linked := migrationCurrentSuffixContractsInVersionOrder(slices.Concat(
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
		migrationGroupSchemaContracts(),
	))
	linked = slices.DeleteFunc(linked, func(contract snMainnetMigrationContract) bool {
		return contract.artifact.requiredVersion <= registered
	})
	if err := migrationSuffixOrderError(contracts, linked, registered, server.MigrationCount()); err != nil {
		t.Fatal(err)
	}
	artifacts := migrationCurrentSuffixArtifacts()
	if len(artifacts) != len(contracts) {
		t.Fatalf("suffix has %d artifacts for %d contracts", len(artifacts), len(contracts))
	}
	var expressions []string
	for index, contract := range contracts {
		if artifacts[index] != contract.artifact {
			t.Fatalf("suffix artifact %d differs from its contract", index)
		}
		for migrationCurrentSuffixFirstVersion+len(expressions) < contract.artifact.requiredVersion {
			expressions = append(expressions, "true")
		}
		expressions = append(expressions, contract.query)
	}
	if migrationCurrentSuffixArtifactQueries() != strings.Join(expressions, ",\n") {
		t.Fatal("the emitted SQL changed a contract expression or a placeholder column")
	}
}

// DB-backed: under the owner rule this runs only after the branch, with its
// migrations, is merged to main.
//
// A rolled-back fault in each published shape reaches the signal as drift of
// its own migration.
func TestIdentityRetentionSchemaFaultsReachSignal(t *testing.T) {
	indexVersion := server.RetiredChildNetworkClientIndexMigrationVersion()
	// registration v2's contract owns the key history custody from its
	// version on, so a fault at the head is drift of its version
	historyVersion := server.ClientKeyRegistrationV2MigrationVersion()
	faults := []struct {
		name    string
		version int
		sql     string
	}{
		{"retired child index dropped", indexVersion, `DROP INDEX network_client_retired_child_deactivate_time`},
		{"retired child index covers every client", indexVersion, `DROP INDEX network_client_retired_child_deactivate_time;
			CREATE INDEX network_client_retired_child_deactivate_time ON network_client (deactivate_time, client_id)`},
		{"history truncate guard dropped", historyVersion, `DROP TRIGGER st_client_key_history_truncate_guard ON st_client_key_history`},
		{"history guard refuses retention again", historyVersion, `CREATE OR REPLACE FUNCTION st_client_key_history_immutable_guard() RETURNS trigger
			LANGUAGE plpgsql AS 'BEGIN RAISE EXCEPTION ''signed client-key history is immutable''; END'`},
		{"client delete records no gone time", historyVersion, `CREATE OR REPLACE FUNCTION st_client_key_retire_deleted_client() RETURNS trigger
			LANGUAGE plpgsql AS 'BEGIN UPDATE st_client_key_head SET retired = true WHERE client_id = OLD.client_id; RETURN OLD; END'`},
		{"gone time made optional", historyVersion, `ALTER TABLE st_client_key_gone ALTER COLUMN gone_time DROP NOT NULL`},
		{"gone time lookup dropped", historyVersion, `DROP INDEX st_client_key_gone_gone_time`},
		{"unique registration hash constraint rebuilt", server.ClientKeyHistoryRegistrationHashUniqueDropMigrationVersion(),
			`ALTER TABLE st_client_key_history ADD CONSTRAINT st_client_key_history_registration_hash_key UNIQUE (registration_hash)`},
		{"unique registration hash index rebuilt", server.ClientKeyHistoryRegistrationHashUniqueDropMigrationVersion(),
			`CREATE UNIQUE INDEX st_client_key_history_registration_hash_key ON st_client_key_history (registration_hash)`},
	}
	var observed []snMainnetMigrationAlertObservation
	snMainnetMigrationTestEnv().Run(t, func(t testing.TB) {
		if _, drift := migrationPingDatabaseCheck(t, t.Context()); drift != "" {
			t.Fatalf("healthy identity retention reports drift: %s", drift)
		}
		for _, fault := range faults {
			snMainnetMigrationFaultTx(t, func(ctx context.Context, tx server.PgTx) {
				if _, err := tx.Exec(ctx, fault.sql); err != nil {
					t.Fatalf("apply %s: %v", fault.name, err)
				}
				alerts, err := NewMigrationsSignal().Run(ctx, syntheticSettings(&snMainnetMigrationTxSource{tx: tx}))
				if err != nil {
					t.Fatalf("inspect %s: %v", fault.name, err)
				}
				artifact := migrationCurrentSuffixTestContract(t, fault.version).artifact
				observed = append(observed, snMainnetMigrationAlertObservation{
					alerts: alerts, want: fmt.Sprintf("%s@v%d", artifact.name, fault.version),
				})
			})
		}
	})
	if len(observed) != len(faults) {
		t.Fatalf("observed %d schema faults, want %d", len(observed), len(faults))
	}
	for index, observation := range observed {
		if alert := requireAlertClass(t, observation.alerts, "migration-schema-drift"); !strings.Contains(alert.Markdown(), observation.want) {
			t.Fatalf("%s lost its owning migration: %s", faults[index].name, alert.Markdown())
		}
	}
}
