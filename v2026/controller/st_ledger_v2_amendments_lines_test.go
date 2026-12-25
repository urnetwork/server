package controller

// The api's and the taskworker's amendments reader takes a published file that
// carries the version 5 line (the cap safe harbor) and the version 4 line (the
// egress hash scheme) beside the version 1 line. A reader built against an sn
// that does not read a version refuses the whole file: it keeps the last
// verified file and raises the amendments alert on every refresh. So a new
// version is signed only once every running build reads it, and this test fails
// on a source lock whose sn does not. Pure: the lines are signed with a
// generated key, as personal_sign on a hardware wallet does; no real signature.

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

// The lines for operator 1 from epoch 12, word for word as they are signed.
const (
	stAmendmentTestV5Line = "UR settlement amendment v5: chain 964, sn 25, no 1, from epoch 12, cap safe harbor, deposit exactly the epoch cap, compliant while the source root is not committed or once its statement verifies, pool weight from last verified usage within 8 epochs"
	stAmendmentTestV4Line = "UR settlement amendment v4: chain 964, sn 25, no 1, from epoch 12, egress hash scheme mainnet-epoch-v1, one random key per settlement epoch, units egress prefix, key deleted one day after its epoch"
)

// The EIP-191 personal_sign signature of line by key, r ‖ s ‖ v with v 27 or
// 28, as the file carries it. It is computed here rather than by the amendment
// package, so the test also builds against an sn that has no entry type for the
// line.
func stAmendmentTestSignLine(t *testing.T, key *ecdsa.PrivateKey, line string) string {
	t.Helper()
	hash := crypto.Keccak256(fmt.Appendf(nil, "\x19Ethereum Signed Message:\n%d%s", len(line), line))
	signature, err := crypto.Sign(hash, key)
	if err != nil {
		t.Fatal(err)
	}
	signature[crypto.RecoveryIDOffset] += 27
	return "0x" + hex.EncodeToString(signature)
}

// Serves a file of lines, each signed by the site's key, in the order given,
// and returns it.
func (self *stAmendmentTestSite) publishLines(t *testing.T, lines ...string) []byte {
	t.Helper()
	var file strings.Builder
	file.WriteString("sn: 25\nsigned_amendments:\n")
	for _, line := range lines {
		file.WriteString("  - line: \"" + line + "\"\n    signature: \"" + stAmendmentTestSignLine(t, self.key, line) + "\"\n")
	}
	raw := []byte(file.String())
	self.served.Store(raw)
	return raw
}

// From the file in force today (version 1 alone), the reader takes the file
// with the version 5 line added, then the one with the version 4 line added
// too: no alert, the file stored and held, every entry of a kind the reader
// knows, and the version 1 entry still in force.
func TestStLedgerV2AmendmentsReadsVersion4And5Lines(t *testing.T) {
	ctx := context.Background()
	site := newStAmendmentTestSite(t)
	cfg := stAmendmentTestConfig(t, "enabled: false\n")
	v1 := stAmendmentTestLine(t, 8)

	site.publishLines(t, v1)
	if _, err := stLedgerV2ReadAmendments(ctx, cfg); err != nil || len(site.alerts) != 0 {
		t.Fatalf("the version 1 file: %v; alerts %v", err, site.alerts)
	}

	for _, step := range []struct {
		name  string
		lines []string
		// the kind of each entry: 1 the extender pool, 3 the egress hash
		// scheme, 4 the cap safe harbor (0 is a version the reader does not
		// read)
		kinds []uint8
	}{
		{"with the version 5 line", []string{v1, stAmendmentTestV5Line}, []uint8{1, 4}},
		{"with the version 5 and version 4 lines", []string{v1, stAmendmentTestV5Line, stAmendmentTestV4Line}, []uint8{1, 4, 3}},
	} {
		raw := site.publishLines(t, step.lines...)
		amendments, err := stLedgerV2ReadAmendments(ctx, cfg)
		if err != nil || len(site.alerts) != 0 {
			t.Fatalf("%s: the reader refused the published file: %v; alerts %v", step.name, err, site.alerts)
		}
		entries := amendments.file.Entries()
		if len(entries) != len(step.lines) {
			t.Fatalf("%s: %d entries in force, want %d", step.name, len(entries), len(step.lines))
		}
		for i := range entries {
			line, err := entries[i].Line()
			if err != nil || line != step.lines[i] {
				t.Fatalf("%s: entry %d reads %q, %v; want %q", step.name, i, line, err, step.lines[i])
			}
			if kind := uint8(entries[i].Kind()); kind != step.kinds[i] {
				t.Fatalf("%s: entry %d is of kind %d, want %d", step.name, i, kind, step.kinds[i])
			}
		}
		if !bytes.Equal(site.store.raw, raw) {
			t.Fatalf("%s: the stored file is not the published one", step.name)
		}
		// decisions that do not fetch read the stored copy
		held, _, err := stLedgerV2HeldAmendments(ctx, cfg)
		if err != nil || held == nil || len(held.Entries()) != len(step.lines) {
			t.Fatalf("%s: the held file: %v, %v", step.name, held, err)
		}
		if got, err := amendments.extenders(ctx, 12); err != nil || got.FirstEpoch != 8 || !got.InForce(12) {
			t.Fatalf("%s: the extender pool at epoch 12: %+v, %v; want in force from epoch 8", step.name, got, err)
		}
	}
}
