package dnswatch

import (
	"context"
	"errors"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A resolver that answers from a table of questions, or fails the ones it is
// told to. A question it does not hold has no records. It records what was
// asked. Safe for concurrent use.
type tableResolver struct {
	answers map[question][]Record
	failed  map[question]bool
	asked   chan question
}

func (self *tableResolver) Lookup(ctx context.Context, name string, recordType RecordType) ([]Record, error) {
	one := question{name: normalizeName(name), recordType: recordType}
	if self.asked != nil {
		self.asked <- one
	}
	if self.failed[one] {
		return nil, &ServerError{Reason: "serverfailure"}
	}
	return slices.Clone(self.answers[one]), nil
}

// The synthetic lb's addresses (documentation ranges).
var (
	testLbV4 = []string{"192.0.2.70", "192.0.2.84"}
	testLbV6 = []string{"2001:db8:5870::1"}
)

func testLbAddresses() []netip.Addr {
	addresses := []netip.Addr{}
	for _, value := range append(slices.Clone(testLbV4), testLbV6...) {
		addresses = append(addresses, netip.MustParseAddr(value))
	}
	return addresses
}

// Answers as a recursive resolver serves them, keyed by question.
type testAnswers map[question][]Record

// Sets the records of name's question of recordType: each value a record of
// that type at name.
func (self testAnswers) set(name string, recordType RecordType, values ...string) {
	records := []Record{}
	for _, value := range values {
		records = append(records, Record{Name: name, Type: recordType, Data: value})
	}
	self[question{name: name, recordType: recordType}] = records
}

// A proxied name: Cloudflare's addresses and an HTTPS record, no CNAME.
func (self testAnswers) proxied(name string) {
	self.set(name, TypeA, "104.16.132.229", "172.66.40.118")
	self.set(name, TypeAaaa, "2606:4700:3108::ac42:2876")
	self.set(name, TypeHttps, "1 .")
	delete(self, question{name: name, recordType: TypeCname})
}

// A CNAME at name to target, as a recursive resolver answers each question:
// the CNAME, then the target's records of the type.
func (self testAnswers) cname(name string, target string, targetV4 string, targetHttps bool) {
	cnameRecord := Record{Name: name, Type: TypeCname, Data: target}
	self[question{name: name, recordType: TypeCname}] = []Record{cnameRecord}
	self[question{name: name, recordType: TypeA}] = []Record{cnameRecord, {Name: target, Type: TypeA, Data: targetV4}}
	self[question{name: name, recordType: TypeAaaa}] = []Record{cnameRecord}
	https := []Record{cnameRecord}
	if targetHttps {
		https = append(https, Record{Name: target, Type: TypeHttps, Data: "1 ."})
	}
	self[question{name: name, recordType: TypeHttps}] = https
}

// The CAA records the apex of a Cloudflare zone of ours serves, as
// beingyour.com's authoritative servers answered on 2026-12-09 with our eight
// records in the zone: Cloudflare's ten, which stand in for our letsencrypt.org,
// pki.goog and ssl.com records, and our two sectigo.com records.
func testCloudflareServedCaa() []string {
	return []string{
		"0 issue comodoca.com",
		"0 issue digicert.com; cansignhttpexchanges=yes",
		"0 issue letsencrypt.org",
		"0 issue pki.goog; cansignhttpexchanges=yes",
		"0 issue sectigo.com",
		"0 issue ssl.com",
		"0 issuewild comodoca.com",
		"0 issuewild digicert.com; cansignhttpexchanges=yes",
		"0 issuewild letsencrypt.org",
		"0 issuewild pki.goog; cansignhttpexchanges=yes",
		"0 issuewild sectigo.com",
		"0 issuewild ssl.com",
	}
}

// After the CAA records' pending window (DefaultDomains' CaaPendingUntil): a
// missing record is a change.
var testAfterCaaPending = time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)

// The CAA records the apex of bringyour.com and ur.network serves.
func testRoute53ServedCaa() []string {
	return []string{"0 issue letsencrypt.org", "0 issuewild letsencrypt.org", "0 issue amazon.com"}
}

