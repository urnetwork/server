// Exercise the entire sender policy through synthetic private DNS exchanges.
package model

import (
	"context"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"
)

// Configure two senders out of order to exercise the DNS host's canonical list.
func mailDnsSpfTestReader(t *testing.T) *mailDnsReader {
	t.Helper()
	settings := dnsservice.DefaultDnsSettings()
	settings.MailValidators = []string{"127.0.0.1:5301", "[::1]:5302"}
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{"zone.example.": {
		Glue: map[string][]string{"ns1": {"192.0.2.1"}, "ns2": {"192.0.2.2"}},
	}}
	if err := settings.SetSendingAddresses([]dnsservice.DnsSendingAddress{
		{Address: netip.MustParseAddr("192.0.2.11"), Name: "o2.sender.example"},
		{Address: netip.MustParseAddr("192.0.2.10"), Name: "o1.sender.example"},
	}); err != nil {
		t.Fatal(err)
	}
	reader, ok := MailDnsReaderFor("zone.example", settings).(*mailDnsReader)
	if !ok {
		t.Fatal("missing SPF reader")
	}
	return reader
}

// Return a single record split into two character strings.
func mailDnsSpfTxt(owner, text string) *dns.TXT {
	middle := len(text) / 2
	return &dns.TXT{
		Hdr: dns.RR_Header{Name: owner, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 300},
		Txt: []string{text[:middle], text[middle:]},
	}
}

// A correct bounce record can still authorize the wrong addresses. Each site
// must evaluate its own include, including terms after the first sender.
func TestMailDnsSpfIncludedSenders(t *testing.T) {
	const shared = "_spf.zone.example."
	const valid = "v=spf1 ip4:192.0.2.10 ip4:192.0.2.11 -all"
	q := MailDnsQuestion{Kind: "label", Domain: "tenant.zone.example", Owner: "b.tenant.zone.example.",
		Type: "TXT", Want: "v=spf1 include:_spf.zone.example ~all"}
	reader := mailDnsSpfTestReader(t)
	for _, test := range []struct {
		name   string
		values []string
		state  string
	}{
		{name: "canonical", values: []string{valid, "v=spf10 unrelated"}, state: "ok"},
		{name: "duplicate", values: []string{valid, valid}, state: "wrong"},
		{name: "missing", state: "wrong"},
		{name: "wrong sender", values: []string{"v=spf1 ip4:192.0.2.10 ip4:192.0.2.12 -all"}, state: "wrong"},
		{name: "missing sender", values: []string{"v=spf1 ip4:192.0.2.10 -all"}, state: "wrong"},
		{name: "wide prefix", values: []string{"v=spf1 ip4:192.0.2.10/24 -all"}, state: "wrong"},
		{name: "syntax", values: []string{"v=spf1 ip4:192.0.2.10 ip4:broken -all"}, state: "wrong"},
		{name: "soft fail", values: []string{"v=spf1 ip4:192.0.2.10 ~all"}, state: "wrong"},
		{name: "redirect", values: []string{valid + " redirect=elsewhere.example"}, state: "wrong"},
		{name: "cycle", values: []string{q.Want}, state: "wrong"},
		{name: "macro", values: []string{"v=spf1 include:%{d}.example -all"}, state: "wrong"},
		{name: "lookup limit", values: []string{"v=spf1 ip4:192.0.2.10" + strings.Repeat(" a", 11) + " -all"}, state: "wrong"},
		{name: "void limit", values: []string{"v=spf1 ip4:192.0.2.10" + strings.Repeat(" exists:none.example", 3) + " -all"}, state: "wrong"},
		{name: "size limit", values: []string{"v=spf1 " + strings.Repeat("x", 440) + " -all"}, state: "wrong"},
		{name: "timeout", state: "unreachable"},
		{name: "bad signature", state: "bogus"},
	} {
		var includes []string
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			question := query.Question[0]
			reply := new(dns.Msg).SetReply(query)
			if question.Qtype != dns.TypeTXT {
				t.Fatalf("%s unexpected lookup %v", test.name, question)
			}
			if question.Name == q.Owner {
				reply.Authoritative = !query.RecursionDesired
				reply.Answer = []dns.RR{mailDnsSpfTxt(q.Owner, q.Want)}
				return reply, nil
			}
			if question.Name != shared || !query.RecursionDesired || !slices.Contains(reader.validators[:], endpoint) {
				t.Fatalf("%s unauthorized lookup %s at %s", test.name, question.Name, endpoint)
			}
			if transport == "udp" {
				includes = append(includes, endpoint)
			}
			if endpoint == reader.validators[0] {
				reply.Answer = []dns.RR{mailDnsSpfTxt(shared, valid)}
				return reply, nil
			}
			switch test.name {
			case "timeout":
				return nil, context.DeadlineExceeded
			case "bad signature":
				reply.Rcode = dns.RcodeServerFailure
				reply.SetEdns0(1232, true)
				reply.IsEdns0().Option = []dns.EDNS0{&dns.EDNS0_EDE{InfoCode: dns.ExtendedErrorCodeDNSBogus}}
			default:
				for _, text := range test.values {
					reply.Answer = append(reply.Answer, mailDnsSpfTxt(shared, text))
				}
			}
			return reply, nil
		}
		evidence := reader.ReadMailRecord(t.Context(), q)
		second := evidence.Validators[1]
		if len(evidence.Authorities) != 2 || evidence.Authorities[0].State != "ok" || evidence.Authorities[1].State != "ok" ||
			!slices.Equal(includes, reader.validators[:]) || evidence.Validators[0].State != "ok" ||
			second.State != test.state || second.Have != q.Want || second.ReplacedTtl != 5*time.Minute ||
			test.state != "ok" && second.Reason != mailDnsSpfTarget {
			t.Fatalf("%s includes %v evidence %+v", test.name, includes, evidence)
		}
	}
}

