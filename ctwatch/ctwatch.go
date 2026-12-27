// Package ctwatch judges the certificates that Certificate Transparency logs
// hold for our domains, as Cert Spotter's public search API (SSLMate) lists
// them: a certificate is expected only when its issuer is one we use for the
// domain and every name it certifies in the domain is one we serve
// (CLOUDFLARE.md G14 in the xops repo). Anyone who can change one of our
// zones, or who controls a CA, can get a certificate for our names; CT is
// where it shows. The package reads public CT data only and knows nothing of
// where it runs: the taskworker's watch (taskworker/work/ct_watch.go) pages
// through each domain's issuances with the API's cursor and keeps what this
// package finds.
//
// The expected issuers and names live in code (DefaultDomains): a new name on
// a certificate, or a new CA, is a change here first. They were written from
// the unexpired certificates of 2026-12-09:
//   - Let's Encrypt issues our own certificates (warpctl certs issue): the
//     main-* names of every domain, bringyour.com's platform names and host
//     wildcards, the per-extender measurement names, cdn.ww.dev and
//     www.ww.dev.
//   - Cloudflare's Universal SSL and its certificates for proxied names come
//     from Google Trust Services, Let's Encrypt, SSL.com or Sectigo, in the
//     Cloudflare zones only. The vendors behind DNS-only names (Stripe,
//     Shopify, UptimeRobot, Substack, Brevo) use Google Trust Services and
//     Let's Encrypt.
//   - Amazon issued the ACM certificates of ur.xyz, bringyour.com and
//     ur.network (their apex and www) and nothing else.
//
// Names outside the domain asked about are not judged: a vendor may put its
// own names beside ours (Cloudflare's *.sni.cloudflaressl.com), and another of
// our domains is judged when it is asked about.
package ctwatch

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A certificate authority the watch knows.
type Issuer string

const (
	IssuerLetsEncrypt Issuer = "letsencrypt"
	IssuerGoogle      Issuer = "google"
	IssuerSslCom      Issuer = "sslcom"
	IssuerSectigo     Issuer = "sectigo"
	IssuerAmazon      Issuer = "amazon"
)

// How an issuance's issuer is recognized: the CAA domain Cert Spotter lists for
// it (issuer.caa_domains, which SSLMate recommends for programmatic
// comparison), or, when it lists none, its curated friendly name.
type knownIssuer struct {
	issuer       Issuer
	caaDomain    string
	friendlyName string
}

var knownIssuers = []knownIssuer{
	{issuer: IssuerLetsEncrypt, caaDomain: "letsencrypt.org", friendlyName: "Let's Encrypt"},
	{issuer: IssuerGoogle, caaDomain: "pki.goog", friendlyName: "Google Trust Services"},
	{issuer: IssuerSslCom, caaDomain: "ssl.com", friendlyName: "SSL.com"},
	{issuer: IssuerSectigo, caaDomain: "sectigo.com", friendlyName: "Sectigo"},
	{issuer: IssuerAmazon, caaDomain: "amazon.com", friendlyName: "Amazon Trust Services"},
}

// The known issuer of an issuance's issuer, "" for one the watch does not know.
func recognizeIssuer(caaDomains []string, friendlyName string) Issuer {
	for _, known := range knownIssuers {
		if slices.ContainsFunc(caaDomains, func(caaDomain string) bool {
			return strings.EqualFold(strings.TrimSpace(caaDomain), known.caaDomain)
		}) {
			return known.issuer
		}
	}
	if len(caaDomains) == 0 {
		for _, known := range knownIssuers {
			if strings.EqualFold(strings.TrimSpace(friendlyName), known.friendlyName) {
				return known.issuer
			}
		}
	}
	return ""
}

// Issuers that may certify Names.
type Rule struct {
	Issuers []Issuer
	// Each an exact name, a literal wildcard name such as "*.ur.io" included,
	// or a pattern whose "{id}" label stands for one extender id, written as
	// connect's Id.String writes it (lower case hex, grouped 8-4-4-4-12).
	Names []string
}

// A domain and the certificates expected for it.
type Domain struct {
	Name  string
	Rules []*Rule
	// The tbs_sha256 of certificates reviewed and accepted although
	// unexpected, in lower case hex: they are no longer findings.
	Accepted []string
}

// The CAs of Cloudflare's Universal SSL and edge certificates, which also
// cover our own Let's Encrypt certificates and the vendors' in its zones.
func cloudflareZoneIssuers() []Issuer {
	return []Issuer{IssuerLetsEncrypt, IssuerGoogle, IssuerSslCom, IssuerSectigo}
}

// The main-* names a lb certificate carries in every domain.
func mainNames(domain string) []string {
	names := []string{}
	for _, label := range []string{"api", "app", "connect", "gossip", "grafana", "lb", "mcp", "mmm", "proxy", "web"} {
		names = append(names, "main-"+label+"."+domain)
	}
	return names
}

