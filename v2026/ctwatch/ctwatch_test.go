package ctwatch

import (
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The issuers as Cert Spotter describes them (2026-12-09), with their CAA
// domains.
var (
	testLetsEncrypt = &IssuanceIssuer{FriendlyName: "Let's Encrypt", Name: "C=US, O=Let's Encrypt, CN=YE1", CaaDomains: []string{"letsencrypt.org"}}
	testGoogle      = &IssuanceIssuer{FriendlyName: "Google Trust Services", Name: "C=US, O=Google Trust Services, CN=WE1", CaaDomains: []string{"pki.goog"}}
	testSectigo     = &IssuanceIssuer{FriendlyName: "Sectigo", Name: "C=GB, O=Sectigo Limited, CN=Sectigo Public Server Authentication CA DV E36", CaaDomains: []string{"sectigo.com", "comodo.com", "comodoca.com", "usertrust.com", "trust-provider.com", "entrust.net", "affirmtrust.com"}}
	testSslCom      = &IssuanceIssuer{FriendlyName: "SSL.com", Name: "C=US, O=SSL Corporation, CN=Cloudflare TLS Issuing ECC CA 4", CaaDomains: []string{"ssl.com"}}
	testAmazon      = &IssuanceIssuer{FriendlyName: "Amazon Trust Services", Name: "C=US, O=Amazon, CN=Amazon RSA 2048 M01", CaaDomains: []string{"amazon.com", "amazontrust.com", "awstrust.com", "amazonaws.com"}}
	testOtherCa     = &IssuanceIssuer{FriendlyName: "DigiCert", Name: "C=US, O=DigiCert Inc, CN=DigiCert Global G2 TLS RSA SHA256 2020 CA1", CaaDomains: []string{"digicert.com"}}
)

// A synthetic issuance of names by issuer, with a hash of its own.
func testIssuance(id string, issuer *IssuanceIssuer, names ...string) *Issuance {
	return &Issuance{
		Id:         id,
		TbsSha256:  strings.Repeat(id, 64)[:64],
		CertSha256: strings.Repeat("c", 64),
		DnsNames:   names,
		Issuer:     issuer,
		NotBefore:  time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		NotAfter:   time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC),
	}
}

func testDomain(t *testing.T, name string) *Domain {
	t.Helper()
	for _, domain := range DefaultDomains() {
		if domain.Name == name {
			return domain
		}
	}
	t.Fatalf("no default domain %s", name)
	return nil
}

// The certificates we use are expected, in the shapes the domains held on
// 2026-12-09: our Let's Encrypt certificates, Cloudflare's Universal SSL and
// edge certificates from each of its CAs, the vendors' certificates, the ACM
// certificates, and the extenders' measurement certificates. A vendor's own
// names beside ours are not judged.
func TestJudgeExpectsTheCertificatesWeUse(t *testing.T) {
	extenderId := "01a18c65-71dd-3fb8-4753-a3c4514d08cb"
	for _, c := range []struct {
		domain   string
		issuance *Issuance
	}{
		{"ur.io", testIssuance("1", testLetsEncrypt, append(mainNames("ur.io"), "docs.ur.io", "preview.ur.io", "ur.io", "www.ur.io")...)},
		{"ur.io", testIssuance("2", testGoogle, "*.ur.io", "ur.io")},
		{"ur.io", testIssuance("3", testSectigo, "*.ur.io", "ur.io")},
		{"ur.io", testIssuance("4", testGoogle, "1dd0af0f.sni.cloudflaressl.com", "apt.ur.io")},
		{"ur.io", testIssuance("5", testGoogle, "pay.ur.io")},
		{"ur.io", testIssuance("6", testLetsEncrypt, "account.shop.ur.io")},
		{"ur.io", testIssuance("7", testLetsEncrypt, "r.updates.ur.io")},
		{"ur.xyz", testIssuance("8", testAmazon, "www.ur.xyz")},
		{"ur.xyz", testIssuance("9", testLetsEncrypt, append(mainNames("ur.xyz"), "preview.ur.xyz", "ur.xyz", "www.ur.xyz")...)},
		{"vpn.dev", testIssuance("a", testSslCom, "*.vpn.dev", "vpn.dev")},
		{"ww.dev", testIssuance("b", testLetsEncrypt, "cdn.ww.dev")},
		{"lag.dev", testIssuance("c", testLetsEncrypt, append(mainNames("lag.dev"), "lag.dev", "www.lag.dev")...)},
		{"bringyour.com", testIssuance("d", testAmazon, "bringyour.com", "www.bringyour.com")},
		{"bringyour.com", testIssuance("e", testLetsEncrypt, extenderId+".extender.bringyour.com", extenderId+".ipv4.extender.bringyour.com", extenderId+".ipv6.extender.bringyour.com")},
		{"bringyour.com", testIssuance("f", testLetsEncrypt, "*.snow.bringyour.com", "api-v6.bringyour.com", "main-connect-v4.bringyour.com", "whodis.bringyour.com", "main-mmm.bringyour.com")},
		{"bringyour.com", testIssuance("g", testLetsEncrypt, "*.by-us-fmt-5-edge-7.bringyour.com", "by-us-fmt-5-edge-0.bringyour.com")},
		{"bringyour.com", testIssuance("j", testLetsEncrypt, "*.by-us-fmt-5-edge-8.bringyour.com", "by-us-fmt-5-edge-8.bringyour.com")},
		{"ur.network", testIssuance("h", testAmazon, "ur.network", "www.ur.network")},
		{"ur.network", testIssuance("i", testLetsEncrypt, "*.fireside.ur.network", "api.ur.network", "main-lb.ur.network", "ur.network", "www.ur.network")},
	} {
		if finding := Judge(testDomain(t, c.domain), c.issuance); finding != nil {
			t.Errorf("%s %v by %s: %+v", c.domain, c.issuance.DnsNames, c.issuance.Issuer.FriendlyName, *finding)
		}
	}
}

