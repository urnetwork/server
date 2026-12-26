//go:build sidecar_pending

package feedback

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The policy as the holder answers it, with support's line and the disclosure's version.
func testDraftPolicy(t testing.TB, companies map[string]string, version uint32) *sidecar.ComputePolicy {
	t.Helper()
	line, err := json.Marshal(testSupportLine(t, companies))
	if err != nil {
		t.Fatal(err)
	}
	return &sidecar.ComputePolicy{Version: 1, Support: line, Disclosures: []*sidecar.ComputePolicyDisclosure{{Id: sidecar.SupportDisclosureId, Version: version}}}
}

// A draft goes to the model only where the people who wrote were told of who runs it. It changes nothing in the entry.
func TestSupportDraftGoesOnlyWhereTheSignedListSays(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		sender := world.device(server.NewId(), server.NewId())
		entry := world.postMessage(sender, "", testFeedbackBody(testFeedbackClientRef(), "", "A synthetic question", "")).entry(t).Id
		draft := func() *testFeedbackResponse {
			return world.triage(world.triageCredential, "entries/"+entry+"/draft", "", map[string]string{})
		}
		if response := draft(); response.Status != http.StatusNotFound || !strings.Contains(string(response.Body), "no_model") {
			t.Fatalf("no model is set: %d %s", response.Status, response.Body)
		}
		transport := &testModelTransport{status: http.StatusOK, body: testModelDraft}
		set := func(company string, policy *sidecar.ComputePolicy) {
			t.Helper()
			model, err := NewSupportModel(&SupportModelSettings{Address: "https://model.example.com/v1", Model: "test-model", Company: company}, transport)
			if err != nil {
				t.Fatal(err)
			}
			world.service.deps.Model = model
			world.service.deps.Policy = func() *sidecar.ComputePolicy { return policy }
		}
		listed := map[string]string{"Test Company": "model.example.com"}
		refused := func(name string) {
			t.Helper()
			before := len(transport.requests)
			if response := draft(); response.Status != http.StatusForbidden || len(transport.requests) != before {
				t.Fatalf("%s: %d, %d requests", name, response.Status, len(transport.requests)-before)
			}
		}
		took := func(name string, messages int) {
			t.Helper()
			before := len(transport.requests)
			response := draft()
			if response.Status != http.StatusOK || response.fields(t)["draft"] != "A synthetic draft." || len(transport.requests) != before+1 {
				t.Fatalf("%s: %d %s", name, response.Status, response.Body)
			}
			asked := &chatSupportRequest{}
			if err := json.Unmarshal([]byte(transport.bodies[before]), asked); err != nil || len(asked.Messages) != messages+1 || asked.Messages[1].Content != "A synthetic question" {
				t.Fatalf("%s: the model read %s", name, transport.bodies[before])
			}
		}
		set("Test Company", nil)
		refused("no signed policy")
		set("Test Company", testDraftPolicy(t, nil, 1))
		refused("a company, and an empty list")
		set("Test Company", testDraftPolicy(t, listed, 1))
		took("a listed company", 1)
		// the message went under version 1, and version 2 is the one that names the company
		set("Test Company", testDraftPolicy(t, listed, 2))
		refused("a company its sender was not told of")
		set("", testDraftPolicy(t, nil, 2))
		took("our own model, under any version", 1)

		reply := &TriageWrite{Author: "Test operator", ExpectedSeq: 1, Note: "A synthetic reply"}
		if response := world.triage(world.triageCredential, "entries/"+entry+"/notes", testFeedbackClientRef(), reply); response.Status != http.StatusCreated {
			t.Fatalf("a draft moved the entry: %d", response.Status)
		}
		took("the conversation with its reply", 2)
		if response := world.triage("Triage wrong", "entries/"+entry+"/draft", "", map[string]string{}); response.Status != http.StatusUnauthorized {
			t.Fatalf("a wrong credential: %d", response.Status)
		}
	})
}
