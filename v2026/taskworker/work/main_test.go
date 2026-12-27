// Tests in this package own the config version: a test that orders configs
// sets WARP_CONFIG_VERSION itself. Inherited from the environment, the
// variable would make every enabled probe pass read the disabled marker from
// PostgreSQL, including in tests that have no database.
package work

import (
	"net/netip"
	"os"
	"testing"

	"github.com/urnetwork/server/v2026"
)

func TestMain(m *testing.M) {
	os.Unsetenv("WARP_CONFIG_VERSION")
	// the extenders of these tests are on loopback and documentation addresses
	extenderProbeAddressAllowed = func(addr netip.Addr) (bool, error) { return true, nil }
	os.Exit(server.RunTests(m))
}