// What public DNS served for DefaultDomains on 2026-12-09, once the CAA
// records were added, with synthetic lb and vendor addresses.
func testPublishedAnswers() testAnswers {
	answers := testAnswers{}
	marioSierra := []string{"mario.ns.cloudflare.com", "sierra.ns.cloudflare.com"}
	gregMary := []string{"greg.ns.cloudflare.com", "mary.ns.cloudflare.com"}
	googleMx := []string{"1 aspmx.l.google.com", "5 alt1.aspmx.l.google.com", "5 alt2.aspmx.l.google.com", "10 alt3.aspmx.l.google.com", "10 alt4.aspmx.l.google.com"}
	for _, zone := range []string{"ur.io", "ur.xyz", "ww.dev", "vpn.dev", "lag.dev", "privacytxt.dev", "bringyour.dev", "bringyour.app", "bringyour.info", "bringyour.tools", "beingyour.com"} {
		answers.set(zone, TypeCaa, testCloudflareServedCaa()...)
	}
	for _, zone := range []string{"bringyour.com", "ur.network"} {
		answers.set(zone, TypeCaa, testRoute53ServedCaa()...)
	}

	answers.set("ur.io", TypeNs, marioSierra...)
	answers.set("ur.io", TypeMx, googleMx...)
	answers.set("ur.io", TypeDs, "2371 13 2 924BD455EF2D242DB9A9F76DB1077CD169408A83C318DF5EAB6A9F9ACF25FDAA")
	for _, name := range []string{"ur.io", "www.ur.io", "docs.ur.io", "apt.ur.io", "altstore.ur.io", "feedback.ur.io"} {
		answers.proxied(name)
	}
	// Stripe's target serves an HTTPS record of its own, which is not one at
	// pay.ur.io
	answers.cname("pay.ur.io", "hosted-checkout.stripecdn.com", "198.51.100.7", true)
	answers.cname("shop.ur.io", "shops.myshopify.com", "198.51.100.8", false)
	answers.cname("status.ur.io", "stats.uptimerobot.com", "198.51.100.9", false)
	// the SES Easy DKIM CNAMEs, a CNAME question answered with the CNAME alone
	for _, token := range []string{"gspi5d42v3dgu44z3hxw3oxbrpthkf7n", "w4g7i33vibzg67arjy7ydpmh3pvovx5q", "ywtbmhsmtal5cw5xesw5h2sch5ca3dha"} {
		answers.set(token+"._domainkey.ur.io", TypeCname, token+".dkim.amazonses.com")
	}

	answers.set("ur.xyz", TypeNs, marioSierra...)
	answers.set("ur.xyz", TypeMx, "10 smtp.google.com")
	answers.proxied("ur.xyz")
	answers.proxied("www.ur.xyz")

	answers.set("ww.dev", TypeNs, gregMary...)
	answers.proxied("ww.dev")
	answers.proxied("www.ww.dev")

	answers.set("vpn.dev", TypeNs, gregMary...)

	answers.set("lag.dev", TypeNs, gregMary...)
	// the flattened apex: main-lb's addresses, no CNAME
	answers.set("lag.dev", TypeA, testLbV4[1])
	answers.set("lag.dev", TypeAaaa, testLbV6[0])
	answers.cname("www.lag.dev", "main-lb.bringyour.com", testLbV4[0], false)

	answers.set("privacytxt.dev", TypeNs, marioSierra...)
	answers.set("privacytxt.dev", TypeA, "185.199.108.153", "185.199.109.153", "185.199.110.153", "185.199.111.153")
	answers.set("privacytxt.dev", TypeAaaa, "2606:50c0:8000::153", "2606:50c0:8001::153", "2606:50c0:8002::153", "2606:50c0:8003::153")
	answers.cname("www.privacytxt.dev", "bringyour.github.io", "185.199.108.153", false)

	answers.set("bringyour.dev", TypeNs, gregMary...)
	for _, name := range []string{"bringyour.app", "bringyour.info", "bringyour.tools", "beingyour.com"} {
		answers.set(name, TypeNs, marioSierra...)
	}

	answers.set("bringyour.com", TypeNs, "ns-1368.awsdns-43.org", "ns-1657.awsdns-15.co.uk", "ns-488.awsdns-61.com", "ns-864.awsdns-44.net")
	answers.set("bringyour.com", TypeMx, "1 smtp.google.com")
	answers.set("api.bringyour.com", TypeA, testLbV4[0])
	answers.set("api.bringyour.com", TypeAaaa, testLbV6[0])
	answers.set("connect.bringyour.com", TypeA, testLbV4[1])
	answers.set("connect.bringyour.com", TypeAaaa, testLbV6[0])
	for _, token := range []string{"6echbnd7jeo36uwd3ojerq6i5ehq6fvi", "pmdt3cpurlu62vzo442vcyo3coelzmzs", "yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5"} {
		answers.set(token+"._domainkey.bringyour.com", TypeCname, token+".dkim.amazonses.com")
	}

	answers.set("ur.network", TypeNs, "ns-1136.awsdns-14.org", "ns-136.awsdns-17.com", "ns-1883.awsdns-43.co.uk", "ns-656.awsdns-18.net")
	answers.set("ur.network", TypeMx, append(slices.Clone(googleMx), "15 o4r6wjsase2nc7g3bauhendonptira2vwvrxxnuhmw7fcvcujxga.mx-verification.google.com")...)
	answers.set("ur.network", TypeA, testLbV4[1])
	answers.set("ur.network", TypeAaaa, testLbV6[0])
	return answers
}

