// Operator controls must fail before opening the database on a bad command.
package main

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
)

// Status must not conflate the last signer answer, a primary stop and what was already signed.
func TestComputeChainsStatus(t *testing.T) {
	var out bytes.Buffer
	if err := writeComputeChainsStatus(&out, &model.ComputeChainStopState{Revision: 3, SignerRevision: 2, RecordedBy: "ops", Reason: "unknown transfer"}); err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"platform=stopped", "search_signer_operator_stop=running", "acknowledgment_pending=true", "Signatures already made remain valid."} {
		if !strings.Contains(out.String(), word) {
			t.Fatalf("missing %q in %s", word, out.String())
		}
	}
}

// A bad stop, a clear with only half a signature and a status taking a reason never open the primary.
func TestComputeChainsArguments(t *testing.T) {
	settings := defaultComputeChainsSettings()
	settings.open = func(env string) (*computeservice.ComputeChainStop, error) {
		t.Fatal("invalid command reached the primary")
		return nil, errors.New("no primary")
	}
	for _, line := range [][]string{{"stop", "test", "--by=ops"}, {"stop", "test", "--reason=broken"}, {"clear", "test", "--challenge=a", "--ssh=b"}, {"status", "test", "--reason=oops"}} {
		if err := runComputeChains(line[0], line[1:], settings, io.Discard); err == nil {
			t.Fatalf("accepted %q", line)
		}
	}
}
