package monitor

import (
	"net/http"
	"testing"
)

// The anchored attempt payloads are read with the operator secret at the two
// enrolled api origins and at no other origin, since the api answers them
// only to the operator's monitor and admitted validators once its reads close
// (owner decision 51, 2026-12-12). Without a secret nothing is added.
func TestSubnetEvidencePayloadReadsSendTheSecretToEnrolledOriginsOnly(t *testing.T) {
	settings := DefaultSubnetReplaySettings()
	settings.ApiOrigins = []string{"https://api-a.example", "https://api-b.example"}
	settings.EvidenceSecret = "synthetic-operator-secret"
	seen := map[string]string{}
	client := grafanaHTTPClientFunc(func(request *http.Request) (*http.Response, error) {
		seen[request.URL.Scheme+"://"+request.URL.Host] = request.Header.Get(subnetEvidenceSecretHeader)
		return grafanaFixtureResponse(http.StatusNotFound, ""), nil
	})
	anchor := subnetEvidenceAnchor{payloadHash: [32]byte{1}, payloadBytes: 10}
	for _, origin := range []string{"https://api-a.example", "https://api-b.example", "https://other.example"} {
		if outcome, err := readSubnetEvidencePayload(t.Context(), client, origin, anchor, settings); err != nil || outcome != subnetEvidenceObjectMissing {
			t.Fatalf("%s: outcome %q, error %v", origin, outcome, err)
		}
	}
	for origin, want := range map[string]string{"https://api-a.example": "synthetic-operator-secret", "https://api-b.example": "synthetic-operator-secret", "https://other.example": ""} {
		if secret, ok := seen[origin]; !ok || secret != want {
			t.Fatalf("%s was sent %q (asked %t)", origin, secret, ok)
		}
	}
	settings.EvidenceSecret = ""
	if _, err := readSubnetEvidencePayload(t.Context(), client, "https://api-a.example", anchor, settings); err != nil || seen["https://api-a.example"] != "" {
		t.Fatalf("a monitor without a secret sent %q (%v)", seen["https://api-a.example"], err)
	}
}