// Every check of every default domain, as resolver answers them.
func testCheckAll(resolver Resolver, inputs *Inputs, authoritative bool) []Result {
	results := []Result{}
	for _, domain := range DefaultDomains() {
		results = append(results, CheckDomain(context.Background(), resolver, domain, inputs, &CheckSettings{
			Authoritative: authoritative,
			Concurrency:   4,
		})...)
	}
	return results
}

// The results that are not matches, as "name type outcome: detail".
func testNotMatching(results []Result) []string {
	lines := []string{}
	for _, result := range results {
		if result.Outcome != OutcomeMatch {
			lines = append(lines, result.Name+" "+string(result.Type)+" "+string(result.Outcome)+": "+result.Detail)
		}
	}
	return lines
}

// The published records match every check, from a recursive resolver and from
// an authority; an authority is never asked for DS, which its parent serves.
// A vendor's own HTTPS record behind a CNAME is not an HTTPS record at our
// name.
func TestCheckDomainPublishedRecordsMatch(t *testing.T) {
	for _, authoritative := range []bool{false, true} {
		resolver := &tableResolver{answers: testPublishedAnswers(), asked: make(chan question, 4096)}
		results := testCheckAll(resolver, &Inputs{LbAddresses: testLbAddresses(), Now: testAfterCaaPending}, authoritative)
		close(resolver.asked)
		if lines := testNotMatching(results); 0 < len(lines) {
			t.Fatalf("authoritative=%t: %s", authoritative, strings.Join(lines, "\n"))
		}
		dsAsked := 0
		for one := range resolver.asked {
			if one.recordType == TypeDs {
				dsAsked += 1
			}
		}
		if authoritative && dsAsked != 0 || !authoritative && dsAsked != len(DefaultDomains()) {
			t.Fatalf("authoritative=%t asked DS %d times", authoritative, dsAsked)
		}
		// every domain's apex checks, each key name's CNAME, HTTPS and, unless
		// it follows a vendor, its A and AAAA, and each SES DKIM CNAME
		want := 0
		dkim := 0
		for _, domain := range DefaultDomains() {
			want += 3
			if !authoritative {
				want += 1
			}
			for _, name := range domain.Names {
				want += 2
				if name.Addresses != AddressFollow {
					want += 2
				}
			}
			want += len(domain.SesDkimTokens)
			dkim += len(domain.SesDkimTokens)
		}
		if len(results) != want {
			t.Fatalf("authoritative=%t: %d results, want %d", authoritative, len(results), want)
		}
		dkimResults := 0
		for _, result := range results {
			if result.Type == TypeDkim {
				dkimResults += 1
			}
		}
		if dkim != 6 || dkimResults != dkim {
			t.Fatalf("authoritative=%t: %d DKIM results of %d tokens, want 6", authoritative, dkimResults, dkim)
		}
	}
}