// A CA the domain does not use is an issuer finding, Amazon included outside
// its ACM names' domains; a name of the domain that the issuer may not certify
// is a name finding that lists it. A literal wildcard name matches only
// itself, and an extender pattern only an extender id.
func TestJudgeFindsUnexpectedCertificates(t *testing.T) {
	for _, c := range []struct {
		name       string
		domain     string
		issuance   *Issuance
		reason     string
		unexpected []string
	}{
		{name: "another CA", domain: "ur.io", issuance: testIssuance("1", testOtherCa, "pay.ur.io"), reason: ReasonIssuer},
		{name: "amazon in a cloudflare zone", domain: "ur.io", issuance: testIssuance("2", testAmazon, "ur.io"), reason: ReasonIssuer},
		{name: "a cloudflare CA on route 53", domain: "bringyour.com", issuance: testIssuance("3", testGoogle, "api.bringyour.com"), reason: ReasonIssuer},
		{name: "an issuer cert spotter does not name", domain: "ur.io", issuance: testIssuance("4", nil, "ur.io"), reason: ReasonIssuer},
		{name: "a name we do not serve", domain: "ur.io", issuance: testIssuance("5", testLetsEncrypt, "ur.io", "login.ur.io"), reason: ReasonName, unexpected: []string{"login.ur.io"}},
		{name: "a wildcard name is not every name", domain: "ur.io", issuance: testIssuance("6", testGoogle, "evil.ur.io"), reason: ReasonName, unexpected: []string{"evil.ur.io"}},
		{name: "amazon beyond its ACM names", domain: "ur.xyz", issuance: testIssuance("7", testAmazon, "preview.ur.xyz"), reason: ReasonName, unexpected: []string{"preview.ur.xyz"}},
		{name: "not an extender id", domain: "bringyour.com", issuance: testIssuance("8", testLetsEncrypt, "login.extender.bringyour.com"), reason: ReasonName, unexpected: []string{"login.extender.bringyour.com"}},
		{name: "a deeper name under a host wildcard", domain: "bringyour.com", issuance: testIssuance("9", testLetsEncrypt, "a.b.snow.bringyour.com"), reason: ReasonName, unexpected: []string{"a.b.snow.bringyour.com"}},
		{name: "an edge we do not have", domain: "bringyour.com", issuance: testIssuance("b", testLetsEncrypt, "by-us-fmt-5-edge-9.bringyour.com"), reason: ReasonName, unexpected: []string{"by-us-fmt-5-edge-9.bringyour.com"}},
		{name: "a name beside another domain's", domain: "ur.network", issuance: testIssuance("a", testLetsEncrypt, "beta.example.ur.network", "www.example.org"), reason: ReasonName, unexpected: []string{"beta.example.ur.network"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			finding := Judge(testDomain(t, c.domain), c.issuance)
			if finding == nil {
				t.Fatal("expected")
			}
			if finding.Reason != c.reason || !slices.Equal(finding.UnexpectedNames, c.unexpected) || finding.Domain != c.domain || finding.Id != c.issuance.Id {
				t.Fatalf("finding %+v, want %s %v", *finding, c.reason, c.unexpected)
			}
			for _, name := range finding.Names {
				if name != c.domain && !strings.HasSuffix(name, "."+c.domain) {
					t.Fatalf("finding names %v hold a name outside %s", finding.Names, c.domain)
				}
			}
		})
	}
}

