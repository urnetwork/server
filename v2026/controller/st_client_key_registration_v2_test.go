package controller

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/urfoundation/sn/v2026/protocol"
	connectprotocol "github.com/urnetwork/connect/v2026/protocol"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/startifact"
)

// Pure: the keys decode from the selected profile; a refused value turns
// registration v2 off with its reason, and the purge needs the epoch.
func TestStClientKeyRegistrationV2SelectsItsKeys(t *testing.T) {
	node := func(value string) *yaml.Node {
		var document yaml.Node
		if err := yaml.Unmarshal([]byte(value), &document); err != nil {
			t.Fatal(err)
		}
		return document.Content[0]
	}
	for _, test := range []struct {
		name      string
		fromEpoch *yaml.Node
		purge     *yaml.Node
		epoch     uint64
		purgeOn   bool
		refused   bool
	}{
		{name: "absent", fromEpoch: &yaml.Node{}, purge: &yaml.Node{}},
		{name: "on", fromEpoch: node("42"), purge: &yaml.Node{}, epoch: 42},
		{name: "on with the purge", fromEpoch: node("42"), purge: node("true"), epoch: 42, purgeOn: true},
		{name: "the purge alone", fromEpoch: &yaml.Node{}, purge: node("true"), refused: true},
		{name: "a malformed epoch", fromEpoch: node("soon"), purge: &yaml.Node{}, refused: true},
		{name: "a malformed purge", fromEpoch: node("42"), purge: node("[1]"), refused: true},
	} {
		cfg := &StConfig{}
		stClientKeyRegistrationV2Select(cfg, "mainnet", test.fromEpoch, test.purge)
		if cfg.ClientKeyRegistrationV2FromEpoch != test.epoch || cfg.ClientKeyRegistrationV1Purge != test.purgeOn || (cfg.ClientKeyRegistrationV2ConfigError != "") != test.refused {
			t.Fatalf("%s: epoch %d purge %t error %q", test.name, cfg.ClientKeyRegistrationV2FromEpoch, cfg.ClientKeyRegistrationV1Purge, cfg.ClientKeyRegistrationV2ConfigError)
		}
	}
	if stClientKeyRegistrationV2At(0, protocol.ClientKeyEffectiveBoundary{Epoch: 9}) || !stClientKeyRegistrationV2At(9, protocol.ClientKeyEffectiveBoundary{Epoch: 9}) || stClientKeyRegistrationV2At(10, protocol.ClientKeyEffectiveBoundary{Epoch: 9}) {
		t.Fatal("the switch fires at the wrong boundary")
	}
}

// The switch end to end: registrations before it are v1; at its epoch the
// re-issue steps the client's head, the history route serves the step only to
// a request that reads v2 and answers others 410, a new key follows in v2, and
// the validator observation route answers from the step.
func TestStClientKeyRegistrationV2AtTheSwitch(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		fixture, credential, cfg := newStClientKeyHistoryControllerFixture(tb)
		fixture.boundary.Epoch = 7
		clientID := *credential.ClientId
		key := bytes.Repeat([]byte{9}, 32)
		if err := SetClientKey(tb.Context(), clientID, &connectprotocol.ClientKey{PublicKey: key}); err != nil {
			tb.Fatal(err)
		}
		clientSession := session.Testing_CreateClientSession(tb.Context(), credential)
		read := func(registrationV2 bool) (*GetClientKeyHistoryResult, error) {
			return GetClientKeyHistory(&GetClientKeyHistoryArgs{ClientId: clientID, RegistrationV2: registrationV2}, clientSession)
		}
		// before the switch both requests read the v1 history
		for _, registrationV2 := range []bool{false, true} {
			result, err := read(registrationV2)
			if err != nil || len(result.History) != 1 || !bytes.Contains(result.History[0], []byte("network_id")) {
				tb.Fatalf("v1 history before the switch: %v", err)
			}
		}
		// the re-issue idles until its epoch
		if report, _, err := StReissueClientKeyHistoryV2(tb.Context(), server.Id{}); err != nil || report.Active {
			tb.Fatalf("re-issue before the switch: %+v %v", report, err)
		}
		cfg.ClientKeyRegistrationV2FromEpoch = 7
		report, _, err := StReissueClientKeyHistoryV2(tb.Context(), server.Id{})
		if err != nil || !report.Active || report.Reissued != 1 || report.Failed != 0 || !report.Done {
			tb.Fatalf("re-issue at the switch: %+v %v", report, err)
		}
		if _, err := read(false); err == nil || !strings.HasPrefix(err.Error(), "410 ") {
			tb.Fatalf("a request that does not read v2 was answered: %v", err)
		}
		result, err := read(true)
		if err != nil || len(result.History) != 1 || bytes.Contains(result.History[0], []byte("network_id")) {
			tb.Fatalf("v2 history at the switch: %v", err)
		}
		step, err := startifact.DecodeClientKeyRegistration(result.History[0])
		if err != nil || !step.IsV2() || step.Generation != 2 || !bytes.Equal(step.PublicKey[:], key) {
			tb.Fatalf("the served step: %v", err)
		}
		// a new key is a v2 generation after the step
		rotated := bytes.Repeat([]byte{10}, 32)
		if err := SetClientKey(tb.Context(), clientID, &connectprotocol.ClientKey{PublicKey: rotated}); err != nil {
			tb.Fatal(err)
		}
		result, err = read(true)
		if err != nil || len(result.History) != 2 {
			tb.Fatalf("v2 history after a rotation: %v", err)
		}
		head, err := startifact.DecodeClientKeyRegistration(result.History[1])
		if err != nil || !head.IsV2() || head.Generation != 3 || head.Follows(&step) != nil {
			tb.Fatalf("the rotation: %v", err)
		}

		// the validator observation route answers from the step, with the
		// observation naming the served head
		request := protocol.ClientKeyObservationRequest{ClientID: [16]byte(clientID), ValidatorHotkey: [32]byte{6}, NativeBlock: 101, NativeHash: [32]byte{7}, NativeEpoch: 2, DecisionBoundary: fixture.boundary, Nonce: [32]byte{8}}
		requestBytes, err := json.Marshal(request)
		if err != nil {
			tb.Fatal(err)
		}
		response, err := SnClientKeyObservation(&SnClientKeyObservationArgs{ClientID: clientID, Request: requestBytes}, clientSession)
		if err != nil || len(response.History) != 2 {
			tb.Fatalf("observation of a v2 history: %v", err)
		}
		var envelope startifact.EvidenceEnvelope
		if err := json.Unmarshal(response.History[0], &envelope); err != nil || envelope.Kind != startifact.ClientKeyRegistrationV2EvidenceKind {
			tb.Fatalf("observed wrapper kind %q: %v", envelope.Kind, err)
		}
		if err := json.Unmarshal(response.Observation, &envelope); err != nil {
			tb.Fatal(err)
		}
		observation, err := protocol.DecodeClientKeyObservation(envelope.Payload)
		if err != nil || observation.Generation != 3 {
			tb.Fatalf("the observation names generation %d: %v", observation.Generation, err)
		}
		headHash, err := head.ContentHash()
		if err != nil || observation.RegistrationHash != headHash {
			tb.Fatal("the observation does not name the served head")
		}
	})
}