// Each change an attacker or a mistake could make is the mismatch of the
// check it changes, with the served and expected values, and no other.
func TestCheckDomainReportsEachChange(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(answers testAnswers)
		want   []string
	}{
		{
			name: "ur.io delegated elsewhere",
			change: func(answers testAnswers) {
				answers.set("ur.io", TypeNs, "ns1.attacker.example", "ns2.attacker.example")
			},
			want: []string{"ur.io NS mismatch: served [ns1.attacker.example ns2.attacker.example] want [mario.ns.cloudflare.com sierra.ns.cloudflare.com]"},
		},
		{
			name: "ur.io mail repointed",
			change: func(answers testAnswers) {
				answers.set("ur.io", TypeMx, "10 mx.attacker.example")
			},
			want: []string{"ur.io MX mismatch: served [10 mx.attacker.example] want [1 aspmx.l.google.com 10 alt3.aspmx.l.google.com 10 alt4.aspmx.l.google.com 5 alt1.aspmx.l.google.com 5 alt2.aspmx.l.google.com]"},
		},
		{
			name: "a parked domain receives mail",
			change: func(answers testAnswers) {
				answers.set("beingyour.com", TypeMx, "10 mx.attacker.example")
			},
			want: []string{"beingyour.com MX mismatch: served [10 mx.attacker.example] want []"},
		},
		{
			name: "a CA added to CAA",
			change: func(answers testAnswers) {
				answers.set("bringyour.com", TypeCaa, append(testRoute53ServedCaa(), "0 issue ca.example")...)
			},
			want: []string{"bringyour.com CAA mismatch: served [0 issue amazon.com 0 issue ca.example 0 issue letsencrypt.org 0 issuewild letsencrypt.org] want [0 issue amazon.com 0 issue letsencrypt.org 0 issuewild letsencrypt.org]"},
		},
		{
			name: "CAA removed from a Cloudflare zone",
			change: func(answers testAnswers) {
				answers.set("ur.xyz", TypeCaa)
			},
			want: []string{"ur.xyz CAA mismatch: served [] want [0 issue comodoca.com 0 issue digicert.com; cansignhttpexchanges=yes 0 issue letsencrypt.org 0 issue pki.goog; cansignhttpexchanges=yes 0 issue sectigo.com 0 issue ssl.com 0 issuewild comodoca.com 0 issuewild digicert.com; cansignhttpexchanges=yes +4]"},
		},
		{
			name: "Cloudflare's own CAA records gone, ours served",
			change: func(answers testAnswers) {
				answers.set("ww.dev", TypeCaa, "0 issue letsencrypt.org", "0 issue pki.goog", "0 issue sectigo.com", "0 issue ssl.com",
					"0 issuewild letsencrypt.org", "0 issuewild pki.goog", "0 issuewild sectigo.com", "0 issuewild ssl.com")
			},
			want: []string{"ww.dev CAA mismatch: served [0 issue letsencrypt.org 0 issue pki.goog 0 issue sectigo.com 0 issue ssl.com 0 issuewild letsencrypt.org 0 issuewild pki.goog 0 issuewild sectigo.com 0 issuewild ssl.com] want [0 issue comodoca.com 0 issue digicert.com; cansignhttpexchanges=yes 0 issue letsencrypt.org 0 issue pki.goog; cansignhttpexchanges=yes 0 issue sectigo.com 0 issue ssl.com 0 issuewild comodoca.com 0 issuewild digicert.com; cansignhttpexchanges=yes +4]"},
		},
		{
			name: "DS changed",
			change: func(answers testAnswers) {
				answers.set("ur.io", TypeDs, "1 13 2 ABCD")
			},
			want: []string{"ur.io DS mismatch: served [1 13 2 ABCD] want [2371 13 2 924BD455EF2D242DB9A9F76DB1077CD169408A83C318DF5EAB6A9F9ACF25FDAA]"},
		},
		{
			name: "the apex unproxied, flattened to another origin",
			change: func(answers testAnswers) {
				answers.set("ur.io", TypeA, "203.0.113.5")
				answers.set("ur.io", TypeAaaa, "2001:db8:bad::5")
				answers.set("ur.io", TypeHttps)
			},
			want: []string{
				"ur.io A mismatch: served [203.0.113.5] outside cloudflare's ranges",
				"ur.io AAAA mismatch: served [2001:db8:bad::5] outside cloudflare's ranges",
				"ur.io HTTPS mismatch: served no HTTPS record, want one",
			},
		},
		{
			name: "www unproxied to a CNAME",
			change: func(answers testAnswers) {
				answers.cname("www.ur.io", "origin.attacker.example", "203.0.113.6", false)
			},
			want: []string{
				"www.ur.io CNAME mismatch: served [origin.attacker.example] want []",
				"www.ur.io A mismatch: served [203.0.113.6] outside cloudflare's ranges",
				"www.ur.io AAAA mismatch: served none, want cloudflare addresses",
				"www.ur.io HTTPS mismatch: served no HTTPS record, want one",
			},
		},
		{
			name: "a proxied name deleted",
			change: func(answers testAnswers) {
				answers.set("apt.ur.io", TypeA)
				answers.set("apt.ur.io", TypeAaaa)
				answers.set("apt.ur.io", TypeHttps)
			},
			want: []string{
				"apt.ur.io A mismatch: served none, want cloudflare addresses",
				"apt.ur.io AAAA mismatch: served none, want cloudflare addresses",
				"apt.ur.io HTTPS mismatch: served no HTTPS record, want one",
			},
		},
		{
			name: "the checkout repointed",
			change: func(answers testAnswers) {
				answers.cname("pay.ur.io", "checkout.attacker.example", "203.0.113.7", false)
			},
			want: []string{"pay.ur.io CNAME mismatch: served [checkout.attacker.example] want [hosted-checkout.stripecdn.com]"},
		},
		{
			name: "an HTTPS record added to a DNS-only name",
			change: func(answers testAnswers) {
				answers.set("api.bringyour.com", TypeHttps, "1 .")
			},
			want: []string{"api.bringyour.com HTTPS mismatch: served an HTTPS record, want none"},
		},
		{
			name: "the api answers a foreign address",
			change: func(answers testAnswers) {
				answers.set("api.bringyour.com", TypeA, "203.0.113.8")
			},
			want: []string{"api.bringyour.com A mismatch: served [203.0.113.8] outside the lb's addresses"},
		},
		{
			name: "a parked name starts to resolve",
			change: func(answers testAnswers) {
				answers.set("www.bringyour.tools", TypeA, "203.0.113.9")
			},
			want: []string{"www.bringyour.tools A mismatch: served [203.0.113.9] want none"},
		},
		{
			name: "github pages loses an address",
			change: func(answers testAnswers) {
				answers.set("privacytxt.dev", TypeA, "185.199.108.153", "185.199.109.153", "185.199.110.153")
			},
			want: []string{"privacytxt.dev A mismatch: served [185.199.108.153 185.199.109.153 185.199.110.153] want [185.199.108.153 185.199.109.153 185.199.110.153 185.199.111.153]"},
		},
		{
			// the 12-08 cleanup deleted ur.io's standby as dead; SES requires it
			name: "an SES standby DKIM CNAME deleted",
			change: func(answers testAnswers) {
				delete(answers, question{name: "gspi5d42v3dgu44z3hxw3oxbrpthkf7n._domainkey.ur.io", recordType: TypeCname})
			},
			want: []string{"gspi5d42v3dgu44z3hxw3oxbrpthkf7n._domainkey.ur.io DKIM mismatch: served [] want [gspi5d42v3dgu44z3hxw3oxbrpthkf7n.dkim.amazonses.com]"},
		},
		{
			name: "an SES DKIM CNAME repointed",
			change: func(answers testAnswers) {
				answers.set("yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5._domainkey.bringyour.com", TypeCname, "dkim.attacker.example")
			},
			want: []string{"yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5._domainkey.bringyour.com DKIM mismatch: served [dkim.attacker.example] want [yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5.dkim.amazonses.com]"},
		},
		{
			name: "an SES DKIM CNAME replaced by a key of its own",
			change: func(answers testAnswers) {
				answers.set("w4g7i33vibzg67arjy7ydpmh3pvovx5q._domainkey.ur.io", TypeCname)
			},
			want: []string{"w4g7i33vibzg67arjy7ydpmh3pvovx5q._domainkey.ur.io DKIM mismatch: served [] want [w4g7i33vibzg67arjy7ydpmh3pvovx5q.dkim.amazonses.com]"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			answers := testPublishedAnswers()
			c.change(answers)
			lines := testNotMatching(testCheckAll(&tableResolver{answers: answers}, &Inputs{LbAddresses: testLbAddresses(), Now: testAfterCaaPending}, false))
			if !slices.Equal(lines, c.want) {
				t.Fatalf("not matching:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(c.want, "\n"))
			}
		})
	}
}

