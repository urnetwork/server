package emailauth

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
)

// Synthetic public keys, made for these tests from keys that were then
// discarded: no published key appears here.
const (
	testRsa1024Spki  = "MIGfMA0GCSqGSIb3DQEBAQUAA4GNADCBiQKBgQDZMKijWx4N9x8QAOVyiDrhLFfMH7fmT52tSDXAEy96jAMANZAxYNwvx7bl3BCL1L5HhBT31I+ugf4StFV7rq4LMeIUIjuuJD17X9vbTIxq0tCpTBi50UBbiDxNE2aSvDYiT3Zm/wor1MivbAkc0i9u5Qk9EOhmfdrYd9A72vSmAQIDAQAB"
	testRsa2048Spki  = "MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEAufMY+2oGn4KgJ5MTvKZK0W4w7zPzolo1tTsBpyty67aW1/0KwEbWG9OGF9J90aFUTANNDbWhNgSkq4V14/V1G996C4oiuoc2WRnwEQIJUp7lVevWln2G7saq0pDUWikMwwBtvGG4Rh/wjl3gBytOpNCr7bxKH49ycBpKFZ67Qb3+wNEm++3sK1gPaVSJJ7+aX3w7zusClwhK910nMG1xpvH2e3JEyAgNZUXJT13+E6lFpbkVeHRmx2gdfw4TKz24scUqYCx5974PlEyD6EpCqaMHHLKqn6LyF6duT0Y3hnIxvou2eV/WE+kigz+vyy0rKWWiLNXNb1+ne6rh24mkmwIDAQAB"
	testRsa2048Pkcs1 = "MIIBCgKCAQEAufMY+2oGn4KgJ5MTvKZK0W4w7zPzolo1tTsBpyty67aW1/0KwEbWG9OGF9J90aFUTANNDbWhNgSkq4V14/V1G996C4oiuoc2WRnwEQIJUp7lVevWln2G7saq0pDUWikMwwBtvGG4Rh/wjl3gBytOpNCr7bxKH49ycBpKFZ67Qb3+wNEm++3sK1gPaVSJJ7+aX3w7zusClwhK910nMG1xpvH2e3JEyAgNZUXJT13+E6lFpbkVeHRmx2gdfw4TKz24scUqYCx5974PlEyD6EpCqaMHHLKqn6LyF6duT0Y3hnIxvou2eV/WE+kigz+vyy0rKWWiLNXNb1+ne6rh24mkmwIDAQAB"
	testEd25519      = "IyuFPgN58OrNj+WXquQIyWG5hbYN8oCUJRjLrk+Rd6k="
)

// A resolver that answers from a table: a name's TXT values, or a failure.
// A name it does not hold has no TXT records. It records what was asked.
type testResolver struct {
	txts   map[string][]string
	failed map[string]bool
	asked  []string
}

func newTestResolver(txts map[string][]string) *testResolver {
	return &testResolver{txts: txts, failed: map[string]bool{}}
}

func (self *testResolver) LookupTXT(ctx context.Context, name string) ([]string, error) {
	self.asked = append(self.asked, name)
	if self.failed[name] {
		return nil, errors.New("server failure")
	}
	return slices.Clone(self.txts[name]), nil
}

// The records the default domains publish on 2026-12-08, with synthetic keys
// of the published sizes.
func testPublishedRecords() map[string][]string {
	return map[string][]string{
		"ur.io": {
			"google-site-verification=synthetic",
			"v=spf1 include:_spf.google.com include:amazonses.com ~all",
		},
		"_spf.google.com": {"v=spf1 ip4:192.0.2.0/24 ip6:2001:db8::/32 ~all"},
		"amazonses.com":   {"v=spf1 ip4:198.51.100.0/24 ip4:203.0.113.0/24 -all"},
		"_dmarc.ur.io":    {"v=DMARC1; p=reject; rua=mailto:aggregate@reports.example"},
		// the retiring 1024-bit selector, not expected
		"google._domainkey.ur.io":                           {"v=DKIM1; k=rsa; p=" + testRsa1024Spki},
		"google2048._domainkey.ur.io":                       {"v=DKIM1; k=rsa; p=" + testRsa2048Spki},
		"brevo1._domainkey.ur.io":                           {"k=rsa;p=" + testRsa2048Spki},
		"brevo2._domainkey.ur.io":                           {"k=rsa;p=" + testRsa2048Spki},
		"w4g7i33vibzg67arjy7ydpmh3pvovx5q._domainkey.ur.io": {"p=" + testRsa2048Spki},
		"intercom._domainkey.ur.io":                         {"k=rsa;p=" + testRsa1024Spki},
		// the dead SES selector, not expected
		"gspi5d42v3dgu44z3hxw3oxbrpthkf7n._domainkey.ur.io": {"p="},
		"ur.xyz":                   {"google-site-verification=synthetic", "v=spf1 include:_spf.google.com ~all"},
		"_dmarc.ur.xyz":            {"v=DMARC1; p=reject; sp=reject; adkim=s; aspf=s; rua=mailto:aggregate@reports.example"},
		"google._domainkey.ur.xyz": {"v=DKIM1; k=rsa; p=" + testRsa2048Spki},
		"bringyour.com":            {"v=spf1 include:_spf.google.com include:amazonses.com ~all"},
		"_dmarc.bringyour.com":     {"v=DMARC1; p=reject; rua=mailto:reports@bringyour.example"},
		// the retiring 1024-bit selector, not expected
		"google._domainkey.bringyour.com":     {"v=DKIM1; k=rsa; p=" + testRsa1024Spki},
		"google2048._domainkey.bringyour.com": {"v=DKIM1; k=rsa; p=" + testRsa2048Spki},
	}
}

