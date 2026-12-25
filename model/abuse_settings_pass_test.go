package model

import (
	"testing"
)

// The action pass ends itself before the runner ends it: its two halves, the owed actions and then the ended ones, may
// each take ActionPassMaxTime, and the action a half is at when its time is up still ends.
func TestAbuseActionPassEndsBeforeItsTaskDoes(t *testing.T) {
	settings := DefaultAbuseSettings()
	if settings.ActionPassTaskMaxTime <= 2*settings.ActionPassMaxTime {
		t.Fatalf("two halves of %s in a task of %s", settings.ActionPassMaxTime, settings.ActionPassTaskMaxTime)
	}
}