// A question the server did not answer leaves its checks unobserved, with the
// error class, and a lb name without the lb's addresses is unobserved too:
// neither is a match or a mismatch.
func TestCheckDomainUnobserved(t *testing.T) {
	answers := testPublishedAnswers()
	resolver := &tableResolver{answers: answers, failed: map[question]bool{
		{name: "ur.io", recordType: TypeMx}: true,
	}}
	results := testCheckAll(resolver, &Inputs{}, false)
	lines := testNotMatching(results)
	want := []string{
		"ur.io MX unobserved: serverfailure",
		"lag.dev A unobserved: no_lb_addresses",
		"lag.dev AAAA unobserved: no_lb_addresses",
		"api.bringyour.com A unobserved: no_lb_addresses",
		"api.bringyour.com AAAA unobserved: no_lb_addresses",
		"connect.bringyour.com A unobserved: no_lb_addresses",
		"connect.bringyour.com AAAA unobserved: no_lb_addresses",
		"ur.network A unobserved: no_lb_addresses",
		"ur.network AAAA unobserved: no_lb_addresses",
	}
	if !slices.Equal(lines, want) {
		t.Fatalf("not matching:\n%s", strings.Join(lines, "\n"))
	}
}

// A canceled check asks nothing more and reports its unasked checks
// unobserved.
func TestCheckDomainCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	resolver := &canceledResolver{}
	results := CheckDomain(ctx, resolver, DefaultDomains()[0], &Inputs{}, &CheckSettings{Concurrency: 1})
	for _, result := range results {
		if result.Outcome != OutcomeUnobserved || result.Detail != "canceled" {
			t.Fatalf("%+v after cancellation", result)
		}
	}
	if asked := resolver.asked.Load(); asked != 0 {
		t.Fatalf("asked %d questions after cancellation", asked)
	}
}

