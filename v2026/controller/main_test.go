// Each test's database is a copy of one this process migrates, and goes away
// with the process (server.RunTests).
package controller

import (
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
)

// The receivers' start times as released. The payments of these tests are at
// times of their own, so the receivers count from any time here; the tests of
// the start set one (solanaTestStartTime).
var solanaReleasedStartTimes map[string]time.Time

func TestMain(m *testing.M) {
	// the extenders of these tests are on loopback and documentation addresses
	Testing_SetExtenderActivateAddresses(func(netip.Addr) bool { return true })
	solanaReleasedStartTimes, solanaReceiverStartTimes = solanaReceiverStartTimes, nil
	os.Exit(server.RunTests(m))
}
