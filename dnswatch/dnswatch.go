// Package dnswatch judges the public DNS of our domains against the records
// they are expected to serve, as one DNS server serves them: the apex NS, MX,
// CAA and DS records, the A, AAAA and CNAME records and the HTTPS record's
// presence at each key name, and the Amazon SES DKIM CNAMEs (CLOUDFLARE.md
// G14 in the xops repo). It reads
// public DNS only and knows nothing of where it runs: the taskworker's watch
// (taskworker/work/dns_watch.go) asks each domain's authoritative servers and
// two public resolvers outside Cloudflare through it, so neither a change
// made at the DNS provider nor one a resolver's cache still hides goes unseen.
//
// The expected records live in code (DefaultDomains), like emailauth's: a
// change to our DNS is a change here first, and a record served otherwise is
// a mismatch until the code says so. They were written from the Cloudflare
// export of 2026-12-09 (xops dns/cloudflare-export/2026-12-09) and the public
// answers of that day, and TestDefaultDomainsMatchCloudflareExport checks
// them against an export.
//
// What each check compares:
//   - NS, MX, CAA and DS at the apex: the exact set of records. DS lives at
//     the parent, so only a recursive resolver is asked for it. A Cloudflare
//     zone's apex serves the CAA records Cloudflare adds for its Universal
//     SSL CAs beside the zone's own, once the zone has any of its own
//     (Domain.ServedCaa). Until a domain's CaaPendingUntil, no CAA at all
//     matches too, so the records can be added after the watch expects them.
//   - CNAME at a key name: the one target, or none. A proxied name and a
//     flattened apex answer no CNAME.
//   - A and AAAA at a key name, by its AddressRule: inside Cloudflare's ranges
//     for a proxied name, among the lb's addresses for a name served by our
//     load balancers, an exact set, none at all, or not judged for a name
//     that follows a vendor's CNAME.
//   - HTTPS at a key name: present or absent at the name itself. Cloudflare
//     serves one for every proxied name; its contents rotate with the ECH
//     keys, so only its presence is judged.
//   - An SES Easy DKIM token's <token>._domainkey name: the one CNAME to
//     <token>.dkim.amazonses.com. SES requires all three of an identity's
//     CNAMEs to stay published, the standbys whose keys are empty too. The
//     check is asked as a CNAME and reported as TypeDkim, so that a missing
//     or repointed one pages like an MX change.
//
// A mismatch's Detail carries the served and expected values, which are public
// DNS data.
package dnswatch

