// The deployed files of the config repository, for the tests that check them: a
// registry that no longer fits the code, or a GeoLite2 build that moved an
// address, is to fail a test.
//
// They are read from a checkout that URNETWORK_TEST_CONFIG_DIR names, or that
// is beside server. The variable reaches nothing else: Config's resolver,
// WARP_CONFIG_HOME and every other test keep what test-env.sh gave them, where
// a checkout beside server can become the configuration of the whole suite.
// Only the tests that ask for a file here read it. Their failures can quote it,
// so such a log is not one to share.
package server

import (
	"os"
	"path/filepath"
	"testing"
)

// The variables that can name the checkout, in order. The second is the older
// one, for a config worktree, which an opt-in test of another file reads too.
var testConfigCheckoutEnvs = []string{"URNETWORK_TEST_CONFIG_DIR", "URNETWORK_CONFIG_ROOT"}

// The path of rel in the config checkout. A checkout that a variable names must
// have it; without a variable, missing ends the test when the one beside server
// does not.
func testConfigCheckoutPath(t testing.TB, rel string, missing func(format string, args ...any)) string {
	t.Helper()
	for _, env := range testConfigCheckoutEnvs {
		if root := os.Getenv(env); root != "" {
			path := filepath.Join(root, rel)
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("%s names no config checkout with %s: %s", env, rel, err)
			}
			return path
		}
	}
	// a test runs in its package's directory, somewhere below the module's
	serverDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(serverDirectory, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(serverDirectory)
		if parent == serverDirectory {
			t.Fatal("this test does not run below the server module")
		}
		serverDirectory = parent
	}
	path := filepath.Join(filepath.Dir(serverDirectory), "config", rel)
	if _, err := os.Stat(path); err != nil {
		missing("requires %s of a config checkout, beside server or named by %s: %s", rel, testConfigCheckoutEnvs[0], err)
	}
	return path
}

// The bytes of the file at rel, such as main/onboarding.yml, in the config
// checkout. Skips the test when there is no checkout.
func Testing_ConfigCheckoutFile(t testing.TB, rel string) []byte {
	t.Helper()
	data, err := os.ReadFile(testConfigCheckoutPath(t, filepath.FromSlash(rel), t.Skipf))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// The path of the file at rel in the config checkout, for a test that is a gate:
// it fails when there is no checkout.
func Testing_RequireConfigCheckoutPath(t testing.TB, rel string) string {
	t.Helper()
	return testConfigCheckoutPath(t, filepath.FromSlash(rel), t.Fatalf)
}

// The path of name in the newest build under the config checkout's all/mmdb
// that has it, by the resolver's own order of versions. The build is the name
// of its directory. Skips the test when there is no checkout.
func Testing_ConfigCheckoutMmdb(t testing.TB, name string) string {
	t.Helper()
	directory := testConfigCheckoutPath(t, filepath.Join("all", "mmdb"), t.Skipf)
	paths, err := (resolverFilesystem{}).versionLookup(directory, []string{name})
	if err != nil {
		t.Fatalf("no build in the config checkout has %s: %s", name, err)
	}
	return paths[0]
}
