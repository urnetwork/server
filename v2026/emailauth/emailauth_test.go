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
		// an SES standby selector: its key is empty by design, so it is not
		// expected here, but its CNAME must stay published (SES requires all
		// three; the DNS watch, dnswatch, pages if one goes)
		"gspi5d42v3dgu44z3hxw3oxbrpthkf7n._domainkey.ur.io": {"p="},
		"ur.xyz":                   {"google-site-verification=synthetic", "v=spf1 include:_spf.google.com ~all"},
		"_dmarc.ur.xyz":            {"v=DMARC1; p=reject; sp=reject; adkim=s; aspf=s; rua=mailto:aggregate@reports.example"},
		"google._domainkey.ur.xyz": {"v=DKIM1; k=rsa; p=" + testRsa2048Spki},
		"bringyour.com": {
			"v=spf1 include:_spf.google.com include:amazonses.com -all",
			"yandex-verification: synthetic",
			// Brevo's domain verification (12-09)
			"brevo-code:synthetic",
		},
		"_dmarc.bringyour.com": {"v=DMARC1; p=reject; rua=mailto:reports@bringyour.example"},
		// the retiring 1024-bit selector, not expected
		"google._domainkey.bringyour.com":     {"v=DKIM1; k=rsa; p=" + testRsa1024Spki},
		"google2048._domainkey.bringyour.com": {"v=DKIM1; k=rsa; p=" + testRsa2048Spki},
		// the mail switch's senders (12-09): Brevo, and the SES identity's
		// active selector; its two standby selectors have empty keys and are
		// not expected
		"brevo1._domainkey.bringyour.com":                           {"k=rsa;p=" + testRsa2048Spki},
		"brevo2._domainkey.bringyour.com":                           {"k=rsa;p=" + testRsa2048Spki},
		"yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5._domainkey.bringyour.com": {"p=" + testRsa2048Spki},
		"6echbnd7jeo36uwd3ojerq6i5ehq6fvi._domainkey.bringyour.com": {"p="},
		"pmdt3cpurlu62vzo442vcyo3coelzmzs._domainkey.bringyour.com": {"p="},
		// Brevo's newsletter subdomain
		"updates.ur.io": {
			"v=spf1 include:spf.brevo.com mx -all",
			"brevo-code:synthetic",
		},
		"spf.brevo.com":                   {"v=spf1 ip4:192.0.2.128/25 -all"},
		"_dmarc.updates.ur.io":            {"v=DMARC1; p=reject; rua=mailto:aggregate@reports.example"},
		"brevo1._domainkey.updates.ur.io": {"k=rsa;p=" + testRsa2048Spki},
		"brevo2._domainkey.updates.ur.io": {"k=rsa;p=" + testRsa2048Spki},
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