import (
	"context"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// How the addresses of a key name are judged.
type AddressRule string

const (
	// No A or AAAA records answer for the name.
	AddressNone AddressRule = "none"
	// A proxied name: at least one address of each family, every one inside
	// Cloudflare's published ranges.
	AddressCloudflare AddressRule = "cloudflare"
	// A name our load balancers serve: at least one address of each family,
	// every one an address of an active lb interface (Inputs.LbAddresses).
	AddressLb AddressRule = "lb"
	// Exactly ExactAddresses, by family.
	AddressExact AddressRule = "exact"
	// The addresses of a vendor's CNAME target, which the vendor changes at
	// will: not judged. The CNAME is.
	AddressFollow AddressRule = "follow"
)

// One key name of a domain and what it must answer.
type Name struct {
	// the name below the domain: "" for the apex, "www", ...
	Label string
	// the one CNAME target, "" for no CNAME
	Cname string
	// how its A and AAAA records are judged
	Addresses AddressRule
	// with AddressExact, the addresses of both families
	ExactAddresses []string
	// whether an HTTPS record answers at the name
	Https bool
}

// A domain and the records it must serve.
type Domain struct {
	Name string
	// the authoritative nameservers, which are also the servers the watch asks
	// as the authority
	Ns []string
	// "preference host" each
	Mx []string
	// "flags tag value" each, the value unquoted: the zone's own CAA records
	Caa []string
	// Whether Cloudflare serves its Universal SSL CAs' CAA records
	// (cloudflareUniversalSslCaa) at the apex beside Caa. It does so in a
	// Cloudflare zone with Universal SSL once the zone holds any CAA record.
	CloudflareAddsCaa bool
	// Until then, an apex that serves no CAA at all matches as well as one
	// that serves ServedCaa: the records are added while the watch already
	// expects them, and public resolvers keep an empty answer for up to the
	// zone's negative TTL. Zero: only ServedCaa matches.
	CaaPendingUntil time.Time
	// "keytag algorithm digesttype DIGEST" each, the digest upper case hex
	Ds []string
	// the key names
	Names []*Name
	// The Easy DKIM tokens of the domain's Amazon SES identity, all of them:
	// each <token>._domainkey name must answer a CNAME to
	// <token>.dkim.amazonses.com.
	SesDkimTokens []string
}

// The name's fully qualified form.
func (self *Domain) Fqdn(label string) string {
	if label == "" {
		return normalizeName(self.Name)
	}
	return normalizeName(label + "." + self.Name)
}

// The CAA records the apex serves: the zone's own, and, when Cloudflare adds
// them and the zone has any of its own, Cloudflare's for its Universal SSL
// CAs. For a property and CA domain that Cloudflare covers, it serves its own
// record in place of the zone's: our `0 issue pki.goog` is answered as
// Cloudflare's `0 issue pki.goog; cansignhttpexchanges=yes` (seen on our zones
// 2026-12-09), so only the zone's records for other CA domains show.
func (self *Domain) ServedCaa() []string {
	if !self.CloudflareAddsCaa || len(self.Caa) == 0 {
		return slices.Clone(self.Caa)
	}
	served := cloudflareUniversalSslCaa()
	covered := map[string]bool{}
	for _, record := range served {
		covered[caaIssuerKey(record)] = true
	}
	for _, record := range self.Caa {
		if !covered[caaIssuerKey(record)] {
			served = append(served, record)
		}
	}
	return served
}

// A CAA record's "flags tag issuer": its value up to the parameters.
func caaIssuerKey(record string) string {
	fields := strings.Fields(record)
	if len(fields) < 3 {
		return record
	}
	issuer, _, _ := strings.Cut(strings.Join(fields[2:], " "), ";")
	return fields[0] + " " + strings.ToLower(fields[1]) + " " + strings.ToLower(strings.TrimSpace(issuer))
}

// Whether the apex may serve no CAA at all at now (Domain.CaaPendingUntil).
func (self *Domain) caaPending(now time.Time) bool {
	return now.Before(self.CaaPendingUntil)
}

// The CAA records Cloudflare serves at the apex of a zone with Universal SSL
// once the zone holds any CAA record of its own, so that the CAs Cloudflare
// uses for the zone's edge certificates can keep issuing them. They are not
// records of the zone: the API, the dashboard and the export don't show
// them, and they can't be removed while Universal SSL is on. These are the
// values Cloudflare served on 2026-12-09, on our zones as on others.
// Cloudflare's documentation lists sectigo.com and no DigiCert, and says the
// list changes for operational reasons: a change here follows one of
// Cloudflare's.
func cloudflareUniversalSslCaa() []string {
	return []string{
		"0 issue comodoca.com",
		"0 issue digicert.com; cansignhttpexchanges=yes",
		"0 issue letsencrypt.org",
		"0 issue pki.goog; cansignhttpexchanges=yes",
		"0 issue ssl.com",
		"0 issuewild comodoca.com",
		"0 issuewild digicert.com; cansignhttpexchanges=yes",
		"0 issuewild letsencrypt.org",
		"0 issuewild pki.goog; cansignhttpexchanges=yes",
		"0 issuewild ssl.com",
	}
}

// The domains the watch judges and the records they serve, written from the
// Cloudflare export and the public answers of 2026-12-09. Default on: a change
// to our DNS is a change here.
//   - The 11 Cloudflare zones answer from mario/sierra or greg/mary. ur.io
//     and ur.xyz receive Google Workspace mail; the others receive none.
//     ur.io is DNSSEC-signed (its DS is at .io); no other domain is.
//   - ur.io's apex, www and docs, apt and altstore (R2) and feedback (Nolt)
//     are proxied; pay (Stripe), shop (Shopify) and status (UptimeRobot) are
//     DNS-only CNAMEs to their vendors. ur.xyz and ww.dev serve their apex and
//     www proxied.
//   - lag.dev's apex is a DNS-only CNAME to main-lb.bringyour.com, which
//     Cloudflare flattens into main-lb's addresses; www.lag.dev answers the
//     CNAME itself.
//   - privacytxt.dev is GitHub Pages: GitHub's four addresses of each family
//     at the apex, and www a CNAME to bringyour.github.io.
//   - vpn.dev, bringyour.dev, bringyour.app, bringyour.info, bringyour.tools
//     and beingyour.com serve nothing at their apex or www.
//   - bringyour.com and ur.network are Route 53 zones. api and connect on
//     bringyour.com and ur.network's apex answer lb addresses (Route 53's
//     weighted sets, one address a question).
//   - Every domain publishes CAA (CLOUDFLARE.md G12, owner go 2026-12-09).
//     The Cloudflare zones allow Let's Encrypt, Google Trust Services,
//     SSL.com and Sectigo, and Cloudflare serves its Universal SSL CAs'
//     records with them (ServedCaa). bringyour.com and ur.network allow
//     Let's Encrypt, and Amazon for the ACM certificates of their apex and
//     www. The records are added after this code ships, so until
//     2026-12-12T00:00Z an apex without any CAA matches too; after it, a
//     missing record is a change again.
//   - ur.io and bringyour.com are Amazon SES identities with Easy DKIM. Each
//     publishes its three tokens' CNAMEs, the two standbys with empty keys
//     too, which SES requires to stay published.
func DefaultDomains() []*Domain {
	cloudflareMarioSierra := []string{"mario.ns.cloudflare.com", "sierra.ns.cloudflare.com"}
	cloudflareGregMary := []string{"greg.ns.cloudflare.com", "mary.ns.cloudflare.com"}
	googleWorkspaceMx := []string{
		"1 aspmx.l.google.com",
		"5 alt1.aspmx.l.google.com",
		"5 alt2.aspmx.l.google.com",
		"10 alt3.aspmx.l.google.com",
		"10 alt4.aspmx.l.google.com",
	}
	// The CAs of Cloudflare's edge certificates and R2's custom domains, of
	// the vendors whose names have no CAA of their own (pay, newsletter,
	// feedback), of GitHub Pages and of our own certificates. The names that
	// CNAME to Shopify, UptimeRobot and Brevo follow their targets' CAA.
	cloudflareCaa := []string{
		"0 issue letsencrypt.org",
		"0 issue pki.goog",
		"0 issue sectigo.com",
		"0 issue ssl.com",
		"0 issuewild letsencrypt.org",
		"0 issuewild pki.goog",
		"0 issuewild sectigo.com",
		"0 issuewild ssl.com",
	}
	// Our certificates, wildcards included, are Let's Encrypt's. The apex
	// and www certificates of the CloudFront distributions are ACM's, and
	// name no wildcard.
	route53Caa := []string{
		"0 issue amazon.com",
		"0 issue letsencrypt.org",
		"0 issuewild letsencrypt.org",
	}
	proxied := func(label string) *Name {
		return &Name{Label: label, Addresses: AddressCloudflare, Https: true}
	}
	vendor := func(label string, cname string) *Name {
		return &Name{Label: label, Cname: cname, Addresses: AddressFollow}
	}
	empty := func(label string) *Name {
		return &Name{Label: label, Addresses: AddressNone}
	}
	lb := func(label string) *Name {
		return &Name{Label: label, Addresses: AddressLb}
	}
	parked := func(name string, ns []string) *Domain {
		return &Domain{
			Name:              name,
			Ns:                ns,
			Caa:               cloudflareCaa,
			CloudflareAddsCaa: true,
			Names:             []*Name{empty(""), empty("www")},
		}
	}
	domains := []*Domain{
		{
			Name:              "ur.io",
			Ns:                cloudflareMarioSierra,
			Mx:                googleWorkspaceMx,
			Caa:               cloudflareCaa,
			CloudflareAddsCaa: true,
			Ds:                []string{"2371 13 2 924BD455EF2D242DB9A9F76DB1077CD169408A83C318DF5EAB6A9F9ACF25FDAA"},
			Names: []*Name{
				proxied(""),
				proxied("www"),
				proxied("docs"),
				vendor("pay", "hosted-checkout.stripecdn.com"),
				vendor("shop", "shops.myshopify.com"),
				proxied("apt"),
				proxied("altstore"),
				vendor("status", "stats.uptimerobot.com"),
				proxied("feedback"),
			},
			SesDkimTokens: []string{
				"gspi5d42v3dgu44z3hxw3oxbrpthkf7n",
				"w4g7i33vibzg67arjy7ydpmh3pvovx5q",
				"ywtbmhsmtal5cw5xesw5h2sch5ca3dha",
			},
		},
		{
			Name:              "ur.xyz",
			Ns:                cloudflareMarioSierra,
			Mx:                []string{"10 smtp.google.com"},
			Caa:               cloudflareCaa,
			CloudflareAddsCaa: true,
			Names:             []*Name{proxied(""), proxied("www")},
		},
		{
			Name:              "ww.dev",
			Ns:                cloudflareGregMary,
			Caa:               cloudflareCaa,
			CloudflareAddsCaa: true,
			Names:             []*Name{proxied(""), proxied("www")},
		},
		parked("vpn.dev", cloudflareGregMary),
		{
			Name:              "lag.dev",
			Ns:                cloudflareGregMary,
			Caa:               cloudflareCaa,
			CloudflareAddsCaa: true,
			Names: []*Name{
				lb(""),
				vendor("www", "main-lb.bringyour.com"),
			},
		},
		{
			Name:              "privacytxt.dev",
			Ns:                cloudflareMarioSierra,
			Caa:               cloudflareCaa,
			CloudflareAddsCaa: true,
			Names: []*Name{
				{
					Label:     "",
					Addresses: AddressExact,
					ExactAddresses: []string{
						"185.199.108.153",
						"185.199.109.153",
						"185.199.110.153",
						"185.199.111.153",
						"2606:50c0:8000::153",
						"2606:50c0:8001::153",
						"2606:50c0:8002::153",
						"2606:50c0:8003::153",
					},
				},
				vendor("www", "bringyour.github.io"),
			},
		},
		parked("bringyour.dev", cloudflareGregMary),
		parked("bringyour.app", cloudflareMarioSierra),
		parked("bringyour.info", cloudflareMarioSierra),
		parked("bringyour.tools", cloudflareMarioSierra),
		parked("beingyour.com", cloudflareMarioSierra),
		{
			Name: "bringyour.com",
			Ns: []string{
				"ns-1368.awsdns-43.org",
				"ns-1657.awsdns-15.co.uk",
				"ns-488.awsdns-61.com",
				"ns-864.awsdns-44.net",
			},
			Mx:    []string{"1 smtp.google.com"},
			Caa:   route53Caa,
			Names: []*Name{lb("api"), lb("connect")},
			SesDkimTokens: []string{
				"6echbnd7jeo36uwd3ojerq6i5ehq6fvi",
				"pmdt3cpurlu62vzo442vcyo3coelzmzs",
				"yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5",
			},
		},
		{
			Name: "ur.network",
			Ns: []string{
				"ns-1136.awsdns-14.org",
				"ns-136.awsdns-17.com",
				"ns-1883.awsdns-43.co.uk",
				"ns-656.awsdns-18.net",
			},
			Mx: append(slices.Clone(googleWorkspaceMx),
				"15 o4r6wjsase2nc7g3bauhendonptira2vwvrxxnuhmw7fcvcujxga.mx-verification.google.com",
			),
			Caa:   route53Caa,
			Names: []*Name{lb("")},
		},
	}
	// the CAA records are added once this code is live (CLOUDFLARE.md G12)
	for _, domain := range domains {
		domain.CaaPendingUntil = time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	}
	return domains
}

// What the expectations need from where the watch runs.
type Inputs struct {
	// The addresses of the active lb interfaces, which AddressLb names must
	// answer from. Empty: those addresses cannot be judged, and their checks
	// are unobserved.
	LbAddresses []netip.Addr
	// The time the checks are judged at, for Domain.CaaPendingUntil. Zero:
	// the time of the check.
	Now time.Time
}

// The outcome of one check.
type Outcome string

const (
	OutcomeMatch      Outcome = "match"
	OutcomeMismatch   Outcome = "mismatch"
	OutcomeUnobserved Outcome = "unobserved"
)

// One check of one name and type, as one server answered it.
type Result struct {
	Domain string
	// the fully qualified name
	Name    string
	Type    RecordType
	Outcome Outcome
	// For a mismatch, the served and expected values; for an unobserved
	// check, the error class or why it could not be judged. Public DNS data
	// and fixed reasons only.
	Detail string
}

// How a domain's checks are asked of one server.
type CheckSettings struct {
	// Whether the server is an authority for the domain. An authority is not
	// asked for DS, which its parent serves.
	Authoritative bool
	// The most questions in flight at once. Non-positive means one.
	Concurrency int
}

// One question of a check.
type question struct {
	name       string
	recordType RecordType
}

// CheckDomain judges every check of domain as resolver answers them, in a
// fixed order: the apex NS, MX, CAA and DS, then each key name's CNAME, A,
// AAAA and HTTPS, then each SES DKIM CNAME. A check whose question resolver
// did not answer is unobserved, and so is an AddressLb check without lb
// addresses.
func CheckDomain(ctx context.Context, resolver Resolver, domain *Domain, inputs *Inputs, settings *CheckSettings) []Result {
	if inputs == nil {
		inputs = &Inputs{}
	}
	checks := domainChecks(domain, inputs, settings)
	questions := []question{}
	for _, check := range checks {
		if check.question != nil && !slices.Contains(questions, *check.question) {
			questions = append(questions, *check.question)
		}
	}
	answers := askQuestions(ctx, resolver, questions, max(1, settings.Concurrency))
	results := make([]Result, 0, len(checks))
	for _, check := range checks {
		result := Result{Domain: normalizeName(domain.Name), Name: check.name, Type: check.recordType}
		if check.unjudged != "" {
			result.Outcome = OutcomeUnobserved
			result.Detail = check.unjudged
			results = append(results, result)
			continue
		}
		answer := answers[*check.question]
		if answer.err != nil {
			result.Outcome = OutcomeUnobserved
			result.Detail = ErrorClass(answer.err)
			results = append(results, result)
			continue
		}
		if detail, ok := check.judge(answer.records); ok {
			result.Outcome = OutcomeMatch
		} else {
			result.Outcome = OutcomeMismatch
			result.Detail = detail
		}
		results = append(results, result)
	}
	return results
}

// One check: the question it reads and how its answer is judged, or why it
// cannot be judged.
type check struct {
	name       string
	recordType RecordType
	question   *question
	// the served values and true on a match; on a mismatch, what was served
	// and expected
	judge func(records []Record) (string, bool)
	// set when the check cannot be judged
	unjudged string
}

func domainChecks(domain *Domain, inputs *Inputs, settings *CheckSettings) []*check {
	apex := domain.Fqdn("")
	checks := []*check{}
	exactSet := func(recordType RecordType, expected []string) *check {
		return &check{
			name:       apex,
			recordType: recordType,
			question:   &question{name: apex, recordType: recordType},
			judge: func(records []Record) (string, bool) {
				return judgeExactSet(ownedData(records, apex, recordType), normalizeValues(recordType, expected))
			},
		}
	}
	servedCaa := domain.ServedCaa()
	caaCheck := exactSet(TypeCaa, servedCaa)
	now := inputs.Now
	if now.IsZero() {
		now = time.Now()
	}
	if domain.caaPending(now) {
		caaCheck.judge = func(records []Record) (string, bool) {
			data := ownedData(records, apex, TypeCaa)
			if len(data) == 0 {
				return "", true
			}
			detail, ok := judgeExactSet(data, normalizeValues(TypeCaa, servedCaa))
			if !ok {
				detail += " or none until " + domain.CaaPendingUntil.UTC().Format(time.RFC3339)
			}
			return detail, ok
		}
	}
	checks = append(checks,
		exactSet(TypeNs, domain.Ns),
		exactSet(TypeMx, domain.Mx),
		caaCheck,
	)
	if !settings.Authoritative {
		checks = append(checks, exactSet(TypeDs, domain.Ds))
	}
	for _, name := range domain.Names {
		fqdn := domain.Fqdn(name.Label)
		checks = append(checks, &check{
			name:       fqdn,
			recordType: TypeCname,
			question:   &question{name: fqdn, recordType: TypeCname},
			judge: func(records []Record) (string, bool) {
				expected := []string{}
				if name.Cname != "" {
					expected = append(expected, normalizeName(name.Cname))
				}
				return judgeExactSet(ownedData(records, fqdn, TypeCname), expected)
			},
		})
		if name.Addresses != AddressFollow {
			for _, recordType := range []RecordType{TypeA, TypeAaaa} {
				addressCheck := &check{
					name:       fqdn,
					recordType: recordType,
					question:   &question{name: fqdn, recordType: recordType},
				}
				if name.Addresses == AddressLb && len(inputs.LbAddresses) == 0 {
					addressCheck.question = nil
					addressCheck.unjudged = "no_lb_addresses"
				} else {
					addressCheck.judge = func(records []Record) (string, bool) {
						return judgeAddresses(name, recordType, typedData(records, recordType), inputs.LbAddresses)
					}
				}
				checks = append(checks, addressCheck)
			}
		}
		checks = append(checks, &check{
			name:       fqdn,
			recordType: TypeHttps,
			question:   &question{name: fqdn, recordType: TypeHttps},
			judge: func(records []Record) (string, bool) {
				present := 0 < len(ownedData(records, fqdn, TypeHttps))
				if present == name.Https {
					return "", true
				}
				if present {
					return "served an HTTPS record, want none", false
				}
				return "served no HTTPS record, want one", false
			},
		})
	}
	for _, token := range domain.SesDkimTokens {
		fqdn := domain.Fqdn(token + "._domainkey")
		target := normalizeName(token + ".dkim.amazonses.com")
		checks = append(checks, &check{
			name:       fqdn,
			recordType: TypeDkim,
			question:   &question{name: fqdn, recordType: TypeCname},
			judge: func(records []Record) (string, bool) {
				return judgeExactSet(ownedData(records, fqdn, TypeCname), []string{target})
			},
		})
	}
	return checks
}

// What one question answered.
type answer struct {
	records []Record
	err     error
}

// Asks every question, at most concurrency at once.
func askQuestions(ctx context.Context, resolver Resolver, questions []question, concurrency int) map[question]answer {
	answers := make([]answer, len(questions))
	slots := make(chan struct{}, concurrency)
	var wait sync.WaitGroup
	for index, one := range questions {
		wait.Add(1)
		go func() {
			defer wait.Done()
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				answers[index] = answer{err: ctx.Err()}
				return
			}
			defer func() { <-slots }()
			if err := ctx.Err(); err != nil {
				answers[index] = answer{err: err}
				return
			}
			records, err := resolver.Lookup(ctx, one.name, one.recordType)
			answers[index] = answer{records: records, err: err}
		}()
	}
	wait.Wait()
	byQuestion := make(map[question]answer, len(questions))
	for index, one := range questions {
		byQuestion[one] = answers[index]
	}
	return byQuestion
}

