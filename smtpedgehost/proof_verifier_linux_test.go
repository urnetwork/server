package smtpedgehost

// The verifier of a block whose check runs. A check is a process of its own under Linux's limits, and there is none
// elsewhere (sidecar's proofprocess): proof_verifier_other_test.go has what the block gets there.

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/smtpedgeservice"
	"github.com/urnetwork/sidecar/smtpproof"
)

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
