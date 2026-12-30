package server

import (
	"fmt"
	"sync"

	operator "github.com/urnetwork/operator-core"
)

// The sidecar's migration groups (§19.7, D-OPS-6). A group is pending until its
// own milestone's Gn-out moves it into the migrations slice, and until then it
// lives in db_migrations_sidecar_pending.go under build tag sidecar_pending.
// local and canary set the tag; a release leg never does, so it links main's
// migrations alone. The group is appended in the slice's initializer, because
// an init-time append would escape the catalog's alias of the slice
// (db_migration_catalog.go).
//
// The catalog keys identities by slice position, so a pending group's versions
// move whenever main appends a migration, or a part ahead of it in the pending
// groups grows: a database that applied one is rebuilt after each merge. A
// registered group never changes.
//
// Each group is one function that concatenates its owners' parts in §19.7's
// order and ends with the group's marker, a code migration that changes
// nothing. Each owner adds its tables to its own part, so tracks that add to
// one group merge without touching each other's lines. MG3 and MG4 create
// nothing (§19.7), so they have no function and no marker.
//
// Code that reads a group's tables stays off unless this binary links the
// group, which each group's marker reports. Then the binary's migration head
// includes the group, so without the tables the binary never reports ready
// (router.CheckStartupReadiness). The marker travels with the group, so a Gn-out
// that moves the group with server/local/sidecar-migrations turns its code on
// and needs no other edit.

// The code migrations that end each group and mark it linked.
const (
	sidecarMg0MigrationId = "sidecar_mg0"
	sidecarMg1MigrationId = "sidecar_mg1"
	sidecarMg2MigrationId = "sidecar_mg2"
	sidecarMg5MigrationId = "sidecar_mg5"
	sidecarMg6MigrationId = "sidecar_mg6"
	sidecarMg7MigrationId = "sidecar_mg7"
	sidecarMg8MigrationId = "sidecar_mg8"
	sidecarMg9MigrationId = "sidecar_mg9"
	// DESIGN-COMPUTE §14.4's groups, after MG9 (CSRV-M12-02)
	sidecarMgC1MigrationId                    = "sidecar_mg_c1"
	sidecarMgC2MigrationId                    = "sidecar_mg_c2"
	sidecarMgC3MigrationId                    = "sidecar_mg_c3"
	sidecarMailDnsMigrationId                 = "sidecar_mail_dns"
	sidecarMailPolicyMigrationId              = "sidecar_mail_dns_policy"
	sidecarMailObservationMigrationId         = "sidecar_mail_dns_observation"
	sidecarAbuseFlaggerAttributionMigrationId = "sidecar_abuse_flagger_attribution"
	sidecarWalletDoubleKeyMigrationId         = "sidecar_wallet_double_key"
	sidecarInviteScimUserMigrationId          = "sidecar_invite_scim_user"
	sidecarTeamChargesMigrationId             = "sidecar_team_charges"
	servicesInquiryMigrationId                = "services_inquiry"
	sidecarMemberSuspensionMigrationId        = "sidecar_member_suspension"
	sidecarPlanEndMigrationId                 = "sidecar_plan_end"
	sidecarPlanEndNoticeMigrationId           = "sidecar_plan_end_notice"
	missingCommandMigrationId                 = "sidecar_missing_command"
)

// RegisteredMigrationCount counts the release migrations, including promoted
// groups. A pending build also links the unregistered tail in MigrationCount.
func RegisteredMigrationCount() int {
	return MigrationCount() - len(sidecarPendingMigrations())
}

// Whether this binary links the group that the code migration id ends, asked once
// and only after the migrations slice is built.
func sidecarGroupLinked(id string) func() bool {
	return sync.OnceValue(func() bool {
		return 0 < CodeMigrationVersion(id)
	})
}