// A certificate with no name in the domain is not the domain's; an accepted
// certificate is no finding, and a kept finding judged again after its
// acceptance is gone. An issuer without CAA domains is known by its name.
func TestJudgeAcceptedForeignAndFriendlyName(t *testing.T) {
	domain := testDomain(t, "ur.io")
	if finding := Judge(domain, testIssuance("1", testOtherCa, "shop.example.com")); finding != nil {
		t.Fatalf("a certificate of other names is a finding: %+v", *finding)
	}
	unexpected := testIssuance("2", testLetsEncrypt, "login.ur.io")
	finding := Judge(domain, unexpected)
	if finding == nil {
		t.Fatal("expected")
	}
	if again := Rejudge(domain, finding); again == nil || again.Reason != ReasonName {
		t.Fatalf("judged again: %+v", again)
	}
	domain.Accepted = append(domain.Accepted, unexpected.TbsSha256)
	if Judge(domain, unexpected) != nil || Rejudge(domain, finding) != nil {
		t.Fatal("an accepted certificate is still a finding")
	}
	byName := testIssuance("3", &IssuanceIssuer{FriendlyName: "Let's Encrypt"}, "www.ur.io")
	if finding := Judge(testDomain(t, "ur.io"), byName); finding != nil {
		t.Fatalf("an issuer known by its name: %+v", *finding)
	}
}

// A retired name stays out of the rules and only its last certificate is
// accepted, by its tbs_sha256: that certificate is no finding, and a finding
// of it kept from before the acceptance is gone when judged again. Any other
// certificate for the name is a finding: a renewal with the same names from
// the same CA, and a certificate from any CA.
func TestJudgeRetiredNameAcceptsOnlyItsLastCertificate(t *testing.T) {
	retiredName := "beta.app.ur.network"
	domain := testDomain(t, "ur.network")
	// as Cert Spotter lists it; its other name is not ours
	last := &Issuance{
		Id:        "1",
		TbsSha256: "2d8d371d0a482f0956217a1b9c78ca44ce879a3d310dfa864e956dd7b2703e66",
		DnsNames:  []string{retiredName, "www.example.org"},
		Issuer:    testLetsEncrypt,
		NotBefore: time.Date(2026, 10, 24, 6, 43, 48, 0, time.UTC),
		NotAfter:  time.Date(2027, 1, 22, 6, 43, 47, 0, time.UTC),
	}
	if finding := Judge(domain, last); finding != nil {
		t.Fatalf("the accepted certificate is a finding: %+v", *finding)
	}
	unaccepted := *domain
	unaccepted.Accepted = nil
	kept := Judge(&unaccepted, last)
	if kept == nil || kept.Reason != ReasonName || !slices.Equal(kept.UnexpectedNames, []string{retiredName}) {
		t.Fatalf("the certificate before its acceptance: %+v", kept)
	}
	if again := Rejudge(domain, kept); again != nil {
		t.Fatalf("a kept finding of the accepted certificate judged again: %+v", *again)
	}

	renewal := testIssuance("2", testLetsEncrypt, retiredName, "www.example.org")
	finding := Judge(domain, renewal)
	if finding == nil || finding.Reason != ReasonName || !slices.Equal(finding.UnexpectedNames, []string{retiredName}) {
		t.Fatalf("a renewal: %+v", finding)
	}
	for _, c := range []struct {
		id     string
		issuer *IssuanceIssuer
	}{
		{id: "3", issuer: testLetsEncrypt},
		{id: "4", issuer: testGoogle},
		{id: "5", issuer: testSectigo},
		{id: "6", issuer: testSslCom},
		{id: "7", issuer: testAmazon},
		{id: "8", issuer: testOtherCa},
	} {
		if finding := Judge(domain, testIssuance(c.id, c.issuer, retiredName)); finding == nil {
			t.Errorf("a certificate for the retired name by %s is no finding", c.issuer.FriendlyName)
		}
	}
}

// The defaults are well formed: every rule names known issuers and only
// names of its domain, and every accepted tbs_sha256 is written as Judge
// compares it.
func TestDefaultDomainsAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, domain := range DefaultDomains() {
		if seen[domain.Name] {
			t.Errorf("%s repeats", domain.Name)
		}
		seen[domain.Name] = true
		if len(domain.Rules) == 0 {
			t.Errorf("%s has no rule", domain.Name)
		}
		for _, rule := range domain.Rules {
			for _, issuer := range rule.Issuers {
				if !slices.ContainsFunc(knownIssuers, func(known knownIssuer) bool { return known.issuer == issuer }) {
					t.Errorf("%s: unknown issuer %s", domain.Name, issuer)
				}
			}
			for _, name := range rule.Names {
				if name != normalizeName(name) || name != domain.Name && !strings.HasSuffix(name, "."+domain.Name) {
					t.Errorf("%s: name %q is outside the domain or not normalized", domain.Name, name)
				}
			}
		}
		for _, tbsSha256 := range domain.Accepted {
			if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(tbsSha256) {
				t.Errorf("%s: accepted %q is not a lower case hex sha256", domain.Name, tbsSha256)
			}
		}
	}
	if !slices.Equal(slices.Sorted(maps.Keys(seen)), []string{"bringyour.com", "lag.dev", "ur.io", "ur.network", "ur.xyz", "vpn.dev", "ww.dev"}) {
		t.Fatalf("domains = %v", seen)
	}
}
