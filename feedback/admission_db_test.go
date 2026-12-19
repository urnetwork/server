//go:build sidecar_pending

// Simultaneous submissions by one device must agree on replay and the remaining allowance.
package feedback

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// Start the requests together and collect both before checking their responses.
func testFeedbackConcurrentPosts(t testing.TB, world *testFeedbackWorld, device *testFeedbackSender, tier sidecar.SupportTier, refs [2]string) map[int]int {
	t.Helper()
	requests := make([]*http.Request, 0, len(refs))
	for _, ref := range refs {
		var body any
		if tier == sidecar.SupportTierAuto {
			body = testFeedbackReport(ref, "support_log", "events_dropped")
		} else {
			body = testFeedbackBody(ref, "", "Synthetic race.", "")
		}
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequestWithContext(world.ctx, http.MethodPost, "/v1/entries", bytes.NewReader(data))
		request.Header.Set("Authorization", "Bearer "+device.Token)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Idempotency-Key", ref)
		request.Header.Set(feedbackHeaderTier, string(tier))
		request.Header.Set(feedbackHeaderApproved, sidecar.SupportApprovedNone)
		requests = append(requests, request)
	}
	start := make(chan struct{})
	results := make(chan int, len(requests))
	for _, request := range requests {
		go func() {
			<-start
			recorder := httptest.NewRecorder()
			world.service.Handler().ServeHTTP(recorder, request)
			results <- recorder.Code
		}()
	}
	close(start)
	counts := map[int]int{}
	for range requests {
		counts[<-results]++
	}
	return counts
}

// A retry consumes no additional allowance. Two fresh submissions compete for one remaining place.
func TestFeedbackConcurrentRetryAndAdmission(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultFeedbackSettings()
		settings.PersonHourMaxCount = 1
		world := newTestFeedbackWorld(t, settings, true)
		device := world.device(server.NewId(), server.NewId())
		ref := testFeedbackClientRef()
		retry := testFeedbackConcurrentPosts(t, world, device, sidecar.SupportTierHuman, [2]string{ref, ref})
		if retry[http.StatusCreated] != 1 || retry[http.StatusOK] != 1 {
			t.Fatalf("concurrent retry answered %v", retry)
		}
		other := world.device(server.NewId(), server.NewId())
		fresh := testFeedbackConcurrentPosts(t, world, other, sidecar.SupportTierHuman, [2]string{testFeedbackClientRef(), testFeedbackClientRef()})
		if fresh[http.StatusCreated] != 1 || fresh[http.StatusTooManyRequests] != 1 {
			t.Fatalf("concurrent posts answered %v", fresh)
		}
	})
}

// Concurrent retries of both the first and a subsequent report count each submission just once.
func TestFeedbackConcurrentReportRetry(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		caller := &FeedbackCaller{SidecarId: device.SidecarId}
		first := testFeedbackClientRef()
		initial := testFeedbackConcurrentPosts(t, world, device, sidecar.SupportTierAuto, [2]string{first, first})
		if initial[http.StatusCreated] != 1 || initial[http.StatusOK] != 1 {
			t.Fatalf("concurrent first report answered %v", initial)
		}
		second := testFeedbackClientRef()
		coalesced := testFeedbackConcurrentPosts(t, world, device, sidecar.SupportTierAuto, [2]string{second, second})
		if coalesced[http.StatusOK] != 2 {
			t.Fatalf("concurrent repeat answered %v", coalesced)
		}
		created, err := world.service.store.LookupClientRef(world.ctx, caller, first)
		if err != nil || len(created) != 1 {
			t.Fatal("first report did not keep exactly one item")
		}
		replay, err := world.service.store.LookupClientRef(world.ctx, caller, second)
		if err != nil || len(replay) != 1 || replay[0].Id != created[0].Id || replay[0].Seq != created[0].Seq {
			t.Fatal("coalesced report changed the item or sequence")
		}
		if count := testFeedbackColumn(t, world.ctx, created[0].Id, "occurrence_count"); count != "2" {
			t.Fatalf("concurrent retries counted %s occurrences", count)
		}
	})
}

// A retry cannot redirect its original reply to a different entry. Deletion never takes a new follow-up.
func TestFeedbackFollowupReplayAndDeletion(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		entry := world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "One.", "")).entry(t).Id
		other := world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "Two.", "")).entry(t).Id
		ref := testFeedbackClientRef()
		if post := world.postMessage(device, entry, testFeedbackBody(ref, entry, "First reply.", "")); post.Status != http.StatusCreated {
			t.Fatalf("follow-up answered %d", post.Status)
		}
		if post := world.postMessage(device, other, testFeedbackBody(ref, other, "Wrong entry.", "")); post.Status != http.StatusNotFound {
			t.Fatalf("redirected retry answered %d", post.Status)
		}
		if answer := world.call(device, http.MethodDelete, "/v1/entries/"+entry, nil, nil); answer.Status != http.StatusOK {
			t.Fatalf("delete answered %d", answer.Status)
		}
		if post := world.postMessage(device, entry, testFeedbackBody(testFeedbackClientRef(), entry, "Late reply.", "")); post.Status != http.StatusNotFound {
			t.Fatalf("late follow-up answered %d", post.Status)
		}
	})
}

// The retry key for a coalesced report has the same seven-day lifetime as the original report's key.
func TestFeedbackCoalescedReferenceExpires(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		device := world.device(server.NewId(), server.NewId())
		first := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		second := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		created := world.postReport(device, first.ClientRef, first)
		coalesced := world.postReport(device, second.ClientRef, second)
		if created.Status != http.StatusCreated || coalesced.Status != http.StatusOK || coalesced.entry(t).Id != created.entry(t).Id {
			t.Fatal("reports did not coalesce")
		}
		caller := &FeedbackCaller{SidecarId: device.SidecarId}
		if found, err := world.service.store.LookupClientRef(world.ctx, caller, second.ClientRef); err != nil || len(found) != 1 {
			t.Fatal("coalesced reference unavailable")
		}
		world.clock.Advance(world.settings.ClientRefRetention + world.settings.SweepInterval)
		if _, err := world.service.Sweep(world.ctx); err != nil {
			t.Fatal(err)
		}
		for _, ref := range []string{first.ClientRef, second.ClientRef} {
			if found, err := world.service.store.LookupClientRef(world.ctx, caller, ref); err != nil || len(found) != 0 {
				t.Fatal("expired retry reference remained")
			}
		}
	})
}