var (
	sidecarMg0Linked = sidecarGroupLinked(sidecarMg0MigrationId)
	sidecarMg1Linked = sidecarGroupLinked(sidecarMg1MigrationId)
	sidecarMg2Linked = sidecarGroupLinked(sidecarMg2MigrationId)
	sidecarMg5Linked = sidecarGroupLinked(sidecarMg5MigrationId)
	sidecarMg6Linked = sidecarGroupLinked(sidecarMg6MigrationId)
	sidecarMg7Linked = sidecarGroupLinked(sidecarMg7MigrationId)
	sidecarMg8Linked = sidecarGroupLinked(sidecarMg8MigrationId)
	sidecarMg9Linked = sidecarGroupLinked(sidecarMg9MigrationId)

	sidecarMgC1Linked                    = sidecarGroupLinked(sidecarMgC1MigrationId)
	sidecarMgC2Linked                    = sidecarGroupLinked(sidecarMgC2MigrationId)
	sidecarMgC3Linked                    = sidecarGroupLinked(sidecarMgC3MigrationId)
	sidecarMailDnsLinked                 = sidecarGroupLinked(sidecarMailDnsMigrationId)
	sidecarMailPolicyLinked              = sidecarGroupLinked(sidecarMailPolicyMigrationId)
	sidecarMailObservationLinked         = sidecarGroupLinked(sidecarMailObservationMigrationId)
	sidecarAbuseFlaggerAttributionLinked = sidecarGroupLinked(sidecarAbuseFlaggerAttributionMigrationId)
	sidecarWalletDoubleKeyLinked         = sidecarGroupLinked(sidecarWalletDoubleKeyMigrationId)
	sidecarInviteScimUserLinked          = sidecarGroupLinked(sidecarInviteScimUserMigrationId)
	sidecarTeamChargesLinked             = sidecarGroupLinked(sidecarTeamChargesMigrationId)
	servicesInquiryLinked                = sidecarGroupLinked(servicesInquiryMigrationId)
	sidecarMemberSuspensionLinked        = sidecarGroupLinked(sidecarMemberSuspensionMigrationId)
	sidecarPlanEndLinked                 = sidecarGroupLinked(sidecarPlanEndMigrationId)
	sidecarPlanEndNoticeLinked           = sidecarGroupLinked(sidecarPlanEndNoticeMigrationId)
	missingCommandLinked                 = sidecarGroupLinked(missingCommandMigrationId)
)

// Whether this binary links MG0, §7's P0: network_client_owner, and the altered
// account_api_key and auth_code. Nothing may read or write them while it is
// false. MG0 also widens the competition's source guards to admit sidecar and
// operator-core as the eleventh and twelfth repositories
// (competitionSidecarSourceMigration); a database without it refuses a source
// graph that names either.
func SidecarMg0Linked() bool {
	return sidecarMg0Linked()
}

// Whether this binary links MG1: §5's identity tables, §7's auth keys, admin
// event log and admin token uses, §18's lease and §20's limit overrides. Nothing
// may read or write its tables while it is false.
func SidecarMg1Linked() bool {
	return sidecarMg1Linked()
}

// Whether this binary links MG2: §8's ACL head and acks and
// network_client.acl_subject_client_id, and §20's quota state, usage, debit
// journal and usage batches.
func SidecarMg2Linked() bool {
	return sidecarMg2Linked()
}

// Whether this binary links MG5: §12's dns tables, §13's tls tables, §14's two
// report tables (plan-SMTP-report-intake-home), §16's approval_use and §21's
// seven abuse tables.
func SidecarMg5Linked() bool {
	return sidecarMg5Linked()
}

// Whether mail DNS status, delegated domains and managed report sources are available together.
func SidecarMailDnsLinked() bool {
	return sidecarMailDnsLinked()
}

// Whether the reserved policy host has durable MX and departure state (QD-2239).
func SidecarMailPolicyLinked() bool {
	return SidecarMailDnsLinked() && sidecarMailPolicyLinked()
}

// The policy marker follows the nullable columns. Unlinked binaries return zero.
func SidecarMailPolicyMigrationVersion() int {
	return CodeMigrationVersion(sidecarMailPolicyMigrationId)
}

// Whether QD-2243's bounded history and its parent check table are linked.
func SidecarMailObservationLinked() bool {
	return SidecarMailDnsLinked() && sidecarMailObservationLinked()
}

