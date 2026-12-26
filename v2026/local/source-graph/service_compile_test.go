// A reviewed graph must compile each service that consumes runtime capabilities.
package sourcegraph

import (
	"testing"
)

// Actual service entry points expose stale sibling APIs that module pins and
// dependency-only tests cannot detect. They compile against the commits the
// lock pins wherever the sibling checkouts stand, so a change whose code needs
// a sibling API the lock does not pin fails here before it lands, not in a
// release build.
func TestReleaseSourceGraphBuildsRuntimeConsumers(t *testing.T) {
	if err := buildWithLockedSiblings(t.Context(), serverDirectory(t), readSourceLock(t), t.TempDir(), "./cli/api", "./cli/taskworker", "./cli/connect", "./cli/proxy", "./bringyourctl"); err != nil {
		t.Fatal(err)
	}
}

// The services above reach about half of server's packages and no test. Every
// other program, every test and every file only Linux compiles must build from
// the lock as well, or main has no source graph a landing check can compile.
func TestReleaseSourceGraphChecksEveryPackage(t *testing.T) {
	if err := checkWithLockedSiblings(t.Context(), serverDirectory(t), readSourceLock(t), t.TempDir(), "./..."); err != nil {
		t.Fatal(err)
	}
}
