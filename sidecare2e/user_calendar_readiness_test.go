//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Checks the app calendar entry points needed for the ordinary TOOL-3 journey.
package sidecare2e

import (
	"reflect"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
)

// The guarded mail and provider cases run independently of the app readiness check.
func TestE2eUserTool3CalendarReadiness(t *testing.T) {
	calendarType := reflect.TypeFor[*sdk.SidecarCalendar]()
	var missingMethods []string
	for _, method := range []string{"Links", "SetLink", "Connect", "Undo"} {
		if _, ok := calendarType.MethodByName(method); !ok {
			missingMethods = append(missingMethods, method)
		}
	}
	if len(missingMethods) > 0 {
		t.Skipf("TOOL-3 requires the app calendar path. SidecarCalendar is missing %s", strings.Join(missingMethods, ", "))
	}
	t.Fatal("the app calendar methods are present. TOOL-3 requires the mail-to-calendar journey through the public app, approval, and provider paths")
}
