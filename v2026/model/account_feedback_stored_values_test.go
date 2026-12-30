package model

// Hermetic tests (no database) of the rating and the text a feedback stores
// (account_feedback_model.go feedbackStarCount, feedbackText).

import (
	"math"
	"testing"
)

// 1 to 5 stars are kept as they are.
func TestFeedbackStarCountKeepsTheScale(t *testing.T) {
	for starCount := 1; starCount <= 5; starCount += 1 {
		if got := feedbackStarCount(starCount); got != starCount {
			t.Errorf("feedbackStarCount(%d) = %d, want it as sent", starCount, got)
		}
	}
}

// Anything else is no rating: what the apps send for none, the -1 of older
// Windows and Linux builds, and any number a client makes up, never the
// nearest star.
func TestFeedbackStarCountStoresNoRatingForEverythingElse(t *testing.T) {
	for _, starCount := range []int{0, -1, 6, 10, math.MaxInt32, math.MinInt32, math.MaxInt64, math.MinInt64} {
		if got := feedbackStarCount(starCount); got != 0 {
			t.Errorf("feedbackStarCount(%d) = %d, want 0", starCount, got)
		}
	}
}

// The text is stored as written, white space, emoji and line breaks included,
// and only NUL characters are left out. No text stays no text.
func TestFeedbackTextLeavesOutOnlyNulCharacters(t *testing.T) {
	for _, c := range []struct {
		text string
		want string
	}{
		{"", ""},
		{" it stops\n\tafter an hour \U0001F641 ", " it stops\n\tafter an hour \U0001F641 "},
		{"it\x00 stops\x00", "it stops"},
		{"\x00", ""},
	} {
		got := feedbackText(&c.text)
		if got == nil {
			t.Errorf("feedbackText(%q) = nil, want %q", c.text, c.want)
		} else if *got != c.want {
			t.Errorf("feedbackText(%q) = %q, want %q", c.text, *got, c.want)
		}
	}
	if got := feedbackText(nil); got != nil {
		t.Errorf("feedbackText(nil) = %q, want nil", *got)
	}
}