// The observation marker follows the table and expiry index, or zero in an unlinked binary.
func SidecarMailObservationMigrationVersion() int {
	return CodeMigrationVersion(sidecarMailObservationMigrationId)
}

// Whether a team holds its switch for what it pays at other networks' sites (owner decision 1145). Nothing may read or
// write the two columns while it is false.
func SidecarTeamChargesLinked() bool {
	return SidecarMg6Linked() && sidecarTeamChargesLinked()
}

// Whether a membership can be suspended and brought back, and a removal can wait (owner decision 1446). Nothing may read
// or write the two columns while it is false.
func SidecarMemberSuspensionLinked() bool {
	return SidecarMg6Linked() && sidecarMemberSuspensionLinked()
}

// The marker follows both columns and their index, or is zero in an unlinked binary.
func SidecarMemberSuspensionMigrationVersion() int {
	return CodeMigrationVersion(sidecarMemberSuspensionMigrationId)
}

// Whether this binary links network_plan_end, the day a network's plan ended (owner decision 1504). Nothing may read or
// write the table while it is false.
func SidecarPlanEndLinked() bool {
	return sidecarPlanEndLinked()
}

// The marker follows the table, or is zero in an unlinked binary.
func SidecarPlanEndMigrationVersion() int {
	return CodeMigrationVersion(sidecarPlanEndMigrationId)
}

// Whether this binary links network_plan_end_deletion, network_plan_end_notice and network_checkout_unpaid: the day a
// network's files with us are deleted after its plan's end, the mails that told it, and the checkouts whose money is still
// to come (owner decision 1504). Nothing may read or write any of them, tell a day or delete for a plan's end while it is
// false.
func SidecarPlanEndNoticeLinked() bool {
	return SidecarPlanEndLinked() && sidecarPlanEndNoticeLinked()
}

// The marker follows both tables, or is zero in an unlinked binary.
func SidecarPlanEndNoticeMigrationVersion() int {
	return CodeMigrationVersion(sidecarPlanEndNoticeMigrationId)
}

// Whether this binary links missing_command_tally, the daily counts of the commands `ur bash` didn't have
// (model/missing_command_model.go). Nothing may read or write it, and no report is taken, while it is false.
func MissingCommandLinked() bool {
	return missingCommandLinked()
}

// The marker follows the table, or is zero in an unlinked binary.
func MissingCommandMigrationVersion() int {
	return CodeMigrationVersion(missingCommandMigrationId)
}

// The marker follows both columns, or is zero in an unlinked binary.
func SidecarTeamChargesMigrationVersion() int {
	return CodeMigrationVersion(sidecarTeamChargesMigrationId)
}

// The marker follows every mail DNS table, index and scheduling column.
// Its position changes when a pending group grows. A release links none.
func SidecarMailDnsMigrationVersion() int {
	return CodeMigrationVersion(sidecarMailDnsMigrationId)
}

// Whether this binary links the action-level trusted flagger attribution and its count index.
func SidecarAbuseFlaggerAttributionLinked() bool {
	return sidecarAbuseFlaggerAttributionLinked()
}

// Whether this binary links services_inquiry, the Services form's three newer kinds of request
// (model/services_inquiry_model.go). They are refused while it is false.
func ServicesInquiryLinked() bool {
	return servicesInquiryLinked()
}

// Whether this binary links MG6: §7's Team tables, §8's network_acl_share, §17's
// network_bridge_share, and §20's tier, team_credit index and meter reports.
func SidecarMg6Linked() bool {
	return sidecarMg6Linked()
}

// Whether this binary links MG7: §15's mail tables.
func SidecarMg7Linked() bool {
	return sidecarMg7Linked()
}

// Whether this binary links MG8: §18's sidecar_push_token.
func SidecarMg8Linked() bool {
	return sidecarMg8Linked()
}

// Whether this binary links MG9: §14's smtp tables but the two report tables,
// which are MG5's.
func SidecarMg9Linked() bool {
	return sidecarMg9Linked()
}

