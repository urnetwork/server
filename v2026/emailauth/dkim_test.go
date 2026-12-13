package emailauth

import (
	"context"
	"encoding/base64"
	"slices"
	"testing"
)

// Each selector's key is judged: a missing, duplicated, revoked or
// unparseable key is a regression, a short RSA key a Warning, and a strong
// key, RSA or Ed25519, passes.
func TestCheckDkimJudgesEachSelector(t *testing.T) {
	for _, c := range []struct {
		txts    []string
		code    string
		detail  string
		warning bool
	}{
		{txts: []string{"v=DKIM1; k=rsa; p=" + testRsa2048Spki}},
		{txts: []string{"k=rsa;p=" + testRsa2048Spki}},
		{txts: []string{"p=" + testRsa2048Spki}},
		// a bare PKCS #1 key, as some publishers write one
		{txts: []string{"v=DKIM1; p=" + testRsa2048Pkcs1}},
		{txts: []string{"v=DKIM1; k=ed25519; p=" + testEd25519}},
		// a key folded with white space, beside another value at the name
		{txts: []string{"site-verification=synthetic", "v=DKIM1; k=rsa; p=" + testRsa2048Spki[:100] + " " + testRsa2048Spki[100:]}},
		{txts: []string{"v=DKIM1; k=rsa; p=" + testRsa1024Spki}, code: DkimWeakKey, detail: "bits=1024", warning: true},
		{txts: nil, code: DkimMissing},
		{txts: []string{"site-verification=synthetic"}, code: DkimMissing},
		{txts: []string{"p=" + testRsa2048Spki, "p=" + testRsa1024Spki}, code: DkimMultiple, detail: "records=2"},
		// revoked
		{txts: []string{"p="}, code: DkimEmptyKey},
		{txts: []string{"v=DKIM1; k=rsa; p= "}, code: DkimEmptyKey},
		{txts: []string{"p=!!not-base64!!"}, code: DkimInvalidKey, detail: "p is not base64"},
		{txts: []string{"p=" + base64.StdEncoding.EncodeToString([]byte("not a key"))}, code: DkimInvalidKey, detail: "p is not an RSA public key"},
		{txts: []string{"k=ed25519; p=" + testRsa2048Spki}, code: DkimInvalidKey, detail: "p is not 32 bytes"},
		{txts: []string{"k=dsa; p=" + testRsa2048Spki}, code: DkimInvalidKey, detail: "k=dsa is not a key type"},
		{txts: []string{"v=DKIM2; p=" + testRsa2048Spki}, code: DkimInvalidKey, detail: "v is not DKIM1 first"},
		{txts: []string{"k=rsa; v=DKIM1; p=" + testRsa2048Spki}, code: DkimInvalidKey, detail: "v is not DKIM1 first"},
		{txts: []string{"v=DKIM1; p=" + testRsa2048Spki + "; p=" + testRsa2048Spki}, code: DkimInvalidKey, detail: "the tag p is given twice"},
	} {
		resolver := newTestResolver(map[string][]string{"mail._domainkey.example.org": c.txts})
		findings, err := CheckDkim(context.Background(), resolver, &Domain{Name: "example.org", DkimSelectors: []string{"mail"}}, DefaultSettings())
		if err != nil {
			t.Fatal(err)
		}
		want := []Finding{}
		if c.code != "" {
			want = append(want, Finding{Domain: "example.org", Selector: "mail", Kind: KindDkim, Code: c.code, Detail: c.detail, Warning: c.warning})
		}
		if !slices.Equal(findings, want) {
			t.Errorf("%q: findings = %+v, want %+v", c.txts, findings, want)
		}
	}
}

// The key size threshold is the settings', and non-positive warns of no key;
// an Ed25519 key is never short.
func TestCheckDkimWeakKeyFollowsTheSettings(t *testing.T) {
	resolver := newTestResolver(map[string][]string{
		"short._domainkey.example.org":   {"p=" + testRsa1024Spki},
		"long._domainkey.example.org":    {"p=" + testRsa2048Spki},
		"ed25519._domainkey.example.org": {"k=ed25519; p=" + testEd25519},
	})
	domain := &Domain{Name: "example.org", DkimSelectors: []string{"short", "long", "ed25519"}}
	for minBits, warned := range map[int][]string{
		0:    {},
		1024: {},
		2048: {"short"},
		4096: {"short", "long"},
	} {
		settings := DefaultSettings()
		settings.MinRsaKeyBits = minBits
		findings, err := CheckDkim(context.Background(), resolver, domain, settings)
		if err != nil {
			t.Fatal(err)
		}
		selectors := []string{}
		for _, finding := range findings {
			if finding.Code != DkimWeakKey || !finding.Warning {
				t.Fatalf("min %d: %+v", minBits, finding)
			}
			selectors = append(selectors, finding.Selector)
		}
		if !slices.Equal(selectors, warned) {
			t.Errorf("min %d: warned %v, want %v", minBits, selectors, warned)
		}
	}
}
