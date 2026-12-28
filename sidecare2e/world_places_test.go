//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

package sidecare2e

// Where api looks an address up as it answers a device that asks for an exit. The tests' configuration names no database
// of places, and without one api refuses that ask, so no device of the world would ever get its way out.

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/server"
)

var worldPlacesInUse atomic.Bool

// Has the process read the repo's own database, which knows no address, where the configuration has none. Called before
// anything of the world runs; a case's second world finds it in place.
func useWorldPlaces(t testing.TB) {
	t.Helper()
	if _, err := server.Config.ResourcePath(server.GeoLite2CityResourcePath); err == nil || !worldPlacesInUse.CompareAndSwap(false, true) {
		return
	}
	t.Cleanup(func() { worldPlacesInUse.Store(false) })
	server.UseIpDbFileForTest(t, filepath.Join("..", "local", "testdata", "config", "local", "mmdb", "geolite2.mmdb"))
}
