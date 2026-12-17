//go:build !sidecar_pending

package work

import "testing"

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
