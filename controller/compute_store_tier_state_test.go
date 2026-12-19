// The state a store's answer gives compute_tier (DESIGN-COMPUTE §48.17: active, retry, ending, ended): a period in
// the store's billing retry or grace is retry, a cancelled or paused one runs to its end as ending, an expired one is
// ended, and any other reads as active where it renews.

package controller

import (
	"testing"

	sidecarmodel "github.com/urnetwork/sidecar/model"
)

// Keep retry, cancellation and expiration distinct when interpreting store replies.
func TestComputeStoreTierStates(t *testing.T) {
	for _, c := range []struct {
		notificationType string
		renews           bool
		want             sidecarmodel.ComputeTierState
	}{
		{"SUBSCRIBED", true, sidecarmodel.ComputeTierStateActive},
		{"DID_RENEW", true, sidecarmodel.ComputeTierStateActive},
		{"DID_CHANGE_RENEWAL_PREF", true, sidecarmodel.ComputeTierStateActive},
		{"DID_CHANGE_RENEWAL_STATUS", false, sidecarmodel.ComputeTierStateEnding},
		{"DID_FAIL_TO_RENEW", true, sidecarmodel.ComputeTierStateRetry},
		{"DID_FAIL_TO_RENEW", false, sidecarmodel.ComputeTierStateRetry},
		{"GRACE_PERIOD_EXPIRED", true, sidecarmodel.ComputeTierStateRetry},
		{"EXPIRED", false, sidecarmodel.ComputeTierStateEnded},
		{"EXPIRED", true, sidecarmodel.ComputeTierStateEnded},
	} {
		if got := computeAppleTierState(c.notificationType, c.renews); got != c.want {
			t.Errorf("the App Store's %s, renews %t: %d, want %d", c.notificationType, c.renews, got, c.want)
		}
	}
	for _, c := range []struct {
		subscriptionState string
		renews            bool
		want              sidecarmodel.ComputeTierState
	}{
		{computePlayStateActive, true, sidecarmodel.ComputeTierStateActive},
		{computePlayStateActive, false, sidecarmodel.ComputeTierStateEnding},
		{computePlayStateGrace, true, sidecarmodel.ComputeTierStateRetry},
		{computePlayStateOnHold, true, sidecarmodel.ComputeTierStateRetry},
		{computePlayStateCancelled, false, sidecarmodel.ComputeTierStateEnding},
		{computePlayStatePaused, true, sidecarmodel.ComputeTierStateEnding},
		{computePlayStateExpired, false, sidecarmodel.ComputeTierStateEnded},
		{computePlayStatePendingCancelled, false, sidecarmodel.ComputeTierStateEnded},
	} {
		if got := computePlayTierState(c.subscriptionState, c.renews); got != c.want {
			t.Errorf("Play's %s, renews %t: %d, want %d", c.subscriptionState, c.renews, got, c.want)
		}
	}
}
