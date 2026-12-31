//go:build sidecar_pending

// The service, customer view and operator view share the same private event stream.
package feedback

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server"
)

// An update racing a reply needs a fresh read. A follow-up retains the prior closure reason.
func TestTriageStatusNeedsExpectedSeq(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		credential := world.triageCredential
		sender := world.device(server.NewId(), server.NewId())
		entry := world.postMessage(sender, "", testFeedbackBody(testFeedbackClientRef(), "", "A question", "")).entry(t).Id
		path := "entries/" + entry + "/status"
		write := &TriageWrite{Author: "Test operator", ExpectedSeq: 1, To: "closed", Reason: "answered", Note: "Answered."}
		key := testFeedbackClientRef()
		if response := world.triage(credential, path, key, write); response.Status != http.StatusCreated || !response.fields(t)["final"].(bool) {
			t.Fatalf("close returned %d", response.Status)
		}
		for _, key := range []string{key, server.RequireParseId(key).String()} {
			if response := world.triage(credential, path, key, write); response.Status != http.StatusOK || !response.entry(t).Replayed {
				t.Fatalf("status retry did not replay under %s", key)
			}
		}
		write.To, write.Reason = "received", ""
		if response := world.triage(credential, path, testFeedbackClientRef(), write); response.Status != http.StatusConflict {
			t.Fatalf("stale write returned %d", response.Status)
		}
		if response := world.postMessage(sender, entry, testFeedbackBody(testFeedbackClientRef(), entry, "More details", "")); response.Status != http.StatusCreated {
			t.Fatalf("follow-up returned %d", response.Status)
		}
		if testFeedbackColumn(t, world.ctx, entry, "close_reason") != "answered" {
			t.Fatal("follow-up lost the closed reason")
		}
		if response := world.triage(credential, "entries?product=urnetwork&status=closed", "", nil); response.Status != http.StatusOK ||
			!bytes.Contains(response.Body, []byte(entry)) || bytes.Contains(response.Body, []byte("A question")) {
			t.Fatal("status filter did not return just the summary")
		}
		world.clock.Advance(world.settings.BodyRetentionAfterFinal + time.Hour)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		view := world.triage(credential, "entries/"+entry, "", nil)
		if view.Status != http.StatusOK || bytes.Contains(view.Body, []byte("Test operator")) || bytes.Contains(view.Body, []byte("Answered.")) {
			t.Fatal("the attribution survived body retention")
		}
	})
}

