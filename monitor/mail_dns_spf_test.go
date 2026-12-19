// Exercise the TXT presentation and wire forms at the scheduled monitor boundary.
package monitor

import (
	"fmt"
	"net/netip"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/model"
)

// The generated address list crosses a TXT character-string boundary. The
// receiver joins both fragments without adding spaces or quotation marks.
func TestMailDnsSharedSpfTxtFragments(t *testing.T) {
	const root = "zone.example."
	settings := dnsservice.DefaultDnsSettings()
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {ReportMx: "rpt.report.example"}}
	want := "v=spf1"
	for i := 1; i <= 20; i++ {
		address := netip.MustParseAddr(fmt.Sprintf("192.0.2.%d", i))
		settings.SendingAddresses = append(settings.SendingAddresses, dnsservice.DnsSendingAddress{
			Address: address, Name: fmt.Sprintf("o%d.out.sender.example.", i),
		})
		want += " ip4:" + address.String()
	}
	want += " -all"
	if len(want) > model.DefaultMailDnsSettings().SpfMaxBytes || !strings.Contains(dnsservice.DnsSpfRdata(settings), `" "`) {
		t.Fatal("fixture must use multiple character strings within the SPF limit")
	}
	reader := &mailDnsTestReader{}
	checkSharedMailDns(t.Context(), root, settings, reader, func(mailDnsRecord, model.MailDnsEvidence) bool {
		return false
	})
	count := 0
	for _, q := range reader.queries {
		if q.Owner == "_spf."+root && q.Type == "TXT" {
			count++
			if q.Want != want || q.Kind != "root" {
				t.Fatalf("wrong shared SPF question %+v", q)
			}
		}
	}
	if count != 1 {
		t.Fatalf("shared SPF checks %d", count)
	}
}
