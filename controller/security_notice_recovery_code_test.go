// The recovery code notice as the Owner reads it (owner decision 1377).
package controller

import (
	"html"
	"regexp"
	"strings"
	"testing"
	"time"
)

// A recovery whose code alone lets the device in, in the sample Team.
func securityRecoveryCodeNoticeSample() *SecurityRecoveryCodeUsedTemplate {
	notice := &SecurityRecoveryCodeUsedTemplate{}
	notice.nameNetwork(securityNoticeSampleNetworkName)
	// said in UTC, whatever zone it was read in
	notice.ActivateTime = time.Date(2026, 12, 28, 14, 30, 0, 0, time.FixedZone("synthetic", 2*60*60))
	return notice
}

// The words are the owner's, in both parts.
func TestSecurityRecoveryCodeNoticeSaysTheOwnersWords(t *testing.T) {
	subject, bodyHtml, bodyText := securityNoticeText(t, securityRecoveryCodeNoticeSample())
	if subject != "Somebody used your recovery code to get into the Team synthetic-sample-network" {
		t.Fatalf("subject = %q", subject)
	}
	paragraphs := []string{
		"Somebody used your recovery code to get into the Team synthetic-sample-network. The new device gets in on December 28, 2026, 12:30 UTC.",
		"If this was you, you don't need to do anything.",
		"If it wasn't, stop it on one of your devices, or call an admin or another Owner of the Team now. Without a device, start a recovery yourself with your code: the last one started counts.",
	}
	if !strings.Contains(bodyText, "\n"+strings.Join(paragraphs, "\n\n")+"\n") {
		t.Errorf("the text part doesn't say it:\n%s", bodyText)
	}
	for _, paragraph := range paragraphs {
		if !strings.Contains(bodyHtml, ">"+html.EscapeString(paragraph)+"</p>") {
			t.Errorf("the html part is missing %q", paragraph)
		}
	}
}

// Where the code alone doesn't let the device in, the notice says so and never that there is nothing to do.
func TestSecurityRecoveryCodeNoticeSaysWhenItTakesASignature(t *testing.T) {
	notice := securityRecoveryCodeNoticeSample()
	notice.NeedsSignature = true
	_, bodyHtml, bodyText := securityNoticeText(t, notice)
	for part, body := range map[string]string{"html": bodyHtml, "text": bodyText} {
		for _, want := range []string{
			"The new device can get in from December 28, 2026, 12:30 UTC on, but only if an admin or another Owner of the Team signs too.",
			"If this was you, ask one of them to sign.",
		} {
			if !strings.Contains(body, want) {
				t.Errorf("the %s part is missing %q:\n%s", part, want, body)
			}
		}
		for _, stray := range []string{"need to do anything", "gets in on", "the last one started counts"} {
			if strings.Contains(body, stray) {
				t.Errorf("the %s part says %q of a recovery that takes a signature", part, stray)
			}
		}
	}
}

// The Team's name is its Owners' own text: escaped in the html part and on one line everywhere. A Team that is gone is
// "your Team".
func TestSecurityRecoveryCodeNoticeShowsTheTeamsNameSafely(t *testing.T) {
	notice := securityRecoveryCodeNoticeSample()
	notice.nameNetwork("Ops <a href=\"https://synthetic.example\">net</a> &\r\nBcc: x")
	subject, bodyHtml, bodyText := securityNoticeText(t, notice)
	if strings.ContainsAny(subject, "\r\n") || !strings.HasSuffix(subject, "the Team Ops <a href=\"https://synthetic.example\">net</a> & Bcc: x") {
		t.Errorf("subject = %q", subject)
	}
	if strings.Contains(bodyHtml, `<a href="https://synthetic.example"`) || !strings.Contains(bodyHtml, "Ops &lt;a href=") {
		t.Error("the html part doesn't escape the name")
	}
	if strings.Contains(bodyText, "\nBcc: x") {
		t.Errorf("the name breaks its line:\n%s", bodyText)
	}
	if subject, _, _ := securityNoticeText(t, &SecurityRecoveryCodeUsedTemplate{}); subject != "Somebody used your recovery code to get into your Team" {
		t.Errorf("a Team with no name to show: subject = %q", subject)
	}
}

// It adds no link and no id to what every mail's frame has, and goes by email alone, through the outbox.
func TestSecurityRecoveryCodeNoticeHasNoLinkAndNoId(t *testing.T) {
	notice := securityRecoveryCodeNoticeSample()
	_, bodyHtml, _ := securityNoticeText(t, notice)
	content, _, found := strings.Cut(bodyHtml, "&copy;")
	if !found {
		t.Fatal("the html part has no footer")
	}
	if links := regexp.MustCompile(`href="([^"]*)"`).FindAllStringSubmatch(content, -1); len(links) != 1 || links[0][1] != "https://ur.io" {
		t.Errorf("the links above the footer are %v, want the wordmark's alone", links)
	}
	for _, paragraph := range notice.Paragraphs() {
		if strings.Contains(paragraph, "://") || regexp.MustCompile(`[0-9a-f]{8}`).MatchString(paragraph) {
			t.Errorf("the notice carries a link or an id: %q", paragraph)
		}
	}
	if SmsAllowed(notice) {
		t.Error("the notice is allowed by SMS")
	}
	if _, ok := accountMessageTemplates[notice.Name()]; !ok {
		t.Error("the notice does not go through the outbox")
	}
}
