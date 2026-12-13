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

// An anchored payload is retired 60 days of 12-second blocks after its
// anchor: the operator deletes attempt objects 72 days after their upload,
// once their epoch's claim window has closed (owner decisions 51 and 55,
// 2026-12-12), and a retired payload is neither read nor lost. Zero retires
// none.
func TestSubnetEvidencePayloadRetiredAfterTheRetention(t *testing.T) {
	settings := DefaultSubnetReplaySettings()
	if settings.PayloadRetiredBlocks != 60*24*60*60/12 {
		t.Fatalf("payloads retire after %d blocks, want 60 days of 12-second blocks", settings.PayloadRetiredBlocks)
	}
	state := &subnetSettlementState{checkpoint: subnetReplayEvmCheckpoint{number: 1_000_000}}
	for block, retired := range map[uint64]bool{1_000_000: false, 1_000_000 - 431_999: false, 1_000_000 - 432_000: true, 1: true} {
		if got := subnetEvidencePayloadRetired(subnetEvidenceAnchor{block: block}, state, settings); got != retired {
			t.Fatalf("an anchor at block %d: retired %t, want %t", block, got, retired)
		}
	}
	settings.PayloadRetiredBlocks = 0
	if subnetEvidencePayloadRetired(subnetEvidenceAnchor{block: 1}, state, settings) {
		t.Fatal("zero retired a payload")
	}
	if subnetEvidencePayloadRetired(subnetEvidenceAnchor{block: 1}, nil, DefaultSubnetReplaySettings()) {
		t.Fatal("a payload was retired without a settlement state")
	}
}