// A failure that comes back in the release that fixed it, or a later one, waits for a developer, and reopens nothing by
// itself. The hosted cases' stand-in answers the same.
func TestTriageQueuesAFailureThatCameBackAfterItsFix(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		parity := newTestSupportParity(t)
		sender := parity.world.device(server.NewId(), server.NewId())
		report := func(version string) *testFeedbackResponse {
			body := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
			body.Client.Version = version
			data, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			return parity.call("a report from "+version, sender, http.MethodPost, "/v1/entries", map[string]string{
				"Idempotency-Key": body.ClientRef, "Content-Type": "application/json",
				feedbackHeaderTier: string(sidecar.SupportTierAuto), feedbackHeaderApproved: sidecar.SupportApprovedNone,
			}, data)
		}
		entry := report("v1.4.2").entry(t).Id
		expect := func(when string, regressed bool) {
			t.Helper()
			queued, err := parity.worldDesk.Regressed(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			shown, err := parity.worldDesk.Show(t.Context(), entry)
			if err != nil {
				t.Fatal(err)
			}
			if shown.Regressed != regressed || (len(queued) == 1 && queued[0].Id == entry && queued[0].Regressed) != regressed || (!regressed && len(queued) != 0) {
				t.Errorf("%s: %d items wait and the item says %v, want %v", when, len(queued), shown.Regressed, regressed)
			}
			parity.work(when+", the queue", func(desk *sidecartest.SupportDesk) (any, error) { return desk.Regressed(t.Context()) })
			parity.work(when+", the item", func(desk *sidecartest.SupportDesk) (any, error) {
				item, err := desk.Show(t.Context(), entry)
				if err != nil {
					return nil, err
				}
				return item.Regressed, nil
			})
		}
		status := func(to string, fixedIn string) {
			t.Helper()
			for _, desk := range []*sidecartest.SupportDesk{parity.worldDesk, parity.fakeDesk} {
				var err error
				if to == FeedbackStatusFixed {
					_, err = desk.MarkFixed(t.Context(), entry, fixedIn, "Fixed.")
				} else {
					_, err = desk.SetStatus(t.Context(), entry, to, "It came back.")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
		}

		status(FeedbackStatusFixed, "next")
		report("v1.4.2")
		expect("fixed in no release yet", false)
		status(FeedbackStatusFixed, "1.5")
		report("v1.4.9")
		expect("from a release before the fix", false)

		again := report("v1.5.0+0a1b")
		expect("from the release that fixed it", true)
		if answer := again.entry(t); answer.Status != FeedbackStatusFixed || again.fields(t)["final"] != true || answer.Seq != 3 {
			t.Errorf("the repeat moved the item: %s", again.Body)
		}
		// another device, still on the old release, takes nothing back
		report("v1.4.2")
		expect("then from an older release", true)

		status(FeedbackStatusInProgress, "")
		expect("reopened", false)
		status(FeedbackStatusFixed, "1.9")
		expect("fixed again", false)
		// 1.10 is past 1.9, though its text sorts before
		report("v1.10")
		expect("from a release past the second fix", true)
		// a deleted item takes no write, so none waits in the queue
		parity.call("the deletion", sender, http.MethodDelete, "/v1/entries/"+entry, nil, nil)
		if queued, err := parity.worldDesk.Regressed(t.Context()); err != nil || len(queued) != 0 {
			t.Errorf("a deleted item still waits: %d, %v", len(queued), err)
		}
		parity.work("deleted, the queue", func(desk *sidecartest.SupportDesk) (any, error) { return desk.Regressed(t.Context()) })
		if refused := parity.world.triage(parity.world.triageCredential, "entries?regressed=maybe", "", nil); refused.Status != http.StatusBadRequest {
			t.Errorf("an unknown filter answered %d", refused.Status)
		}
	})
}

// One event reaches the device through the normal stream. A triage-only author never goes with it.
func TestTriageNoteBecomesANoteEvent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		credential := world.triageCredential
		sender := world.device(server.NewId(), server.NewId())
		body := testFeedbackBody(testFeedbackClientRef(), "", "Hello", "")
		data := []byte("small attachment")
		testFeedbackDeclareFile(body, "sample.txt", data)
		entry := world.postMessage(sender, "", body).entry(t).Id
		if response := world.postAttachment(sender, entry, body.ClientRef, 1, "text/plain; charset=utf-8", data); response.Status != http.StatusCreated {
			t.Fatalf("attachment returned %d", response.Status)
		}
		world.hints()
		key := testFeedbackClientRef()
		path := "entries/" + entry
		write := &TriageWrite{Author: "Synthetic Operator", ExpectedSeq: 2, Note: "Reply text"}
		if response := world.triage(credential, path+"/notes", key, write); response.Status != http.StatusCreated || response.entry(t).Seq != 3 {
			t.Fatalf("note returned %d", response.Status)
		}
		if response := world.triage(credential, path+"/notes", key, write); response.Status != http.StatusOK || !response.entry(t).Replayed {
			t.Fatal("reply duplicate was not recognized")
		}
		write.Note = "Changed"
		if response := world.triage(credential, path+"/notes", key, write); response.Status != http.StatusConflict {
			t.Fatal("a write id accepted other content")
		}
		hints := world.hints()
		if len(hints) != 1 || testFeedbackHintOf(t, hints[0].Hint).Seq != 3 {
			t.Fatal("note missing or replayed push")
		}
		events, response := world.events(sender, "member", "", "note,body")
		if len(events) != 3 || events[2].Event.Note != "Reply text" || events[2].Event.By != feedbackBySupport ||
			bytes.Contains(response.Body, []byte(write.Author)) || bytes.Contains(response.Body, []byte(key)) {
			t.Fatal("customer event missing, repeated or included operator details")
		}
		view := world.triage(credential, path, "", nil)
		if view.Status != http.StatusOK || !bytes.Contains(view.Body, []byte(write.Author)) ||
			!bytes.Contains(view.Body, []byte(body.Files[0].Sha256)) || bytes.Contains(view.Body, []byte("blob_key")) {
			t.Fatal("triage view missed author or manifest or exposed storage key")
		}
		if response := world.call(sender, http.MethodDelete, "/v1/"+path, nil, nil); response.Status != http.StatusOK {
			t.Fatalf("delete returned %d", response.Status)
		}
		view = world.triage(credential, path, "", nil)
		if view.Status != http.StatusOK || bytes.Contains(view.Body, []byte(write.Author)) || bytes.Contains(view.Body, []byte("Reply text")) {
			t.Fatal("deleted note or author retained")
		}
		if response := world.triage(credential, path+"/notes", key, write); response.Status != http.StatusNotFound {
			t.Fatal("a late retry restored deleted content")
		}
	})
}

