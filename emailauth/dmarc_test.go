package emailauth

import (
	"context"
	"slices"
	"testing"
)

// Each regression of a domain's DMARC record is found, and only it.
func TestCheckDmarcFindsEachRegression(t *testing.T) {
	domain := &Domain{Name: "example.org"}
	for _, c := range []struct {
		txts   []string
		code   string
		detail string
	}{
		// none
		{txts: nil, code: DmarcMissing},
		{txts: []string{"google-site-verification=synthetic"}, code: DmarcMissing},
		// a version that does not match precisely is not a DMARC record
		{txts: []string{"v=dmarc1; p=reject"}, code: DmarcMissing},
		{txts: []string{"v=DMARC2; p=reject"}, code: DmarcMissing},
		// more than one: a receiver applies none
		{txts: []string{"v=DMARC1; p=reject", "v=DMARC1; p=none"}, code: DmarcMultiple, detail: "records=2"},
		// a policy that is not reject
		{txts: []string{"v=DMARC1; p=none; rua=mailto:aggregate@reports.example"}, code: DmarcPolicyNotReject, detail: "p=none"},
		{txts: []string{"v=DMARC1; p=quarantine"}, code: DmarcPolicyNotReject, detail: "p=quarantine"},
		// a subdomain policy that is present and not reject
		{txts: []string{"v=DMARC1; p=reject; sp=none"}, code: DmarcSubdomainPolicyNotReject, detail: "sp=none"},
		{txts: []string{"v=DMARC1; p=reject; sp=quarantine"}, code: DmarcSubdomainPolicyNotReject, detail: "sp=quarantine"},
		// unparseable
		{txts: []string{"v=DMARC1; rua=mailto:aggregate@reports.example"}, code: DmarcUnparseable, detail: "the record has no p"},
		{txts: []string{"v=DMARC1; p=rejected"}, code: DmarcUnparseable, detail: "p=rejected is not a policy"},
		{txts: []string{"v=DMARC1; p=reject; sp=always"}, code: DmarcUnparseable, detail: "sp=always is not a policy"},
		{txts: []string{"v=DMARC1; p"}, code: DmarcUnparseable, detail: "the tag p has no value"},
		{txts: []string{"v=DMARC1; p=reject; p=none"}, code: DmarcUnparseable, detail: "the tag p is given twice"},
	} {
		findings, err := CheckDmarc(context.Background(), newTestResolver(map[string][]string{"_dmarc.example.org": c.txts}), domain)
		if err != nil {
			t.Fatal(err)
		}
		want := []Finding{{Domain: "example.org", Kind: KindDmarc, Code: c.code, Detail: c.detail}}
		if !slices.Equal(findings, want) {
			t.Errorf("%q: findings = %+v, want %+v", c.txts, findings, want)
		}
	}
}

// A reject policy passes, with or without a subdomain policy of reject,
// whatever its other tags and spacing, beside other TXT values.
func TestCheckDmarcPassesAReject(t *testing.T) {
	domain := &Domain{Name: "example.org"}
	for _, txts := range [][]string{
		{"v=DMARC1; p=reject"},
		{"v=DMARC1;p=reject;"},
		{"v=DMARC1; p=REJECT; rua=mailto:aggregate@reports.example"},
		{"v=DMARC1; p=reject; sp=reject; adkim=s; aspf=s; rua=mailto:aggregate@reports.example"},
		{"google-site-verification=synthetic", " v=DMARC1 ; p=reject ; pct=100 "},
	} {
		findings, err := CheckDmarc(context.Background(), newTestResolver(map[string][]string{"_dmarc.example.org": txts}), domain)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 0 {
			t.Errorf("%q: findings = %+v", txts, findings)
		}
	}
}

// Both policies are found at once, and a long value is shown bounded.
func TestCheckDmarcReportsBothPoliciesAndBoundsDetails(t *testing.T) {
	findings, err := CheckDmarc(context.Background(), newTestResolver(map[string][]string{
		"_dmarc.example.org": {"v=DMARC1; p=none; sp=quarantine"},
	}), &Domain{Name: "example.org"})
	if err != nil {
		t.Fatal(err)
	}
	if codes := testCodes(findings); !slices.Equal(codes, []string{DmarcPolicyNotReject, DmarcSubdomainPolicyNotReject}) {
		t.Fatalf("codes = %v", codes)
	}
	_, err = ParseDmarc("v=DMARC1; p=" + testRsa2048Spki)
	if err == nil || len(err.Error()) > 64 {
		t.Fatalf("a long value reached the detail whole: %v", err)
	}
}