// The records as published pass every check with no finding, not even a
// Warning: every expected key is 2048 bits. The retiring google selectors of
// ur.io and bringyour.com, the SES standby selectors and the deleted intercom
// selector are never asked.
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
	if len(findings) != 0 {
		t.Fatalf("findings = %+v, want none", findings)
	}
	for _, name := range resolver.asked {
		if strings.HasPrefix(name, "google._domainkey.ur.io") || strings.HasPrefix(name, "google._domainkey.bringyour.com") || strings.HasPrefix(name, "gspi5d42v3dgu44z3hxw3oxbrpthkf7n.") || strings.HasPrefix(name, "ywtbmhsmtal5cw5xesw5h2sch5ca3dha.") || strings.HasPrefix(name, "6echbnd7jeo36uwd3ojerq6i5ehq6fvi.") || strings.HasPrefix(name, "pmdt3cpurlu62vzo442vcyo3coelzmzs.") || strings.HasPrefix(name, "intercom._domainkey.") {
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
	if len(findings) != 0 {
		t.Fatalf("ur.io findings = %+v", findings)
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

// updates.ur.io, Brevo's newsletter subdomain, is judged like ur.io (owner,
// 2026-12-08): a missing Brevo key or a DMARC that stops rejecting there is a
// regression, because Brevo's newsletters would then fail DMARC.
func TestUpdatesUrIoBrevoRecordsAreJudged(t *testing.T) {
	var updates *Domain
	for _, domain := range DefaultDomains() {
		if domain.Name == "updates.ur.io" {
			updates = domain
		}
	}
	if updates == nil {
		t.Fatalf("updates.ur.io is not a default domain")
	}
	if !slices.Equal(updates.DkimSelectors, []string{"brevo1", "brevo2"}) {
		t.Fatalf("updates.ur.io selectors=%v want [brevo1 brevo2]", updates.DkimSelectors)
	}

	records := testPublishedRecords()
	findings, err := CheckDomain(context.Background(), newTestResolver(records), updates, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("as published: findings=%v want none", testCodes(findings))
	}

	records = testPublishedRecords()
	delete(records, "brevo2._domainkey.updates.ur.io")
	findings, err = CheckDomain(context.Background(), newTestResolver(records), updates, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if !testHasRegression(findings, "brevo2") {
		t.Fatalf("missing brevo2 key: findings=%v want a DKIM regression", testCodes(findings))
	}

	records = testPublishedRecords()
	records["_dmarc.updates.ur.io"] = []string{"v=DMARC1; p=none; rua=mailto:aggregate@reports.example"}
	findings, err = CheckDomain(context.Background(), newTestResolver(records), updates, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if !testHasRegression(findings, "") {
		t.Fatalf("p=none: findings=%v want a DMARC regression", testCodes(findings))
	}
}

// bringyour.com is the mail switch's ready sender (12-09): the SES identity's
// active selector and Brevo's two selectors must each publish a valid key, so a
// missing or emptied one is a regression before the switch needs it. The SES
// standby selectors' keys are not judged here: they are empty by design, and
// a missing standby CNAME is the DNS watch's to page on (dnswatch).
func TestBringyourComMailSwitchSelectorsAreJudged(t *testing.T) {
	bringyour := testDomain("bringyour.com")
	if bringyour == nil {
		t.Fatal("bringyour.com is not a default domain")
	}
	want := []string{"google2048", "brevo1", "brevo2", "yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5"}
	if !slices.Equal(bringyour.DkimSelectors, want) {
		t.Fatalf("bringyour.com selectors=%v want %v", bringyour.DkimSelectors, want)
	}

	records := testPublishedRecords()
	delete(records, "6echbnd7jeo36uwd3ojerq6i5ehq6fvi._domainkey.bringyour.com")
	findings, err := CheckDomain(context.Background(), newTestResolver(records), bringyour, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 0 {
		t.Fatalf("as published, a standby gone: findings=%v want none", testCodes(findings))
	}

	for _, selector := range []string{"brevo1", "brevo2", "yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5"} {
		records := testPublishedRecords()
		delete(records, selector+"._domainkey.bringyour.com")
		findings, err := CheckDomain(context.Background(), newTestResolver(records), bringyour, DefaultSettings())
		if err != nil {
			t.Fatal(err)
		}
		if !testHasRegression(findings, selector) {
			t.Fatalf("missing %s key: findings=%v want a DKIM regression", selector, testCodes(findings))
		}
	}

	records = testPublishedRecords()
	records["yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5._domainkey.bringyour.com"] = []string{"p="}
	findings, err = CheckDomain(context.Background(), newTestResolver(records), bringyour, DefaultSettings())
	if err != nil {
		t.Fatal(err)
	}
	wantFindings := []Finding{
		{Domain: "bringyour.com", Selector: "yhpfw3ktx2tkqw35kbtvdcv2xrg4flw5", Kind: KindDkim, Code: DkimEmptyKey},
	}
	if !slices.EqualFunc(findings, wantFindings, func(a Finding, b Finding) bool {
		return a.Domain == b.Domain && a.Selector == b.Selector && a.Kind == b.Kind && a.Code == b.Code && a.Warning == b.Warning
	}) {
		t.Fatalf("emptied SES key: findings=%+v want %+v", findings, wantFindings)
	}
}

// Whether findings hold a regression (not a Warning) for selector ("" for
// DMARC and SPF).
func testHasRegression(findings []Finding, selector string) bool {
	for _, finding := range findings {
		if !finding.Warning && finding.Selector == selector {
			return true
		}
	}
	return false
}
