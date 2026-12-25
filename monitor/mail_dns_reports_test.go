package monitor

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/model"
)

// Answers every question ok but the ones states names, by type.
type mailDnsTypeReader struct {
	states map[string]string
}

// See model.MailDnsReader: the authority and both validators agree.
func (self *mailDnsTypeReader) ReadMailRecord(ctx context.Context, q model.MailDnsQuestion) model.MailDnsEvidence {
	observation := model.MailDnsObservation{State: "ok"}
	if state := self.states[q.Type]; state != "" {
		observation.State = state
	}
	return model.MailDnsEvidence{
		Authorities: []model.MailDnsObservation{observation},
		Validators:  [2]model.MailDnsObservation{observation, observation},
	}
}

// MAILDNS-5. What the monitor tells the dns block for B21, beside its page: a shared name's fault once two checks an
// hour apart found it past the TTLs, and its end at the first check that passes. A broken chain and a reverse name are
// the rota's alone, paged and never shown to a person. A word api did not take goes again at the next run.
func TestMailDnsReportsSharedFaults(t *testing.T) {
	const root = "mail.example."
	settings := dnsservice.DefaultDnsSettings()
	settings.Roots = []string{root}
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
	settings.SendingAddresses = []dnsservice.DnsSendingAddress{{Address: netip.MustParseAddr("192.0.2.25"), Name: "o1.out.report.example."}}
	reader := &mailDnsTypeReader{states: map[string]string{}}
	source := func(string, *dnsservice.DnsSettings) model.MailDnsReader { return reader }
	var monitor mailDnsMonitor
	start := time.Unix(1234, 0)
	run := func(elapsed time.Duration, paged bool, refuse error, want map[string]bool) {
		t.Helper()
		if got := monitor.checkWith(t.Context(), settings, start.Add(elapsed), source); paged != (len(got) == 1) {
			t.Fatalf("at %v the findings are %+v", elapsed, got)
		}
		sent := map[string]bool{}
		err := monitor.sendReports(t.Context(), func(ctx context.Context, root string, fault bool) error {
			sent[root] = fault
			return refuse
		})
		if !errors.Is(err, refuse) || !maps.Equal(sent, want) {
			t.Fatalf("at %v sent %v, want %v: %v", elapsed, sent, want, err)
		}
	}
	fine, fault := map[string]bool{root: false}, map[string]bool{root: true}
	refused := errors.New("the dns block is away")

	run(0, false, nil, fine)
	run(time.Minute, false, nil, map[string]bool{})
	reader.states["TXT"] = "wrong"
	run(time.Hour, false, nil, fine)
	run(2*time.Hour, true, refused, fault)
	run(2*time.Hour+time.Minute, true, nil, fault)
	run(2*time.Hour+2*time.Minute, true, nil, map[string]bool{})
	run(3*time.Hour, true, nil, fault)
	delete(reader.states, "TXT")
	run(4*time.Hour, false, nil, fine)

	reader.states["TXT"] = "bogus"
	run(5*time.Hour, true, nil, fine)
	delete(reader.states, "TXT")
	run(6*time.Hour, false, nil, fine)

	reader.states["PTR"] = "wrong"
	run(7*time.Hour, false, nil, fine)
	run(8*time.Hour, true, nil, fine)
}
