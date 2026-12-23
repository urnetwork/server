package main

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect/v2026"
)

// A visibly synthetic log id key: test data never holds a deployment's key.
var testingLogIdKey = []byte("synthetic-log-id-key-for-tests-only-0123456789")

// The child of TestCompetitionQualifyStderrHashesIdentifiers: main, given a
// flag named by an id, which the flag package quotes in its error.
func TestCompetitionQualifyStderrChild(t *testing.T) {
	id := os.Getenv("URNETWORK_COMPETITION_QUALIFY_CHILD_ID")
	if id == "" {
		t.Skip("run by TestCompetitionQualifyStderrHashesIdentifiers")
	}
	os.Args = []string{"competitionqualify", "-" + id}
	main()
}

// What competitionqualify writes to stderr goes through the services'
// scrubber, while its stdout stays the supervisor's result channel (owner,
// 2026-12-08: "Make no logs true - logs should not include unhashed ids. We
// need to update this everywhere."). Its stderr used to be written as is, so
// an error that quoted an id logged it unhashed.
func TestCompetitionQualifyStderrHashesIdentifiers(t *testing.T) {
	vaultHome := t.TempDir()
	logYml := "id_hash_key: " + base64.StdEncoding.EncodeToString(testingLogIdKey) + "\n"
	if err := os.WriteFile(filepath.Join(vaultHome, "log.yml"), []byte(logYml), 0600); err != nil {
		t.Fatal(err)
	}
	id := connect.NewId()
	child := exec.Command(os.Args[0], "-test.run=^TestCompetitionQualifyStderrChild$", "-test.count=1")
	child.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		// a test binary reads a vault only below its temp directory
		"TMPDIR=" + os.TempDir(),
		"GOTMPDIR=" + os.Getenv("GOTMPDIR"),
		"HOME=" + t.TempDir(),
		"WARP_HOME=" + t.TempDir(),
		"WARP_VAULT_HOME=" + vaultHome,
		"URNETWORK_COMPETITION_QUALIFY_CHILD_ID=" + id.String(),
	}
	var stdout, stderr strings.Builder
	child.Stdout = &stdout
	child.Stderr = &stderr
	before := time.Now()
	err := child.Run()
	after := time.Now()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 1 {
		t.Fatalf("the child ended with %v, want the failure status 1: %q", err, stderr.String())
	}
	if strings.Contains(stderr.String(), id.String()) || strings.Contains(stdout.String(), id.String()) {
		t.Fatalf("the id reached the log unhashed: stderr %q", stderr.String())
	}
	hasher := connect.NewLogIdHasher(&connect.LogIdHashSettings{
		Key:            testingLogIdKey,
		RotationPeriod: connect.DefaultLogIdHashSettings().RotationPeriod,
	})
	found := false
	for _, token := range []string{hasher.HashId(id, before), hasher.HashId(id, after)} {
		if strings.Contains(stderr.String(), "flag provided but not defined: -"+token+"\n") {
			found = true
		}
	}
	if !found {
		t.Fatalf("the flag error did not name the id by its token: %q", stderr.String())
	}
}
