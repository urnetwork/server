//go:build !sidecar_pending

// Exercise a release build without the pending mail DNS migration.
package work

import "testing"

// Both scheduling and execution must be harmless before the schema is linked.
func TestMailDnsWorkerDormantBeforeMigration(t *testing.T) {
	ScheduleMailRecords(nil, nil)
	result, err := MailRecords(&MailRecordsArgs{}, nil)
	if err != nil || result.Failed || result.Pass != nil {
		t.Fatalf("worker started before registration %+v %v", result, err)
	}
	if err := MailRecordsPost(&MailRecordsArgs{}, result, nil, nil); err != nil {
		t.Fatal(err)
	}
}