// Fails every question with its context's error, counting them.
type canceledResolver struct {
	asked atomic.Int64
}

func (self *canceledResolver) Lookup(ctx context.Context, name string, recordType RecordType) ([]Record, error) {
	self.asked.Add(1)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return nil, errors.New("not canceled")
}

// The defaults are well formed: lower case names, nameservers for every
// domain, and a consistent rule for every key name. Each call returns new
// domains, so a caller's change never reaches another's.
func TestDefaultDomainsAreWellFormed(t *testing.T) {
	domains := DefaultDomains()
	seen := map[string]bool{}
	for _, domain := range domains {
		if domain.Name != normalizeName(domain.Name) || seen[domain.Name] {
			t.Errorf("domain %q is not normalized or repeats", domain.Name)
		}
		seen[domain.Name] = true
		if len(domain.Ns) < 2 {
			t.Errorf("%s has %d nameservers", domain.Name, len(domain.Ns))
		}
		for _, ns := range domain.Ns {
			if ns != normalizeName(ns) {
				t.Errorf("%s nameserver %q is not normalized", domain.Name, ns)
			}
		}
		// an SES Easy DKIM identity has three tokens, 32 lower case letters
		// and digits each, and every one stays published
		if len(domain.SesDkimTokens) != 0 && len(slices.Compact(slices.Sorted(slices.Values(domain.SesDkimTokens)))) != 3 {
			t.Errorf("%s has SES DKIM tokens %v, want three distinct", domain.Name, domain.SesDkimTokens)
		}
		for _, token := range domain.SesDkimTokens {
			if len(token) != 32 || strings.Trim(token, "abcdefghijklmnopqrstuvwxyz0123456789") != "" {
				t.Errorf("%s: SES DKIM token %q is not 32 lower case letters and digits", domain.Name, token)
			}
		}
		cloudflare := slices.ContainsFunc(domain.Ns, func(ns string) bool { return strings.HasSuffix(ns, ".ns.cloudflare.com") })
		if domain.CloudflareAddsCaa != cloudflare {
			t.Errorf("%s: CloudflareAddsCaa is %t for nameservers %v", domain.Name, domain.CloudflareAddsCaa, domain.Ns)
		}
		for _, value := range domain.Caa {
			fields := strings.Fields(value)
			if len(fields) < 3 || fields[0] != "0" || (fields[1] != "issue" && fields[1] != "issuewild") || strings.Contains(value, `"`) {
				t.Errorf("%s: CAA %q is not \"0 issue|issuewild value\" with the value unquoted", domain.Name, value)
			}
		}
		labels := map[string]bool{}
		for _, name := range domain.Names {
			if labels[name.Label] {
				t.Errorf("%s repeats %q", domain.Name, name.Label)
			}
			labels[name.Label] = true
			switch name.Addresses {
			case AddressCloudflare:
				if name.Cname != "" || !name.Https {
					t.Errorf("%s: a proxied name answers no CNAME and an HTTPS record", domain.Fqdn(name.Label))
				}
			case AddressFollow:
				if name.Cname == "" || name.Https {
					t.Errorf("%s: a name that follows a vendor needs its CNAME, and no HTTPS of its own", domain.Fqdn(name.Label))
				}
			case AddressExact:
				if len(name.ExactAddresses) == 0 {
					t.Errorf("%s: exact addresses are missing", domain.Fqdn(name.Label))
				}
				for _, value := range name.ExactAddresses {
					if _, err := netip.ParseAddr(value); err != nil {
						t.Errorf("%s: %v", domain.Fqdn(name.Label), err)
					}
				}
			case AddressNone, AddressLb:
			default:
				t.Errorf("%s: unknown address rule %q", domain.Fqdn(name.Label), name.Addresses)
			}
		}
	}
	domains[0].Ns[0] = "changed.example"
	if DefaultDomains()[0].Ns[0] == "changed.example" {
		t.Fatal("DefaultDomains shares its slices between calls")
	}
	domains[0].Caa[0] = "0 issue changed.example"
	if DefaultDomains()[0].Caa[0] == "0 issue changed.example" {
		t.Fatal("DefaultDomains shares its CAA records between calls")
	}
	if !slices.Equal(slices.Sorted(maps.Keys(seen)), []string{
		"beingyour.com", "bringyour.app", "bringyour.com", "bringyour.dev", "bringyour.info", "bringyour.tools",
		"lag.dev", "privacytxt.dev", "ur.io", "ur.network", "ur.xyz", "vpn.dev", "ww.dev",
	}) {
		t.Fatalf("domains = %v", slices.Sorted(maps.Keys(seen)))
	}
}

