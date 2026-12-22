// Page the rota from real reads of the shared mail records at fake name servers.
package monitor

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/pager"
)

// MAILDNS-5. The check reads the root's records, a sending address's HELO name and its PTR over the wire. A
// weakened policy pages the first person once, after failures past its TTL, and its repair resolves the page.
func TestSharedMailDnsSignalPages(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const root = "zone.example."
	const reverse = "2.0.192.in-addr.arpa."
	harness := newPagerHarness()
	clock := sidecartest.NewFakeClock(harness.clock.Now())
	settings := dnsservice.DefaultDnsSettings()
	settings.Roots = []string{root}
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {
		ReportMx: "rpt.reports.example.",
		Glue:     map[string][]string{"ns1": {"192.0.2.53"}, "ns2": {"198.51.100.53"}},
	}}
	check(settings.SetSendingAddresses([]dnsservice.DnsSendingAddress{{Address: netip.MustParseAddr("192.0.2.25"), Name: "out1.reports.example."}}))

	// URnetwork's own name servers, holding what production writes at the root
	urnetworkSettings := sidecartest.DefaultFakeDnsHostSettings()
	urnetworkSettings.Clock = clock
	urnetwork, err := sidecartest.NewFakeDnsHost(urnetworkSettings)
	check(err)
	t.Cleanup(urnetwork.Close)
	// a reverse zone is answered unsigned, with no DS above it
	check(errors.Join(
		urnetwork.AddZone(root, sidecartest.FakeDnsHostZoneSettings{Signed: true}),
		urnetwork.AddZone(reverse, sidecartest.FakeDnsHostZoneSettings{}),
	))
	sets, err := model.DnsRootRecords(root, settings)
	check(err)
	for _, set := range sets {
		// its name servers' addresses among them, which a reverse zone's delegation has no glue for
		if !slices.Contains([]uint16{dns.TypeA, dns.TypeMX, dns.TypeTXT}, set.Type) || len(set.Rdata) == 0 {
			continue
		}
		check(urnetwork.AddRecord(root, set.Owner, dns.TypeToString[set.Type], strings.ReplaceAll(strings.Trim(set.Rdata[0], `"`), `" "`, "")))
	}
	check(urnetwork.AddRecord(reverse, "25", "PTR", "out1.reports.example."))

	internetSettings := sidecartest.DefaultFakeDnsInternetSettings()
	internetSettings.Clock = clock
	internetSettings.RegistryZones = append(internetSettings.RegistryZones, "arpa.", "in-addr.arpa.")
	internetSettings.Root = root
	internetSettings.RootSigners = []*dns.DS{urnetwork.ZoneKey(root).Dnskey.ToDS(dns.SHA256)}
	delegated := []sidecartest.FakeDnsHostServer{}
	for i, name := range []string{"ns1", "ns2"} {
		at := urnetwork.Servers()[i].Address
		address := netip.MustParseAddr(settings.RootRecords[root].Glue[name][0])
		internetSettings.RootServers = append(internetSettings.RootServers, sidecartest.FakeDnsInternetServer{
			Name: name, Addresses: []netip.Addr{address},
			Authority: sidecartest.FakeDnsAuthorityFunc(func(ctx context.Context, from string, query *dns.Msg) (*dns.Msg, error) {
				return urnetwork.Network().Exchange(ctx, from, at, query)
			}),
		})
		delegated = append(delegated, sidecartest.FakeDnsHostServer{Name: name + "." + root, Address: address})
	}
	internet, err := sidecartest.NewFakeDnsInternet(internetSettings)
	check(err)
	t.Cleanup(internet.Close)
	check(internet.Registry().DelegateTo(reverse, delegated, nil))
	check(internet.AddDomain("reports.example", "plainhost", sidecartest.FakeDnsHostZoneSettings{Signed: true}))
	platform := internet.Host("plainhost")
	check(errors.Join(
		platform.AddRecord("reports.example", "*._report._dmarc.rpt", "TXT", "v=DMARC1"),
		platform.AddRecord("reports.example", "out1", "A", "192.0.2.25"),
		platform.AddRecord("reports.example", "out1", "TXT", "v=spf1 a -all"),
	))
	settings.MailValidators, err = internet.Endpoints("site", "outside")
	check(err)
	t.Cleanup(model.Testing_SetMailDnsNetwork(&model.MailDnsNetwork{Dial: internet.Network().Dialer("monitor"), Roots: x509.NewCertPool()}))

	signal := Testing_NewSharedMailDnsSignal(func() *dnsservice.DnsSettings { return settings }, nil, nil)
	notifier := NewPagerAlertNotifier(harness.settings())
	t.Cleanup(func() { closePager(t, notifier) })
	signalSettings := syntheticSettings(&syntheticSource{})
	signalSettings.Now = harness.clock.Now
	hour := func() int {
		t.Helper()
		alerts, err := signal.Run(t.Context(), signalSettings)
		check(err)
		notifier.Handle(signal, SignalExecution{Alerts: alerts})
		flushPager(t, notifier)
		clock.Advance(time.Hour)
		harness.clock.Advance(time.Hour)
		return len(alerts)
	}
	// what the check reads otherwise than it wants, before its rule of two failures
	differing := func() []string {
		differences := []string{}
		checkSharedMailDns(t.Context(), root, settings, model.MailDnsReaderFor(root, settings), func(record mailDnsRecord, evidence model.MailDnsEvidence) bool {
			for _, answer := range append(slices.Clone(evidence.Authorities), evidence.Validators[:]...) {
				if answer.State != "ok" {
					differences = append(differences, fmt.Sprintf("%+v: %+v", record, evidence))
					break
				}
			}
			return false
		})
		return differences
	}
	if count, differences := hour(), differing(); count != 0 || len(differences) != 0 {
		t.Fatalf("a whole set gave %d alerts\n%s\n%v", count, strings.Join(differences, "\n"), internet.Resolver("site").BogusReasons())
	}
	if len(internet.Relay("ns1").Queries()) == 0 || len(internet.Resolver("outside").Queries()) == 0 {
		t.Fatal("the check read no name server")
	}
	check(urnetwork.ReplaceRecord(root, "_dmarc", "TXT", "v=DMARC1; p=none"))
	if count := hour(); count != 0 {
		t.Fatal("one failure paged")
	}
	paged := 0
	for range 30 {
		if paged = hour(); 0 < paged {
			break
		}
	}
	requirePagedPeople(t, harness.sink, pager.FakeFirstPerson)
	if hour() == 0 {
		t.Fatal("the alarm ended with the fault still there")
	}
	if keys, page := harness.sink.OpenKeys(), harness.sink.Notifications()[0].Page; paged != 1 || len(keys) != 1 || keys[0] != page.DedupKey || page.Class != "mail-dns-platform" {
		t.Fatalf("%d alerts, open pages %v, %+v", paged, keys, page)
	}
	requirePagedPeople(t, harness.sink, pager.FakeFirstPerson)
	check(urnetwork.ReplaceRecord(root, "_dmarc", "TXT", sharedMailDnsRootPolicy(sets, root)))
	for range 30 {
		hour()
	}
	if keys := harness.sink.OpenKeys(); len(keys) != 0 {
		t.Fatalf("still open after the repair: %v\n%s\n%s", keys, strings.Join(differing(), "\n"), harness.logged())
	}
	requirePagedPeople(t, harness.sink, pager.FakeFirstPerson)
}

// The root's policy as production writes it.
func sharedMailDnsRootPolicy(sets []dnsservice.DnsRecordSet, root string) string {
	for _, set := range sets {
		if set.Owner == "_dmarc."+root {
			return strings.Trim(set.Rdata[0], `"`)
		}
	}
	return ""
}
