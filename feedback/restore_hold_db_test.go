//go:build sidecar_pending

package feedback

import (
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// A recovery hold after readiness protects every data route and keeps due work
// untouched. An authorized clear resumes from the same deadlines and sequence.
func TestFeedbackRestoreHoldAfterReadiness(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		ref := testFeedbackClientRef()
		data := []byte("synthetic report")
		body := testFeedbackBody(ref, "", "Keep the conversation.", "")
		testFeedbackDeclareBundle(body, data)
		entry := world.postMessage(device, "", body).entry(t).Id
		if answer := world.postAttachment(device, entry, ref, 0, feedbackBundleContentType, data); answer.Status != http.StatusCreated {
			t.Fatalf("upload answered %d", answer.Status)
		}
		world.hints()
		if !world.service.Ready() {
			t.Fatal("service did not become ready")
		}
		world.restoreHeld.Store(true)
		world.clock.Advance(8 * 24 * time.Hour)
		requireHold := func(response *testFeedbackResponse) {
			t.Helper()
			if response.Status != http.StatusServiceUnavailable || response.Header.Get("Retry-After") != "60" {
				t.Fatalf("held admission returned %d with retry %q", response.Status, response.Header.Get("Retry-After"))
			}
		}
		path := "/v1/entries/" + entry
		for range 2 {
			requireHold(world.call(nil, http.MethodGet, path+"/status", nil, nil))
			requireHold(world.call(device, http.MethodGet, path+"/status", nil, nil))
			requireHold(world.call(device, http.MethodDelete, path, nil, nil))
			requireHold(world.call(device, http.MethodGet, "/v1/events", nil, nil))
			requireHold(world.call(device, http.MethodGet, "/v1/entries?client_ref="+ref, nil, nil))
			requireHold(world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "Unavailable.", "")))
			requireHold(world.postMessage(device, entry, testFeedbackBody(testFeedbackClientRef(), entry, "No follow-up.", "")))
			requireHold(world.postAttachment(device, entry, ref, 0, feedbackBundleContentType, data))
			requireHold(world.triage(world.triageCredential, "entries", "", nil))
			requireHold(world.triage(world.triageCredential, "entries/"+entry, "", nil))
			for _, route := range []string{"entries/" + entry + "/notes", "entries/" + entry + "/status", "pause"} {
				requireHold(world.triage(world.triageCredential, route, testFeedbackClientRef(), &TriageWrite{
					Author: "Test operator", ExpectedSeq: 2, Note: "Not allowed",
				}))
			}
			sweep, err := world.service.Sweep(world.ctx)
			if err != nil || sweep.BundleCount != 0 || sweep.ClientRefCount != 0 {
				t.Fatalf("held sweep returned %+v, %v", sweep, err)
			}
			testFeedbackCleanupState(t, world, 1, 0)
			if testFeedbackColumn(t, world.ctx, entry, "client_ref") != ref || testFeedbackColumn(t, world.ctx, entry, "seq") != "2" || len(world.hints()) != 0 {
				t.Fatal("a held request changed the entry, its deadline or the hint queue")
			}
		}
		world.restoreHeld.Store(false)
		if response := world.call(device, http.MethodGet, path+"/status", nil, nil); response.Status != http.StatusOK || response.entry(t).Seq != 2 {
			t.Fatal("clear did not preserve the entry")
		}
		sweep, err := world.service.Sweep(world.ctx)
		if err != nil || sweep.BundleCount != 1 || sweep.ClientRefCount == 0 {
			t.Fatalf("due work did not resume: %+v, %v", sweep, err)
		}
		testFeedbackCleanupState(t, world, 0, 0)
	})
}

// An older restore snapshot can carry a cleanup receipt for a live object.
func TestFeedbackRecoveryProtectsLinkedAttachments(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		ref := testFeedbackClientRef()
		data := []byte("synthetic file")
		body := testFeedbackBody(ref, "", "Keep until deleted.", "")
		testFeedbackDeclareFile(body, "test.txt", data)
		entry := world.postMessage(device, "", body).entry(t).Id
		if response := world.postAttachment(device, entry, ref, 1, "text/plain; charset=utf-8", data); response.Status != http.StatusCreated {
			t.Fatalf("upload answered %d", response.Status)
		}
		server.Tx(world.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(world.ctx, `
				INSERT INTO feedback_blob_cleanup (blob_key,due_time,uploading)
				SELECT blob_key,create_time,false FROM feedback_attachment
				WHERE entry_id=$1
			`, entry))
		})
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		testFeedbackCleanupState(t, world, 1, 1)
		if response := world.call(device, http.MethodDelete, "/v1/entries/"+entry, nil, nil); response.Status != http.StatusOK {
			t.Fatalf("deleting a file with a restored obligation returned %d", response.Status)
		}
		testFeedbackCleanupState(t, world, 0, 0)
	})
}
