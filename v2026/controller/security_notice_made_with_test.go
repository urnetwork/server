package controller

import (
	"strings"
	"testing"
)

// The payout wallet notice says whether the account's sign-in made a change or
// one of its devices did, after what it was made with, decoded from the outbox
// row as delivery decodes it. A change listed before the credential was kept
// reads as it did, and one made with nothing known has no row.
func TestSecurityPayoutWalletNoticeSaysSignInOrDevice(t *testing.T) {
	for _, c := range []struct {
		via        string
		credential string
		want       string
	}{
		{via: "web", credential: "sign_in", want: "Made with: The ur.io website, signed in to your account\n"},
		{via: "linux", credential: "device", want: "Made with: The URnetwork app for Linux, by one of your devices (no sign-in)\n"},
		{credential: "device", want: "Made with: One of your devices (no sign-in)\n"},
		{credential: "sign_in", want: "Made with: A sign-in to your account\n"},
		{via: "api_key", credential: "api_key", want: "Made with: An API key\n"},
		{via: "android", want: "Made with: The URnetwork app for Android\n"},
		{want: ""},
	} {
		templateJson := `{"changes":[{"change_time":"2026-12-12T07:00:00Z","destination":"subnet_network_consent","new_chain":"TAO","new_wallet":"5F3s…YjQX"`
		if c.via != "" {
			templateJson += `,"via":"` + c.via + `"`
		}
		if c.credential != "" {
			templateJson += `,"credential":"` + c.credential + `"`
		}
		templateJson += `}]}`
		template, err := decodeAccountMessageTemplate("security_payout_wallet_changed", templateJson)
		if err != nil {
			t.Fatal(err)
		}
		_, bodyHtml, bodyText := securityNoticeText(t, template)
		if c.want == "" {
			if strings.Contains(bodyText, "Made with:") {
				t.Errorf("a change made with nothing known has a made-with row:\n%s", bodyText)
			}
			continue
		}
		if !strings.Contains(bodyText, c.want) {
			t.Errorf("via %q credential %q: text part missing %q:\n%s", c.via, c.credential, c.want, bodyText)
		}
		if made := strings.TrimSuffix(strings.TrimPrefix(c.want, "Made with: "), "\n"); !strings.Contains(bodyHtml, made) {
			t.Errorf("via %q credential %q: html part missing %q", c.via, c.credential, made)
		}
	}
}
