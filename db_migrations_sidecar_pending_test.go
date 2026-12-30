//go:build sidecar_pending

package server

import (
	"context"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The pending groups under the sidecar_pending build tag (§19.7, D-OPS-6).

// Each pending group by name, in §19.7's order: the order the slice's tail holds
// them in, and the order Gn-outs promote them in.
func sidecarPendingGroups() []struct {
	name     string
	markerId string
	group    []any
} {
	return []struct {
		name     string
		markerId string
		group    []any
	}{
		{name: "MG0", markerId: sidecarMg0MigrationId, group: sidecarMg0Migrations()},
		{name: "MG1", markerId: sidecarMg1MigrationId, group: sidecarMg1Migrations()},
		{name: "MG2", markerId: sidecarMg2MigrationId, group: sidecarMg2Migrations()},
		{name: "MG5", markerId: sidecarMg5MigrationId, group: sidecarMg5Migrations()},
		{name: "MG6", markerId: sidecarMg6MigrationId, group: sidecarMg6Migrations()},
		{name: "MG7", markerId: sidecarMg7MigrationId, group: sidecarMg7Migrations()},
		{name: "MG8", markerId: sidecarMg8MigrationId, group: sidecarMg8Migrations()},
		{name: "MG9", markerId: sidecarMg9MigrationId, group: sidecarMg9Migrations()},
		{name: "MG-C1", markerId: sidecarMgC1MigrationId, group: sidecarMgC1Migrations()},
		{name: "MG-C2", markerId: sidecarMgC2MigrationId, group: sidecarMgC2Migrations()},
		{name: "MG-C3", markerId: sidecarMgC3MigrationId, group: sidecarMgC3Migrations()},
	}
}

// The pending groups and append-only follow-ups end the slice in order. Each
// group marker reports the version it occupies immediately after its group.
func TestSidecarGroupsEndTheMigrations(t *testing.T) {
	pending := sidecarPendingMigrations()
	head := sidecarGroupsBase()
	offset := 0
	for _, group := range sidecarPendingGroups() {
		if len(group.group) == 0 {
			t.Fatalf("%s is empty, with no marker", group.name)
		}
		marker, ok := group.group[len(group.group)-1].(*CodeMigration)
		if !ok || marker.id != group.markerId {
			t.Fatalf("%s does not end with its marker %s", group.name, group.markerId)
		}
		for index, migration := range group.group {
			identity, err := migrationIdentity(migration)
			if err != nil {
				t.Fatal(err)
			}
			linked, err := MigrationIdentity(head + offset + index)
			if err != nil {
				t.Fatal(err)
			}
			if linked != identity {
				t.Fatalf("migration %d is not %s's entry %d", head+offset+index, group.name, index)
			}
		}
		offset += len(group.group)
		if got := CodeMigrationVersion(group.markerId); got != head+offset {
			t.Fatalf("%s's marker is at version %d, not %d", group.name, got, head+offset)
		}
	}
	for _, migration := range slices.Concat(
		sidecarComputeProjectionRecoveryMigrations(),
		sidecarAbuseFlaggerAttributionMigrations(),
		sidecarComputeRollupMigrations(),
		sidecarMg5MailDnsMigrations(),
	) {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the pending follow-up: %v", head+offset, err)
		}
		offset += 1
	}
	// MG-F1 after the follow-ups, ending with its marker
	feedback := sidecarMgF1Migrations()
	if marker, ok := feedback[len(feedback)-1].(*CodeMigration); !ok || marker.id != sidecarMgF1MigrationId {
		t.Fatalf("MG-F1 does not end with its marker %s", sidecarMgF1MigrationId)
	}
	for index, migration := range feedback {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset + index)
		if err != nil || linked != identity {
			t.Fatalf("migration %d is not MG-F1's entry %d: %v", head+offset+index, index, err)
		}
	}
	offset += len(feedback)
	if got := CodeMigrationVersion(sidecarMgF1MigrationId); got != head+offset {
		t.Fatalf("MG-F1's marker is at version %d, not %d", got, head+offset)
	}
	for _, migration := range sidecarFeedbackTriageMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the feedback triage follow-up: %v", head+offset, err)
		}
		offset++
	}
	if got := CodeMigrationVersion(sidecarFeedbackTriageMigrationId); got != head+offset {
		t.Fatalf("feedback triage marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarMailPolicyMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the mail policy follow-up: %v", head+offset, err)
		}
		offset++
	}
	if got := SidecarMailPolicyMigrationVersion(); got != head+offset {
		t.Fatalf("mail policy marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarMailObservationMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the mail observation follow-up: %v", head+offset, err)
		}
		offset++
	}
	if got := SidecarMailObservationMigrationVersion(); got != head+offset {
		t.Fatalf("mail observation marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarWalletDoubleKeyMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the wallet double key follow-up: %v", head+offset, err)
		}
		offset++
	}
	if got := CodeMigrationVersion(sidecarWalletDoubleKeyMigrationId); got != head+offset {
		t.Fatalf("wallet double key marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarInviteScimUserMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the invite SCIM user follow-up: %v", head+offset, err)
		}
		offset++
	}
	if got := CodeMigrationVersion(sidecarInviteScimUserMigrationId); got != head+offset {
		t.Fatalf("invite SCIM user marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarTeamChargesMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the team charges follow-up: %v", head+offset, err)
		}
		offset++
	}
	if got := SidecarTeamChargesMigrationVersion(); got != head+offset {
		t.Fatalf("team charges marker at %d, want %d", got, head+offset)
	}
	inquiry := servicesInquiryMigrations()
	for _, migration := range inquiry {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the services inquiry group: %v", head+offset, err)
		}
		offset++
	}
	if marker, ok := inquiry[len(inquiry)-1].(*CodeMigration); !ok || marker.id != servicesInquiryMigrationId {
		t.Fatalf("the services inquiry group does not end with its marker %s", servicesInquiryMigrationId)
	}
	if got := CodeMigrationVersion(servicesInquiryMigrationId); got != head+offset {
		t.Fatalf("services inquiry marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarMemberSuspensionMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the member suspension group: %v", head+offset, err)
		}
		offset++
	}
	if got := SidecarMemberSuspensionMigrationVersion(); got != head+offset {
		t.Fatalf("member suspension marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarPlanEndMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the plan end group: %v", head+offset, err)
		}
		offset++
	}
	if got := SidecarPlanEndMigrationVersion(); got != head+offset {
		t.Fatalf("plan end marker at %d, want %d", got, head+offset)
	}
	for _, migration := range sidecarPlanEndNoticeMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the plan end notice group: %v", head+offset, err)
		}
		offset++
	}
	if got := SidecarPlanEndNoticeMigrationVersion(); got != head+offset {
		t.Fatalf("plan end notice marker at %d, want %d", got, head+offset)
	}
	for _, migration := range networkNamesMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the network names group: %v", head+offset, err)
		}
		offset++
	}
	if got := NetworkNamesMigrationVersion(); got != head+offset {
		t.Fatalf("network names marker at %d, want %d", got, head+offset)
	}
	for _, migration := range missingCommandMigrations() {
		identity, err := migrationIdentity(migration)
		if err != nil {
			t.Fatal(err)
		}
		linked, err := MigrationIdentity(head + offset)
		if err != nil || linked != identity {
			t.Fatalf("migration %d does not match the missing commands group: %v", head+offset, err)
		}
		offset++
	}
	if got := MissingCommandMigrationVersion(); got != head+offset {
		t.Fatalf("missing commands marker at %d, want %d", got, head+offset)
	}
	// once a group is registered, the release's later migrations may follow it
	if len(migrations) < head+offset || (sidecarRegisteredBase == 0 && offset != len(pending)) {
		t.Fatalf("the groups hold %d migrations after version %d of %d and the pending tail %d", offset, head, len(migrations), len(pending))
	}
	for _, linked := range []func() bool{
		SidecarMg0Linked, SidecarMg1Linked, SidecarMg2Linked, SidecarMg5Linked,
		SidecarMg6Linked, SidecarMg7Linked, SidecarMg8Linked, SidecarMg9Linked,
		SidecarMgC1Linked, SidecarMgC2Linked, SidecarMgC3Linked,
		SidecarAbuseFlaggerAttributionLinked,
		SidecarMailDnsLinked, SidecarMailPolicyLinked, SidecarMailObservationLinked,
		SidecarMgF1Linked, SidecarWalletDoubleKeyLinked, SidecarInviteScimUserLinked,
		SidecarTeamChargesLinked, ServicesInquiryLinked, SidecarMemberSuspensionLinked, SidecarPlanEndLinked,
		SidecarPlanEndNoticeLinked,
		NetworkNamesLinked, MissingCommandLinked,
	} {
		if !linked() {
			t.Fatal("a build with the tag does not report every group linked")
		}
	}
	// the initializer's alias sees the groups, which an init-time append would escape
	if len(migrationCatalogMigrations) != len(migrations) {
		t.Fatalf("the catalog sees %d migrations of %d", len(migrationCatalogMigrations), len(migrations))
	}
}