// A HELO must not authorize a different sender or a second address family.
func TestMailDnsSpfHeloAddresses(t *testing.T) {
	reader := mailDnsSpfTestReader(t)
	q := MailDnsQuestion{Kind: "platform", Owner: "o1.sender.example.", Type: "TXT", Want: "v=spf1 a -all"}
	for _, test := range []struct {
		name    string
		address string
		ipv6    bool
		alias   bool
		state   string
	}{
		{name: "one sender", address: "192.0.2.10", state: "ok"},
		{name: "another sender", address: "192.0.2.11", state: "wrong"},
		{name: "missing", state: "wrong"},
		{name: "additional family", address: "192.0.2.10", ipv6: true, state: "wrong"},
		{name: "alias", address: "192.0.2.10", alias: true, state: "wrong"},
	} {
		var calls []string
		reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
			question := query.Question[0]
			if question.Name != q.Owner || !query.RecursionDesired || !slices.Contains(reader.validators[:], endpoint) {
				t.Fatalf("unexpected lookup %v at %s", question, endpoint)
			}
			calls = append(calls, endpoint+"/"+dns.TypeToString[question.Qtype])
			reply := new(dns.Msg).SetReply(query)
			header := dns.RR_Header{Name: q.Owner, Rrtype: question.Qtype, Class: dns.ClassINET}
			switch question.Qtype {
			case dns.TypeTXT:
				reply.Answer = []dns.RR{mailDnsSpfTxt(q.Owner, q.Want)}
			case dns.TypeA:
				if test.address != "" {
					reply.Answer = []dns.RR{&dns.A{Hdr: header, A: net.ParseIP(test.address)}}
				}
			case dns.TypeAAAA:
				if test.ipv6 {
					reply.Answer = []dns.RR{&dns.AAAA{Hdr: header, AAAA: net.ParseIP("2001:db8::11")}}
				}
				if test.alias {
					header.Rrtype = dns.TypeCNAME
					reply.Answer = []dns.RR{&dns.CNAME{Hdr: header, Target: "outside.example."}}
				}
			default:
				t.Fatalf("unexpected query type %d", question.Qtype)
			}
			return reply, nil
		}
		evidence := reader.ReadMailRecord(t.Context(), q)
		var want []string
		for _, endpoint := range reader.validators {
			want = append(want, endpoint+"/TXT", endpoint+"/A")
			if test.address == "192.0.2.10" {
				want = append(want, endpoint+"/AAAA")
			}
		}
		if !slices.Equal(calls, want) || evidence.Validators[0].State != test.state || evidence.Validators[1].State != test.state {
			t.Fatalf("%s calls %v evidence %+v", test.name, calls, evidence)
		}
	}
}

