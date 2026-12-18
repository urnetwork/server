package monitor

import (
	"context"
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/model"
)

type mailDnsTestReader struct {
	queries   []model.MailDnsQuestion
	authority string
	second    string
}

func (self *mailDnsTestReader) ReadMailRecord(ctx context.Context, q model.MailDnsQuestion) model.MailDnsEvidence {
	self.queries = append(self.queries, q)
	return model.MailDnsEvidence{
		Authorities: []model.MailDnsObservation{{State: self.authority}},
		Validators:  [2]model.MailDnsObservation{{State: "unreachable"}, {State: self.second}},
	}
}

func TestMailDnsPlatformAlarm(t *testing.T) {
	root := "mail.example."
	settings := dnsservice.DefaultDnsSettings()
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
	reader := &mailDnsTestReader{authority: "ok", second: "ok"}
	check := func() []finding {
		reader.queries = nil
		return checkSharedMailDns(context.Background(), root, settings, reader)
	}
	if got := check(); len(got) != 0 || len(reader.queries) < 5 {
		t.Fatalf("single resolver outage %v %v", got, reader.queries)
	}
	reader.second = "unreachable"
	if got := check(); len(got) != len(reader.queries) || got[0].tier != tierPage {
		t.Fatalf("both validators out %+v", got)
	}
	reader.authority, reader.second = "missing", "ok"
	if got := check(); len(got) != len(reader.queries) {
		t.Fatalf("authority missing %+v", got)
	}
}
