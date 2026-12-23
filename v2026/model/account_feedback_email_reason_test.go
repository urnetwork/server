package model

// Hermetic tests (no database) of the email answer a feedback stores
// (account_feedback_model.go feedbackEmailReason): only the emails' reason
// ids pass, never free text.

import (
	"encoding/json"
	"testing"
)

// Each reason id an email's feedback link carries is kept as it is, with the
// white space around it trimmed, and older onboarding links' 1..4 become
// their ids.
func TestFeedbackEmailReasonKeepsTheEmailsReasonIds(t *testing.T) {
	for _, c := range []struct {
		reason string
		want   string
	}{
		// the onboarding feedback email's four
		{"not_needed", "not_needed"},
		{"not_working", "not_working"},
		{"trust", "trust"},
		{"other", "other"},
		// the re-engagement R2 email's five
		{"stopped", "stopped"},
		{"slow", "slow"},
		{"switched", "switched"},
		{" slow\n", "slow"},
		// older onboarding links
		{"1", "not_needed"},
		{"2", "not_working"},
		{"3", "trust"},
		{"4", "other"},
	} {
		if got := feedbackEmailReason(c.reason); got != c.want {
			t.Errorf("feedbackEmailReason(%q) = %q, want %q", c.reason, got, c.want)
		}
	}
}

// Anything else is no reason: free text, an unknown id, another case, and
// what a client could build from a reason, so the column never holds what a
// client wrote.
func TestFeedbackEmailReasonDropsEverythingElse(t *testing.T) {
	for _, reason := range []string{
		"",
		" ",
		"the tunnel stops after an hour",
		"Slow",
		"SLOW",
		"price",
		"5",
		"0",
		"slow,stopped",
		"slow; DROP TABLE account_feedback",
		"not_working​",
	} {
		if got := feedbackEmailReason(reason); got != "" {
			t.Errorf("feedbackEmailReason(%q) = %q, want no reason", reason, got)
		}
	}
}

// The request's email_reason, as the router decodes the body, is the args'
// EmailReason; a request without it has none.
func TestFeedbackSendArgsDecodeTheEmailReason(t *testing.T) {
	var args FeedbackSendArgs
	if err := json.Unmarshal([]byte(`{"needs":{"other":"it stops"},"star_count":2,"email_reason":"slow"}`), &args); err != nil {
		t.Fatal(err)
	}
	if args.EmailReason != "slow" || args.StarCount != 2 || args.Needs.Other == nil || *args.Needs.Other != "it stops" {
		t.Fatalf("decoded %+v", args)
	}
	args = FeedbackSendArgs{}
	if err := json.Unmarshal([]byte(`{"needs":{"other":"it stops"},"star_count":2}`), &args); err != nil {
		t.Fatal(err)
	}
	if args.EmailReason != "" {
		t.Fatalf("a request without email_reason decoded %q", args.EmailReason)
	}
}
