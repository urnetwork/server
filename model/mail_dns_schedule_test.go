// Exercise the mail records reader through an in-process exchange on both address families.
package model

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/sidecar/dnsservice"
)

// Return the zone's record with synthetic router addresses for the address records served at the edge.
func mailDnsScheduleAnswers(t testing.TB, set dnsservice.DnsRecordSet) []dns.RR {
	t.Helper()
	values := set.Rdata
	switch set.Type {
	case dns.TypeA:
		values = []string{"192.0.2.21"}
	case dns.TypeAAAA:
		values = []string{"2001:db8::21"}
	}
	var answers []dns.RR
	for _, value := range values {
		record, err := dns.NewRR(fmt.Sprintf("%s 3600 IN %s %s", set.Owner, dns.TypeToString[set.Type], value))
		if err != nil {
			t.Fatal(err)
		}
		answers = append(answers, record)
	}
	return answers
}

// Every record must survive a truncated or oversized datagram at each authority. Removing the record
// must reach the same readers and change the verdict. Only the two reserved validators may recurse.
func TestMailDnsScheduleAuthorities(t *testing.T) {
	const root = "zone.example."
	const apex = "abcdefghij." + root
	const alias = "alias." + root
	settings := dnsservice.DefaultDnsSettings()
	settings.RootRecords = map[string]*dnsservice.DnsRootRecordSettings{root: {
		Glue: map[string][]string{
			"ns1": {"192.0.2.1", "2001:db8::1"},
			"ns2": {"192.0.2.2", "2001:db8::2"},
		},
	}}
	settings.MailValidators = []string{"127.0.0.1:5301", "[::1]:5302"}
	reader, ok := MailDnsReaderFor(root, settings).(*mailDnsReader)
	if !ok {
		t.Fatal("missing reader")
	}
	wantCalls := []string{
		"192.0.2.1:53/udp", "192.0.2.1:53/tcp", "[2001:db8::1]:53/udp", "[2001:db8::1]:53/tcp",
		"192.0.2.2:53/udp", "192.0.2.2:53/tcp", "[2001:db8::2]:53/udp", "[2001:db8::2]:53/tcp",
		"127.0.0.1:5301/udp", "[::1]:5302/udp",
	}
	run := func(kind string, domain string, sets []dnsservice.DnsRecordSet) {
		t.Helper()
		if len(sets) == 0 {
			t.Fatalf("empty %s zone", kind)
		}
		for _, set := range sets {
			q := MailDnsQuestion{Domain: strings.TrimSuffix(domain, "."), Kind: kind, Owner: set.Owner,
				Type: dns.TypeToString[set.Type], Want: mailDnsValues(&set), Private: true}
			answers := mailDnsScheduleAnswers(t, set)
			for _, state := range []string{"ok", "missing"} {
				var calls []string
				want := wantCalls
				include := state == "ok" && q.Type == "TXT" && q.Owner == "b."+domain
				if include {
					want = slices.Concat(wantCalls[:8], []string{
						"127.0.0.1:5301/udp", "127.0.0.1:5301/include", "[::1]:5302/udp", "[::1]:5302/include",
					})
				}
				reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
					recursive := slices.Contains(settings.MailValidators, endpoint)
					if include && len(query.Question) == 1 && query.Question[0].Name == "_spf."+root {
						if !recursive || !query.RecursionDesired || query.IsEdns0() == nil || query.Question[0].Qtype != dns.TypeTXT || transport != "udp" {
							t.Fatalf("unexpected SPF include at %s: %v", endpoint, query)
						}
						calls = append(calls, endpoint+"/include")
						reply := new(dns.Msg).SetReply(query)
						reply.Answer = mailDnsScheduleAnswers(t, dnsservice.DnsRecordSet{
							Owner: "_spf." + root, Type: dns.TypeTXT, Rdata: []string{`"v=spf1 -all"`},
						})
						return reply, nil
					}
					calls = append(calls, endpoint+"/"+transport)
					if len(query.Question) != 1 || query.Question[0].Name != q.Owner || query.Question[0].Qtype != set.Type ||
						query.RecursionDesired != recursive || (query.IsEdns0() != nil) != recursive {
						t.Fatalf("unexpected %s question at %s: %v", q.Type, endpoint, query)
					}
					reply := new(dns.Msg).SetReply(query)
					reply.Authoritative = !recursive
					switch {
					case !recursive && transport == "udp" && endpoint == "[2001:db8::2]:53":
						// An oversized response also requires a retry when the truncation bit is clear.
						reply.Extra = []dns.RR{&dns.TXT{Hdr: dns.RR_Header{Name: q.Owner, Rrtype: dns.TypeTXT, Class: dns.ClassINET},
							Txt: []string{strings.Repeat("a", 250), strings.Repeat("b", 250)}}}
					case !recursive && transport == "udp":
						reply.Truncated = true
					case state == "ok":
						reply.Answer = answers
					}
					return reply, nil
				}
				evidence := reader.ReadMailRecord(t.Context(), q)
				if !slices.Equal(calls, want) || len(evidence.Authorities) != 4 {
					t.Fatalf("%s %s %s: calls %v, evidence %+v", q.Owner, q.Type, state, calls, evidence)
				}
				for _, observed := range slices.Concat(evidence.Authorities, evidence.Validators[:]) {
					if observed.State != state || state == "ok" && observed.ReplacedTtl != time.Hour {
						t.Fatalf("%s %s expected %s, got %+v", q.Owner, q.Type, state, observed)
					}
				}
			}
		}
	}
	ttl := &settings.Ttl
	for _, state := range []*DnsZoneState{
		{Root: root, Apex: apex, MailPolicy: dnsTestMailPolicy()},
		{Root: root, Apex: apex, Mail: true, MailPolicy: dnsTestMailPolicy()},
	} {
		run("label", apex, testDnsSystemRecords(t, state, ttl))
	}
	run("alias", alias, testDnsSystemRecords(t, &DnsZoneState{Root: root, Apex: alias, Mail: true}, ttl))
	scope, err := DnsScopeRecords(&DnsScopeState{Root: root, Apex: apex, Scope: "eng", Mail: true, MailPolicy: dnsTestMailPolicy()}, ttl)
	if err != nil {
		t.Fatal(err)
	}
	run("scope", "eng."+apex, scope)

	settings.MailValidators[1] = settings.MailValidators[0]
	if MailDnsReaderFor(root, settings) != nil {
		t.Fatal("duplicate validator accepted")
	}
}