// The data of records of recordType whose owner is name.
func ownedData(records []Record, name string, recordType RecordType) []string {
	data := []string{}
	for _, record := range records {
		if record.Type == recordType && record.Name == name {
			data = append(data, record.Data)
		}
	}
	return data
}

// The data of every record of recordType, at any name of the chain.
func typedData(records []Record, recordType RecordType) []string {
	data := []string{}
	for _, record := range records {
		if record.Type == recordType {
			data = append(data, record.Data)
		}
	}
	return data
}

// Expected values in the form records are normalized to.
func normalizeValues(recordType RecordType, values []string) []string {
	normalized := make([]string, 0, len(values))
	for _, value := range values {
		fields := strings.Fields(value)
		switch recordType {
		case TypeNs, TypeCname:
			normalized = append(normalized, normalizeName(value))
		case TypeMx:
			if len(fields) == 2 {
				normalized = append(normalized, fields[0]+" "+normalizeName(fields[1]))
			} else {
				normalized = append(normalized, strings.Join(fields, " "))
			}
		case TypeCaa:
			if 3 <= len(fields) {
				normalized = append(normalized, fields[0]+" "+strings.ToLower(fields[1])+" "+strings.Join(fields[2:], " "))
			} else {
				normalized = append(normalized, strings.Join(fields, " "))
			}
		case TypeDs:
			if 4 <= len(fields) {
				normalized = append(normalized, strings.Join(fields[:3], " ")+" "+strings.ToUpper(strings.Join(fields[3:], "")))
			} else {
				normalized = append(normalized, strings.Join(fields, " "))
			}
		default:
			normalized = append(normalized, value)
		}
	}
	return normalized
}

