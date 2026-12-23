// Each test's database is a copy of one this process migrates, and goes away
// with the process (server.RunTests).
package localoperator

import (
	"os"
	"testing"

	"github.com/urnetwork/server/v2026"
)

func TestMain(m *testing.M) {
	os.Exit(server.RunTests(m))
}
