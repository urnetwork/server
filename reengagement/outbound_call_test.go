// SPDX-License-Identifier: MPL-2.0

package reengagement

import (
	"strings"
	"testing"
	"time"
)

// The email to the support inbox says that a reader asked for a call about
// Team and which answer they tapped, in the launch email's words, and nothing
// else. Anything that is not one of the six answers reads as none.
func TestOutboundCallMessageSaysOnlyTheCallAndTheAnswer(t *testing.T) {
	const asked = "A reader of the Team launch email asked for a call about Team."
	tapped := map[string]string{
		AnswerMachines:                  "The answer they tapped: My machines",
		AnswerDomain:                    "The answer they tapped: A service on my own domain",
		AnswerAgents:                    "The answer they tapped: My AI agents",
		AnswerFiles:                     "The answer they tapped: Files we share",
		AnswerSecurity:                  "The answer they tapped: Checking it for security",
		AnswerOther:                     "The answer they tapped: Something else",
		"":                              "They have not saved an answer.",
		"stopped":                       "They have not saved an answer.",
		"<a href=https://site.example>": "They have not saved an answer.",
	}
	for answer, words := range tapped {
		message := NewOutboundCallMessage("", answer)
		if message.Subject != "A reader asked for a call about Team" || strings.ContainsAny(message.Subject, "\r\n") {
			t.Errorf("%q: subject %q", answer, message.Subject)
		}
		if want := asked + "\n\n" + words + "\n"; message.Text != want {
			t.Errorf("%q: text %q, want %q", answer, message.Text, want)
		}
		if want := "<p>" + asked + "</p><p>" + words + "</p>"; message.Html != want {
			t.Errorf("%q: html %q, want %q", answer, message.Html, want)
		}
	}
	if len(tapped) < len(LaunchAnswers("")) {
		t.Error("an answer is untested")
	}
}

// The invite's defaults are the campaign's sender, the stream's reply-to as the
// support inbox, an hour's wait and the launch links' own life. Each call
// returns its own copy.
func TestOutboundCallSettingsDefaults(t *testing.T) {
	s := DefaultOutboundSettings()
	if want := (OutboundCallSettings{SenderName: "Brien at URnetwork", SenderEmail: "support@ur.io", HoldWait: time.Hour, MaxAge: 45 * 24 * time.Hour}); *s.Call != want {
		t.Errorf("defaults %+v, want %+v", *s.Call, want)
	}
	if s.Call.MaxAge != s.TokenTtl {
		t.Errorf("a yes is sent for %s, and its link lives %s", s.Call.MaxAge, s.TokenTtl)
	}
	s.Call.SenderName = "changed"
	if DefaultOutboundSettings().Call.SenderName == "changed" {
		t.Error("the settings are shared")
	}
}