// The sender limit applies to new messages, follow-ups, files and reports, preserving earlier receipts.
func TestPauseRefusesTheSender(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		credential := world.triageCredential
		networkId := server.NewId()
		server.Tx(world.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(world.ctx, `
				INSERT INTO network (network_id,network_name,admin_user_id) VALUES ($1,$2,$3)
			`, networkId, "support-"+networkId.String(), server.NewId()))
		})
		sender := world.device(networkId, server.NewId())
		body := testFeedbackBody(testFeedbackClientRef(), "", "Agent submission", "assistant")
		data := []byte("test bundle")
		testFeedbackDeclareBundle(body, data)
		entry := world.postMessage(sender, "", body).entry(t).Id
		pause := &TriagePause{Network: networkId.String(), Agent: "assistant", Author: "Operator"}
		for range 2 {
			if response := world.triage(credential, "pause", "", pause); response.Status != http.StatusOK {
				t.Fatalf("pause returned %d", response.Status)
			}
		}
		refused := func(response *testFeedbackResponse) {
			t.Helper()
			if response.Status != http.StatusForbidden || response.fields(t)["error"] != "support_paused" {
				t.Fatalf("paused sender got %d", response.Status)
			}
		}
		refused(world.postMessage(sender, "", testFeedbackBody(testFeedbackClientRef(), "", "Later", pause.Agent)))
		refused(world.postMessage(sender, entry, testFeedbackBody(testFeedbackClientRef(), entry, "Follow-up", pause.Agent)))
		refused(world.postAttachment(sender, entry, body.ClientRef, 0, feedbackBundleContentType, data))
		if response := world.postMessage(sender, "", body); response.Status != http.StatusOK || !response.entry(t).Replayed {
			t.Fatal("a pause hid a committed receipt")
		}
		if response := world.postMessage(sender, "", testFeedbackBody(testFeedbackClientRef(), "", "Person", "")); response.Status != http.StatusCreated {
			t.Fatal("agent pause blocked the person")
		}
		pause.Agent = "a_" + testFeedbackClientRef()
		if response := world.triage(credential, "pause", "", pause); response.Status != http.StatusOK {
			t.Fatal("automatic sender pause failed")
		}
		report := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		report.Sender = &sidecar.SupportBodySender{Agent: pause.Agent}
		refused(world.postReport(sender, report.ClientRef, report))
		otherReport := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		otherReport.Sender = &sidecar.SupportBodySender{Agent: "a_" + testFeedbackClientRef()}
		if response := world.postReport(sender, otherReport.ClientRef, otherReport); response.Status != http.StatusCreated {
			t.Fatal("automatic sender pause blocked another sender")
		}
		pause.Agent = ""
		if response := world.triage(credential, "pause", "", pause); response.Status != http.StatusOK {
			t.Fatal("network pause failed")
		}
		refused(world.postMessage(sender, "", testFeedbackBody(testFeedbackClientRef(), "", "Person", "")))
		ref := testFeedbackClientRef()
		refused(world.postReport(sender, ref, testFeedbackReport(ref, "support", "post_failed")))
		other := world.device(server.NewId(), server.NewId())
		if response := world.postMessage(other, "", testFeedbackBody(testFeedbackClientRef(), "", "Other", "assistant")); response.Status != http.StatusCreated {
			t.Fatal("unrelated network was paused")
		}
		server.Tx(world.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(world.ctx, "DELETE FROM network WHERE network_id=$1", networkId))
			var count int
			server.Raise(tx.QueryRow(world.ctx, "SELECT count(*) FROM feedback_pause WHERE network_id=$1", networkId).Scan(&count))
			if count != 0 {
				t.Errorf("%d pauses survived the network", count)
			}
		})
	})
}