// The domains the watch reads and the certificates expected for them,
// written from the unexpired certificates of 2026-12-09. Default on: a new
// name or CA is a change here.
func DefaultDomains() []*Domain {
	// the hosts named in bringyour.com's and ur.network's lb certificates
	hostLabels := []string{"connect", "cosmic", "crisp", "fireside", "fuji", "gala", "honey", "jazz", "snow"}
	platformNames := func(domain string) []string {
		names := []string{domain, "www." + domain}
		for _, label := range []string{"api", "api-v4", "api-v6", "connect", "connect-v4", "connect-v6", "gossip", "grafana", "mcp"} {
			names = append(names, label+"."+domain)
		}
		for _, label := range []string{"api-v4", "api-v6", "connect-v4", "connect-v6"} {
			names = append(names, "main-"+label+"."+domain)
		}
		for _, host := range hostLabels {
			names = append(names, "*."+host+"."+domain)
		}
		return append(names, mainNames(domain)...)
	}
	bringyourNames := platformNames("bringyour.com")
	for _, label := range []string{"app", "auth", "cosmic", "crisp", "fireside", "fuji", "gala", "honey", "jazz", "snow", "manager", "whodis"} {
		bringyourNames = append(bringyourNames, label+".bringyour.com")
	}
	// the edges' own names, on the lb certificate or on an edge's own
	// certificate: edge-0 to edge-8
	for edge := range 9 {
		host := "by-us-fmt-5-edge-" + strconv.Itoa(edge) + ".bringyour.com"
		bringyourNames = append(bringyourNames, host, "*."+host)
	}
	// the extenders' measurement names (connect lag_names.go)
	bringyourNames = append(bringyourNames,
		"{id}.extender.bringyour.com",
		"{id}.ipv4.extender.bringyour.com",
		"{id}.ipv6.extender.bringyour.com",
	)
	cloudflareZone := func(domain string, labels ...string) []string {
		names := []string{domain, "*." + domain}
		for _, label := range labels {
			names = append(names, label+"."+domain)
		}
		return append(names, mainNames(domain)...)
	}
	return []*Domain{
		{
			Name: "ur.io",
			Rules: []*Rule{{
				Issuers: cloudflareZoneIssuers(),
				Names: cloudflareZone("ur.io",
					"www", "docs", "preview",
					"apt", "altstore", "feedback",
					"pay", "shop", "account.shop", "status", "newsletter",
					"img.updates", "r.updates",
				),
			}},
		},
		{
			Name: "ur.xyz",
			Rules: []*Rule{
				{Issuers: cloudflareZoneIssuers(), Names: cloudflareZone("ur.xyz", "www", "preview")},
				{Issuers: []Issuer{IssuerAmazon}, Names: []string{"ur.xyz", "www.ur.xyz"}},
			},
		},
		{
			Name:  "ww.dev",
			Rules: []*Rule{{Issuers: cloudflareZoneIssuers(), Names: cloudflareZone("ww.dev", "www", "cdn")}},
		},
		{
			Name:  "vpn.dev",
			Rules: []*Rule{{Issuers: cloudflareZoneIssuers(), Names: cloudflareZone("vpn.dev", "www")}},
		},
		{
			Name:  "lag.dev",
			Rules: []*Rule{{Issuers: cloudflareZoneIssuers(), Names: cloudflareZone("lag.dev", "www")}},
		},
		{
			Name: "bringyour.com",
			Rules: []*Rule{
				{Issuers: []Issuer{IssuerLetsEncrypt}, Names: bringyourNames},
				{Issuers: []Issuer{IssuerAmazon}, Names: []string{"bringyour.com", "www.bringyour.com"}},
			},
		},
		{
			Name: "ur.network",
			Rules: []*Rule{
				{Issuers: []Issuer{IssuerLetsEncrypt}, Names: platformNames("ur.network")},
				{Issuers: []Issuer{IssuerAmazon}, Names: []string{"ur.network", "www.ur.network"}},
			},
			Accepted: []string{
				// a retired name's last certificate (Let's Encrypt, 2026-10-24),
				// accepted until it expires 2027-01-22. The name stays out of
				// the rules, so any other certificate for it is a finding
				// (owner, 2026-12-09).
				"2d8d371d0a482f0956217a1b9c78ca44ce879a3d310dfa864e956dd7b2703e66",
			},
		},
	}
}

// One issuance, the fields of Cert Spotter's issuance object the watch reads
// (https://sslmate.com/help/reference/ct_search_api_v1).
type Issuance struct {
	// opaque; the cursor of the next page
	Id string `json:"id"`
	// shared by a certificate and its precertificate
	TbsSha256  string          `json:"tbs_sha256"`
	CertSha256 string          `json:"cert_sha256"`
	DnsNames   []string        `json:"dns_names"`
	Issuer     *IssuanceIssuer `json:"issuer"`
	NotBefore  time.Time       `json:"not_before"`
	NotAfter   time.Time       `json:"not_after"`
}

