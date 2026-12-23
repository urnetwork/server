// The monitor holds services_inquiry to its shape wherever the binary carries its migration.
package monitor

import (
	"testing"

	"github.com/urnetwork/server"
)

func TestServicesInquiryMigrationContract(t *testing.T) {
	contracts := servicesInquiryMigrationContracts()
	if !server.ServicesInquiryLinked() {
		if len(contracts) != 0 {
			t.Fatal("a release without the group pinned services_inquiry")
		}
		return
	}
	if len(contracts) != 1 {
		t.Fatal("missing the contract of services_inquiry")
	}
	contract := migrationCurrentSuffixTestContract(t, server.CodeMigrationVersion("services_inquiry"))
	testFeedbackSchemaFault(t, contract.artifact, "DROP INDEX services_inquiry_create_time")
}
