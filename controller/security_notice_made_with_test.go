package controller

import (
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// The payout wallet notice says whether the account's sign-in made a change or
// one of its devices did, after what it was made with. A change listed before
// the credential was kept reads as it did.
func TestSecurityPayoutWalletNoticeSaysSignInOrDevice(t *testing.T) {
	changeTime := time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		via        string
		credential string
		want       string
	}{
		{via: model.SecurityNoticeViaWeb, credential: session.RequestCredentialSignIn, want: "Made with: The ur.io website, signed in to your account\n"},
		{via: model.SecurityNoticeViaLinux, credential: session.RequestCredentialDevice, want: "Made with: The URnetwork app for Linux, by one of your devices (no sign-in)\n"},
		{credential: session.RequestCredentialDevice, want: "Made with: One of your devices (no sign-in)\n"},
		{credential: session.RequestCredentialSignIn, want: "Made with: A sign-in to your account\n"},
		{via: model.SecurityNoticeViaApiKey, credential: session.RequestCredentialApiKey, want: "Made with: An API key\n"},
		{via: model.SecurityNoticeViaAndroid, want: "Made with: The URnetwork app for Android\n"},
	} {
		notice := &SecurityPayoutWalletChangedTemplate{SecurityWalletNotice: model.SecurityWalletNotice{
			Changes: []*model.SecurityWalletChange{{
				ChangeTime:  changeTime,
				Destination: model.SecurityWalletDestinationSubnetNetworkConsent,
				NewChain:    "TAO",
				NewWallet:   "5F3s…YjQX",
				Via:         c.via,
				Credential:  c.credential,
			}},
		}}
		_, bodyHtml, bodyText := securityNoticeText(t, notice)
		if !strings.Contains(bodyText, c.want) {
			t.Errorf("via %q credential %q: text part missing %q:\n%s", c.via, c.credential, c.want, bodyText)
		}
		if made := strings.TrimSuffix(strings.TrimPrefix(c.want, "Made with: "), "\n"); !strings.Contains(bodyHtml, made) {
			t.Errorf("via %q credential %q: html part missing %q", c.via, c.credential, made)
		}
	}
	// with neither known, no row
	notice := &SecurityPayoutWalletChangedTemplate{SecurityWalletNotice: model.SecurityWalletNotice{
		Changes: []*model.SecurityWalletChange{{ChangeTime: changeTime, Destination: model.SecurityWalletDestinationUsdc}},
	}}
	if _, _, bodyText := securityNoticeText(t, notice); strings.Contains(bodyText, "Made with:") {
		t.Errorf("a change made with nothing known has a made-with row:\n%s", bodyText)
	}
}