type IssuanceIssuer struct {
	FriendlyName string   `json:"friendly_name"`
	Name         string   `json:"name"`
	CaaDomains   []string `json:"caa_domains"`
}

// Why a certificate is unexpected.
const (
	// its issuer is not one the domain uses
	ReasonIssuer = "issuer"
	// it certifies a name of the domain that its issuer may not certify
	ReasonName = "name"
)

// Every reason, in a fixed order.
func Reasons() []string {
	return []string{ReasonIssuer, ReasonName}
}

// An unexpected certificate. It holds what judging it again needs, so a
// finding kept across runs is judged by the code that runs, and carries only
// public CT data.
type Finding struct {
	Domain    string `json:"domain"`
	Id        string `json:"id"`
	TbsSha256 string `json:"tbs_sha256"`
	// the issuer's curated name and CAA domains
	IssuerName       string   `json:"issuer_name"`
	IssuerCaaDomains []string `json:"issuer_caa_domains,omitempty"`
	// the names it certifies in the domain
	Names []string `json:"names"`
	// with ReasonName, the names its issuer may not certify
	UnexpectedNames []string  `json:"unexpected_names,omitempty"`
	NotBefore       time.Time `json:"not_before"`
	NotAfter        time.Time `json:"not_after"`
	Reason          string    `json:"reason"`
}

// The issuance a finding was made from, as Judge reads it.
func (self *Finding) issuance() *Issuance {
	return &Issuance{
		Id:        self.Id,
		TbsSha256: self.TbsSha256,
		DnsNames:  self.Names,
		Issuer:    &IssuanceIssuer{FriendlyName: self.IssuerName, CaaDomains: self.IssuerCaaDomains},
		NotBefore: self.NotBefore,
		NotAfter:  self.NotAfter,
	}
}

// Rejudge judges a kept finding again with domain's rules, nil when it is no
// longer unexpected: its certificate was accepted, or the rules now expect it.
func Rejudge(domain *Domain, finding *Finding) *Finding {
	return Judge(domain, finding.issuance())
}

// Judge returns the finding of an unexpected issuance, nil for an expected
// one, one that certifies no name of the domain, or one the domain accepted.
// An unknown issuer is ReasonIssuer even when its names are unexpected too.
func Judge(domain *Domain, issuance *Issuance) *Finding {
	domainName := normalizeName(domain.Name)
	names := []string{}
	for _, dnsName := range issuance.DnsNames {
		name := normalizeName(dnsName)
		if name == domainName || strings.HasSuffix(name, "."+domainName) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	names = slices.Compact(names)
	if len(names) == 0 {
		return nil
	}
	if slices.Contains(domain.Accepted, strings.ToLower(issuance.TbsSha256)) {
		return nil
	}
	finding := &Finding{
		Domain:    domainName,
		Id:        issuance.Id,
		TbsSha256: strings.ToLower(issuance.TbsSha256),
		Names:     names,
		NotBefore: issuance.NotBefore,
		NotAfter:  issuance.NotAfter,
	}
	var issuer Issuer
	if issuance.Issuer != nil {
		finding.IssuerName = issuance.Issuer.FriendlyName
		finding.IssuerCaaDomains = slices.Clone(issuance.Issuer.CaaDomains)
		issuer = recognizeIssuer(issuance.Issuer.CaaDomains, issuance.Issuer.FriendlyName)
	}
	domainIssuers := []Issuer{}
	for _, rule := range domain.Rules {
		domainIssuers = append(domainIssuers, rule.Issuers...)
	}
	if issuer == "" || !slices.Contains(domainIssuers, issuer) {
		finding.Reason = ReasonIssuer
		return finding
	}
	for _, name := range names {
		allowed := slices.ContainsFunc(domain.Rules, func(rule *Rule) bool {
			return slices.Contains(rule.Issuers, issuer) && slices.ContainsFunc(rule.Names, func(pattern string) bool {
				return nameMatches(pattern, name)
			})
		})
		if !allowed {
			finding.UnexpectedNames = append(finding.UnexpectedNames, name)
		}
	}
	if len(finding.UnexpectedNames) == 0 {
		return nil
	}
	finding.Reason = ReasonName
	return finding
}

// One extender id label, as connect's Id.String writes it.
var extenderIdLabel = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Whether name is pattern: equal label by label, a "{id}" label matching one
// extender id. A literal "*" label matches only itself.
func nameMatches(pattern string, name string) bool {
	patternLabels := strings.Split(normalizeName(pattern), ".")
	nameLabels := strings.Split(name, ".")
	if len(patternLabels) != len(nameLabels) {
		return false
	}
	for index, patternLabel := range patternLabels {
		if patternLabel == "{id}" {
			if !extenderIdLabel.MatchString(nameLabels[index]) {
				return false
			}
			continue
		}
		if patternLabel != nameLabels[index] {
			return false
		}
	}
	return true
}

// A name as the watch compares it: lower case, without surrounding space or
// the trailing dot.
func normalizeName(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}
