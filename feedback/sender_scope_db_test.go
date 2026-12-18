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
