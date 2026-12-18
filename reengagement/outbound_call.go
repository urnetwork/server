// SPDX-License-Identifier: MPL-2.0

package reengagement

// The call invite on team_1_launch's answer page (mmm/outbound/PLAN.md §9,
// Q-OB-21; launch-plan-call-yes-route, QD-1495). The page's second button asks
// for a call about Team. The server records the yes once a campaign and sends
// one email to the support inbox, where the call is arranged. The email comes
// from the campaign's sender, and a reply to it goes to the reader. It says
// only that the reader asked for a call, and which answer they tapped. Pure:
// controller/reengagement_outbound_answer.go records the yes and sends.

import (
	"html"
	"time"
)

// The call invite's settings.
type OutboundCallSettings struct {
	// The campaign's sender, which the email to the support inbox comes from:
	// mmm/outbound/program.json's sender.
	SenderName  string
	SenderEmail string
	// The support inbox. Empty is the stream's reply-to address, where the
	// readers' replies already go.
	SupportEmail string
	// How long a yes waits before its email is tried again while the program
	// is switched off, when no email may leave. Non-positive tries again at
	// once.
	HoldWait time.Duration
	// The oldest a yes may be and still be sent: the life of its launch link.
	// Non-positive sends one of any age.
	MaxAge time.Duration
}

// The call invite's defaults. Each call returns its own copy.
func DefaultOutboundCallSettings() *OutboundCallSettings {
	return &OutboundCallSettings{
		SenderName:  "Brien at URnetwork",
		SenderEmail: "support@ur.io",
		HoldWait:    time.Hour,
		MaxAge:      45 * 24 * time.Hour,
	}
}

// The Brevo tag on the email to the support inbox. It is no campaign's tag, so
// the webhook counts the email under no template, and no wave's tag, so the
// email never enters a stop line's complaint rate.
const OutboundCallTag = "outbound_call"

// The words of the email to the support inbox.
type OutboundCallMessage struct {
	Subject string
	Text    string
	Html    string
}

// Writes the email for a reader whose saved answer is `answer` ("" when none
// is). Nothing else about the reader is in it.
func NewOutboundCallMessage(version string, answer string) *OutboundCallMessage {
	asked := "A reader of the Team launch email asked for a call about Team."
	tapped := "They have not saved an answer."
	if words := OutboundAnswerWords(version, answer); words != "" {
		tapped = "The answer they tapped: " + words
	}
	return &OutboundCallMessage{
		Subject: "A reader asked for a call about Team",
		Text:    asked + "\n\n" + tapped + "\n",
		Html:    "<p>" + html.EscapeString(asked) + "</p><p>" + html.EscapeString(tapped) + "</p>",
	}
}
