// Exercise strict custom DNS copies and selector fallback with synthetic records.
package model

import (
	"context"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The policy host gets every public interface and the MX hosts only routers.
func TestMailDnsStrictCopy(t *testing.T) {
	const domain = "shop.example"
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	zone := &mailDnsSnapshot{root: "zone.example.", apex: "team.zone.example.", checks: map[mailDnsKey]*mailDnsCheck{}}
	router := server.ServicesMailInterface{Ipv4: netip.MustParseAddr("192.0.2.2"), Ipv6: netip.MustParseAddr("2001:db8::2"), Router: true}
	other := server.ServicesMailInterface{Ipv4: netip.MustParseAddr("192.0.2.1"), Ipv6: netip.MustParseAddr("2001:db8::1")}
	zone.addresses = mailDnsPublicSets([]server.ServicesMailInterface{router, other, router})
	zone.addTarget("label", zone.apex, dnsTlsaOwner("mx", zone.apex), "TLSA", "3 1 1 "+strings.Repeat("A", 64))
	hosts := []string{"in.shop.example.", "mx.shop.example."}
	zone.addCustomDomain(domain, "token", "off", "", "", hosts)
	want := map[string]string{
		"in.shop.example. A":             "192.0.2.2",
		"in.shop.example. AAAA":          "2001:db8::2",
		"mx.shop.example. A":             "192.0.2.2",
		"mx.shop.example. AAAA":          "2001:db8::2",
		"mta-sts.shop.example. A":        "192.0.2.1\n192.0.2.2",
		"mta-sts.shop.example. AAAA":     "2001:db8::1\n2001:db8::2",
		"_25._tcp.mx.shop.example. TLSA": zone.targets[0].Want,
		"_25._tcp.in.shop.example. TLSA": zone.targets[0].Want,
		"b.shop.example. MX":             "10 in.shop.example.\n10 mx.shop.example.",
		"b.shop.example. TXT":            "v=spf1 include:_spf.zone.example ~all",
	}
	for _, target := range zone.targets {
		zone.checks[target.id()] = &mailDnsCheck{
			domain: domain, kind: target.Kind, lastCheck: now,
			MailRecord: MailRecord{Owner: target.Owner, Type: target.Type, Want: target.Want, Have: "192.0.2.99"},
		}
	}
	zone.addresses = mailDnsAddresses{}
	if !zone.strictCopy(domain, hosts, now) {
		t.Fatal("complete address evidence was refused")
	}
	custom := &mailDnsCustom{domain: domain, token: "token", management: "off"}
	for _, row := range zone.copyRecords(custom, []string{"delegate"}, "ns", hosts) {
		key := row.Owner + " " + row.Type
		if expected, ok := want[key]; ok {
			if row.Want != expected {
				t.Fatalf("%s = %q, want %q", key, row.Want, expected)
			}
			delete(want, key)
		}
		if row.Owner == "mta-sts.shop.example." && row.Type == "CNAME" || row.Owner == "shop.example." || row.Want == "192.0.2.99" {
			t.Fatalf("unsafe copy %+v", row)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing copies %v", want)
	}
	if zone.strictCopy(domain, hosts, now.Add(DefaultMailDnsSettings().StaleAfter+time.Second)) ||
		zone.strictCopy(domain, hosts[:1], now) || zone.strictCopy(domain, hosts, now.Add(-time.Second)) {
		t.Fatal("stale, changed or future host evidence was accepted")
	}
	row := zone.checks[mailDnsKey{domain: domain, owner: hosts[0], rrtype: "A"}]
	for _, bad := range []string{"", "192.0.2.99", "2001:db8::2", "192.0.2.2\n192.0.2.2"} {
		row.Want = bad
		if zone.strictCopy(domain, hosts, now) {
			t.Fatalf("invalid router set %q", bad)
		}
	}
}

// Mismatched owners, ambiguous addresses and incomplete families cannot yield strict copies.
func TestMailDnsStrictScope(t *testing.T) {
	zone := &mailDnsSnapshot{root: "zone.example.", apex: "team.zone.example."}
	row := &DnsCustomHostRow{Host: "in.shop.example", Root: zone.root, Owner: "mx." + zone.apex, State: sidecar.DnsCustomHostStateActive}
	hosts, ok := zone.strictHosts("shop.example", []*DnsCustomHostRow{row})
	if !ok || len(hosts) != 1 || hosts[0] != "in.shop.example." {
		t.Fatalf("active hosts %v, %v", hosts, ok)
	}
	if hosts, ok := zone.strictHosts("other.example", []*DnsCustomHostRow{row}); !ok || len(hosts) != 0 {
		t.Fatal("cross-domain MX")
	}
	for _, mutate := range []func(*DnsCustomHostRow){
		func(r *DnsCustomHostRow) { r.Owner = "mx.other.zone.example." },
		func(r *DnsCustomHostRow) { r.Root = "other.example." },
		func(r *DnsCustomHostRow) { r.NetworkId = server.NewId() },
	} {
		changed := *row
		mutate(&changed)
		if _, ok := zone.strictHosts("shop.example", []*DnsCustomHostRow{&changed}); ok {
			t.Fatal("substituted MX host")
		}
	}
	router := server.ServicesMailInterface{Ipv4: netip.MustParseAddr("192.0.2.2"), Ipv6: netip.MustParseAddr("2001:db8::2"), Router: true}
	for _, entries := range [][]server.ServicesMailInterface{
		nil,
		{{Ipv4: router.Ipv4, Router: true}},
		{{Ipv6: router.Ipv6, Router: true}},
		{router, {Ipv4: router.Ipv4}},
		{router, {Ipv4: netip.MustParseAddr("127.0.0.1")}},
		{router, {Ipv6: netip.MustParseAddr("fe80::1")}},
	} {
		if sets := mailDnsPublicSets(entries); sets != (mailDnsAddresses{}) {
			t.Fatalf("partial inventory %+v", sets)
		}
	}
}

// A matched host's explicit refusal guides manual setup without signing or onboarding.
func TestMailDnsManualSelectorEvidence(t *testing.T) {
	const config = `hosts:
  - identity: host.example
    name: Example
    nameserver_suffixes: [ns.example]
`
	reader := &mailDnsReader{validators: [2]string{"first", "second"}}
	identity := "host.example"
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		reply := new(dns.Msg).SetReply(query)
		q := query.Question[0]
		header := dns.RR_Header{Name: q.Name, Rrtype: q.Qtype, Class: dns.ClassINET}
		switch q.Qtype {
		case dns.TypeTXT:
			if identity != "" {
				reply.Answer = []dns.RR{&dns.TXT{Hdr: header, Txt: []string{identity}}}
			}
		case dns.TypeNS:
			reply.Answer = []dns.RR{&dns.NS{Hdr: header, Ns: "first.ns.example."}}
		default:
			t.Fatal("unexpected provider question")
		}
		return reply, nil
	}
	for _, tc := range []struct {
		identity, capability, prior, mode string
	}{
		{identity: "host.example", capability: "    ns: false\n", mode: "cname"},
		{capability: "    ns: false\n", mode: "cname"},
		{identity: "other.example", capability: "    ns: false\n", mode: "ns"},
		{identity: "host.example", mode: "ns"},
		{identity: "host.example", prior: "cname", mode: "cname"},
		{identity: "host.example", capability: "    ns: true\n", mode: "ns"},
	} {
		identity = tc.identity
		host := reader.connectHost([]byte(config+tc.capability), nil)
		if host == nil || host.SigningKey != nil {
			t.Fatal("manual host setup")
		}
		match, err := host.Discover(t.Context(), "_domainconnect.shop.example")
		custom := &mailDnsCustom{mode: tc.prior}
		if err != nil || match == nil || match.Id != "" || match.ApplyBase != "" || custom.delegation(match) != tc.mode {
			t.Fatalf("manual match %+v, %v for %+v", match, err, tc)
		}
	}
	custom := &mailDnsCustom{mode: "cname"}
	if custom.delegation(nil) != "cname" {
		t.Fatal("failed discovery undid a confirmed fallback")
	}
}
