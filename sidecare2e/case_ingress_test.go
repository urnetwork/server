//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// How a world's ingress sends a request on, so that a service behind it can answer before the whole request has
// arrived, as it can behind the lb.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A request as an ingress of a world sends it on, for the services behind it to answer as they do behind the lb: before
// the last of the request has gone on, too. Go's server otherwise closes the request's body as the answer starts, and a
// transport that still reads it, if only once past the length it knows, breaks the call off and cuts the answer short.
func caseIngressRequest(w http.ResponseWriter, r *http.Request) (*http.Request, error) {
	if err := http.NewResponseController(w).EnableFullDuplex(); err != nil {
		return nil, err
	}
	request := r.Clone(r.Context())
	request.RequestURI = ""
	if 0 < r.ContentLength {
		request.Body = struct {
			io.Reader
			io.Closer
		}{Reader: io.LimitReader(r.Body, r.ContentLength), Closer: r.Body}
	}
	return request, nil
}

// An answer that starts first reaches the caller, the rest of the request still goes on, and past its length the body
// only ends, closed or not.
func TestE2eCaseIngressAnswersWhileARequestIsStillSent(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	first := bytes.Repeat([]byte("a"), 16*1024)
	relayed := make(chan error, 1)
	ingress := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relayed <- func() error {
			request, err := caseIngressRequest(w, r)
			if err != nil {
				return err
			}
			half := make([]byte, len("first "))
			if _, err := io.ReadFull(request.Body, half); err != nil {
				return err
			}
			if _, err := w.Write(first); err != nil {
				return err
			}
			if err := http.NewResponseController(w).Flush(); err != nil {
				return err
			}
			rest, err := io.ReadAll(request.Body)
			if err != nil {
				return err
			}
			if err := r.Body.Close(); err != nil {
				return err
			}
			if n, err := request.Body.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
				return errors.Join(errors.New("the body did not just end past its length"), err)
			}
			_, err = w.Write(append(half, rest...))
			return err
		}()
	}))
	defer ingress.Close()
	body, send := io.Pipe()
	defer send.Close()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, ingress.URL, body)
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = int64(len("first then"))
	sent := make(chan error, 1)
	go func() {
		_, err := io.Copy(send, strings.NewReader("first "))
		sent <- err
	}()
	reply, err := ingress.Client().Do(request)
	if err != nil {
		t.Fatalf("the answer did not start before the request was whole: %v", err)
	}
	defer reply.Body.Close()
	got := make([]byte, len(first))
	if _, err := io.ReadFull(reply.Body, got); err != nil || !bytes.Equal(got, first) {
		t.Fatalf("the answer's first part did not come before the request was whole: %v", err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(send, strings.NewReader("then")); err != nil {
		t.Fatalf("the ingress took no more of the request once it answered: %v", err)
	}
	rest, err := io.ReadAll(reply.Body)
	if err != nil || string(rest) != "first then" {
		t.Fatalf("the answer ended with %q: %v", rest, err)
	}
	if err := <-relayed; err != nil {
		t.Fatal(err)
	}
}