// Every group passes the static check (sidecarGroupFindings): no drop, rename or
// truncation, no SET NOT NULL, an existing table indexed only online, and a
// registered function replaced only to widen it.
func TestSidecarGroupsAreAdditive(t *testing.T) {
	for _, group := range sidecarPendingGroups() {
		for _, finding := range sidecarGroupFindings(group.name, group.group) {
			t.Error(finding)
		}
	}
	for _, finding := range sidecarGroupFindings("compute projection recovery", sidecarComputeProjectionRecoveryMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("mail records", sidecarMg5MailDnsMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("abuse flagger attribution", sidecarAbuseFlaggerAttributionMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("compute rollup", sidecarComputeRollupMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("feedback triage", sidecarFeedbackTriageMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("mail policy", sidecarMailPolicyMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("mail observation", sidecarMailObservationMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("wallet double key", sidecarWalletDoubleKeyMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("invite SCIM user", sidecarInviteScimUserMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("team charges", sidecarTeamChargesMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("MG-F1", sidecarMgF1Migrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("services inquiry", servicesInquiryMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("member suspension", sidecarMemberSuspensionMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("plan end", sidecarPlanEndMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("plan end notice", sidecarPlanEndNoticeMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("network names", networkNamesMigrations()) {
		t.Error(finding)
	}
	for _, finding := range sidecarGroupFindings("missing commands", missingCommandMigrations()) {
		t.Error(finding)
	}
}

func TestAbuseFlaggerAttributionMigrationPreservesLegacyActions(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := t.Context()
		previous := CodeMigrationVersion(sidecarAbuseFlaggerAttributionMigrationId) - len(sidecarAbuseFlaggerAttributionMigrations())
		ApplyDbMigrationsUpTo(ctx, previous)
		insertLegacy := func() Id {
			actionId := NewId()
			MaintenanceDb(ctx, func(conn PgConn) {
				RaisePgResult(conn.Exec(ctx, `
					INSERT INTO abuse_action (action_id, case_id, category, kind, target, by_machine, review_state, create_time)
					VALUES ($1, $2, 'phishing', 'host_kill', 'page.fixture.example', true, 'pending', now())
				`, actionId, NewId()))
			}, OptReadWrite())
			return actionId
		}
		before := insertLegacy()
		ApplyDbMigrations(ctx)
		if got := DbVersion(ctx); got != MigrationCount() {
			t.Fatalf("migration version = %d, want %d", got, MigrationCount())
		}
		after := insertLegacy()
		MaintenanceDb(ctx, func(conn PgConn) {
			var count int
			Raise(conn.QueryRow(ctx, `
				SELECT COUNT(*) FROM abuse_action
				WHERE action_id = ANY($1::uuid[]) AND kind = 'host_kill' AND flagger_id IS NULL
			`, []Id{before, after}).Scan(&count))
			if count != 2 {
				t.Errorf("old writers before and after migration left %d legacy host kills, want 2", count)
			}
		})
	})
}

// Migrate a database with operations already written by the preceding release. Legacy writes after the upgrade
// leave the acknowledgement unset, and an old state-based reader still sees the same terminal operation states.
func TestComputeProjectionRecoveryMigrationPreservesLegacyOperations(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		previous := CodeMigrationVersion(sidecarMgC3MigrationId)
		ApplyDbMigrationsUpTo(ctx, previous)
		if got := DbVersion(ctx); got != previous {
			t.Fatalf("legacy migration version = %d, want %d", got, previous)
		}
		networkId := NewId()
		insertLegacy := func(state int16) Id {
			opKey := NewId()
			MaintenanceDb(ctx, func(conn PgConn) {
				RaisePgResult(conn.Exec(ctx, `
					INSERT INTO compute_op (op_key, network_id, shard, state, kind, subject_ref, sidecar_id, provider,
						hold_nano_usd, reserve_nano_usd, start_time)
					VALUES ($1, $2, 0, $3, 6, $4, $5, 8, 0, 0, now())
				`, opKey, networkId, state, NewId(), NewId()))
			}, OptReadWrite())
			return opKey
		}
		applied := insertLegacy(3)
		voided := insertLegacy(4)
		ApplyDbMigrations(ctx)
		if got := DbVersion(ctx); got != MigrationCount() {
			t.Fatalf("recovery migration version = %d, want %d", got, MigrationCount())
		}
		legacyAfter := insertLegacy(4)
		MaintenanceDb(ctx, func(conn PgConn) {
			var indexed bool
			Raise(conn.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM pg_index
					WHERE indrelid = 'compute_op'::regclass AND indexrelid = to_regclass('compute_op_network_state')
						AND indisvalid AND indisready
						AND pg_get_indexdef(indexrelid, 1, true) = 'network_id'
						AND pg_get_indexdef(indexrelid, 2, true) = 'state'
				)
			`).Scan(&indexed))
			if !indexed {
				t.Error("the rollup cannot look up an account's open and settled operations by network and state")
			}
			for _, opKey := range []Id{applied, voided, legacyAfter} {
				var pending bool
				Raise(conn.QueryRow(ctx, `SELECT projection_dropped IS NULL FROM compute_op WHERE op_key = $1`, opKey).Scan(&pending))
				if !pending {
					t.Errorf("legacy operation %s lacks pending projection recovery", opKey)
				}
			}
			RaisePgResult(conn.Exec(ctx, `UPDATE compute_op SET projection_dropped = true WHERE network_id = $1`, networkId))
			var appliedCount, voidCount int
			Raise(conn.QueryRow(ctx, `
				SELECT count(*) FILTER (WHERE state = 3), count(*) FILTER (WHERE state = 4)
				FROM compute_op WHERE network_id = $1
			`, networkId).Scan(&appliedCount, &voidCount))
			if appliedCount != 1 || voidCount != 2 {
				t.Errorf("legacy reader found %d applied and %d void operations", appliedCount, voidCount)
			}
		}, OptReadWrite())
	})
}

// A database that applies every pending group reaches the binary's head, with
// each group's marker recorded and each table the groups create in place
// (FS-54's tagged case).
func TestSidecarGroupsApplyOnAPrivateDatabase(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		if got := DbVersion(ctx); got != MigrationCount() {
			t.Fatalf("version = %d of %d", got, MigrationCount())
		}
		tables := []string{}
		for _, group := range sidecarPendingGroups() {
			for _, migration := range group.group {
				if value, ok := migration.(*SqlMigration); ok {
					for _, match := range sidecarGroupCreateTablePattern.FindAllStringSubmatch(value.sql, -1) {
						tables = append(tables, strings.ToLower(match[1]))
					}
				}
			}
		}
		MaintenanceDb(ctx, func(conn PgConn) {
			for _, table := range tables {
				var found *string
				Raise(conn.QueryRow(ctx, `SELECT to_regclass($1)::text`, table).Scan(&found))
				if found == nil {
					t.Errorf("%s is not in the migrated database", table)
				}
			}
		})
	})
}

// Readiness needs the head, MG0 included, so a binary that links it is unready
// on a database that lacks its tables (§19.4, §19.7's code row).
func TestSidecarMg0IsInTheBinarysRequiredHead(t *testing.T) {
	if got := MinimumRuntimeMigrationVersion(); got != MigrationCount() {
		t.Fatalf("the binary requires head %d of %d", got, MigrationCount())
	}
}

// CODESTYLE's migration rules: the group may add tables, columns and indexes. It
// may not touch what the running release reads or writes, but for the
// competition's source guards, which it widens (sidecarGroupFindings holds that
// entry to a widening, and the tests of competitionSidecarSourceMigration to its
// text and behavior).
func TestSidecarMg0IsAdditive(t *testing.T) {
	statement := regexp.MustCompile(`(?is)^\s*(CREATE TABLE network_client_owner\b|SET LOCAL lock_timeout = '2s';\s+ALTER TABLE \w+\s+ADD COLUMN\b|CREATE INDEX (CONCURRENTLY )?auth_code_api_key_id\b)`)
	refused := regexp.MustCompile(`(?i)\b(DROP COLUMN|DROP TABLE|ALTER COLUMN|RENAME|SET NOT NULL|NOT VALID|TRUNCATE|UPDATE|DELETE|transaction_timeout)\b`)
	required := regexp.MustCompile(`(?i)ADD COLUMN \w+ [\w ]*NOT NULL`)
	widened := 0
	for index, migration := range sidecarMg0Migrations() {
		sqls := []string{}
		switch value := migration.(type) {
		case *SqlMigration:
			if value.sql == competitionSidecarSourceMigration() {
				widened++
				continue
			}
			sqls = append(sqls, value.sql)
		case *OnlineSqlMigration:
			// the restart step drops only what an interrupted build of this index left
			if value.recoverySql != "DROP INDEX CONCURRENTLY IF EXISTS auth_code_api_key_id" {
				t.Fatalf("entry %d recovers with %q", index, value.recoverySql)
			}
			if !strings.Contains(value.sql, "CONCURRENTLY") {
				t.Fatalf("entry %d locks an existing table: %q", index, value.sql)
			}
			sqls = append(sqls, value.sql, value.auditSql)
		case *CodeMigration:
			if value.id != sidecarMg0MigrationId {
				t.Fatalf("entry %d runs code %s", index, value.id)
			}
		default:
			t.Fatalf("entry %d is a %T", index, migration)
		}
		for _, sql := range sqls {
			if !statement.MatchString(sql) {
				t.Errorf("entry %d is not an addition: %s", index, sql)
			}
			if refused.MatchString(sql) || required.MatchString(sql) {
				t.Errorf("entry %d changes what the running release uses: %s", index, sql)
			}
		}
	}
	if widened != 1 {
		t.Fatalf("MG0 holds the competition's permissive step %d times", widened)
	}
	if findings := sidecarGroupFindings("MG0", sidecarMg0Migrations()); len(findings) != 0 {
		t.Fatalf("MG0 is refused: %q", findings)
	}
}

// What the running release does to the two tables MG0 alters, in its own shapes.
// A release from before MG0 names no new column, so each must work on either side
// of the group: this is the release that runs while MG0 applies, and the one a
// rollback restarts on the migrated schema (FS-55).
func requireRunningReleaseShapes(t testing.TB, ctx context.Context) {
	t.Helper()
	networkId := NewId()
	authCodeId := NewId()
	apiKeyId := NewId()
	now := NowUtc()
	MaintenanceTx(ctx, func(tx PgTx) {
		RaisePgResult(tx.Exec(ctx, `
			INSERT INTO auth_code (
				auth_code_id, network_id, user_id, auth_code, create_time, end_time,
				uses, remaining_uses, principal, origin_session_id
			) VALUES ($1, $2, $3, $4, $5, $6, 1, 1, '', NULL)
		`, authCodeId, networkId, NewId(), authCodeId.String(), now, now.Add(time.Minute)))
		var remaining int
		Raise(tx.QueryRow(ctx, `
			SELECT remaining_uses FROM auth_code WHERE auth_code = $1 AND network_id = $2 AND active FOR UPDATE
		`, authCodeId.String(), networkId).Scan(&remaining))
		RaisePgResult(tx.Exec(ctx, `DELETE FROM auth_code WHERE auth_code_id = $1`, authCodeId))

		RaisePgResult(tx.Exec(ctx, `
			INSERT INTO account_api_key (api_key_id, network_id, api_key, name) VALUES ($1, $2, $3, $4)
		`, apiKeyId, networkId, apiKeyId.String(), "shape"))
		var name string
		var createTime time.Time
		Raise(tx.QueryRow(ctx, `
			SELECT name, create_time FROM account_api_key WHERE api_key_id = $1 AND network_id = $2
		`, apiKeyId, networkId).Scan(&name, &createTime))
		RaisePgResult(tx.Exec(ctx, `DELETE FROM account_api_key WHERE api_key_id = $1 AND network_id = $2`, apiKeyId, networkId))
	})
}

// The release that is running when MG0 applies keeps working, before and after,
// and nothing of the group is required of a row that release writes.
func TestSidecarMg0RunsBesideTheRunningRelease(t *testing.T) {
	(&TestEnv{ApplyDbMigrations: false, RerunCount: 0}).Run(t, func(t testing.TB) {
		ctx := context.Background()
		running := sidecarGroupsBase()
		ApplyDbMigrationsUpTo(ctx, running)
		requireRunningReleaseShapes(t, ctx)

		var ownerTable *string
		MaintenanceDb(ctx, func(conn PgConn) {
			Raise(conn.QueryRow(ctx, `SELECT to_regclass('network_client_owner')::text`).Scan(&ownerTable))
		})
		if ownerTable != nil {
			t.Fatal("the running release's schema already holds MG0")
		}

		ApplyDbMigrations(ctx)
		if got := DbVersion(ctx); got != MigrationCount() {
			t.Fatalf("version = %d of %d", got, MigrationCount())
		}
		requireRunningReleaseShapes(t, ctx)

		columns := map[string]string{}
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT table_name || '.' || column_name, is_nullable
				FROM information_schema.columns
				WHERE
					(table_name = 'account_api_key' AND column_name IN ('scopes', 'expire_time', 'creator_user_id')) OR
					(table_name = 'auth_code' AND column_name IN ('api_key_id', 'limited', 'team_sso'))
			`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var column string
					var nullable string
					Raise(result.Scan(&column, &nullable))
					columns[column] = nullable
				}
			})
		})
		want := []string{"account_api_key.creator_user_id", "account_api_key.expire_time", "account_api_key.scopes", "auth_code.api_key_id", "auth_code.limited", "auth_code.team_sso"}
		got := []string{}
		for column, nullable := range columns {
			got = append(got, column)
			if nullable != "YES" {
				t.Errorf("%s is NOT NULL", column)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("columns = %v, want %v", got, want)
		}
	})
}

// §7.7's owner columns, with a client id and the marks that default to none.
func TestNetworkClientOwnerColumns(t *testing.T) {
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		columns := []string{}
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT column_name
				FROM information_schema.columns
				WHERE table_name = 'network_client_owner'
				ORDER BY ordinal_position
			`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var column string
					Raise(result.Scan(&column))
					columns = append(columns, column)
				}
			})
		})
		want := []string{
			"client_id", "owner_user_id", "member_id", "sponsor_user_id", "auth_key_id",
			"tagged", "ephemeral", "admin_refused", "strict_exp", "acl_enforcing", "declares_no_egress",
			// MG1's (plan-TEAM-enroll-client-key) and MG8's (owner decision 197), each added nullable
			"client_public_key", "forward_only",
		}
		if !slices.Equal(columns, want) {
			t.Fatalf("columns = %v, want %v", columns, want)
		}

		clientId := NewId()
		MaintenanceTx(ctx, func(tx PgTx) {
			RaisePgResult(tx.Exec(ctx, `INSERT INTO network_client_owner (client_id) VALUES ($1)`, clientId))
			var adminRefused, strictExp bool
			Raise(tx.QueryRow(ctx, `SELECT admin_refused, strict_exp FROM network_client_owner WHERE client_id = $1`, clientId).Scan(&adminRefused, &strictExp))
			if adminRefused || strictExp {
				t.Fatalf("a bare owner row is marked: %t %t", adminRefused, strictExp)
			}
			// MG8's mark is nullable, and a row minted without it reads as unmarked
			var forwardOnly *bool
			Raise(tx.QueryRow(ctx, `SELECT forward_only FROM network_client_owner WHERE client_id = $1`, clientId).Scan(&forwardOnly))
			if forwardOnly != nil {
				t.Fatalf("a bare owner row carries forward_only = %t", *forwardOnly)
			}
		})
	})
}

// CODESTYLE's migration rules for MG8's §7 part (TEAM-M2-20; owner decision 197): one nullable column on MG0's
// owner row, its lock bounded, ahead of §18's part as §19.7's MG8 line orders them.
func TestSidecarMg8TeamPartIsAdditive(t *testing.T) {
	nullableColumn := regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '\d+s';\s*ALTER TABLE network_client_owner ADD COLUMN forward_only bool NULL\s*$`)
	part := sidecarMg8TeamMigrations()
	if len(part) != 1 {
		t.Fatalf("MG8's §7 part holds %d entries", len(part))
	}
	value, ok := part[0].(*SqlMigration)
	if !ok || !nullableColumn.MatchString(value.sql) {
		t.Fatalf("MG8's §7 part is not forward_only's nullable column: %v", part[0])
	}
	group := sidecarMg8Migrations()
	if first, ok := group[0].(*SqlMigration); !ok || first.sql != value.sql {
		t.Fatalf("MG8 does not open with its §7 part")
	}
	// never MG0: the group P0 promotes first carries no forward_only
	for index, migration := range sidecarMg0Migrations() {
		if sqlMigration, ok := migration.(*SqlMigration); ok && strings.Contains(sqlMigration.sql, "forward_only") {
			t.Errorf("MG0's entry %d names forward_only", index)
		}
	}
}

// CODESTYLE's migration rules for MG1's §7 part: new tables and their indexes,
// and nullable columns on MG0's owner row, each lock bounded
// (plan-TEAM-enroll-client-key's client_public_key).
func TestSidecarMg1TeamPartIsAdditive(t *testing.T) {
	statement := regexp.MustCompile(`(?is)^\s*(CREATE TABLE (network_auth_key|network_admin_event|admin_token_use)\b|CREATE INDEX (network_auth_key|network_admin_event|admin_token_use)_\w+ ON (network_auth_key|network_admin_event|admin_token_use)\b)`)
	nullableColumn := regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '\d+s';\s*ALTER TABLE network_client_owner ADD COLUMN \w+ \w+ NULL\s*$`)
	refused := regexp.MustCompile(`(?i)\b(DROP|ALTER|RENAME|NOT VALID|TRUNCATE|UPDATE|DELETE|transaction_timeout)\b`)
	for index, migration := range sidecarMg1TeamMigrations() {
		switch value := migration.(type) {
		case *SqlMigration:
			if nullableColumn.MatchString(value.sql) {
				continue
			}
			if !statement.MatchString(value.sql) {
				t.Errorf("entry %d is not an addition: %s", index, value.sql)
			}
			if refused.MatchString(value.sql) {
				t.Errorf("entry %d changes what the running release uses: %s", index, value.sql)
			}
		default:
			t.Fatalf("entry %d is a %T", index, migration)
		}
	}
}

// CODESTYLE's migration rules for MG1's §5 part: new tables and their indexes
// only.
func TestSidecarMg1CorePartIsAdditive(t *testing.T) {
	statement := regexp.MustCompile(`(?is)^\s*(CREATE TABLE (sidecar_identity|sidecar_identity_binding)\b|CREATE (UNIQUE )?INDEX (sidecar_identity|sidecar_identity_binding)_\w+ ON (sidecar_identity|sidecar_identity_binding)\b)`)
	refused := regexp.MustCompile(`(?i)\b(DROP|ALTER|RENAME|NOT VALID|TRUNCATE|UPDATE|DELETE|REFERENCES|transaction_timeout)\b`)
	migrations := sidecarMg1CoreMigrations()
	if len(migrations) == 0 {
		t.Fatal("MG1's §5 part is empty")
	}
	for index, migration := range migrations {
		switch value := migration.(type) {
		case *SqlMigration:
			if !statement.MatchString(value.sql) {
				t.Errorf("entry %d is not an addition: %s", index, value.sql)
			}
			if refused.MatchString(value.sql) {
				t.Errorf("entry %d changes what the running release uses, or ties a row to the reaper: %s", index, value.sql)
			}
		default:
			t.Fatalf("entry %d is a %T", index, migration)
		}
	}
}

// The metadata row each column of MG1's tables shows under (§2.8, I-18), with
// words of that row's sees that name it. The full guard is TEST-M1-03's; this
// keeps MG1's own columns from growing without a row in the meantime.
var sidecarMg1ColumnRows = map[string][2]string{
	"network_auth_key.auth_key_id":     {"api-11", "auth keys"},
	"network_auth_key.network_id":      {"api-11", "auth keys"},
	"network_auth_key.secret_sha256":   {"api-11", "hashed secret"},
	"network_auth_key.creator_user_id": {"api-11", "creator"},
	"network_auth_key.tag_ids":         {"api-11", "tags"},
	"network_auth_key.create_time":     {"api-11", "auth keys"},
	"network_auth_key.expire_time":     {"api-11", "expiry"},
	"network_auth_key.max_uses":        {"api-11", "uses"},
	"network_auth_key.use_count":       {"api-11", "uses"},
	"network_auth_key.ephemeral":       {"api-11", "ephemeral"},
	"network_auth_key.pre_approved":    {"api-11", "pre-approved"},
	"network_auth_key.sealed_name":     {"api-11", "sealed name"},

	"network_admin_event.network_id":   {"api-8", "admin events"},
	"network_admin_event.seq":          {"api-8", "per-network seq"},
	"network_admin_event.event_time":   {"api-8", "admin events"},
	"network_admin_event.actor_kind":   {"api-8", "actor"},
	"network_admin_event.actor_id":     {"api-8", "actor"},
	"network_admin_event.action":       {"api-8", "action"},
	"network_admin_event.target_kind":  {"api-8", "target"},
	"network_admin_event.target_id":    {"api-8", "target"},
	"network_admin_event.result":       {"api-8", "result"},
	"network_admin_event.request_id":   {"api-8", "request id"},
	"network_admin_event.prev_sha256":  {"api-8", "hash chain"},
	"network_admin_event.chain_sha256": {"api-8", "hash chain"},

	"sidecar_identity.sidecar_id":          {"api-5", "sidecar_id"},
	"sidecar_identity.network_id":          {"api-5", "network_id"},
	"sidecar_identity.identity_public_key": {"api-5", "identity public key"},
	"sidecar_identity.identity_alg":        {"api-5", "algorithm"},
	"sidecar_identity.status":              {"api-5", "status"},
	"sidecar_identity.create_time":         {"api-5", "create and revoke times"},
	"sidecar_identity.revoke_time":         {"api-5", "create and revoke times"},
	"sidecar_identity.storage_holder_n":    {"api-5", "which device that is and which ones had it before, in turn"},
	"sidecar_identity.storage_enclave_id":  {"api-5", "the tag of its enclave where it is one's start"},

	"sidecar_identity_binding.sidecar_id":        {"api-5", "append-only bindings"},
	"sidecar_identity_binding.generation":        {"api-5", "generation"},
	"sidecar_identity_binding.client_id":         {"api-5", "client_id"},
	"sidecar_identity_binding.client_public_key": {"api-5", "client public key"},
	"sidecar_identity_binding.signatures":        {"api-5", "dual signatures"},
	"sidecar_identity_binding.create_time":       {"api-5", "time"},
	"sidecar_identity_binding.device_client_id":  {"api-5", "its app's own client"},
	"sidecar_identity_binding.session_id":        {"api-5", "the session of the sign-in it lives on"},
}

// Each MG1 column maps to a row of §2.8's list whose store names its table and
// whose sees says the mapped words, and each mapped column exists.
func TestSidecarMg1ColumnsMapToMetadataRows(t *testing.T) {
	listPath := "../sidecar/metadata_list.yml"
	listBytes, err := os.ReadFile(listPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("no sidecar checkout beside the server (%s)", listPath)
	}
	if err != nil {
		t.Fatal(err)
	}
	// a row is its id line and the indented lines under it
	rowText := func(rowId string) string {
		lines := strings.Split(string(listBytes), "\n")
		for i, line := range lines {
			if line != rowId+":" {
				continue
			}
			row := []string{}
			for _, next := range lines[i+1:] {
				if !strings.HasPrefix(next, "  ") {
					break
				}
				row = append(row, next)
			}
			return strings.Join(row, "\n")
		}
		return ""
	}

	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		columns := map[string]bool{}
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT table_name || '.' || column_name
				FROM information_schema.columns
				WHERE table_name IN ('network_auth_key', 'network_admin_event', 'sidecar_identity', 'sidecar_identity_binding')
			`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var column string
					Raise(result.Scan(&column))
					columns[column] = true
				}
			})
		})
		for column := range columns {
			mapped, ok := sidecarMg1ColumnRows[column]
			if !ok {
				t.Errorf("%s maps to no row of §2.8's list", column)
				continue
			}
			row := rowText(mapped[0])
			table, _, _ := strings.Cut(column, ".")
			if !strings.Contains(row, table) {
				t.Errorf("%s: row %s does not store %s", column, mapped[0], table)
			}
			if !strings.Contains(row, mapped[1]) {
				t.Errorf("%s: row %s does not say %q", column, mapped[0], mapped[1])
			}
		}
		for column := range sidecarMg1ColumnRows {
			if !columns[column] {
				t.Errorf("%s is mapped but does not exist", column)
			}
		}
	})
}

// CODESTYLE's migration rules for MG2's §8 part: its two new tables and an index
// on one, and network_client's one nullable column, added with its lock wait
// bounded.
func TestSidecarMg2AclPartIsAdditive(t *testing.T) {
	statement := regexp.MustCompile(`(?is)^\s*(CREATE TABLE (network_acl_head|network_acl_ack)\b|CREATE INDEX network_acl_ack_\w+ ON network_acl_ack\b|SET LOCAL lock_timeout = '2s';\s*ALTER TABLE network_client ADD COLUMN acl_subject_client_id uuid NULL\s*$)`)
	refused := regexp.MustCompile(`(?i)\b(DROP|RENAME|NOT VALID|NOT NULL DEFAULT gen|TRUNCATE|UPDATE|DELETE|REFERENCES|transaction_timeout)\b`)
	migrations := sidecarMg2AclMigrations()
	if len(migrations) != 4 {
		t.Fatalf("MG2's §8 part holds %d migrations", len(migrations))
	}
	for index, migration := range migrations {
		switch value := migration.(type) {
		case *SqlMigration:
			if !statement.MatchString(value.sql) {
				t.Errorf("entry %d is not an addition: %s", index, value.sql)
			}
			if refused.MatchString(value.sql) {
				t.Errorf("entry %d changes what the running release uses: %s", index, value.sql)
			}
		default:
			t.Fatalf("entry %d is a %T", index, migration)
		}
	}
}

// CODESTYLE's migration rules for MG2's §20 part's tail (storage-tiers-server; §20.7; owner decision 816): its last
// three entries add network_quota_state's two nullable grace columns, each with its lock wait bounded, and their partial
// index, changing nothing the running release uses.
func TestSidecarMg2QuotaGracePartIsAdditive(t *testing.T) {
	migrations := sidecarMg2QuotaMigrations()
	if len(migrations) < 3 {
		t.Fatalf("MG2's §20 part holds %d migrations", len(migrations))
	}
	want := []*regexp.Regexp{
		regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '2s';\s*ALTER TABLE network_quota_state ADD COLUMN grace_kind varchar\(8\) NULL\s*$`),
		regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '2s';\s*ALTER TABLE network_quota_state ADD COLUMN grace_end_time timestamp NULL\s*$`),
		regexp.MustCompile(`(?is)^\s*CREATE INDEX network_quota_state_grace_end ON network_quota_state \(grace_end_time, network_id\) WHERE grace_end_time IS NOT NULL\s*$`),
	}
	refused := regexp.MustCompile(`(?i)\b(DROP|RENAME|NOT VALID|SET NOT NULL|NULL DEFAULT|DEFAULT|TRUNCATE|UPDATE|DELETE|REFERENCES|transaction_timeout)\b`)
	tail := migrations[len(migrations)-len(want):]
	for index, migration := range tail {
		value, ok := migration.(*SqlMigration)
		if !ok {
			t.Fatalf("entry %d is a %T", index, migration)
		}
		if !want[index].MatchString(value.sql) {
			t.Errorf("entry %d is not the grace's addition: %s", index, value.sql)
		}
		if refused.MatchString(value.sql) {
			t.Errorf("entry %d changes what the running release uses: %s", index, value.sql)
		}
	}
}