// Whether this binary links MG-C1, DESIGN-COMPUTE §14.4's ledger (M12): BAL's compute_* ledger tables, compute_terms
// among them. The compute block's readiness requires it, and nothing may read or write its tables while it is false.
func SidecarMgC1Linked() bool {
	return sidecarMgC1Linked()
}

// Whether this binary links MG-C2, §14.4's providers (M12): PROV's compute_provider and compute_provider_price,
// INFER's compute_catalog_version, GAMMA's compute_provider_ledger, compute_gamma_op and compute_payout (no deposit
// table since QD-1636), and SRCH's compute_search_outcome_hour and compute_search_flag. The compute block's readiness
// requires it.
func SidecarMgC2Linked() bool {
	return sidecarMgC2Linked()
}

// Whether this binary links MG-C3, §14.4's enclaves (M14): ENC's compute_enclave and compute_enclave_event. The
// compute block reads it per request, on the enclave routes alone, so the block is ready between M12's exit and M14's.
func SidecarMgC3Linked() bool {
	return sidecarMgC3Linked()
}

// The least server_version_num MG-C1 runs on: PostgreSQL 15, the first with UNIQUE NULLS NOT DISTINCT, which its
// rollups use (§14.4; production runs 18). A version number, so a constant.
const computePostgresMinVersionNum = 150000

// The statement that refuses a database below floor, a server_version_num, raising before anything of its group is
// applied; it creates nothing. server's runner applies each statement in its own transaction, so a refused run leaves
// the group unapplied from this statement on.
func computePostgresFloorSql(floor int) string {
	return fmt.Sprintf(`
		DO $compute_postgres_floor$
		BEGIN
			IF current_setting('server_version_num')::int < %d THEN
				RAISE EXCEPTION 'MG-C1 needs a server_version_num of at least %d (UNIQUE NULLS NOT DISTINCT), and this database runs %%', current_setting('server_version');
			END IF;
		END
		$compute_postgres_floor$
	`, floor, floor)
}

// MG-C1's first step (§14.4): db migrate on a database older than PostgreSQL 15, as a local, T3 or canary one may be,
// fails closed with nothing of the group applied.
func computeRequirePostgres15() *SqlMigration {
	return newSqlMigration(computePostgresFloorSql(computePostgresMinVersionNum))
}

// A compute part's steps as the migrations slice holds them: each registered statement (sidecar/model's
// RegisterComputeMigrationPart, CONTRACTS C-30), in its order. A data step, which the registry refuses, panics here
// too, so the slice never holds a step it would skip. Declared here, outside the pending file, so a group's function
// moves at its Gn-out with nothing of the pending file behind it.
func sidecarComputeMigrationValues(parts ...[]*operator.Migration) []any {
	values := []any{}
	for _, part := range parts {
		for _, migration := range part {
			if migration == nil || migration.Sql == "" || migration.Code != nil {
				panic(fmt.Errorf("a compute migration part holds a step that is no statement"))
			}
			values = append(values, newSqlMigration(migration.Sql))
		}
	}
	return values
}

// Whether a binary that links a pending group may run. A pending group's
// versions are not final, so it must never reach a database that outlives the
// next merge. An env of "" is a binary with no WARP_ENV. Evaluation credential
// overrides refuse in the same way (localEvaluationCredential).
func sidecarPendingAllowed(env string, testBinary bool) bool {
	return testBinary || env == "local" || env == "canary"
}

// Whether a sign-in wallet's row can hold the double key its network registered (DESIGN-MCP §51.5). Nothing may read or
// write the column while it is false, and api then refuses a sign-up that sends one, so none believes it holds one.
func SidecarWalletDoubleKeyLinked() bool {
	return sidecarWalletDoubleKeyLinked()
}

// Whether an invitation's row can hold the SCIM user id the team's IdP knows the invited person by (§7.6). Nothing may
// read or write the column while it is false: only a provisioning still queued then gives a join its id.
func SidecarInviteScimUserLinked() bool {
	return SidecarMg6Linked() && sidecarInviteScimUserLinked()
}