// Whether served is exactly expected as sets, and the detail of a mismatch.
func judgeExactSet(served []string, expected []string) (string, bool) {
	servedSet := sortedUnique(served)
	expectedSet := sortedUnique(expected)
	if slices.Equal(servedSet, expectedSet) {
		return "", true
	}
	return "served " + formatValues(servedSet) + " want " + formatValues(expectedSet), false
}

// Judges a name's addresses of one family by its rule.
func judgeAddresses(name *Name, recordType RecordType, served []string, lbAddresses []netip.Addr) (string, bool) {
	addresses := []netip.Addr{}
	for _, value := range served {
		address, err := netip.ParseAddr(value)
		if err != nil {
			return "served an unparseable address", false
		}
		addresses = append(addresses, address.Unmap())
	}
	servedSet := sortedUnique(served)
	switch name.Addresses {
	case AddressNone:
		if len(addresses) == 0 {
			return "", true
		}
		return "served " + formatValues(servedSet) + " want none", false
	case AddressCloudflare:
		if len(addresses) == 0 {
			return "served none, want cloudflare addresses", false
		}
		outside := []string{}
		for _, address := range addresses {
			if !IsCloudflareAddress(address) {
				outside = append(outside, address.String())
			}
		}
		if len(outside) == 0 {
			return "", true
		}
		return "served " + formatValues(sortedUnique(outside)) + " outside cloudflare's ranges", false
	case AddressLb:
		if len(addresses) == 0 {
			return "served none, want lb addresses", false
		}
		foreign := []string{}
		for _, address := range addresses {
			if !slices.ContainsFunc(lbAddresses, func(lbAddress netip.Addr) bool { return lbAddress.Unmap() == address }) {
				foreign = append(foreign, address.String())
			}
		}
		if len(foreign) == 0 {
			return "", true
		}
		return "served " + formatValues(sortedUnique(foreign)) + " outside the lb's addresses", false
	case AddressExact:
		expected := []string{}
		for _, value := range name.ExactAddresses {
			address, err := netip.ParseAddr(value)
			if err != nil {
				continue
			}
			if address.Is4() == (recordType == TypeA) {
				expected = append(expected, address.String())
			}
		}
		normalizedServed := []string{}
		for _, address := range addresses {
			normalizedServed = append(normalizedServed, address.String())
		}
		return judgeExactSet(normalizedServed, expected)
	default:
		return "", true
	}
}

func sortedUnique(values []string) []string {
	sorted := slices.Clone(values)
	slices.Sort(sorted)
	return slices.Compact(sorted)
}

// The most values a detail lists before it counts the rest.
const detailMaxValues = 8

func formatValues(values []string) string {
	if len(values) == 0 {
		return "[]"
	}
	shown := values
	suffix := ""
	if detailMaxValues < len(shown) {
		shown = shown[:detailMaxValues]
		suffix = " +" + strconv.Itoa(len(values)-detailMaxValues)
	}
	return "[" + strings.Join(shown, " ") + suffix + "]"
}
