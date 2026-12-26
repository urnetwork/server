// Each test's database is a copy of one this process migrates, and goes away
// with the process (server.RunTests).
package controller

import (
	"net/netip"
	"os"
	"testing"

	"github.com/urnetwork/server/v2026"
)

func TestMain(m *testing.M) {
	// the extenders of these tests are on loopback and documentation addresses
	Testing_SetExtenderActivateAddresses(func(netip.Addr) bool { return true })
	os.Exit(server.RunTests(m))
}
