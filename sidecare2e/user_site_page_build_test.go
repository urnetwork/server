//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"testing"

	connectprotocol "github.com/urnetwork/connect/protocol"
)

// The page's build is made apart from this program, and an older one can be left where a run looks for it. Its first calls may
// then pass, and a later one through an exit gets no answer, which reads as a fault of the page.
var errSitePageBuildOlder = errors.New("the page was not built from the sources of this program: connect's messages differ between them, so the page and the case's exits misread each other. Make the inputs again (container/README.md, Inputs)")

// The messages of connect as the compiler wrote their description into this program, and into every build of the same sources.
func connectMessages() ([]byte, error) {
	packed, _ := (&connectprotocol.Ack{}).Descriptor()
	reader, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(reader)
}

// Refuses a build of the page whose messages are not those of the devices and exits that it meets in a case.
func checkSitePageBuild(build []byte) error {
	messages, err := connectMessages()
	if err != nil {
		return err
	}
	if !bytes.Contains(build, messages) {
		return errSitePageBuildOlder
	}
	return nil
}

// A build with the same messages is taken, and one in which a single field has another number is not.
func TestSitePageBuildHasTheMessagesOfThisProgram(t *testing.T) {
	messages, err := connectMessages()
	if err != nil {
		t.Fatal(err)
	}
	build := func(messages []byte) []byte {
		return bytes.Join([][]byte{[]byte("the code before"), messages, []byte("the code after")}, nil)
	}
	if err := checkSitePageBuild(build(messages)); err != nil {
		t.Fatalf("a build of the same sources: %v", err)
	}
	// a field in its description: its name, then its number (FieldDescriptorProto 1 and 3)
	field := []byte("\x0a\x0bgrouped_ack\x18")
	at := bytes.Index(messages, field)
	if at < 0 {
		t.Fatal("Pack.grouped_ack is not where the description of a field has it")
	}
	older := bytes.Clone(messages)
	older[at+len(field)] += 1
	if err := checkSitePageBuild(build(older)); !errors.Is(err, errSitePageBuildOlder) {
		t.Fatalf("a build in which grouped_ack has another number: %v, want %v", err, errSitePageBuildOlder)
	}
}
