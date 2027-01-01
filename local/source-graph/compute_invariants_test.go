// Resolve the compute matrix from the same locked sources the server builds.

package sourcegraph

import (
	"bytes"
	"os/exec"
	"path/filepath"
	"testing"
)

// Run only the matrix checker. A missing assertion in any supplied module
// fails the source check independently of build tags and milestone exits.
func TestReleaseSourceGraphComputeInvariantSources(t *testing.T) {
	server := serverDirectory(t)
	scratch := t.TempDir()
	locked := func(sibling string) string {
		t.Helper()
		revision := reviewedRevision(t, sibling, "urnetwork/"+sibling)
		tree, description, err := lockedSiblingTree(t.Context(), filepath.Join(server, "..", sibling), filepath.Join(scratch, sibling), sibling, revision)
		if err != nil {
			t.Fatal(err)
		}
		t.Log(description)
		return tree
	}
	sidecar, sdk := locked("sidecar"), locked("sdk")
	command := exec.CommandContext(t.Context(), "go", "test", "-count=1", "-v",
		"-run", "^TestComputeInvariant(sEachNamed|TestsExist)$", "compute_invariants_test.go",
		"-args", "-compute-server-source", server, "-compute-sdk-source", sdk)
	command.Dir = sidecar
	command.Env = offlineGoEnvironment()
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("check the locked compute matrix: %v\n%s", err, output)
	}
	for _, name := range []string{"TestComputeInvariantsEachNamed", "TestComputeInvariantTestsExist"} {
		if !bytes.Contains(output, []byte("--- PASS: "+name+" ")) {
			t.Fatalf("the locked matrix did not run %s\n%s", name, output)
		}
	}
	if bytes.Contains(output, []byte("source=unchecked")) {
		t.Fatalf("the source graph left a package unchecked\n%s", output)
	}
	t.Logf("%s", output)
}
