//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_native_s5

package sidecare2e

// support_door_test.go -- our support service, which the signed policy names by its host alone, in a world whose door has a port of
// its own. The exchange gives a credential for a service of our domain, port and all, so what a device asks for by the release's name
// is asked for here by the world's.

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
)

// The longest form of a token's request that the door reads.
const supportDoorFormByteCount = 256 * 1024

// request as it came, but for a credential's request at a journeys' door that names the feedback service without the door's port.
func withSupportsPort(listener net.Listener, request *http.Request) (*http.Request, error) {
	if _, ok := listener.(*aloneHomeListener); !ok || request.Method != http.MethodPost || request.URL.Path != "/oauth/token" {
		return request, nil
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, supportDoorFormByteCount))
	if err != nil {
		return nil, err
	}
	if form, err := url.ParseQuery(string(body)); err == nil {
		host, port, _ := net.SplitHostPort(request.Host)
		if domain, found := strings.CutPrefix(host, "auth."); found && port != "" && form.Get("resource") == "https://feedback."+domain {
			form.Set("resource", "https://"+net.JoinHostPort("feedback."+domain, port))
			body = []byte(form.Encode())
		}
	}
	changed := request.Clone(request.Context())
	changed.Body, changed.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	changed.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return changed, nil
}

func TestAloneDoorNamesSupportAsTheExchangeDoes(t *testing.T) {
	for _, each := range []struct{ resource, asked string }{
		{"https://feedback.store-five.example", "https://feedback.store-five.example:10443"},
		{"https://dns.store-five.example:10443", "https://dns.store-five.example:10443"},
		{"https://feedback.other.example", "https://feedback.other.example"},
	} {
		form := url.Values{"resource": {each.resource}, "scope": {"feedback:send feedback:read:own"}}
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://auth.store-five.example:10443/oauth/token", strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		changed, err := withSupportsPort(&aloneHomeListener{}, request)
		if err != nil {
			t.Fatal(err)
		}
		if asked := changed.PostFormValue("resource"); asked != each.asked || changed.PostFormValue("scope") != form.Get("scope") {
			t.Errorf("%s is asked for as %q, with the scopes %q", each.resource, asked, changed.PostFormValue("scope"))
		}
	}
}
