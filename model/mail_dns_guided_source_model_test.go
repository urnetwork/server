// Keep a third-party-only report's identity separate from sending activity.
package model

import (
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

// A zero contribution must be unique, name the verified token owner and
// carry no managed source. Existing platform rows in the same report survive.
func TestMailDnsGuidedCounts(t *testing.T) {
	owner := sidecar.NewId()
	const domain = "shop.example"
	zero := smtpedgeservice.SmtpAggregateCount{NetworkId: owner, Domain: domain}
	positive := smtpedgeservice.SmtpAggregateCount{NetworkId: owner, Domain: "sender.example", MessageCount: 12, DkimPassCount: 12}
	names := []string{domain}
	report := &smtpedgeservice.SmtpAggregateReport{
		Kind:   smtpedgeservice.SmtpAggregateKindDmarc,
		Counts: []*smtpedgeservice.SmtpAggregateCount{&positive, &zero},
	}
	if !mailDnsGuidedCounts(report, owner, names, nil) || positive.MessageCount != 12 || positive.DkimPassCount != 12 {
		t.Fatal("a valid mixed report lost its platform counts")
	}
	for _, invalid := range [][]string{nil, {domain, domain}, {"SHOP.example"}, {"other.example"}, {"shop.example."}} {
		if mailDnsGuidedCounts(report, owner, invalid, nil) {
			t.Fatalf("accepted ambiguous attribution %v", invalid)
		}
	}
	if mailDnsGuidedCounts(report, sidecar.NewId(), names, nil) ||
		mailDnsGuidedCounts(report, owner, names, []smtpedgeservice.SmtpDmarcSource{{Domain: domain}}) {
		t.Fatal("crossed a network or source boundary")
	}
	report.Counts = append(report.Counts, &zero)
	if mailDnsGuidedCounts(report, owner, names, nil) {
		t.Fatal("counted an identity twice")
	}
	for _, change := range []smtpedgeservice.SmtpAggregateCount{
		{MessageCount: 1}, {DkimPassCount: 1}, {SpfPassCount: 1}, {QuarantineCount: 1},
		{RejectCount: 1}, {SuccessCount: 1}, {FailureCount: 1}, {PolicyType: "sts"},
	} {
		change.NetworkId, change.Domain = owner, domain
		report.Counts = []*smtpedgeservice.SmtpAggregateCount{&change}
		if mailDnsGuidedCounts(report, owner, names, nil) {
			t.Fatalf("accepted a nonzero identity %+v", change)
		}
	}
	report.Kind = smtpedgeservice.SmtpAggregateKindTlsRpt
	report.Counts = []*smtpedgeservice.SmtpAggregateCount{&zero}
	if mailDnsGuidedCounts(report, owner, names, nil) {
		t.Fatal("accepted a TLS report as DMARC evidence")
	}
}
