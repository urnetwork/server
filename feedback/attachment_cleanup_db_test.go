//go:build sidecar_pending

// Retention and deletion against the private stack with an in-memory bucket and a clock the test controls.
package feedback

import (
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/urnetwork/server"
)

// Count the keys awaiting adoption or removal, independently of the stored bytes.
func testFeedbackPendingRemovals(t testing.TB, world *testFeedbackWorld) int {
	t.Helper()
	count := 0
	server.Db(world.ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(world.ctx, "SELECT count(*) FROM feedback_blob_cleanup").Scan(&count))
	})
	return count
}

// Distinguish revoked access, physical deletion and the cleanup receipt.
func testFeedbackCleanupState(t testing.TB, world *testFeedbackWorld, objects, pending int) {
	t.Helper()
	if got := world.blobs.count(); got != objects {
		t.Fatalf("%d stored objects, expected %d", got, objects)
	}
	if got := testFeedbackPendingRemovals(t, world); got != pending {
		t.Fatalf("%d pending removals, expected %d", got, pending)
	}
}

// Successful adoption survives the upload deadline. Removal survives an unavailable bucket and completes once.
func TestFeedbackAttachmentCleanupRecovers(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		ref := testFeedbackClientRef()
		data := []byte("synthetic report")
		body := testFeedbackBody(ref, "", "Please investigate.", "")
		testFeedbackDeclareBundle(body, data)
		entry := world.postMessage(device, "", body).entry(t).Id
		if answer := world.postAttachment(device, entry, ref, 0, feedbackBundleContentType, data); answer.Status != http.StatusCreated {
			t.Fatalf("upload answered %d", answer.Status)
		}
		world.clock.Advance(world.settings.RequestTimeout)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		testFeedbackCleanupState(t, world, 1, 0)

		world.blobs.refuseRemovals(true)
		if answer := world.call(device, http.MethodDelete, "/v1/entries/"+entry, nil, nil); answer.Status != http.StatusOK {
			t.Fatalf("delete answered %d", answer.Status)
		}
		if testFeedbackColumn(t, world.ctx, entry, "body") != "" {
			t.Fatal("bucket outage prevented access revocation")
		}
		testFeedbackCleanupState(t, world, 1, 1)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		testFeedbackCleanupState(t, world, 1, 1)
		world.blobs.refuseRemovals(false)
		world.clock.Advance(world.settings.SweepInterval)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		testFeedbackCleanupState(t, world, 0, 0)
	})
}

// Delete between bucket write and event commit. A late completion cannot reattach the bytes.
func TestFeedbackAttachmentInterruptedByDelete(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		ref := testFeedbackClientRef()
		data := []byte("synthetic report")
		body := testFeedbackBody(ref, "", "Forget the attachment.", "")
		testFeedbackDeclareBundle(body, data)
		entry := world.postMessage(device, "", body).entry(t).Id
		entryId, err := strconv.ParseInt(entry, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		key := "feedback/interrupted"
		if err := world.service.store.reserveUpload(world.ctx, key, world.clock.Now().Add(world.settings.RequestTimeout)); err != nil {
			t.Fatal(err)
		}
		if err := world.blobs.Put(world.ctx, key, data, feedbackBundleContentType); err != nil {
			t.Fatal(err)
		}
		if answer := world.call(device, http.MethodDelete, "/v1/entries/"+entry, nil, nil); answer.Status != http.StatusOK {
			t.Fatalf("delete answered %d", answer.Status)
		}
		post := &feedbackAttachmentPost{
			Caller:  &FeedbackCaller{NetworkId: device.NetworkId, SidecarId: device.SidecarId, MemberId: device.MemberId},
			EntryId: entryId, Key: ref + "-0", ClientRef: ref, ContentType: feedbackBundleContentType, ByteCount: int64(len(data)),
		}
		if _, _, err := world.service.store.AddAttachment(world.ctx, world.service.limits, post, feedbackAttachmentBundle, key, world.clock.Now()); !errors.Is(err, errFeedbackNotFound) {
			t.Fatalf("late attachment returned %v", err)
		}
		testFeedbackCleanupState(t, world, 1, 1)
		world.clock.Advance(world.settings.RequestTimeout)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		testFeedbackCleanupState(t, world, 0, 0)
	})
}

// A sweep that claims an expired reservation fences the event writer even when the bucket is still unreachable.
func TestFeedbackExpiredUploadCannotCommit(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		key := "feedback/expired"
		if err := world.service.store.reserveUpload(world.ctx, key, world.clock.Now().Add(world.settings.RequestTimeout)); err != nil {
			t.Fatal(err)
		}
		if err := world.blobs.Put(world.ctx, key, []byte("incomplete"), feedbackBundleContentType); err != nil {
			t.Fatal(err)
		}
		world.blobs.refuseRemovals(true)
		world.clock.Advance(world.settings.RequestTimeout)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		adopted := false
		if err := feedbackTx(world.ctx, func(tx server.PgTx) {
			adopted = feedbackAdoptUploadInTx(world.ctx, tx, key)
		}); err != nil {
			t.Fatal(err)
		}
		if adopted {
			t.Fatal("expired upload was linked")
		}
		testFeedbackCleanupState(t, world, 1, 1)
		world.blobs.refuseRemovals(false)
		world.clock.Advance(world.settings.SweepInterval)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		testFeedbackCleanupState(t, world, 0, 0)
	})
}
