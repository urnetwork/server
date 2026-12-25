// The network authority notice as its recipients read it (R-TEAM-12, §7.8's
// notices; TEAM-M2-16, TEAM-M6-05).
package controller

import (
	"html"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/model"
)

// A Delegation, an AdminSet change and an IdP, in the sample network.
func securityNetworkAuthorityNoticeSample() *SecurityNetworkAuthorityChangedTemplate {
	changeTime := time.Date(2026, 11, 10, 9, 30, 0, 0, time.UTC)
	notice := &SecurityNetworkAuthorityChangedTemplate{}
	notice.nameNetwork(securityNoticeSampleNetworkName)
	notice.Changes = []*model.SecurityNetworkAuthorityChange{
		{ChangeTime: changeTime, Action: model.SecurityNetworkAuthorityDelegation},
		{ChangeTime: changeTime.Add(time.Second), Action: model.SecurityNetworkAuthorityAdminSet},
		{ChangeTime: changeTime.Add(2 * time.Second), Action: model.SecurityNetworkAuthorityIdp, Via: model.SecurityNoticeViaWeb},
	}
	return notice
}

// A Delegation, an AdminSet change and an IdP: the notice says in which network
// what kind of change each was and when, how an IdP was added, with the
// security lines, and names no key, member or IdP.
func TestSecurityNetworkAuthorityNoticeSaysWhatChanged(t *testing.T) {
	subject, bodyHtml, bodyText := securityNoticeText(t, securityNetworkAuthorityNoticeSample())
	if subject != "Who can admit devices to your URnetwork network synthetic-sample-network changed" {
		t.Fatalf("subject = %q", subject)
	}
	for _, want := range []string{
		subject + ".",
		// the footer says whose addresses it reached, and for which network
		"of your URnetwork network synthetic-sample-network whenever who can admit devices to it, or sign\nits members in, changes.",
		"When: November 10, 2026, 09:30:00 UTC\nChange: A delegation that admits devices was added\n",
		"When: November 10, 2026, 09:30:01 UTC\nChange: The network's admins changed\n",
		"Change: A sign-in provider was added\nMade with: The ur.io website\n",
		securityNoticeContactLine,
		"To sign out every other device: " + securityNoticeOtherSessionsUrl,
	} {
		if !strings.Contains(bodyText, want) {
			t.Errorf("text part missing %q:\n%s", want, bodyText)
		}
	}
	for _, want := range []string{
		"A delegation that admits devices was added",
		"A sign-in provider was added",
		`contact <a class="ur-link" href="mailto:security@ur.io"`,
		"Sent to the sign-in email addresses of the owners and admins of your URnetwork network synthetic-sample-network whenever who can admit devices to it, or sign its members in, changes.",
	} {
		if !strings.Contains(bodyHtml, want) {
			t.Errorf("html part missing %q", want)
		}
	}
}

// The network authority notice is email only, and goes through the outbox.
func TestSecurityNetworkAuthorityNoticeIsNeverSentBySms(t *testing.T) {
	notice := &SecurityNetworkAuthorityChangedTemplate{}
	if SmsAllowed(notice) {
		t.Fatalf("%s is allowed by SMS", notice.Name())
	}
	if _, ok := accountMessageTemplates[notice.Name()]; !ok {
		t.Fatalf("%s does not go through the outbox", notice.Name())
	}
}

// A new SCIM bearer (QD-828): the notice says one was issued and that the earlier one stopped working, and names no
// bearer, IdP or member.
func TestSecurityNetworkAuthorityNoticeSaysAScimTokenWasIssued(t *testing.T) {
	notice := &SecurityNetworkAuthorityChangedTemplate{}
	notice.Changes = []*model.SecurityNetworkAuthorityChange{
		{ChangeTime: time.Date(2026, 11, 15, 9, 30, 0, 0, time.UTC), Action: model.SecurityNetworkAuthorityScimToken, Via: model.SecurityNoticeViaWeb},
	}
	_, bodyHtml, bodyText := securityNoticeText(t, notice)
	want := "A new SCIM token for the network's identity provider was issued, and any earlier one stopped working"
	if !strings.Contains(bodyText, "Change: "+want+"\n") || !strings.Contains(bodyHtml, html.EscapeString(want)) {
		t.Fatalf("the notice does not say a SCIM token was issued:\n%s", bodyText)
	}
	if strings.Contains(bodyText, "ur-scim-") || strings.Contains(bodyHtml, "ur-scim-") {
		t.Fatal("the notice names a bearer")
	}
}

// The sign-in rule (§7.6): each notice says what the network takes from now on, and neither is the default text.
func TestSecurityNetworkAuthorityNoticeSaysTheSignInRuleChanged(t *testing.T) {
	for action, want := range map[string]string{
		model.SecurityNetworkAuthoritySsoRequired: "The network now takes only its sign-in provider's sign-ins",
		model.SecurityNetworkAuthoritySsoOptional: "The network no longer takes only its sign-in provider's sign-ins",
		model.SecurityNetworkAuthoritySsoDomainFailing: "The DNS record that verifies the network's domain is missing. Unless it is put back within days, " +
			"the domain is dropped and the network no longer takes only its sign-in provider's sign-ins",
		model.SecurityNetworkAuthorityOwnerReauth: "Owners of the network can sign in without its sign-in provider again",
		model.SecurityNetworkAuthorityIdpRemoved: "A sign-in provider was removed. People who signed in through it now use the network's next provider, " +
			"or their own account if there is none. If that provider had ended somebody's access, remove them: the network's admin events name whose access stays open without it",
	} {
		notice := &SecurityNetworkAuthorityChangedTemplate{}
		notice.Changes = []*model.SecurityNetworkAuthorityChange{
			{ChangeTime: time.Date(2026, 12, 22, 9, 30, 0, 0, time.UTC), Action: action, Via: model.SecurityNoticeViaWeb},
		}
		_, bodyHtml, bodyText := securityNoticeText(t, notice)
		if !strings.Contains(bodyText, "Change: "+want+"\n") || !strings.Contains(bodyHtml, html.EscapeString(want)) {
			t.Fatalf("the notice does not say %q:\n%s", want, bodyText)
		}
	}
}
