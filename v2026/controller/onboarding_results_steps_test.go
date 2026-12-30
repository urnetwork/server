// SPDX-License-Identifier: MPL-2.0

package controller

import (
	"context"
	"testing"
	"time"
)

// A step outside its hours, or on a loaded primary, reads and writes nothing
// and keeps the pass where it is.
func TestOnboardingResultsStepWaits(t *testing.T) {
	settings := DefaultOnboardingResultsStepSettings()
	at := func(clock string) time.Time {
		v, err := time.Parse(time.DateTime, "2026-12-28 "+clock)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	pass := OnboardingResultsPass{From: at("00:00:00").AddDate(0, 0, -60), To: at("00:00:00").AddDate(0, 0, -1), Day: at("00:00:00").AddDate(0, 0, -7), RetentionEvents: 9}
	for _, test := range []struct {
		name   string
		now    string
		loaded string
		next   time.Time
	}{
		{"before the hours", "02:00:00", "", at("21:00:00")},
		{"after the hours", "23:30:00", "", at("21:00:00").AddDate(0, 0, 1)},
		{"loaded", "21:10:00", "61 backends running on cpu", at("21:15:00")},
		{"loaded at the end of the hours", "23:27:00", "61 backends running on cpu", at("21:00:00").AddDate(0, 0, 1)},
	} {
		settings.Saturation = func(context.Context) (string, error) {
			if test.loaded == "" {
				t.Errorf("%s: the load was asked", test.name)
			}
			return test.loaded, nil
		}
		result, err := runOnboardingResultsStep(t.Context(), pass, at(test.now), settings)
		if err != nil {
			t.Fatal(err)
		}
		if result.Pass != pass || !result.NextAt.Equal(test.next) {
			t.Errorf("%s: %+v, want the same pass at %s", test.name, result, test.next)
		}
	}
	if got := settings.nextStart(at("22:00:00")); !got.Equal(at("22:00:00")) {
		t.Errorf("a step within the hours starts at %s", got)
	}
}
