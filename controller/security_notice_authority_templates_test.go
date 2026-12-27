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

// A change of what a person may manage by one of the network's own roles has its own words, and names neither the role,
// the right nor the person.
func TestSecurityNetworkAuthorityNoticeSaysWhoMayManageChanged(t *testing.T) {
	notice := &SecurityNetworkAuthorityChangedTemplate{}
	notice.Changes = []*model.SecurityNetworkAuthorityChange{
		{ChangeTime: time.Date(2026, 11, 15, 9, 30, 0, 0, time.UTC), Action: model.SecurityNetworkAuthorityRoleRights},
	}
	_, bodyHtml, bodyText := securityNoticeText(t, notice)
	want := "Who may manage the network through one of its own roles changed"
	if !strings.Contains(bodyText, "Change: "+want+"\n") || !strings.Contains(bodyHtml, html.EscapeString(want)) {
		t.Fatalf("the notice does not say it:\n%s", bodyText)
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

// Every change of how a team's identity provider lets people in has words of its
// own, which name no provider, member or secret.
func TestSecurityNetworkAuthorityNoticeSaysWhatBecameOfAProvider(t *testing.T) {
	seen := map[string]bool{}
	for _, action := range []string{
		model.SecurityNetworkAuthorityIdpSecret,
		model.SecurityNetworkAuthorityIdpRemoved,
		model.SecurityNetworkAuthorityIdpKeyMade,
		model.SecurityNetworkAuthorityIdpKeyUsed,
		model.SecurityNetworkAuthoritySsoRequired,
		model.SecurityNetworkAuthoritySsoNotRequired,
		model.SecurityNetworkAuthorityMemberReadmit,
		model.SecurityNetworkAuthorityIdpRepair,
	} {
		notice := &SecurityNetworkAuthorityChangedTemplate{}
		notice.Changes = []*model.SecurityNetworkAuthorityChange{{ChangeTime: time.Date(2026, 12, 26, 9, 30, 0, 0, time.UTC), Action: action}}
		_, _, bodyText := securityNoticeText(t, notice)
		_, change, _ := strings.Cut(bodyText, "Change: ")
		change, _, _ = strings.Cut(change, "\n")
		if change == "" || change == action || strings.Contains(change, "_") || seen[change] {
			t.Errorf("%s reads %q", action, change)
		}
		seen[change] = true
	}
}
