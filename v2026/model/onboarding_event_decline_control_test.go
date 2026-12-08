package model

import (
	"strings"
	"testing"

	"github.com/urnetwork/connect/v2026"
)

// The Windows and Linux apps' offer page sends offer.declined with control
// continue_free for its "Continue with the free plan" button, which is the free
// plan link of the other apps. The schema refused it, so no desktop decline was
// stored; it is stored as free_plan_link, so the readouts count it with the
// other apps' declines.
func TestValidateClientEventStoresTheDesktopDeclineAsTheFreePlanLink(t *testing.T) {
	props, err := ValidateClientEvent(EventOfferDeclined, map[string]any{
		"control": "continue_free", "elapsed_ms": float64(4200),
	})
	connect.AssertEqual(t, nil, err)
	connect.AssertEqual(t, "free_plan_link", props["control"])
	connect.AssertEqual(t, int64(4200), props["elapsed_ms"])

	// the controls the other apps send are stored as they are
	for _, control := range EventDeclineControl {
		props, err := ValidateClientEvent(EventOfferDeclined, map[string]any{"control": control})
		connect.AssertEqual(t, nil, err)
		connect.AssertEqual(t, control, props["control"])
	}

	// a control no app sends is still refused
	_, err = ValidateClientEvent(EventOfferDeclined, map[string]any{"control": "continue_paid"})
	if err == nil || !strings.Contains(err.Error(), "one of") {
		t.Errorf("an unknown decline control was not refused: %v", err)
	}
}
