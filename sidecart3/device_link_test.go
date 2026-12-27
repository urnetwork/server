package sidecart3

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/sidecartest"
)

// A base transport that keeps each answer's stream open until its request ends.
type linkTestTransport struct {
	requestCount int
}

// Answers the first word of a stream that goes on until request ends.
func (self *linkTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	self.requestCount += 1
	reader, writer := io.Pipe()
	context.AfterFunc(request.Context(), func() { writer.CloseWithError(request.Context().Err()) })
	go io.WriteString(writer, "first")
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader, Request: request}, nil
}

// A cut ends the answer a device is still reading and refuses what it sends next, and the device's requests go again
// from the link it moves to.
func TestADevicesLinkEndsAndRefusesItsRequests(t *testing.T) {
	link, err := NewT3DeviceLink(nil, "laptop", nil)
	if err != nil {
		t.Fatal(err)
	}
	base := &linkTestTransport{}
	transport := &t3LinkTransport{link: link, base: base}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	send := func() (*http.Response, error) {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.example/watch", strings.NewReader("body"))
		if err != nil {
			t.Fatal(err)
		}
		return transport.RoundTrip(request)
	}

	first := make([]byte, len("first"))
	watching, err := send()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(watching.Body, first); err != nil || string(first) != "first" {
		t.Fatalf("the device read %q over its link: %v", first, err)
	}
	if ended, err := link.Down(); err != nil || ended != 1 {
		t.Fatalf("the cut ended %d requests, want the one in flight: %v", ended, err)
	}
	if count, err := watching.Body.Read(first); count != 0 || !errors.Is(err, sidecartest.ErrCaseLinkDown) {
		t.Fatalf("the device read %d more bytes over a link it left: %v", count, err)
	}
	watching.Body.Close()
	if _, err := send(); !errors.Is(err, sidecartest.ErrCaseLinkDown) || base.requestCount != 1 {
		t.Fatalf("a device with no network sent a request (%d reached the services): %v", base.requestCount, err)
	}

	if ended, err := link.Move("cellular"); err != nil || ended != 0 {
		t.Fatalf("the move ended %d requests, want none: %v", ended, err)
	}
	again, err := send()
	if err != nil {
		t.Fatalf("the device's request from its next link: %v", err)
	}
	if _, err := io.ReadFull(again.Body, first); err != nil || string(first) != "first" {
		t.Fatalf("the device read %q over its next link: %v", first, err)
	}
	again.Body.Close()
	if ended, err := link.Down(); err != nil || ended != 0 {
		t.Fatalf("the second cut ended %d requests, want none: %v", ended, err)
	}
}
