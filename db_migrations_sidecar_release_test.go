//go:build !sidecar_pending

package server

import (
	"strings"
	"testing"
)

// What each of the first groups creates, by its marker.
var sidecarGroupReleaseNames = map[string][]string{
	sidecarMg0MigrationId: {"network_client_owner", "auth_code_api_key_id"},
	// with §20's part (QUOTA-M1-02)
	sidecarMg1MigrationId: {"network_auth_key", "network_admin_event", "sidecar_identity", "network_sidecar_limit"},
	// §20's part (QUOTA-M2-02)
	sidecarMg2MigrationId: {
		"network_quota_state", "network_service_usage", "service_debit_journal", "service_usage_batch", "protect_pending_service_debit",
	},
}

// A group stays pending until its own Gn-out. A release build links none that is
// pending, so none reports linked, and no statement of the migrations slice names
// what such a group creates or ends with. One that promote registered is linked,
// at its version.
func TestReleaseBuildRegistersNoPendingGroup(t *testing.T) {
	names := []string{}
	for _, group := range []struct {
		id     string
		linked func() bool
	}{
		{id: sidecarMg0MigrationId, linked: SidecarMg0Linked},
		{id: sidecarMg1MigrationId, linked: SidecarMg1Linked},
		{id: sidecarMg2MigrationId, linked: SidecarMg2Linked},
		{id: sidecarMg5MigrationId, linked: SidecarMg5Linked},
		{id: sidecarMg6MigrationId, linked: SidecarMg6Linked},
		{id: sidecarMg7MigrationId, linked: SidecarMg7Linked},
		{id: sidecarMg8MigrationId, linked: SidecarMg8Linked},
		{id: sidecarMg9MigrationId, linked: SidecarMg9Linked},
		{id: sidecarMgC1MigrationId, linked: SidecarMgC1Linked},
		{id: sidecarMgC2MigrationId, linked: SidecarMgC2Linked},
		{id: sidecarMgC3MigrationId, linked: SidecarMgC3Linked},
		{id: sidecarAbuseFlaggerAttributionMigrationId, linked: SidecarAbuseFlaggerAttributionLinked},
		{id: sidecarMailDnsMigrationId, linked: SidecarMailDnsLinked},
		{id: sidecarMgF1MigrationId, linked: SidecarMgF1Linked},
		{id: sidecarFeedbackTriageMigrationId, linked: SidecarFeedbackTriageLinked},
		{id: sidecarMailPolicyMigrationId, linked: SidecarMailPolicyLinked},
		{id: sidecarMailObservationMigrationId, linked: SidecarMailObservationLinked},
		{id: sidecarTeamChargesMigrationId, linked: SidecarTeamChargesLinked},
		{id: servicesInquiryMigrationId, linked: ServicesInquiryLinked},
		{id: sidecarMemberSuspensionMigrationId, linked: SidecarMemberSuspensionLinked},
		{id: sidecarPlanEndMigrationId, linked: SidecarPlanEndLinked},
		{id: sidecarPlanEndNoticeMigrationId, linked: SidecarPlanEndNoticeLinked},
		{id: networkNamesMigrationId, linked: NetworkNamesLinked},
		{id: missingCommandMigrationId, linked: MissingCommandLinked},
	} {
		registered := 0 < sidecarRegisteredVersions[group.id]
		if group.linked() != registered {
			t.Fatalf("%s: linked = %t in a release build, registered = %t", group.id, group.linked(), registered)
		}
		if !registered {
			names = append(append(names, group.id), sidecarGroupReleaseNames[group.id]...)
		}
	}
	if 0 < len(sidecarPendingMigrations()) {
		t.Fatal("a release build has pending migrations")
	}
	// MG0's permissive competition step replaces functions main already names,
	// so the name check below cannot see it
	if version := CompetitionSidecarSourceMigrationVersion(); (0 < version) != (0 < sidecarRegisteredVersions[sidecarMg0MigrationId]) {
		t.Fatalf("a release build registers the competition's permissive step at version %d without MG0", version)
	}
	for index, migration := range migrations {
		sql := ""
		switch value := migration.(type) {
		case *SqlMigration:
			sql = value.sql
		case *OnlineSqlMigration:
			sql = value.sql + value.auditSql
		case *CodeMigration:
			sql = value.id
		}
		for _, name := range names {
			if strings.Contains(sql, name) {
				t.Fatalf("migration %d names %s", index, name)
			}
		}
	}
}
