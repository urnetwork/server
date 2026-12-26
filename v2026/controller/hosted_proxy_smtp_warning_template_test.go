package controller

// The warning of a hosted proxy that sent to SMTP's port 25
// (hosted_proxy_smtp_warning_template.go): what the model stores decodes into
// the template, and the email says the attempt was blocked, the network is
// not suspended, and the window in which a repeat suspends it. It reads as the
// port rule hosted proxies enforce, not as a report on the network's traffic
// (owner 2026-12-21).

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026/model"
)

func hostedProxySmtpWarningSample() *HostedProxySmtpWarningTemplate {
	warnTime := time.Date(2026, time.March, 1, 12, 30, 0, 0, time.UTC)
	return &HostedProxySmtpWarningTemplate{
		NetworkSmtpWarning: model.NetworkSmtpWarning{
			WarnTime:           warnTime,
			RepeatBanStartTime: warnTime.Add(24 * time.Hour),
			RepeatBanEndTime:   warnTime.Add(30 * 24 * time.Hour),
		},
	}
}

func TestHostedProxySmtpWarningEmailNamesTheWindow(t *testing.T) {
	sample := hostedProxySmtpWarningSample()
	templateJson, err := json.Marshal(&sample.NetworkSmtpWarning)
	if err != nil {
		t.Fatal(err)
	}
	template, err := decodeAccountMessageTemplate(model.NetworkSmtpWarningTemplateName, string(templateJson))
	if err != nil {
		t.Fatal(err)
	}
	subject, bodyHtml, bodyText, err := RenderEmailTemplate(template)
	if err != nil {
		t.Fatal(err)
	}
	if subject != "A port 25 warning for your URnetwork network" {
		t.Fatalf("subject = %q", subject)
	}
	normalText := strings.Join(strings.Fields(bodyText), " ")
	for _, want := range []string{
		"On March 1, 2026, 12:30:00 UTC, a hosted proxy",
		"SMTP port 25",
		"your network is not suspended",
		"make that change before March 2, 2026, 12:30:00 UTC",
		"between March 2, 2026, 12:30:00 UTC and March 31, 2026, 12:30:00 UTC, your network will be suspended",
		"From March 31, 2026, 12:30:00 UTC, the next one gets a new warning instead",
		"https://ur.io/app/proxies",
		"https://ur.io/terms",
		"https://ur.io/docs/hosted-proxies",
	} {
		if !strings.Contains(normalText, want) {
			t.Errorf("text part lacks %q", want)
		}
		if !strings.HasPrefix(want, "https://") && !strings.Contains(bodyHtml, want) {
			t.Errorf("html part lacks %q", want)
		}
	}
	for _, href := range []string{"https://ur.io/app/proxies", "https://ur.io/terms", "https://ur.io/docs/hosted-proxies"} {
		if !strings.Contains(bodyHtml, `href="`+href+`"`) {
			t.Errorf("html part lacks the link %s", href)
		}
	}
}

// The email states the rule and the block, says what is kept and why, and how
// to send email without the block. The words of the first warnings, which
// told the admin what a proxy "tried" to do, are gone (owner 2026-12-21: the
// warning must not read as if the network's traffic is watched).
func TestHostedProxySmtpWarningEmailReadsAsThePortRule(t *testing.T) {
	subject, bodyHtml, bodyText, err := RenderEmailTemplate(hostedProxySmtpWarningSample())
	if err != nil {
		t.Fatal(err)
	}
	normalText := strings.Join(strings.Fields(bodyText), " ")
	for _, want := range []string{
		"Hosted proxies block SMTP port 25, the port mail servers use to deliver to each other.",
		"a hosted proxy on your URnetwork network hit this block. This is a warning: your network is not suspended.",
		"The block checks only the port number. We keep only the time of this warning, so we can tell whether a later block is a repeat.",
		"submission port (587 or 465) or an email service.",
	} {
		if !strings.Contains(normalText, want) {
			t.Errorf("text part lacks %q", want)
		}
		if !strings.Contains(bodyHtml, want) {
			t.Errorf("html part lacks %q", want)
		}
	}
	for _, part := range []struct {
		name string
		body string
	}{
		{"subject", subject},
		{"html part", bodyHtml},
		{"text part", normalText},
	} {
		lower := strings.ToLower(part.body)
		for _, gone := range []string{
			"tried to send email",
			"tries to send email",
			"sending email through hosted proxies isn't allowed",
			"find the app or tool that did it",
		} {
			if strings.Contains(lower, gone) {
				t.Errorf("%s still says %q", part.name, gone)
			}
		}
	}
}