// Neither an unsupported policy nor a former owner's record may select
// another DNS name. An empty wildcard sender set requires no further lookup.
func TestMailDnsSpfLookupScope(t *testing.T) {
	reader := mailDnsSpfTestReader(t)
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		t.Fatalf("unexpected query %v at %s", query.Question, endpoint)
		return nil, nil
	}
	for _, test := range []struct {
		owner    string
		text     string
		departed bool
		state    string
	}{
		{owner: "*.zone.example.", text: "v=spf1 -all", state: "ok"},
		{owner: "_spf.zone.example.", text: "v=spf1 ip4:192.0.2.10 ip4:192.0.2.11 -all", state: "ok"},
		{owner: "_spf.zone.example.", text: "v=spf1 ip4:192.0.2.11/24 -all", state: "wrong"},
		{owner: "b.zone.example.", text: "v=spf1 include:_spf.outside.example ~all", state: "wrong"},
		{owner: "b.zone.example.", text: "v=spf1 include:_spf.zone.example -all", state: "wrong"},
		{owner: "b.zone.example.", text: "v=spf1 include:_spf.zone.example ~all", departed: true, state: "ok"},
	} {
		q := MailDnsQuestion{Domain: "zone.example", Owner: test.owner, Type: "TXT", Want: test.text, Departed: test.departed}
		result := MailDnsObservation{State: "ok", Have: q.Want}
		reader.checkMailDnsSpf(t.Context(), q, reader.validators[0], &result)
		if result.State != test.state {
			t.Fatalf("%s %s got %+v", test.owner, test.text, result)
		}
	}
}

// An outage of a shared sender list is visible, but never starts a customer
// repair or shortens the retry window for a later fault in the bounce record.
func TestMailDnsSpfSharedOutageRecovery(t *testing.T) {
	settings := DefaultMailDnsSettings()
	start := time.Unix(100, 0)
	for _, kind := range []string{"custom", "label"} {
		for _, state := range []string{"wrong", "bogus", "unreachable"} {
			check := mailDnsCheck{kind: kind}
			check.Type, check.Owner = "TXT", "b.tenant.example."
			shared := MailDnsObservation{State: state, Reason: mailDnsSpfTarget, Have: "v=spf1 include:_spf.zone.example ~all"}
			evidence := MailDnsEvidence{
				Authorities: []MailDnsObservation{{State: "ok", Have: shared.Have}},
				Validators:  [2]MailDnsObservation{shared, shared},
			}
			// hidden at first as any other, then the operators' for everyone, never a person's own fault
			for index, elapsed := range []time.Duration{0, settings.SecondRetry} {
				now := start.Add(elapsed)
				prompt := []string{"hidden", "ours"}[index]
				check.observe(settings, now, check.finding(now, evidence))
				if check.State != state || check.Have != shared.Have || check.persistent(settings) ||
					check.prompt(settings, true) != prompt || check.prompt(settings, false) != prompt {
					t.Fatalf("shared %s %s %+v", kind, state, check)
				}
			}
			now := start.Add(2 * settings.SecondRetry)
			fault := MailDnsObservation{State: "wrong", Reason: "unexpected_value", Have: "v=spf1 +all"}
			check.observe(settings, now, fault)
			if check.prompt(settings, true) != "hidden" || check.failCount != 1 {
				t.Fatal("shared fault consumed the domain's retry")
			}
			check.observe(settings, now.Add(settings.FirstRetry), fault)
			if kind == "custom" && (check.prompt(settings, true) != "fix" || check.prompt(settings, false) != "ask_admin") ||
				kind == "label" && check.prompt(settings, true) != "ours" {
				t.Fatalf("missing independent %s fault %+v", kind, check)
			}
			check.observe(settings, now.Add(2*settings.FirstRetry), MailDnsObservation{State: "ok", Have: shared.Have})
			if check.prompt(settings, true) != "hidden" || check.firstFail != nil || check.lastPass == nil {
				t.Fatalf("failed recovery %+v", check)
			}
		}
	}
}
