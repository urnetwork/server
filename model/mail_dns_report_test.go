// Verify the temporary report flags independently of any database or service.
package model

import (
	"errors"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

// Repeated policy rows combine only for the same owner and network. A
// positive count on a different row cannot make a zero-count signal valid.
func TestMailDnsReportSignalRows(t *testing.T) {
	networkId := sidecar.NewId()
	report := smtpTestAggregate("reporter.example", "row-signals", networkId, 0)
	report.Kind = smtpedgeservice.SmtpAggregateKindTlsRpt
	report.Counts = []*smtpedgeservice.SmtpAggregateCount{
		{NetworkId: networkId, Domain: "shop.example", PolicyType: "sts", FailureCount: 4},
		{NetworkId: networkId, Domain: "shop.example", PolicyType: "sts", FailureCount: 2},
		{NetworkId: networkId, Domain: "shop.example", PolicyType: "tlsa", FailureCount: 3},
		{NetworkId: networkId, Domain: "other.example", PolicyType: "sts", FailureCount: 1},
		{NetworkId: sidecar.NewId(), Domain: "shop.example", PolicyType: "sts", FailureCount: 1},
		{NetworkId: networkId, Domain: "shop.example", PolicyType: "tlsa"},
	}
	checks, err := smtpTlsReportSignals(report, []bool{true, false, false, false, false, true})
	if err != nil || len(checks) != 1 || !checks[smtpAggregateRowKey{networkId: networkId, domain: "shop.example", policyType: "sts"}] {
		t.Fatalf("wrong scheduled counts %+v, %v", checks, err)
	}
	rows, err := smtpAggregateRows(report)
	if err != nil || len(rows) != 4 || rows[0].FailureCount != 6 || rows[1].FailureCount != 3 {
		t.Fatalf("aggregate lost counts %+v, %v", rows, err)
	}
	if _, err := smtpTlsReportSignals(report, []bool{true}); !errors.Is(err, ErrSmtpRowRefused) {
		t.Fatalf("misaligned signal list %v", err)
	}
	report.Kind = smtpedgeservice.SmtpAggregateKindDmarc
	if _, err := smtpTlsReportSignals(report, make([]bool, len(report.Counts))); !errors.Is(err, ErrSmtpRowRefused) {
		t.Fatalf("wrong report kind %v", err)
	}
}
