// Each test's database is a copy of one this process migrates, and goes away
// with the process (server.RunTests).
package handlers

import (
	"net/netip"
	"os"
	"testing"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/controller"
)

// Puts back the addresses an extender is activated from in production.
var restoreExtenderActivateAddresses func()

func TestMain(m *testing.M) {
	// the extenders of these tests are on loopback
	restoreExtenderActivateAddresses = controller.Testing_SetExtenderActivateAddresses(
		func(netip.Addr) bool { return true },
	)
	os.Exit(server.RunTests(m))
}
