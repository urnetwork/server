package onboarding

import (
	"testing"

	"github.com/urnetwork/connect/v2026"
)

func TestEmailTrackerVocabulary(t *testing.T) {
	connect.AssertEqual(t, []string{StepE1, StepE2, StepE3, StepE4, StepE5}, FlowSteps())
	connect.AssertEqual(t, 15, len(EmailTrackerOutcomes()))
}
