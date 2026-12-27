//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The shared close keeps what a device sends a service apart from what it sends the api, also where the world runs no
// block of that service and the api answers for it.

package sidecare2e

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/sidecart3"
)

// The close keeps what a device sends a service the world runs no block of as that service's, though api answers it, and
// what it sends api as api's: a service's token belongs in the one and is a finding in the other.
func TestE2eCaseCloseNamesTheServiceARequestWasFor(t *testing.T) {
	recorder := &caseCloseRecorder{}
	defer recorder.end()
	settings := defaultCaseCloseSettings("HARNESS-4")
	closing := &caseClose{settings: settings, capture: sidecartest.NewPrivacyCapture()}
	closing.CaseClose = sidecartest.NewCaseClose(recorder, "HARNESS-4", settings.Close)
	sidecarSettings := sidecart3.DefaultT3SidecarSettings()
	closing.listen(sidecarSettings)
	for name, url := range map[string]string{
		"dns": "https://dns.sidecart3.example/dns/zone", "sockets": "https://SOCKETS.sidecart3.example/socket/registrations",
		"api": "https://api.sidecart3.example/acl/ack",
	} {
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer synthetic-"+name)
		sidecarSettings.ApiTee(request, []byte("asked "+name), http.StatusNotFound, []byte("answered "+name))
	}
	for _, name := range []string{"dns", "sockets", "api"} {
		for source, text := range map[string]string{" request head": "Bearer synthetic-" + name, " request body": "asked " + name, " response body": "answered " + name} {
			if kept := closing.capture.Bodies(sidecartest.PrivacyClassHandler, name+source); len(kept) != 1 || !bytes.Contains(kept[0], []byte(text)) {
				t.Errorf("the close kept %q as %s%s, wanted the one that holds %q", kept, name, source, text)
			}
		}
	}
}
