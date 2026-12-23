package model

import (
	"testing"
	"time"
)

// While a domain is set up its records are read every 30 seconds for ten minutes. A record still missing then is read
// again an hour later, when its prompt shows, then after six hours and daily, as one that failed a single check is.
func TestMailDnsSetupPollKeepsRetries(t *testing.T) {
	settings := DefaultMailDnsSettings()
	settings.JitterBuckets = 0
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	missing := MailDnsObservation{State: "missing", Reason: "no_record"}
	row := &mailDnsCheck{domain: "shop.example", kind: "custom", MailRecord: MailRecord{Owner: "shop.example.", Type: "MX"}}
	for elapsed := time.Duration(0); elapsed <= settings.PollDuration; elapsed += settings.PollInterval {
		row.observe(settings, now.Add(elapsed), missing)
	}
	if row.prompt(settings, true) != "hidden" {
		t.Fatal("the poll alone prompted")
	}
	for _, step := range []struct {
		delay  time.Duration
		prompt string
	}{
		{delay: settings.FirstRetry, prompt: "fix"},
		{delay: settings.SecondRetry, prompt: "fix"},
		{delay: settings.Daily, prompt: "fix"},
	} {
		next := row.nextCheck(settings)
		if next.Sub(row.lastCheck) != step.delay {
			t.Fatalf("the check comes again after %s, not %s", next.Sub(row.lastCheck), step.delay)
		}
		row.observe(settings, next, missing)
		if prompt := row.prompt(settings, true); prompt != step.prompt {
			t.Fatalf("%s on the prompt is %q, not %q", step.delay, prompt, step.prompt)
		}
	}
}
