//go:build sidecar_pending

package feedback

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// Look inside messages and attachment receipts as well as the lookup columns.
// Upload a file near the end of its message's window. It survives as a file,
// without retaining the client_ref until its own upload anniversary.
func TestFeedbackEmbeddedReferencesExpire(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		data := []byte("synthetic bundle")
		body := testFeedbackBody(testFeedbackClientRef(), "", "First message.", "")
		testFeedbackDeclareBundle(body, data)
		entry := world.postMessage(device, "", body).entry(t).Id
		if response := world.postAttachment(device, entry, body.ClientRef, 0, feedbackBundleContentType, data); response.Status != http.StatusCreated {
			t.Fatalf("bundle upload answered %d", response.Status)
		}
		file := []byte("file content")
		reply := testFeedbackBody(testFeedbackClientRef(), entry, "Details.", "")
		testFeedbackDeclareFile(reply, "report.txt", file)
		testFeedbackDeclareBundle(reply, data)
		if response := world.postMessage(device, entry, reply); response.Status != http.StatusCreated {
			t.Fatalf("reply answered %d", response.Status)
		}
		world.clock.Advance(6 * 24 * time.Hour)
		if response := world.postAttachment(device, entry, reply.ClientRef, 1, "text/plain; charset=utf-8", file); response.Status != http.StatusCreated {
			t.Fatalf("file upload answered %d", response.Status)
		}
		world.clock.Advance(2 * 24 * time.Hour)
		sweep, err := world.service.Sweep(world.ctx)
		if err != nil || sweep.BundleCount != 1 || sweep.ClientRefCount < 4 || sweep.BodyCount != 0 {
			t.Fatalf("first retention pass returned %+v, %v", sweep, err)
		}
		testFeedbackCleanupState(t, world, 1, 0)
		var first, followup []byte
		var attachment string
		var refs, count int
		server.Db(world.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(world.ctx, `
				SELECT body FROM feedback_entry WHERE entry_id=$1 AND client_ref IS NULL
			`, entry).Scan(&first))
			server.Raise(conn.QueryRow(world.ctx, `
				SELECT body FROM feedback_event WHERE entry_id=$1 AND event_type=$2
			`, entry, FeedbackEventFollowup).Scan(&followup))
			server.Raise(conn.QueryRow(world.ctx, `
				SELECT count(client_ref) FROM feedback_event WHERE entry_id=$1
			`, entry).Scan(&refs))
			server.Raise(conn.QueryRow(world.ctx, `
				SELECT count(*),min(attachment_key) FROM feedback_attachment WHERE entry_id=$1
			`, entry).Scan(&count, &attachment))
		})
		if count != 1 || attachment != "file-4" || refs != 0 {
			t.Fatalf("retained %d attachments with key %q and %d event references", count, attachment, refs)
		}
		if !bytes.Contains(first, []byte(body.Text)) || !bytes.Contains(followup, []byte(reply.Text)) || !bytes.Contains(followup, []byte(reply.Files[0].Sha256)) {
			t.Fatal("a retained message lost its text or file manifest")
		}
		view := world.triage(world.triageCredential, "entries/"+entry, "", nil)
		if view.Status != http.StatusOK || !bytes.Contains(view.Body, []byte(reply.Text)) {
			t.Fatal("retained conversation was unreadable")
		}
		for _, value := range [][]byte{first, followup, view.Body} {
			for _, expired := range []string{body.ClientRef, reply.ClientRef, body.Bundle.Sha256} {
				if bytes.Contains(value, []byte(expired)) {
					t.Fatal("embedded replay key or bundle hash retained")
				}
			}
		}
		if response := world.postAttachment(device, entry, reply.ClientRef, 1, "text/plain; charset=utf-8", file); response.Status == http.StatusOK || response.Status == http.StatusCreated {
			t.Fatal("a file replay used an expired key")
		}
		sweep, err = world.service.Sweep(world.ctx)
		if err != nil || sweep.BundleCount+sweep.ClientRefCount+sweep.BodyCount != 0 {
			t.Fatalf("repeated pass returned %+v, %v", sweep, err)
		}
		testFeedbackCleanupState(t, world, 1, 0)
	})
}

// Match the wire decoder's handling of case variants and escaped field names.
func TestFeedbackRetentionRecognizesWireFieldNames(t *testing.T) {
	body := []byte(`{"CLiEnT_REF":"first","client_\u0072ef":"last","Bundle":{},"text":"hello"}`)
	if string(feedbackRetainedBody(body)) != `{"text":"hello"}` || feedbackRetainedBody(nil) != nil {
		t.Fatal("retention left a short-lived field or changed a removed body")
	}
}