// The apex of a zone off Cloudflare serves exactly its own CAA records. A
// Cloudflare zone's apex serves Cloudflare's Universal SSL records, and of its
// own only those for a CA domain Cloudflare's don't name: Cloudflare's
// `pki.goog; cansignhttpexchanges=yes` stands in for the zone's `pki.goog`,
// while the zone's `sectigo.com` shows beside Cloudflare's comodoca.com. A
// Cloudflare zone without records of its own serves none. The served records
// are a new slice each time.
func TestServedCaa(t *testing.T) {
	own := []string{"0 issue letsencrypt.org", "0 issuewild letsencrypt.org"}
	cloudflareOwn := []string{"0 issue pki.goog", "0 issue sectigo.com", "0 issuewild letsencrypt.org"}
	for _, c := range []struct {
		name   string
		domain *Domain
		want   []string
	}{
		{name: "off cloudflare", domain: &Domain{Name: "a.example", Caa: own}, want: own},
		{name: "off cloudflare, none", domain: &Domain{Name: "b.example"}, want: []string{}},
		{name: "cloudflare", domain: &Domain{Name: "c.example", Caa: cloudflareOwn, CloudflareAddsCaa: true}, want: append(cloudflareUniversalSslCaa(), "0 issue sectigo.com")},
		{name: "cloudflare, none", domain: &Domain{Name: "d.example", CloudflareAddsCaa: true}, want: []string{}},
		{name: "our cloudflare zones", domain: DefaultDomains()[0], want: testCloudflareServedCaa()},
	} {
		t.Run(c.name, func(t *testing.T) {
			served := c.domain.ServedCaa()
			if !slices.Equal(sortedUnique(served), sortedUnique(c.want)) || len(served) != len(c.want) {
				t.Fatalf("served %v, want %v", served, c.want)
			}
			if 0 < len(served) {
				served[0] = "0 issue changed.example"
				if c.domain.ServedCaa()[0] == "0 issue changed.example" {
					t.Fatal("ServedCaa shares its slice")
				}
			}
			// the check judges the served records, from a resolver that serves them
			resolver := &tableResolver{answers: map[question][]Record{}}
			apex := c.domain.Fqdn("")
			for _, value := range c.want {
				resolver.answers[question{name: apex, recordType: TypeCaa}] = append(resolver.answers[question{name: apex, recordType: TypeCaa}], Record{Name: apex, Type: TypeCaa, Data: value})
			}
			for _, result := range CheckDomain(context.Background(), resolver, c.domain, nil, &CheckSettings{Authoritative: true}) {
				if result.Type == TypeCaa && result.Outcome != OutcomeMatch {
					t.Fatalf("CAA %s: %s", result.Outcome, result.Detail)
				}
			}
		})
	}
}

