// Check the version and contents of the mail DNS migration contract.
package monitor

import (
	"strings"
	"testing"

	"github.com/urnetwork/server"
)

// Require the contract to follow the linked migration marker and stay absent otherwise.
func TestMailDnsMigrationContractFollowsTheMarker(t *testing.T) {
	version := server.SidecarMailDnsMigrationVersion()
	contracts := mailDnsMigrationContracts()
	if !server.SidecarMailDnsLinked() {
		if version != 0 || len(contracts) != 0 {
			t.Fatal("release pinned pending mail tables")
		}
		return
	}
	if version == 0 || len(contracts) != 1 {
		t.Fatal("missing mail contract")
	}
	contract := migrationCurrentSuffixTestContract(t, version)
	for _, name := range []string{"mail_dns_check", "smtp_dmarc_source", "mail_records_due", "network_dns_zone_records_backfill", "mail_delegation", "cache_seconds"} {
		if !strings.Contains(contract.query, name) {
			t.Fatalf("contract left out %s", name)
		}
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		row, drift := migrationPingDatabaseCheck(t, t.Context())
		if row[contract.artifact.rowColumn] != "t" || drift != "" {
			t.Fatalf("mail schema at %d returned %q, drift %s", version, row[contract.artifact.rowColumn], drift)
		}
	})
}

// An older writer has no obligation to populate a policy. Both columns stay nullable.
func TestMailPolicyMigrationFollowsFeedbackTriage(t *testing.T) {
	version := server.SidecarMailPolicyMigrationVersion()
	contracts := mailPolicyMigrationContracts()
	if !server.SidecarMailPolicyLinked() {
		if version != 0 || len(contracts) != 0 {
			t.Fatal("unlinked policy has a pending contract")
		}
		return
	}
	if version <= server.SidecarMailDnsMigrationVersion() || len(contracts) != 1 {
		t.Fatal("missing independent policy suffix")
	}
	contract := migrationCurrentSuffixTestContract(t, version)
	for _, name := range []string{"network_dns_custom_host", "mail_policy_mx", "mail_policy_departure"} {
		if !strings.Contains(contract.query, name) {
			t.Fatalf("contract omitted %s", name)
		}
	}
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		row, drift := migrationPingDatabaseCheck(t, t.Context())
		if row[contract.artifact.rowColumn] != "t" || drift != "" {
			t.Fatalf("policy schema at %d returned %q, drift %s", version, row[contract.artifact.rowColumn], drift)
		}
	})
}
