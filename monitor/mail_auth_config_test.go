// The daily check's one config file, its standing state without mailboxes, the forms the three providers really
// write, and the spam verdict.
package monitor

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar/dnsservice"
)

// A provider that takes the mail into its spam folder warns, by a sentence of its own; one that also fails
// authentication warns of that. The next healthy day clears it.
func TestMailAuthSpam(t *testing.T) {
	settings, sender := mailAuthTestSite(t)
	probe := mailAuthTestProbe()
	now := time.Date(2026, 1, 2, 0, 5, 0, 0, time.UTC)
	sender.spam = "yahoo"
	got := mailAuthTestTick(t, probe, settings, now, sender)
	if len(got) != 1 || got[0].target != "yahoo" || !strings.Contains(got[0].symptom, "spam folder") || got[0].unobservable {
		t.Fatalf("mail in spam gave %d warnings", len(got))
	}
	sender.fail = "yahoo"
	now = now.Add(24 * time.Hour)
	if got = mailAuthTestTick(t, probe, settings, now, sender); len(got) != 1 || strings.Contains(got[0].symptom, "spam folder") {
		t.Fatal("a failed signature was told as spam alone")
	}
	sender.fail, sender.spam = "", ""
	if got = mailAuthTestTick(t, probe, settings, now.Add(24*time.Hour), sender); len(got) != 0 {
		t.Fatal("a healthy day kept the warning")
	}
}

// The frame has exactly these parts: one without the spam mark, or with another, is no report.
func TestMailAuthFrameHoldsTheSpamMark(t *testing.T) {
	report := mailAuthReport{Deliveries: []mailAuthDelivery{{Results: "x", Spam: true}}}
	data, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var got mailAuthReport
	if !readMailAuthFrame(bytes.NewReader(data), int64(len(data)), &got) || !got.Deliveries[0].Spam {
		t.Fatal("the exact frame was refused")
	}
	for _, altered := range []string{
		strings.Replace(string(data), `,"spam":true`, "", 1),
		strings.Replace(string(data), `"spam":true`, `"spam":true,"folder":"x"`, 1),
		strings.Replace(string(data), `"spam":true`, `"Spam":true`, 1),
	} {
		got = mailAuthReport{}
		if altered == string(data) || readMailAuthFrame(strings.NewReader(altered), int64(len(altered)), &got) {
			t.Errorf("admitted %s", altered)
		}
	}
}

// What Gmail, Outlook.com and Yahoo write, by their public examples: Gmail and Yahoo name the signer by header.i,
// Yahoo's service is a host that changes, and Outlook.com names no service and gives DMARC's action as a bare word.
func TestMailAuthProviderForms(t *testing.T) {
	const domain = "check.ur.example"
	pins := map[string]string{"gmail": mailAuthGmailService, "outlook": mailAuthOutlookService, "yahoo": mailAuthYahooService}
	passed := func(provider, field string) bool {
		return mailAuthPassed(mailAuthProviderField(provider, field, pins[provider]), pins[provider], domain)
	}
	gmail := `mx.google.com; dkim=pass header.i=@check.ur.example header.s=abc header.b="a/b+c"; ` +
		`spf=pass (google.com: domain of x@b.check.ur.example designates 192.0.2.10 as permitted sender) smtp.mailfrom=x@b.check.ur.example; ` +
		`dmarc=pass (p=REJECT sp=REJECT dis=NONE) header.from=check.ur.example`
	outlook := `spf=pass (sender IP is 192.0.2.10) smtp.mailfrom=b.check.ur.example; dkim=pass (signature was verified) header.d=check.ur.example;` +
		`dmarc=pass action=none header.from=check.ur.example;compauth=pass reason=100`
	yahoo := `atlas-production.v2-mail-prod1-gq1.omega.yahoo.com; dkim=pass header.i=@check.ur.example header.s=abc; ` +
		`spf=pass smtp.mailfrom=b.check.ur.example; dmarc=pass(p=REJECT) header.from=check.ur.example;`
	for provider, field := range map[string]string{"gmail": gmail, "outlook": outlook, "yahoo": yahoo} {
		if !passed(provider, field) {
			t.Errorf("%s's own form is refused", provider)
		}
		for _, method := range []string{"spf=pass", "dkim=pass", "dmarc=pass"} {
			if passed(provider, strings.Replace(field, method, strings.Replace(method, "pass", "fail", 1), 1)) {
				t.Errorf("%s's %s failing passes", provider, method)
			}
		}
		if passed(provider, strings.ReplaceAll(field, "@check.ur.example ", "@other.example ")) && provider != "outlook" {
			t.Errorf("%s's signature of another domain passes", provider)
		}
	}
	for name, test := range map[string]struct{ provider, field string }{
		"another service":              {"gmail", strings.Replace(gmail, "mx.google.com;", "mx.google.com.example;", 1)},
		"a name ending like the pin":   {"yahoo", strings.Replace(yahoo, "omega.yahoo.com;", "notyahoo.com;", 1)},
		"no service, not Outlook.com":  {"gmail", strings.TrimPrefix(gmail, "mx.google.com; ")},
		"another service, Outlook.com": {"outlook", "mx.example; " + outlook},
		"a guessed pass":               {"outlook", strings.Replace(outlook, "dmarc=pass", "dmarc=bestguesspass", 1)},
		"a signer named twice":         {"yahoo", strings.Replace(yahoo, "header.s=abc", "header.i=@other.example", 1)},
		"a domain under the signer's":  {"gmail", strings.Replace(gmail, "header.i=@check", "header.i=@x.check", 1)},
	} {
		if passed(test.provider, test.field) {
			t.Errorf("%s passes", name)
		}
	}
	if !passed("outlook", "mx.microsoft.com 1; "+outlook) {
		t.Error("Outlook.com naming its pinned service is refused")
	}
}