// Until a domain's CaaPendingUntil an apex without any CAA matches as well as
// one with the full expected set, and anything else is a change; from then on
// only the full set matches. Every default domain's window closes at
// 2026-12-12T00:00Z. Without Inputs.Now the check judges at the current time.
func TestCaaPendingUntil(t *testing.T) {
	expiry := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	for _, domain := range DefaultDomains() {
		if !domain.CaaPendingUntil.Equal(expiry) {
			t.Errorf("%s: CAA pending until %v, want %v", domain.Name, domain.CaaPendingUntil, expiry)
		}
	}
	caaResults := func(domain *Domain, inputs *Inputs, served ...string) []string {
		resolver := &tableResolver{answers: map[question][]Record{}}
		apex := domain.Fqdn("")
		records := []Record{}
		for _, value := range served {
			records = append(records, Record{Name: apex, Type: TypeCaa, Data: value})
		}
		resolver.answers[question{name: apex, recordType: TypeCaa}] = records
		lines := []string{}
		for _, result := range CheckDomain(context.Background(), resolver, domain, inputs, &CheckSettings{Authoritative: true}) {
			if result.Type == TypeCaa {
				lines = append(lines, string(result.Outcome)+": "+result.Detail)
			}
		}
		return lines
	}
	full := testCloudflareServedCaa()
	partial := full[:6]
	urXyz := func() *Domain {
		for _, domain := range DefaultDomains() {
			if domain.Name == "ur.xyz" {
				return domain
			}
		}
		t.Fatal("no ur.xyz")
		return nil
	}
	before := &Inputs{Now: expiry.Add(-time.Second)}
	after := &Inputs{Now: expiry}
	for _, c := range []struct {
		name   string
		inputs *Inputs
		served []string
		want   string
	}{
		{name: "pending, none yet", inputs: before, served: nil, want: "match: "},
		{name: "pending, all added", inputs: before, served: full, want: "match: "},
		{name: "pending, half added", inputs: before, served: partial, want: "mismatch: served [0 issue comodoca.com 0 issue digicert.com; cansignhttpexchanges=yes 0 issue letsencrypt.org 0 issue pki.goog; cansignhttpexchanges=yes 0 issue sectigo.com 0 issue ssl.com] want [0 issue comodoca.com 0 issue digicert.com; cansignhttpexchanges=yes 0 issue letsencrypt.org 0 issue pki.goog; cansignhttpexchanges=yes 0 issue sectigo.com 0 issue ssl.com 0 issuewild comodoca.com 0 issuewild digicert.com; cansignhttpexchanges=yes +4] or none until 2026-12-12T00:00:00Z"},
		{name: "pending, a foreign CA", inputs: before, served: []string{"0 issue ca.example"}, want: "mismatch: served [0 issue ca.example] want [0 issue comodoca.com 0 issue digicert.com; cansignhttpexchanges=yes 0 issue letsencrypt.org 0 issue pki.goog; cansignhttpexchanges=yes 0 issue sectigo.com 0 issue ssl.com 0 issuewild comodoca.com 0 issuewild digicert.com; cansignhttpexchanges=yes +4] or none until 2026-12-12T00:00:00Z"},
		{name: "expired, none", inputs: after, served: nil, want: "mismatch: served [] want [0 issue comodoca.com 0 issue digicert.com; cansignhttpexchanges=yes 0 issue letsencrypt.org 0 issue pki.goog; cansignhttpexchanges=yes 0 issue sectigo.com 0 issue ssl.com 0 issuewild comodoca.com 0 issuewild digicert.com; cansignhttpexchanges=yes +4]"},
		{name: "expired, all added", inputs: after, served: full, want: "match: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			if lines := caaResults(urXyz(), c.inputs, c.served...); !slices.Equal(lines, []string{c.want}) {
				t.Fatalf("CAA %v, want %q", lines, c.want)
			}
		})
	}

	// a Route 53 zone the same way
	bringyour := DefaultDomains()[len(DefaultDomains())-2]
	if bringyour.Name != "bringyour.com" {
		t.Fatalf("domain %s", bringyour.Name)
	}
	if lines := caaResults(bringyour, before); !slices.Equal(lines, []string{"match: "}) {
		t.Fatalf("bringyour.com pending, none yet: %v", lines)
	}
	if lines := caaResults(bringyour, after); !slices.Equal(lines, []string{"mismatch: served [] want [0 issue amazon.com 0 issue letsencrypt.org 0 issuewild letsencrypt.org]"}) {
		t.Fatalf("bringyour.com expired, none: %v", lines)
	}

	// without Inputs.Now, the time of the check decides
	open := &Domain{Name: "open.example", Caa: []string{"0 issue letsencrypt.org"}, CaaPendingUntil: time.Now().Add(time.Hour)}
	closed := &Domain{Name: "closed.example", Caa: []string{"0 issue letsencrypt.org"}, CaaPendingUntil: time.Now().Add(-time.Hour)}
	if lines := caaResults(open, nil); !slices.Equal(lines, []string{"match: "}) {
		t.Fatalf("an open window without Now: %v", lines)
	}
	if lines := caaResults(closed, nil); !slices.Equal(lines, []string{"mismatch: served [] want [0 issue letsencrypt.org]"}) {
		t.Fatalf("a closed window without Now: %v", lines)
	}
}

// Cloudflare's ranges hold the addresses its proxy answers, of both families,
// and not ours.
func TestIsCloudflareAddress(t *testing.T) {
	for address, want := range map[string]bool{
		"172.66.40.118":             true,
		"104.21.46.217":             true,
		"2606:4700:3108::ac42:2876": true,
		"::ffff:172.67.142.222":     true,
		"65.49.70.70":               false,
		"2001:470:99:5850::1":       false,
		"185.199.108.153":           false,
	} {
		if got := IsCloudflareAddress(netip.MustParseAddr(address)); got != want {
			t.Errorf("%s: %t, want %t", address, got, want)
		}
	}
}
