package controller

import (
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// Holds the first read of the Gamma clock (gammaNow) from now on until
// release, and lets every later read through: entered closes once the first
// is held. A purchase reads the clock first as it loads its view of Gamma,
// before any of its checks. Restored when the test ends.
func MoneyIdempotencyTestHoldGammaFirstClockRead(t testing.TB) (entered <-chan struct{}, release func()) {
	previous := gammaNow
	hold := func() {}
	entered, release = moneyIdempotencyTestHoldFirst(t, &hold)
	gammaNow = func() time.Time {
		hold()
		return previous()
	}
	t.Cleanup(func() {
		gammaNow = previous
	})
	return entered, release
}

// Spends the rest of the network's purchase intents of the current minute
// (allowNetworkIntent), so its next purchase is refused as rate limited.
func MoneyIdempotencyTestSpendNetworkIntents(networkId server.Id) {
	for allowNetworkIntent(networkId) {
	}
}