// A stale authority and a stale recursive cache survive the change together. The old
// answer's lifetime and the two failures an hour apart are independent requirements.
func TestMailDnsSchedulePropagation(t *testing.T) {
	const apex = "label.zone.example."
	q := MailDnsQuestion{Kind: "label", Owner: apex, Domain: strings.TrimSuffix(apex, "."), Type: "MX", Want: "10 mx." + apex}
	reader := &mailDnsReader{authorities: []string{"ns1", "ns2"}, validators: [2]string{"inside", "outside"}}
	behind := true
	reader.exchange = func(ctx context.Context, query *dns.Msg, endpoint, transport string) (*dns.Msg, error) {
		reply := new(dns.Msg).SetReply(query)
		reply.Authoritative = !query.RecursionDesired
		mx := &dns.MX{Hdr: dns.RR_Header{Name: apex, Rrtype: dns.TypeMX, Class: dns.ClassINET, Ttl: 60},
			Preference: 10, Mx: "mx." + apex}
		if behind && (endpoint == "ns2" || endpoint == "outside") {
			mx.Hdr.Ttl, mx.Preference, mx.Mx = 3600, 0, "."
		}
		reply.Answer = []dns.RR{mx}
		return reply, nil
	}
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	limits := DefaultMailDnsSettings()
	row := &mailDnsCheck{domain: q.Domain, kind: q.Kind, MailRecord: MailRecord{Owner: apex, Type: q.Type, Want: q.Want}}
	evidence := reader.ReadMailRecord(t.Context(), q)
	if len(evidence.Authorities) != 2 || evidence.Authorities[1].Have != "0 ." || evidence.Validators[1].Have != "0 ." {
		t.Fatalf("stale responses %+v", evidence)
	}
	row.grace(limits, now, evidence.Authorities[1])
	for _, step := range []struct {
		after  time.Duration
		state  string
		prompt string
	}{
		{after: time.Hour - time.Millisecond, state: "propagating", prompt: "hidden"},
		{after: time.Hour, state: "wrong", prompt: "hidden"},
		{after: 2*time.Hour - time.Millisecond, state: "wrong", prompt: "hidden"},
		{after: 2 * time.Hour, state: "wrong", prompt: "ours"},
		{after: 2*time.Hour + time.Minute, state: "ok", prompt: "hidden"},
	} {
		behind = step.after <= 2*time.Hour
		at := now.Add(step.after)
		row.observe(limits, at, row.finding(at, reader.ReadMailRecord(t.Context(), q)))
		if prompt := row.prompt(limits, true); row.State != step.state || prompt != step.prompt {
			t.Fatalf("after %v got %s and %s, want %s and %s", step.after, row.State, prompt, step.state, step.prompt)
		}
	}
}
