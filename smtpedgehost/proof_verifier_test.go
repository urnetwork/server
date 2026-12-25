// T2 for the block's proof verifier (owner decision 1214, NewProofVerifier): it holds this release's one proof version
// and no key set, checks each part in the image's program, and a block whose program does not run has no verifier and
// is not ready.

package smtpedgehost

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/smtpedgeservice"
	"github.com/urnetwork/sidecar/smtpedgeservice/proofprocess"
	"github.com/urnetwork/sidecar/smtpproof"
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

func testProofPreamble(proofVersion []byte) *sidecar.SmtpProofPreamble {
	return &sidecar.SmtpProofPreamble{
		RecipientDomain:  "recipient.example",
		RecipientCount:   1,
		MessageId:        "message-1@ur.local.example",
		HeaderFromDomain: "sender.root.example",
		DkimSelector:     "s1",
		MessageByteCount: 1024,
		HeloName:         "o1.out.report.example",
		// in the forms the edge issues them in: 36 and 40 characters, synthetic
		XUrRef:         "1.aeibceqtcqkrmfyydenbxifbukr2jjngu4",
		FeedbackId:     "n:c:gaytemzugu3doobzhi5typj6h4:urnetwork",
		EnvelopeDomain: "bounce.root.example",
		MxHost:         "mx.recipient.example",
		ProofKeySet:    proofVersion,
	}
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

// The block's verifier takes a preamble that names this build's proof version, and answers one that names any other, a
// release's to come or a key set of the proof before it, the error the engine turns into KEYS. The verifier is then no
// longer among what the block says it lacks.
func TestBlockVerifierHoldsTheOneProofVersion(t *testing.T) {
	config := testProofConfigLoaded(t)
	verifier, err := NewProofVerifier(t.Context(), config, testProofCheckPath(t))
	if err != nil {
		t.Fatal(err)
	}
	if block := newTestProofBlock(t, config, verifier); lacksVerifier(block) {
		t.Fatalf("a block with its verifier still lacks %q", block.Missing())
	}
	version := smtpproof.PartProofVersion()
	if !verifier.HoldsKeySet(version[:]) {
		t.Error("the verifier does not hold this build's proof version")
	}
	if session, err := verifier.NewSmtpProofSession(testProofPreamble(version[:])); err != nil || session == nil {
		t.Errorf("a preamble naming this build's proof version: %v", err)
	}
	next := slices.Clone(version[:])
	binary.BigEndian.PutUint32(next[len(next)-4:], binary.BigEndian.Uint32(next[len(next)-4:])+1)
	for name, other := range map[string][]byte{
		"another version": next,
		"no version":      nil,
		"a short one":     version[:len(version)-1],
		"zeros":           make([]byte, len(version)),
	} {
		if verifier.HoldsKeySet(other) {
			t.Errorf("the verifier holds %s", name)
		}
		if _, err := verifier.NewSmtpProofSession(testProofPreamble(other)); !errors.Is(err, sidecar.ErrSmtpProofKeySet) {
			t.Errorf("a preamble naming %s: %v", name, err)
		}
	}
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

// config/local's smtpedge.yml gives a block its verifier, as each environment's does: the proof needs nothing of the file.
func TestLocalSmtpEdgeConfigGivesAVerifier(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "local", "smtpedge.yml"))
	if err != nil {
		t.Fatal(err)
	}
	config, err := smtpedgeservice.LoadSmtpEdgeConfig(data, 0)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := NewProofVerifier(t.Context(), config, testProofCheckPath(t))
	if err != nil {
		t.Fatal(err)
	}
	version := smtpproof.PartProofVersion()
	if !verifier.HoldsKeySet(version[:]) {
		t.Error("the local verifier does not hold this build's proof version")
	}
}
