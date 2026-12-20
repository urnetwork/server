package controller

// The warning of a hosted proxy that sent to SMTP's port 25
// (hosted_proxy_smtp_warning_template.go): what the model stores decodes into
// the template, and the email says the attempt was blocked, the network is
// not suspended, and the window in which a repeat suspends it.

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
	if subject != "A hosted proxy on your URnetwork network tried to send email" {
		t.Fatalf("subject = %q", subject)
	}
	normalText := strings.Join(strings.Fields(bodyText), " ")
	for _, want := range []string{
		"On March 1, 2026, 12:30:00 UTC, a hosted proxy",
		"SMTP port 25",
		"your network is not suspended",
		"stop it before March 2, 2026, 12:30:00 UTC",
		"between March 2, 2026, 12:30:00 UTC and March 31, 2026, 12:30:00 UTC, your network will be suspended",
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