// The metadata row each column of MG2's §8 part shows under (§2.8, I-18), with
// words of that row's sees that name it.
var sidecarMg2AclColumnRows = map[string][2]string{
	"network_acl_head.network_id":   {"api-7", "network_acl_head"},
	"network_acl_head.version":      {"api-7", "each network's newest position"},
	"network_acl_head.chain":        {"api-7", "chain digest"},
	"network_acl_head.has_document": {"api-7", "has_document"},

	"network_acl_ack.client_id": {"api-15", "per client"},
	"network_acl_ack.version":   {"api-15", "the projection version it applied"},
	"network_acl_ack.ack_time":  {"api-15", "and when"},

	"network_client.acl_subject_client_id": {"api-4", "acl_subject_client_id"},
}

// A row of §2.8's list: its id line and the indented lines under it, or "".
func sidecarMetadataRowText(listBytes []byte, rowId string) string {
	lines := strings.Split(string(listBytes), "\n")
	for i, line := range lines {
		if line != rowId+":" {
			continue
		}
		row := []string{}
		for _, next := range lines[i+1:] {
			if !strings.HasPrefix(next, "  ") {
				break
			}
			row = append(row, next)
		}
		return strings.Join(row, "\n")
	}
	return ""
}

// Each column MG2's §8 part adds maps to a row of §2.8's list whose store names
// its table, or its column on an existing table, and whose sees says the mapped
// words; each mapped column exists.
func TestSidecarMg2AclColumnsMapToMetadataRows(t *testing.T) {
	listPath := "../sidecar/metadata_list.yml"
	listBytes, err := os.ReadFile(listPath)
	if errors.Is(err, os.ErrNotExist) {
		t.Skipf("no sidecar checkout beside the server (%s)", listPath)
	}
	if err != nil {
		t.Fatal(err)
	}
	DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		columns := map[string]bool{}
		MaintenanceDb(ctx, func(conn PgConn) {
			result, err := conn.Query(ctx, `
				SELECT table_name || '.' || column_name
				FROM information_schema.columns
				WHERE
					table_name IN ('network_acl_head', 'network_acl_ack') OR
					(table_name = 'network_client' AND column_name = 'acl_subject_client_id')
			`)
			WithPgResult(result, err, func() {
				for result.Next() {
					var column string
					Raise(result.Scan(&column))
					columns[column] = true
				}
			})
		})
		for column := range columns {
			mapped, ok := sidecarMg2AclColumnRows[column]
			if !ok {
				t.Errorf("%s maps to no row of §2.8's list", column)
				continue
			}
			row := sidecarMetadataRowText(listBytes, mapped[0])
			table, columnName, _ := strings.Cut(column, ".")
			stored := table
			if table == "network_client" {
				stored = table + "." + columnName
			}
			if !strings.Contains(row, stored) {
				t.Errorf("%s: row %s does not store %s", column, mapped[0], stored)
			}
			if !strings.Contains(row, mapped[1]) {
				t.Errorf("%s: row %s does not say %q", column, mapped[0], mapped[1])
			}
		}
		for column := range sidecarMg2AclColumnRows {
			if !columns[column] {
				t.Errorf("%s is mapped but does not exist", column)
			}
		}
	})
}

