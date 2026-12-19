//go:build sidecar_pending

// A partial grant must preserve the sender boundary through the real routes.
package feedback

import (
	"net/http"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The exchange grants each requested scope independently. Omitting the
// own-read scope must leave a tagged sender confined to its own messages.
func TestFeedbackSendOnlyGrantStaysWithItsSender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		member := world.device(networkId, memberId)
		sender := world.senderOf(FeedbackAudience, networkId, &memberId, true, sidecar.AclFeedbackScopeSend)
		body := testFeedbackBody(testFeedbackClientRef(), "", "Member question.", "")
		entry := world.postMessage(member, "", body).entry(t).Id

		claimed := testFeedbackBody(testFeedbackClientRef(), "", "Member message.", "")
		if reply := world.postMessage(sender, "", claimed); reply.Status != http.StatusUnprocessableEntity {
			t.Errorf("send-only human tier answered %d", reply.Status)
		}
		followup := testFeedbackBody(testFeedbackClientRef(), entry, "Another question.", "helper")
		if reply := world.postMessage(sender, entry, followup); reply.Status != http.StatusNotFound {
			t.Errorf("follow-up on the member's entry answered %d", reply.Status)
		}
		if reply := world.call(sender, http.MethodDelete, "/v1/entries/"+entry, nil, nil); reply.Status != http.StatusNotFound {
			t.Errorf("deleting the member's entry answered %d", reply.Status)
		}
		if testFeedbackColumn(t, world.ctx, entry, "body") == "" || testFeedbackColumn(t, world.ctx, entry, "seq") != "1" {
			t.Error("a refused write changed the member's entry")
		}

		own := testFeedbackBody(testFeedbackClientRef(), "", "Agent question.", "helper")
		ownEntry := world.postMessage(sender, "", own).entry(t).Id
		if _, reply := world.events(sender, "mine", "", "body"); reply.Status != http.StatusForbidden {
			t.Fatalf("a send-only event read answered %d", reply.Status)
		}
		continuation := testFeedbackBody(testFeedbackClientRef(), ownEntry, "More detail.", "helper")
		if reply := world.postMessage(sender, ownEntry, continuation); reply.entry(t).Seq != 2 {
			t.Fatal("sender could not continue its own entry")
		}
		if reply := world.call(sender, http.MethodDelete, "/v1/entries/"+ownEntry, nil, nil); reply.Status != http.StatusOK {
			t.Fatalf("deleting the sender's own entry answered %d", reply.Status)
		}
	})
}

// A token permits only its own sender class. An arbitrary label, including
// a syntactically valid unknown code, must never be filed as an auto report.
func TestFeedbackAutomaticReportsRequireRegisteredCodesAndOpaqueSenders(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultFeedbackSettings()
		settings.AutoAgentDayMaxFingerprintCount = 1
		world := newTestFeedbackWorld(t, settings, true)
		networkId := server.NewId()
		member := world.device(networkId, server.NewId())
		indexer := world.senderOf(FeedbackAudience, networkId, nil, true, sidecar.AclFeedbackScopeAuto)
		opaque := "a_" + testFeedbackClientRef()
		person := &sidecar.SupportBodySender{Person: true}
		index := &sidecar.SupportBodySender{Agent: "indexer", Where: "enclave"}
		agent := &sidecar.SupportBodySender{Agent: opaque}
		for _, c := range []struct {
			name   string
			device *testFeedbackSender
			sender *sidecar.SupportBodySender
			code   string
		}{
			{name: "unregistered code", device: member, sender: person, code: "private_label"},
			{name: "wrong component", device: member, sender: person, code: "post_failed"},
			{name: "sender name", device: member, sender: &sidecar.SupportBodySender{Agent: "helper"}},
			{name: "short reference", device: member, sender: &sidecar.SupportBodySender{Agent: opaque[:len(opaque)-1]}},
			{name: "sender location", device: member, sender: &sidecar.SupportBodySender{Agent: opaque, Where: "local"}},
			{name: "person location", device: member, sender: &sidecar.SupportBodySender{Person: true, Where: "local"}},
			{name: "member as indexer", device: member, sender: index},
			{name: "indexer as person", device: indexer, sender: person},
			{name: "indexer as agent", device: indexer, sender: agent},
		} {
			report := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
			if c.code != "" {
				report.Report.Code = c.code
			}
			report.Sender = c.sender
			if reply := world.postReport(c.device, report.ClientRef, report); reply.Status != http.StatusUnprocessableEntity {
				t.Errorf("%s answered %d", c.name, reply.Status)
			}
			if reply := world.call(c.device, http.MethodGet, "/v1/entries?client_ref="+report.ClientRef, nil, nil); reply.Status != http.StatusNotFound {
				t.Errorf("%s left a receipt", c.name)
			}
		}

		report := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		report.Sender = agent
		reply := world.postReport(member, report.ClientRef, report)
		if reply.Status != http.StatusCreated || testFeedbackColumn(t, world.ctx, reply.entry(t).Id, "agent") != opaque {
			t.Fatal("the service lost the opaque sender")
		}
		if replay := world.postReport(member, report.ClientRef, report); replay.Status != http.StatusOK || !replay.entry(t).Replayed {
			t.Fatal("the report could not be retried")
		}
		next := testFeedbackReport(testFeedbackClientRef(), "support_log", "segment_unreadable")
		next.Sender = agent
		if reply := world.postReport(member, next.ClientRef, next); reply.Status != http.StatusTooManyRequests {
			t.Errorf("a second fingerprint from one agent answered %d", reply.Status)
		}
		next.Sender = &sidecar.SupportBodySender{Agent: "a_" + testFeedbackClientRef()}
		next.ClientRef = testFeedbackClientRef()
		if reply := world.postReport(member, next.ClientRef, next); reply.Status != http.StatusCreated {
			t.Errorf("an independent sender answered %d", reply.Status)
		}
	})
}
