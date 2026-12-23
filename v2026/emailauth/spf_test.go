package emailauth

import (
	"context"
	"fmt"
	"slices"
	"testing"
)

// The findings CheckSpf gives example.org's record, with the other names the
// walk reads.
func testCheckSpf(t *testing.T, domain *Domain, records map[string][]string) []Finding {
	t.Helper()
	findings, err := CheckSpf(context.Background(), newTestResolver(records), domain)
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

// Each regression of a domain's SPF record is found, with its detail.
func TestCheckSpfFindsEachRegression(t *testing.T) {
	domain := &Domain{Name: "example.org"}
	for _, c := range []struct {
		records map[string][]string
		want    []Finding
	}{
		{
			records: map[string][]string{"example.org": {"google-site-verification=synthetic"}},
			want:    []Finding{{Code: SpfMissing}},
		},
		{
			// a permerror: a receiver uses neither
			records: map[string][]string{"example.org": {"v=spf1 -all", "v=spf1 ip4:192.0.2.1 -all"}},
			want:    []Finding{{Code: SpfMultiple, Detail: "records=2"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 ip4:192.0.2.1 +all"}},
			want:    []Finding{{Code: SpfPermissiveAll, Detail: "+all"}},
		},
		{
			// a bare all passes
			records: map[string][]string{"example.org": {"v=spf1 ip4:192.0.2.1 all"}},
			want:    []Finding{{Code: SpfPermissiveAll, Detail: "+all"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 ip4:192.0.2.1 ?all"}},
			want:    []Finding{{Code: SpfPermissiveAll, Detail: "?all"}},
		},
		{
			// a sender that matches nothing is neutral
			records: map[string][]string{"example.org": {"v=spf1 ip4:192.0.2.1"}},
			want:    []Finding{{Code: SpfPermissiveAll, Detail: "no all"}},
		},
		{
			// the redirect's all is the domain's
			records: map[string][]string{
				"example.org":      {"v=spf1 redirect=_spf.example.org"},
				"_spf.example.org": {"v=spf1 ip4:192.0.2.1 ?all"},
			},
			want: []Finding{{Code: SpfPermissiveAll, Detail: "?all"}},
		},
		{
			// an include that passes every sender passes them for the domain
			records: map[string][]string{
				"example.org":      {"v=spf1 include:mail.example.net -all"},
				"mail.example.net": {"v=spf1 +all"},
			},
			want: []Finding{{Code: SpfPermissiveAll, Detail: "include:mail.example.net passes every sender"}},
		},
		{
			records: map[string][]string{
				"example.org": {"v=spf1 include:mail.example.net -all"},
			},
			want: []Finding{{Code: SpfTargetInvalid, Detail: "mail.example.net: no SPF record"}},
		},
		{
			records: map[string][]string{
				"example.org":      {"v=spf1 redirect=mail.example.net"},
				"mail.example.net": {"v=spf1 -all", "v=spf1 ~all"},
			},
			want: []Finding{{Code: SpfTargetInvalid, Detail: "mail.example.net: 2 SPF records"}},
		},
		{
			records: map[string][]string{
				"example.org":      {"v=spf1 include:mail.example.net -all"},
				"mail.example.net": {"v=spf1 frobnicate -all"},
			},
			want: []Finding{{Code: SpfTargetInvalid, Detail: "mail.example.net: frobnicate is not a mechanism"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 frobnicate -all"}},
			want:    []Finding{{Code: SpfUnparseable, Detail: "frobnicate is not a mechanism"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 ip4:192.0.2.300 -all"}},
			want:    []Finding{{Code: SpfUnparseable, Detail: "ip4 has an invalid address"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 ip6:192.0.2.1 -all"}},
			want:    []Finding{{Code: SpfUnparseable, Detail: "ip6 has an invalid address"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 ip4:192.0.2.0/33 -all"}},
			want:    []Finding{{Code: SpfUnparseable, Detail: "ip4 has an invalid prefix"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 include: -all"}},
			want:    []Finding{{Code: SpfUnparseable, Detail: "include has no domain"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 redirect=a.example.net redirect=b.example.net"}},
			want:    []Finding{{Code: SpfUnparseable, Detail: "redirect is given twice"}},
		},
		{
			records: map[string][]string{"example.org": {"v=spf1 all:example.net"}},
			want:    []Finding{{Code: SpfUnparseable, Detail: "all takes no value"}},
		},
	} {
		want := []Finding{}
		for _, finding := range c.want {
			finding.Domain = "example.org"
			finding.Kind = KindSpf
			want = append(want, finding)
		}
		if findings := testCheckSpf(t, domain, c.records); !slices.Equal(findings, want) {
			t.Errorf("%v: findings = %+v, want %+v", c.records["example.org"], findings, want)
		}
	}
}

// Records that end in a fail or a soft fail pass, whatever their mechanisms,
// their case and the records they include or redirect to.
func TestCheckSpfPassesWhatEndsInFail(t *testing.T) {
	domain := &Domain{Name: "example.org"}
	for _, records := range []map[string][]string{
		{"example.org": {"v=spf1 -all"}},
		{"example.org": {"V=SPF1 MX A ip4:192.0.2.0/24 ip6:2001:db8::/32 ~ALL"}},
		{"example.org": {"v=spf1 a/24 mx:example.net/28 ptr exists:%{i}.spf.example.net ?ip4:192.0.2.1 -all exp=explain.example.org"}},
		{
			"example.org":      {"v=spf1 include:_spf.example.net include:mail.example.net ~all"},
			"_spf.example.net": {"v=spf1 ip4:192.0.2.0/24 ~all"},
			"mail.example.net": {"v=spf1 ip4:198.51.100.0/24 -all"},
		},
		{
			// the include's ~all is not a pass, so it does not pass everyone
			"example.org":      {"v=spf1 include:mail.example.net -all"},
			"mail.example.net": {"v=spf1 ~all"},
		},
		{
			"example.org":      {"v=spf1 redirect=_spf.example.org"},
			"_spf.example.org": {"v=spf1 ip4:192.0.2.1 -all"},
		},
		{
			// a redirect beside an all is never followed
			"example.org": {"v=spf1 -all redirect=missing.example.net"},
		},
		{
			// an include behind a macro counts its lookup and is not followed
			"example.org": {"v=spf1 include:%{d}.spf.example.net -all"},
		},
	} {
		if findings := testCheckSpf(t, domain, records); len(findings) != 0 {
			t.Errorf("%v: findings = %+v", records["example.org"], findings)
		}
	}
}

// RFC 7208 §4.6.4: ten DNS-querying terms across the records pass, an
// eleventh is a permerror, and a cycle of includes counts until it passes
// the limit.
func TestCheckSpfCountsLookupsAcrossIncludes(t *testing.T) {
	domain := &Domain{Name: "example.org"}
	chain := func(includes int, terms string) map[string][]string {
		records := map[string][]string{}
		previous := "example.org"
		for i := range includes {
			name := fmt.Sprintf("spf%d.example.net", i)
			records[previous] = []string{"v=spf1 include:" + name + " -all"}
			previous = name
		}
		records[previous] = []string{"v=spf1 " + terms + " -all"}
		return records
	}
	// 6 includes and 4 lookups of the last record: 10
	if findings := testCheckSpf(t, domain, chain(6, "a mx ptr exists:example.net")); len(findings) != 0 {
		t.Fatalf("10 lookups: findings = %+v", findings)
	}
	tooMany := []Finding{{Domain: "example.org", Kind: KindSpf, Code: SpfTooManyLookups, Detail: "lookups>10"}}
	// 7 includes and 4: 11
	if findings := testCheckSpf(t, domain, chain(7, "a mx ptr exists:example.net")); !slices.Equal(findings, tooMany) {
		t.Fatalf("11 lookups: findings = %+v", findings)
	}
	// the redirect counts too
	records := chain(6, "a mx ptr redirect=last.example.net")
	records[fmt.Sprintf("spf%d.example.net", 5)] = []string{"v=spf1 a mx ptr exists:example.net redirect=last.example.net"}
	records["last.example.net"] = []string{"v=spf1 -all"}
	if findings := testCheckSpf(t, domain, records); !slices.Equal(findings, tooMany) {
		t.Fatalf("a redirect past 10: findings = %+v", findings)
	}
	cycle := map[string][]string{
		"example.org":   {"v=spf1 include:a.example.net -all"},
		"a.example.net": {"v=spf1 include:b.example.net -all"},
		"b.example.net": {"v=spf1 include:a.example.net -all"},
	}
	if findings := testCheckSpf(t, domain, cycle); !slices.Equal(findings, tooMany) {
		t.Fatalf("a cycle: findings = %+v", findings)
	}
}

// A domain that sends no mail must publish exactly its record.
func TestCheckSpfHoldsAnExactRecord(t *testing.T) {
	domain := &Domain{Name: "example.org", ExactSpf: "v=spf1 -all"}
	if findings := testCheckSpf(t, domain, map[string][]string{"example.org": {"v=spf1 -all"}}); len(findings) != 0 {
		t.Fatalf("the exact record: findings = %+v", findings)
	}
	for _, record := range []string{"v=spf1 ~all", "v=spf1 ip4:192.0.2.1 -all", "v=spf1  -all", "v=spf1 -ALL"} {
		findings := testCheckSpf(t, domain, map[string][]string{"example.org": {record}})
		if codes := testCodes(findings); len(codes) == 0 || codes[0] != SpfNotExact || findings[0].Detail != "not v=spf1 -all" {
			t.Errorf("%q: findings = %+v", record, findings)
		}
	}
}