// One file gives the monitor and the program the same settings, with the providers' own names where it gives none.
func TestMailAuthOneFile(t *testing.T) {
	const file = "socket: /srv/check/s\nnetwork_domain: check.ur.example\nprogram: {state: /srv/check/state}\n"
	load := func(config string, mailboxes bool) *DnsCanarySettings {
		if config != "" {
			defer server.Config.PushSimpleResource(model.MailAuthFileName, []byte(config))()
		}
		if mailboxes {
			defer server.Vault.PushSimpleResource(MailAuthMailboxesFileName, []byte("gmail: {address: private-test-detail}\n"))()
		}
		settings := DefaultDnsCanarySettings()
		settings.loadMailAuth()
		return settings
	}
	settings := load(file, true)
	want := MailAuthSettings{Socket: "/srv/check/s", NetworkDomain: "check.ur.example",
		Gmail: "mx.google.com", Outlook: "mx.microsoft.com", Yahoo: "yahoo.com"}
	if settings.MailAuth == nil || *settings.MailAuth != want || settings.MailAuthOff != "" {
		t.Fatalf("the file gave %+v, off %q", settings.MailAuth, settings.MailAuthOff)
	}
	for name, off := range map[string]*DnsCanarySettings{"no file": load("", true), "no mailboxes": load(file, false)} {
		if off.MailAuth != nil || off.MailAuthOff == "" {
			t.Errorf("%s: %+v, off %q", name, off.MailAuth, off.MailAuthOff)
		}
		// off is a state the monitor reports at each run, and never an empty answer
		probe := mailAuthTestProbe()
		for range 2 {
			got := probe.checkMailAuth(t.Context(), off, time.Now())
			if len(got) != 1 || !got[0].configuredOff || got[0].unobservable || !strings.Contains(got[0].symptom, "is off") {
				t.Errorf("%s: the monitor reports %+v", name, got)
			}
		}
		if probe.auth.loggedOff != off.MailAuthOff {
			t.Errorf("%s: the log says nothing", name)
		}
	}
	// a file that is there and doesn't read warns, and its content goes nowhere
	broken := load(file+"network_domian: private-test-detail\n", true)
	got := mailAuthTestProbe().checkMailAuth(t.Context(), broken, time.Now())
	if len(got) != 1 || got[0].configuredOff || !got[0].unobservable || strings.Contains(got[0].symptom, "private") {
		t.Errorf("a file that doesn't read: %+v", got)
	}
	pop := server.Config.PushSimpleResource(model.MailAuthFileName, []byte(file+"network_domian: private-test-detail\n"))
	defer pop()
	if _, _, _, err := LoadMailAuthBridge(); err == nil || strings.Contains(err.Error(), "private") {
		t.Errorf("the program's error: %v", err)
	}
	outside := DefaultDnsCanarySettings()
	outside.Source = dnsservice.DnsCanarySourceOutside
	if outside.loadMailAuth(); outside.MailAuth != nil || outside.MailAuthOff != "" {
		t.Error("an outside monitor read the file")
	}
}
