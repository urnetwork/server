// T2 for the block's proof verifier (owner decision 1214, NewProofVerifier): it holds this release's one proof version
// and no key set, checks each part in the image's program, and a block whose program does not run has no verifier and
// is not ready.

package smtpedgehost

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
	"github.com/urnetwork/sidecar/smtpproof"
	"github.com/urnetwork/sidecar/smtpproof/proofprocess"
)

const testProofConfig = `
root: root.example
report_host: rpt.report.example
helo_domain: out.report.example
sending_addresses:
  - {address: 192.0.2.10, helo: o1.out.report.example}
`

// The name under which this test program is the image's check program: what smtpproof/cmd/smtpproofcheck's main does.
const testProofCheckName = "bringyour-smtpproofcheck"

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == testProofCheckName {
		settings := smtpproof.DefaultPartVerifySettings()
		os.Exit(proofprocess.Main(os.Stdin, os.Stdout, func(statement []byte, proof io.Reader, proofByteCount int64) (bool, error) {
			return smtpproof.CheckPart(context.Background(), settings, statement, proof, proofByteCount)
		}))
	}
	os.Exit(m.Run())
}

// The check program at a path of its own: this test program under the check's name.
func testProofCheckPath(t *testing.T) string {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), testProofCheckName)
	if err := os.Symlink(program, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func testProofConfigLoaded(t *testing.T) *smtpedgeservice.SmtpEdgeConfig {
	t.Helper()
	config, err := smtpedgeservice.LoadSmtpEdgeConfig([]byte(testProofConfig), 0)
	if err != nil {
		t.Fatal(err)
	}
	return config
}

// A block over fakes with verifier, nil for none.
func newTestProofBlock(t *testing.T, config *smtpedgeservice.SmtpEdgeConfig, verifier sidecar.SmtpProofVerifier) *Host {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
	fakes := sidecartest.NewFakeHost(ctx, clock, nil, nil, nil)
	block, err := NewBlockHost(ctx, DefaultHostSettings(config), &HostDeps{
		Quota: fakes.Quota, Redis: fakes.Redis, Gates: fakes.Gates, Clock: clock, Log: &testLog{}, Verifier: verifier,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(block.Close)
	return block
}

func lacksVerifier(block *Host) bool {
	return slices.ContainsFunc(block.Missing(), func(text string) bool { return strings.Contains(text, "the proof verifier") })
}

// A check program that isn't there, can't run, answers nothing or takes every proof gives no verifier, and the block built
// without one is not ready and says the verifier is what it lacks. No error names a path.
func TestBlockHasNoVerifierWhenItsCheckDoesNotRun(t *testing.T) {
	config := testProofConfigLoaded(t)
	home := t.TempDir()
	program := func(name string, text string, mode os.FileMode) string {
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, path := range map[string]string{
		"no program":                     filepath.Join(home, "absent"),
		"no path":                        "",
		"one that may not run":           program("plain", "#!/bin/sh\nprintf n\n", 0o644),
		"one that answers nothing":       program("silent", "#!/bin/sh\nexit 0\n", 0o755),
		"one that fails":                 program("failing", "#!/bin/sh\nprintf n\nexit 1\n", 0o755),
		"one that takes a proof of none": program("yes", "#!/bin/sh\nprintf y\n", 0o755),
	} {
		verifier, err := NewProofVerifier(t.Context(), config, path)
		if err == nil || verifier != nil {
			t.Errorf("%s: a verifier was built", name)
			continue
		}
		if strings.Contains(err.Error(), home) {
			t.Errorf("%s: the error names a path: %v", name, err)
		}
	}
	if block := newTestProofBlock(t, config, nil); block.Ready() || !lacksVerifier(block) {
		t.Fatalf("a block whose check does not run is ready, or lacks only %q", block.Missing())
	}
}
