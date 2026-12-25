package server

import "strings"

// The steps of the sidecar groups this binary links, each at the version its place in the migrations slice gives it, for
// the monitor's catalog (monitor/migration_sidecar_steps.go): every version the monitor certifies owns a contract, and a
// group's steps get theirs from their own statements. A Gn-out moves a group's entries byte for byte, so its steps are
// found the same way while it is pending and once it is registered.

// One step of a linked group.
type SidecarGroupStep struct {
	// The version a database reaches by applying it.
	Version int
	// The id of the code migration that ends its group.
	Group string
	// What it applies, for an index built online its statement without CONCURRENTLY; empty for the group's marker,
	// which applies nothing.
	Statement string
}

// Each group's marker and how its first step begins, past its lock timeout. A group is its marker and every step back to
// that one, so a step added to a group is found with it, and a migration main appends between two groups is in neither.
// The two follow-ups without a marker of their own are in the group whose marker comes next.
var sidecarGroupFirstSteps = []struct {
	markerId string
	first    string
}{
	{markerId: sidecarMg0MigrationId, first: "CREATE TABLE network_client_owner ("},
	{markerId: sidecarMg1MigrationId, first: "CREATE TABLE sidecar_identity ("},
	{markerId: sidecarMg2MigrationId, first: "CREATE TABLE network_acl_head ("},
	{markerId: sidecarMg5MigrationId, first: "CREATE TABLE dns_root ("},
	{markerId: sidecarMg6MigrationId, first: "CREATE TABLE network_team ("},
	{markerId: sidecarMg7MigrationId, first: "CREATE TABLE mail_network ("},
	{markerId: sidecarMg8MigrationId, first: "ALTER TABLE network_client_owner ADD COLUMN forward_only "},
	{markerId: sidecarMg9MigrationId, first: "CREATE TABLE smtp_send ("},
	{markerId: sidecarMgC1MigrationId, first: "DO $compute_postgres_floor$ "},
	{markerId: sidecarMgC2MigrationId, first: "CREATE TABLE compute_provider ("},
	{markerId: sidecarMgC3MigrationId, first: "CREATE TABLE compute_enclave ("},
	// the ledger's projection recovery first
	{markerId: sidecarAbuseFlaggerAttributionMigrationId, first: "ALTER TABLE compute_op ADD COLUMN projection_dropped "},
	// the ledger's index by account first
	{markerId: sidecarMailDnsMigrationId, first: "CREATE INDEX compute_op_network_state "},
	{markerId: sidecarMgF1MigrationId, first: "CREATE SEQUENCE feedback_entry_id_seq "},
	{markerId: sidecarFeedbackTriageMigrationId, first: "ALTER TABLE feedback_event ADD COLUMN triage_author "},
	{markerId: sidecarMailPolicyMigrationId, first: "ALTER TABLE network_dns_custom_host ADD COLUMN mail_policy_mx "},
	{markerId: sidecarMailObservationMigrationId, first: "CREATE TABLE mail_dns_observation ("},
	{markerId: sidecarInviteJoinMigrationId, first: "ALTER TABLE sidecar_identity ADD COLUMN invite_id "},
	{markerId: sidecarTeamSeatMigrationId, first: "CREATE TABLE team_seat_subscription ("},
	{markerId: sidecarMemberInviteMigrationId, first: "ALTER TABLE network_member ADD COLUMN invite_id "},
	{markerId: sidecarWalletDoubleKeyMigrationId, first: "ALTER TABLE network_user_auth_wallet ADD COLUMN double_public_key "},
	{markerId: sidecarInviteScimUserMigrationId, first: "ALTER TABLE network_invite ADD COLUMN scim_user_id "},
}

// The linked groups' steps, by version. A group whose first step is not found is left out whole, so its versions stay
// without a contract and the monitor's catalog test names them.
func SidecarGroupSteps() []SidecarGroupStep {
	steps := []SidecarGroupStep{}
	for _, group := range sidecarGroupFirstSteps {
		end := CodeMigrationVersion(group.markerId)
		first := end
		for 0 < first && !strings.HasPrefix(sidecarStepStatement(migrations[first-1]), group.first) {
			first -= 1
		}
		if first == 0 {
			continue
		}
		for version := first; version <= end; version += 1 {
			steps = append(steps, SidecarGroupStep{
				Version:   version,
				Group:     group.markerId,
				Statement: sidecarStepStatement(migrations[version-1]),
			})
		}
	}
	return steps
}

// A migration's statement on one line and past its lock timeout, or empty for one that runs code.
func sidecarStepStatement(migration any) string {
	statement := ""
	switch value := migration.(type) {
	case *SqlMigration:
		statement = value.sql
	case *OnlineSqlMigration:
		statement = value.auditSql
	}
	statement = strings.Join(strings.Fields(statement), " ")
	if bounded, ok := strings.CutPrefix(statement, "SET LOCAL lock_timeout = '"); ok {
		if _, rest, found := strings.Cut(bounded, "; "); found {
			return rest
		}
	}
	return statement
}

// The least server_version_num MG-C1 runs on, which its first step refuses a database below.
func ComputePostgresMinVersionNum() int {
	return computePostgresMinVersionNum
}