// The codes of findings, in order.
func testCodes(findings []Finding) []string {
	codes := []string{}
	for _, finding := range findings {
		codes = append(codes, finding.Code)
	}
	return codes
}

func testDomain(name string) *Domain {
	for _, domain := range DefaultDomains() {
		if domain.Name == name {
			return domain
		}
	}
	return nil
}

// The records as published pass every check. The only finding is the
// expected Warning of the 1024-bit key still in use, intercom on ur.io; the
// retiring google selectors of ur.io and bringyour.com and the dead SES
// selector are not judged.
func TestDefaultDomainsPassAsPublished(t *testing.T) {
	resolver := newTestResolver(testPublishedRecords())
	findings := []Finding{}
	for _, domain := range DefaultDomains() {
		checked, err := CheckDomain(context.Background(), resolver, domain, DefaultSettings())
		if err != nil {
			t.Fatal(err)
		}
		findings = append(findings, checked...)
	}
	want := []Finding{
		{Domain: "ur.io", Selector: "intercom", Kind: KindDkim, Code: DkimWeakKey, Detail: "bits=1024", Warning: true},
	}
	if !slices.Equal(findings, want) {
		t.Fatalf("findings = %+v, want %+v", findings, want)
	}
	for _, name := range resolver.asked {
		if strings.HasPrefix(name, "google._domainkey.ur.io") || strings.HasPrefix(name, "google._domainkey.bringyour.com") || strings.HasPrefix(name, "gspi5d42v3dgu44z3hxw3oxbrpthkf7n.") {
			t.Fatalf("a selector that is not expected was asked: %s", name)
		}
	}
}

// ur.xyz keeps its Google mail (owner, 2026-12-08): its `google` selector
// is expected, so a missing key is an incident and a short one a Warning.
func TestUrXyzExpectsItsGoogleSelector(t *testing.T) {
	records := testPublishedRecords()
	delete(records, "google._domainkey.ur.xyz")
	findings, err := CheckDomain(context.Background(), newTestResolver(records), testDomain("ur.xyz"), DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if codes := testCodes(findings); !slices.Equal(codes, []string{DkimMissing}) {
		t.Fatalf("missing key codes = %v", codes)
	}
	records["google._domainkey.ur.xyz"] = []string{"v=DKIM1; k=rsa; p=" + testRsa1024Spki}
	findings, err = CheckDomain(context.Background(), newTestResolver(records), testDomain("ur.xyz"), DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	want := []Finding{
		{Domain: "ur.xyz", Selector: "google", Kind: KindDkim, Code: DkimWeakKey, Detail: "bits=1024", Warning: true},
	}
	if !slices.Equal(findings, want) {
		t.Fatalf("short key findings = %+v, want %+v", findings, want)
	}
}

// The retiring google selectors of ur.io and bringyour.com may disappear:
// nothing is expected of them.
func TestRetiredGoogleSelectorsMayDisappear(t *testing.T) {
	records := testPublishedRecords()
	delete(records, "google._domainkey.ur.io")
	delete(records, "google._domainkey.bringyour.com")
	findings, err := CheckDomain(context.Background(), newTestResolver(records), testDomain("ur.io"), DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if codes := testCodes(findings); !slices.Equal(codes, []string{DkimWeakKey}) {
		t.Fatalf("ur.io codes = %v, want only intercom's weak key", codes)
	}
	findings, err = CheckDomain(context.Background(), newTestResolver(records), testDomain("bringyour.com"), DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("bringyour.com findings = %+v", findings)
	}
}

// A lookup that does not answer is an error, not a finding: nothing is
// judged from it.
func TestALookupThatFailsJudgesNothing(t *testing.T) {
	for _, name := range []string{"_dmarc.ur.io", "ur.io", "amazonses.com", "brevo2._domainkey.ur.io"} {
		resolver := newTestResolver(testPublishedRecords())
		resolver.failed[name] = true
		findings, err := CheckDomain(context.Background(), resolver, testDomain("ur.io"), DefaultSettings())
		if err == nil {
			t.Fatalf("a failed lookup of %s was judged: %+v", name, findings)
		}
	}
}

func TestNotFoundIsAnAnswer(t *testing.T) {
	if !notFound(&net.DNSError{Err: "no such host", Name: "_dmarc.example.org", IsNotFound: true}) {
		t.Fatal("a name that does not exist was read as a failure")
	}
	for _, err := range []error{nil, errors.New("timeout"), &net.DNSError{Err: "server misbehaving", Name: "example.org", IsTemporary: true}} {
		if notFound(err) {
			t.Fatalf("%v was read as an answer", err)
		}
	}
}