// MG5's §13 part gains owner decision 811's three entries after network_tls_custom_challenge's, in §19.7's order:
// network_tls_sign_in, its retention index, and oauth_authorization_code's nullable ur_client_id with its lock wait
// bounded (tls-signin-issuer). Each is an addition that changes nothing the running release uses.
func TestSidecarMg5TlsSignInMigrationsAreAdditive(t *testing.T) {
	migrations := sidecarMg5TlsMigrations()
	sqlOf := func(index int) string {
		value, ok := migrations[index].(*SqlMigration)
		if !ok {
			t.Fatalf("entry %d is a %T", index, migrations[index])
		}
		return value.sql
	}
	first := -1
	for index := range migrations {
		if value, ok := migrations[index].(*SqlMigration); ok && strings.Contains(value.sql, "CREATE TABLE network_tls_sign_in") {
			first = index
		}
	}
	if first < 1 || len(migrations) < first+3 {
		t.Fatalf("network_tls_sign_in is entry %d of %d", first, len(migrations))
	}
	if !strings.Contains(sqlOf(first-1), "CREATE INDEX network_tls_custom_challenge_expire_time") {
		t.Fatalf("network_tls_sign_in does not follow network_tls_custom_challenge's entries: %s", sqlOf(first-1))
	}
	statements := []*regexp.Regexp{
		regexp.MustCompile(`(?is)^\s*CREATE TABLE network_tls_sign_in \(\s*user_id uuid NOT NULL,\s*network_id uuid NOT NULL,\s*origin varchar\(1024\) NOT NULL,\s*ur_client_id uuid NULL,\s*first_time timestamp NOT NULL,\s*last_time timestamp NOT NULL,\s*accept_charge bool NOT NULL DEFAULT false,\s*PRIMARY KEY \(user_id, origin\)\s*\)\s*$`),
		regexp.MustCompile(`(?is)^\s*CREATE INDEX network_tls_sign_in_last_time ON network_tls_sign_in \(last_time\)\s*$`),
		regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '2s';\s*ALTER TABLE oauth_authorization_code ADD COLUMN ur_client_id uuid NULL\s*$`),
	}
	refused := regexp.MustCompile(`(?i)\b(DROP|RENAME|NOT VALID|TRUNCATE|UPDATE|DELETE|REFERENCES|transaction_timeout)\b`)
	for i, statement := range statements {
		sql := sqlOf(first + i)
		if !statement.MatchString(sql) {
			t.Errorf("entry %d is not the addition it should be: %s", first+i, sql)
		}
		if refused.MatchString(sql) {
			t.Errorf("entry %d changes what the running release uses: %s", first+i, sql)
		}
	}
	for _, finding := range sidecarGroupFindings("MG5's §13 part", migrations) {
		t.Error(finding)
	}
}

// CODESTYLE's migration rules for MG2's grace warning part (storage-grace-pass; §19.4's downgrade grace): four nullable
// columns on network_quota_state, each with its lock wait bounded, changing nothing the running release uses.
func TestSidecarMg2GraceWarningPartIsAdditive(t *testing.T) {
	want := []*regexp.Regexp{
		regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '2s';\s*ALTER TABLE network_quota_state ADD COLUMN grace_warned_lead_days integer NULL\s*$`),
		regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '2s';\s*ALTER TABLE network_quota_state ADD COLUMN grace_warned_time timestamp NULL\s*$`),
		regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '2s';\s*ALTER TABLE network_quota_state ADD COLUMN grace_change_time timestamp NULL\s*$`),
		regexp.MustCompile(`(?is)^\s*SET LOCAL lock_timeout = '2s';\s*ALTER TABLE network_quota_state ADD COLUMN grace_reason varchar\(16\) NULL\s*$`),
	}
	migrations := sidecarMg2GraceWarningMigrations()
	if len(migrations) != len(want) {
		t.Fatalf("the part holds %d migrations", len(migrations))
	}
	for index, migration := range migrations {
		value, ok := migration.(*SqlMigration)
		if !ok {
			t.Fatalf("entry %d is a %T", index, migration)
		}
		if !want[index].MatchString(value.sql) {
			t.Errorf("entry %d is not the warning's addition: %s", index, value.sql)
		}
	}
}
