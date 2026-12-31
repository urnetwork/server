//go:build sidecar_pending

package feedback

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
)

// The service against MG-F1's tables in a fresh database (server.DefaultTestEnv), on the device's own wire types.

// Reads one of an item's columns as text, "" for null.
func testFeedbackColumn(t testing.TB, ctx context.Context, entry string, column string) string {
	t.Helper()
	var value *string
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT `+column+`::text FROM feedback_entry WHERE entry_id = $1`, entry).Scan(&value))
	})
	if value == nil {
		return ""
	}
	return *value
}

// Closes an item as triage would (SUP-M13-09 builds its routes): a status event at now that makes it final.
func testFeedbackClose(t testing.TB, ctx context.Context, entry string, now time.Time) {
	t.Helper()
	entryId, err := strconv.ParseInt(entry, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	err = feedbackTx(ctx, func(tx server.PgTx) {
		head, ok := feedbackEntryHeadOf(ctx, tx, entryId, true)
		if !ok {
			t.Fatalf("no entry %s", entry)
		}
		from := head.Status
		closeReason := "answered"
		feedbackAppend(ctx, tx, head, &feedbackEventRow{
			Type:        FeedbackEventStatus,
			Status:      FeedbackStatusClosed,
			FromStatus:  &from,
			CloseReason: &closeReason,
			Final:       true,
			By:          feedbackBySupport,
			Time:        now,
		})
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestFeedbackEntryIdempotentByClientRef(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)

		clientRef := testFeedbackClientRef()
		body := testFeedbackBody(clientRef, "", "The panel stops at the last step.", "")
		first := world.postMessage(device, "", body)
		if first.Status != http.StatusCreated {
			t.Fatalf("a new message answered %d: %s", first.Status, first.Body)
		}
		answer := first.entry(t)
		if !feedbackEntryPattern.MatchString(answer.Id) || answer.Seq != 1 || answer.Status != FeedbackStatusReceived || answer.Replayed {
			t.Fatalf("a new message answered %+v", answer)
		}
		if id, _ := strconv.ParseInt(answer.Id, 10, 64); id < 100001 {
			t.Fatalf("entry %s is below FB's first id", answer.Id)
		}

		// the same client_ref answers the same item, replayed, and files nothing more
		again := world.postMessage(device, "", body)
		if again.Status != http.StatusOK || again.entry(t).Id != answer.Id || !again.entry(t).Replayed {
			t.Fatalf("a replay answered %d: %s", again.Status, again.Body)
		}
		// and so does the same client_ref with dashes
		dashed := server.RequireParseId(clientRef).String()
		again = world.postMessage(device, "", testFeedbackBody(dashed, "", "The panel stops at the last step.", ""))
		if again.Status != http.StatusOK || again.entry(t).Id != answer.Id || !again.entry(t).Replayed {
			t.Fatalf("a replay with dashes answered %d: %s", again.Status, again.Body)
		}
		var count int
		server.Db(world.ctx, func(conn server.PgConn) {
			server.Raise(conn.QueryRow(world.ctx, `SELECT count(*) FROM feedback_entry WHERE network_id = $1`, networkId).Scan(&count))
		})
		if count != 1 {
			t.Fatalf("a replay filed %d items", count)
		}
		if lookup := world.call(device, http.MethodGet, "/v1/entries?client_ref="+dashed, nil, nil); lookup.Status != http.StatusOK ||
			!strings.Contains(string(lookup.Body), `"id":"`+answer.Id+`"`) {
			t.Fatalf("the lookup with dashes answered %d: %s", lookup.Status, lookup.Body)
		}

		// the lookup finds the sender's own post alone
		lookup := world.call(device, http.MethodGet, "/v1/entries?client_ref="+clientRef, nil, nil)
		if lookup.Status != http.StatusOK || !strings.Contains(string(lookup.Body), `"id":"`+answer.Id+`"`) {
			t.Fatalf("the lookup answered %d: %s", lookup.Status, lookup.Body)
		}
		other := world.device(networkId, memberId)
		if missing := world.call(other, http.MethodGet, "/v1/entries?client_ref="+clientRef, nil, nil); missing.Status != http.StatusNotFound {
			t.Fatalf("another sender's lookup answered %d", missing.Status)
		}

		// a new client_ref is a new item
		next := world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "A second matter.", ""))
		if next.Status != http.StatusCreated || next.entry(t).Id == answer.Id {
			t.Fatalf("a new client_ref answered %d: %s", next.Status, next.Body)
		}

		// a body naming another client_ref than its key is refused
		mismatched := testFeedbackBody(testFeedbackClientRef(), "", "Mismatched.", "")
		data, _ := json.Marshal(mismatched)
		refused := world.call(device, http.MethodPost, "/v1/entries", map[string]string{
			"Idempotency-Key": testFeedbackClientRef(), feedbackHeaderTier: "human", feedbackHeaderApproved: "none",
		}, data)
		if refused.Status != http.StatusUnprocessableEntity || refused.fields(t)["field"] != "client_ref" {
			t.Fatalf("a mismatched client_ref answered %d: %s", refused.Status, refused.Body)
		}
		// no token, no service
		if unauthorized := world.postMessage(nil, "", testFeedbackBody(testFeedbackClientRef(), "", "x", "")); unauthorized.Status != http.StatusUnauthorized {
			t.Fatalf("a post without a token answered %d", unauthorized.Status)
		}
	})
}

func TestFeedbackFollowupAppends(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		phone, laptop := world.device(networkId, memberId), world.device(networkId, memberId)
		tagged := world.tagged(networkId, memberId)

		posted := world.postMessage(phone, "", testFeedbackBody(testFeedbackClientRef(), "", "The first message.", ""))
		entry := posted.entry(t).Id

		// another device of the member continues the item: a followup event, the status unchanged
		followupBody := testFeedbackBody(testFeedbackClientRef(), entry, "More detail from the laptop.", "")
		followup := world.postMessage(laptop, entry, followupBody)
		if followup.Status != http.StatusCreated || followup.entry(t).Seq != 2 || followup.entry(t).Status != FeedbackStatusReceived {
			t.Fatalf("a follow-up answered %d: %s", followup.Status, followup.Body)
		}
		if replay := world.postMessage(laptop, entry, followupBody); replay.Status != http.StatusOK || replay.entry(t).Seq != 2 || !replay.entry(t).Replayed {
			t.Fatalf("a follow-up's replay answered %d: %s", replay.Status, replay.Body)
		}
		// a tagged sidecar continues its own items alone
		if refused := world.postMessage(tagged, entry, testFeedbackBody(testFeedbackClientRef(), entry, "Not mine.", "tagged-agent")); refused.Status != http.StatusNotFound {
			t.Fatalf("a tagged sidecar's follow-up on the person's item answered %d", refused.Status)
		}
		// a body naming another entry is refused
		if refused := world.postMessage(laptop, entry, testFeedbackBody(testFeedbackClientRef(), "100000999", "Elsewhere.", "")); refused.Status != http.StatusUnprocessableEntity {
			t.Fatalf("a follow-up naming another entry answered %d", refused.Status)
		}

		// a final item takes a follow-up too, its status kept
		testFeedbackClose(t, world.ctx, entry, world.clock.Now())
		late := world.postMessage(phone, entry, testFeedbackBody(testFeedbackClientRef(), entry, "It is back.", ""))
		if late.Status != http.StatusCreated || late.entry(t).Seq != 4 || late.entry(t).Status != FeedbackStatusClosed {
			t.Fatalf("a follow-up on a closed item answered %d: %s", late.Status, late.Body)
		}
		events, _ := world.events(phone, "member", "", "body")
		types := []string{}
		for _, event := range events {
			types = append(types, event.Event.Type)
		}
		if !slices.Equal(types, []string{FeedbackEventSubmitted, FeedbackEventFollowup, FeedbackEventStatus, FeedbackEventFollowup}) {
			t.Fatalf("the item's events are %v", types)
		}
		if events[1].Event.Body != "More detail from the laptop." || events[1].Event.Seq != 2 {
			t.Fatalf("the follow-up reads %+v", events[1].Event)
		}
	})
}

// Closed reports coalesce by network and fingerprint. A repeated client reference consumes no occurrence.
func TestFeedbackAutoTierClosedSchemaAndDedupe(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)

		// a field the schema does not name is refused, so the tier carries no text
		withText := map[string]any{}
		data, _ := json.Marshal(testFeedbackReport("", "support_log", "events_dropped"))
		json.Unmarshal(data, &withText)
		clientRef := testFeedbackClientRef()
		withText["client_ref"] = clientRef
		withText["text"] = "free text never rides the auto tier"
		refused := world.postReport(device, clientRef, withText)
		if refused.Status != http.StatusUnprocessableEntity || refused.fields(t)["error"] != "field_not_allowed" || refused.fields(t)["field"] != "text" {
			t.Fatalf("a report with text answered %d: %s", refused.Status, refused.Body)
		}
		badSeverity := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		badSeverity.Report.Severity = "catastrophic"
		if refused := world.postReport(device, badSeverity.ClientRef, badSeverity); refused.Status != http.StatusUnprocessableEntity || refused.fields(t)["field"] != "report.severity" {
			t.Fatalf("an unknown severity answered %d: %s", refused.Status, refused.Body)
		}

		first := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		created := world.postReport(device, first.ClientRef, first)
		if created.Status != http.StatusCreated {
			t.Fatalf("a report answered %d: %s", created.Status, created.Body)
		}
		entry := created.entry(t).Id
		// the same fingerprint from the network coalesces into the item
		second := testFeedbackReport(testFeedbackClientRef(), "support_log", "events_dropped")
		coalesced := world.postReport(device, second.ClientRef, second)
		if coalesced.Status != http.StatusOK || coalesced.entry(t).Id != entry || coalesced.fields(t)["coalesced"] != true {
			t.Fatalf("a repeat answered %d: %s", coalesced.Status, coalesced.Body)
		}
		// the person's devices read what the first said, once, and nothing where no body is asked for
		events, _ := world.events(device, "member", "", "note,body")
		if len(events) != 1 || events[0].Event.Report == nil || *events[0].Event.Report != *first.Report || events[0].Event.Body != "" {
			t.Fatalf("the report's event reads %+v", events)
		}
		if bare, _ := world.events(device, "member", "", ""); len(bare) != 1 || bare[0].Event.Report != nil {
			t.Fatalf("without a body the report's event reads %+v", bare)
		}
		// A retry of that same coalesced report must not count a third occurrence.
		retried := world.postReport(device, second.ClientRef, second)
		if retried.Status != http.StatusOK || retried.entry(t).Id != entry || !retried.entry(t).Replayed {
			t.Fatalf("coalesced retry answered %d", retried.Status)
		}
		if count := testFeedbackColumn(t, world.ctx, entry, "occurrence_count"); count != "2" {
			t.Fatalf("the item counts %s occurrences", count)
		}
		if fingerprint := testFeedbackColumn(t, world.ctx, entry, "fingerprint"); fingerprint != feedbackFingerprint(FeedbackProductUrnetwork, "support_log", "events_dropped") {
			t.Fatalf("the item's fingerprint is %q", fingerprint)
		}

		// the auto tier needs feedback:auto, and a tagged token has none
		tagged := world.tagged(networkId, memberId)
		other := testFeedbackReport(testFeedbackClientRef(), "support_log", "segment_unreadable")
		if refused := world.postReport(tagged, other.ClientRef, other); refused.Status != http.StatusForbidden {
			t.Fatalf("a report without feedback:auto answered %d", refused.Status)
		}
		// the indexer's report files in no member's thread, so no member's read sees it
		indexer := world.senderOf(FeedbackAudience, networkId, nil, true, sidecar.AclFeedbackScopeAuto)
		indexed := testFeedbackReport(testFeedbackClientRef(), "infer", "tee_refused")
		indexed.Sender = &sidecar.SupportBodySender{Agent: "indexer", Where: "enclave"}
		answered := world.postReport(indexer, indexed.ClientRef, indexed)
		if answered.Status != http.StatusCreated {
			t.Fatalf("the indexer's report answered %d: %s", answered.Status, answered.Body)
		}
		if member := testFeedbackColumn(t, world.ctx, answered.entry(t).Id, "member_id"); member != "" {
			t.Fatalf("the indexer's report is in %s's thread", member)
		}
		events, _ = world.events(device, "member", "", "")
		for _, event := range events {
			if event.Event.Entry == answered.entry(t).Id {
				t.Fatal("a member reads the indexer's report")
			}
		}
		// the indexer reads nothing
		if _, response := world.events(indexer, "mine", "", ""); response.Status != http.StatusUnauthorized && response.Status != http.StatusForbidden {
			t.Fatalf("the indexer's read answered %d", response.Status)
		}
	})
}

func TestFeedbackEventsScopeMemberAndMine(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)
		tagged := world.tagged(networkId, memberId)
		stranger := world.device(networkId, server.NewId())

		personal := world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "The person's own words.", "")).entry(t).Id
		taggedEntry := world.postMessage(tagged, "", testFeedbackBody(testFeedbackClientRef(), "", "The tagged agent's report.", "ci-agent")).entry(t).Id

		// a member's device reads the whole conversation, the tagged sidecar's item included
		events, response := world.events(device, "member", "", "note,body")
		if response.Status != http.StatusOK || len(events) != 2 {
			t.Fatalf("scope=member read %d events (%d)", len(events), response.Status)
		}
		if events[0].Event.Entry != personal || events[0].Event.Body != "The person's own words." || events[0].Event.By != feedbackByPerson {
			t.Fatalf("the first event reads %+v", events[0].Event)
		}
		if events[1].Event.Entry != taggedEntry || events[1].Event.Agent != "ci-agent" || events[1].Event.Tier != sidecar.SupportTierAgent {
			t.Fatalf("the second event reads %+v", events[1].Event)
		}
		// from the first's cursor, the second alone
		later, _ := world.events(device, "member", events[0].Cursor, "")
		if len(later) != 1 || later[0].Event.Entry != taggedEntry || later[0].Event.Body != "" {
			t.Fatalf("from the cursor the read holds %d events", len(later))
		}

		// a tagged sidecar reads its own items alone, and never the conversation
		mine, _ := world.events(tagged, "mine", "", "body")
		if len(mine) != 1 || mine[0].Event.Entry != taggedEntry || mine[0].Event.Body != "The tagged agent's report." {
			t.Fatalf("scope=mine read %d events", len(mine))
		}
		if _, refused := world.events(tagged, "member", "", ""); refused.Status != http.StatusForbidden {
			t.Fatalf("a tagged scope=member read answered %d", refused.Status)
		}
		if status := world.call(tagged, http.MethodGet, "/v1/entries/"+personal+"/status", nil, nil); status.Status != http.StatusNotFound {
			t.Fatalf("a tagged sidecar's status read of the person's item answered %d", status.Status)
		}

		// another member sees nothing of it, and 404 alike
		if none, _ := world.events(stranger, "member", "", ""); len(none) != 0 {
			t.Fatalf("another member read %d events", len(none))
		}
		if status := world.call(stranger, http.MethodGet, "/v1/entries/"+personal+"/status", nil, nil); status.Status != http.StatusNotFound {
			t.Fatalf("another member's status read answered %d", status.Status)
		}
		if _, bad := world.events(device, "everyone", "", ""); bad.Status != http.StatusBadRequest {
			t.Fatalf("an unknown scope answered %d", bad.Status)
		}
	})
}

func TestFeedbackStatusEtag(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)
		entry := world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "Status, please.", "")).entry(t).Id

		status := world.call(device, http.MethodGet, "/v1/entries/"+entry+"/status", nil, nil)
		if status.Status != http.StatusOK || status.Header.Get("ETag") != `"1"` || status.entry(t).Status != FeedbackStatusReceived {
			t.Fatalf("the status read answered %d %q: %s", status.Status, status.Header.Get("ETag"), status.Body)
		}
		if unchanged := world.call(device, http.MethodGet, "/v1/entries/"+entry+"/status", map[string]string{"If-None-Match": `"1"`}, nil); unchanged.Status != http.StatusNotModified {
			t.Fatalf("an unchanged status answered %d", unchanged.Status)
		}
		testFeedbackClose(t, world.ctx, entry, world.clock.Now())
		changed := world.call(device, http.MethodGet, "/v1/entries/"+entry+"/status", map[string]string{"If-None-Match": `"1"`}, nil)
		if changed.Status != http.StatusOK || changed.Header.Get("ETag") != `"2"` || changed.entry(t).Status != FeedbackStatusClosed || changed.fields(t)["final"] != true {
			t.Fatalf("a changed status answered %d %q: %s", changed.Status, changed.Header.Get("ETag"), changed.Body)
		}
		for _, missing := range []string{"100000999", "12345", "abc"} {
			if response := world.call(device, http.MethodGet, "/v1/entries/"+missing+"/status", nil, nil); response.Status != http.StatusNotFound {
				t.Fatalf("entry %q answered %d", missing, response.Status)
			}
		}
	})
}

func TestFeedbackAttachmentBounds(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultFeedbackSettings()
		settings.BundleMaxByteCount = 64
		world := newTestFeedbackWorld(t, settings, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)

		bundle := []byte("gzip bytes of the support log")
		file := []byte("compiler output\n")
		clientRef := testFeedbackClientRef()
		body := testFeedbackBody(clientRef, "", "With the logs and a file.", "")
		testFeedbackDeclareBundle(body, bundle)
		testFeedbackDeclareFile(body, "output.txt", file)
		entry := world.postMessage(device, "", body).entry(t).Id

		// exactly what the message declared, or nothing
		if mismatch := world.postAttachment(device, entry, clientRef, 0, feedbackBundleContentType, []byte("other bytes")); mismatch.Status != http.StatusUnprocessableEntity {
			t.Fatalf("a bundle unlike its declaration answered %d", mismatch.Status)
		}
		if wrongType := world.postAttachment(device, entry, clientRef, 1, "application/octet-stream", file); wrongType.Status != http.StatusUnsupportedMediaType {
			t.Fatalf("a file of another type answered %d", wrongType.Status)
		}
		if undeclared := world.postAttachment(device, entry, clientRef, 2, "text/plain; charset=utf-8", file); undeclared.Status != http.StatusUnprocessableEntity {
			t.Fatalf("an undeclared file answered %d", undeclared.Status)
		}
		attached := world.postAttachment(device, entry, clientRef, 0, feedbackBundleContentType, bundle)
		if attached.Status != http.StatusCreated || attached.entry(t).Seq != 2 {
			t.Fatalf("the bundle answered %d: %s", attached.Status, attached.Body)
		}
		if replay := world.postAttachment(device, entry, clientRef, 0, feedbackBundleContentType, bundle); replay.Status != http.StatusOK || !replay.entry(t).Replayed {
			t.Fatalf("the bundle's replay answered %d", replay.Status)
		}
		if filed := world.postAttachment(device, entry, clientRef, 1, "text/plain; charset=utf-8", file); filed.Status != http.StatusCreated {
			t.Fatalf("the file answered %d: %s", filed.Status, filed.Body)
		}
		if world.blobs.count() != 2 {
			t.Fatalf("%d attachments stored", world.blobs.count())
		}

		// past the bound, 413 before anything is read further
		large := bytes.Repeat([]byte("x"), 65)
		largeRef := testFeedbackClientRef()
		largeBody := testFeedbackBody(largeRef, "", "Too large.", "")
		largeBody.Bundle = nil
		largeEntry := world.postMessage(device, "", largeBody).entry(t).Id
		if tooLarge := world.postAttachment(device, largeEntry, largeRef, 0, feedbackBundleContentType, large); tooLarge.Status != http.StatusRequestEntityTooLarge {
			t.Fatalf("an oversized bundle answered %d", tooLarge.Status)
		}

		// one bundle a network every 5 minutes
		nextRef := testFeedbackClientRef()
		nextBody := testFeedbackBody(nextRef, "", "Another log.", "")
		testFeedbackDeclareBundle(nextBody, bundle)
		nextEntry := world.postMessage(device, "", nextBody).entry(t).Id
		limited := world.postAttachment(device, nextEntry, nextRef, 0, feedbackBundleContentType, bundle)
		if limited.Status != http.StatusTooManyRequests || limited.Header.Get("Retry-After") == "" {
			t.Fatalf("a second bundle within the interval answered %d", limited.Status)
		}
		world.clock.Advance(settings.BundleNetworkInterval)
		if later := world.postAttachment(device, nextEntry, nextRef, 0, feedbackBundleContentType, bundle); later.Status != http.StatusCreated {
			t.Fatalf("a bundle after the interval answered %d: %s", later.Status, later.Body)
		}

		// an agent's message without a person's approval sends no file
		agentBody := testFeedbackBody(testFeedbackClientRef(), "", "An agent with a file.", "helper")
		testFeedbackDeclareFile(agentBody, "notes.txt", file)
		if refused := world.postMessage(device, "", agentBody); refused.Status != http.StatusUnprocessableEntity || refused.fields(t)["error"] != "approval_required" {
			t.Fatalf("an agent tier file answered %d: %s", refused.Status, refused.Body)
		}

		// without a bucket every attachment fails closed, the message kept
		closed := newTestFeedbackWorld(t, nil, false)
		closedDevice := closed.device(networkId, memberId)
		closedRef := testFeedbackClientRef()
		closedBody := testFeedbackBody(closedRef, "", "No bucket.", "")
		testFeedbackDeclareBundle(closedBody, bundle)
		closedEntry := closed.postMessage(closedDevice, "", closedBody).entry(t).Id
		if unavailable := closed.postAttachment(closedDevice, closedEntry, closedRef, 0, feedbackBundleContentType, bundle); unavailable.Status != http.StatusServiceUnavailable {
			t.Fatalf("an attachment without a bucket answered %d", unavailable.Status)
		}
	})
}

func TestFeedbackDeleteKeepsIdAndStatus(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)
		tagged := world.tagged(networkId, memberId)

		bundle := []byte("the log")
		clientRef := testFeedbackClientRef()
		body := testFeedbackBody(clientRef, "", "Please forget this one.", "")
		testFeedbackDeclareBundle(body, bundle)
		entry := world.postMessage(device, "", body).entry(t).Id
		world.postAttachment(device, entry, clientRef, 0, feedbackBundleContentType, bundle)
		if world.blobs.count() != 1 {
			t.Fatal("the bundle was not stored")
		}

		if refused := world.call(tagged, http.MethodDelete, "/v1/entries/"+entry, nil, nil); refused.Status != http.StatusNotFound {
			t.Fatalf("a tagged sidecar's delete of the person's item answered %d", refused.Status)
		}
		deleted := world.call(device, http.MethodDelete, "/v1/entries/"+entry, nil, nil)
		if deleted.Status != http.StatusOK || deleted.entry(t).Id != entry || deleted.entry(t).Status != FeedbackStatusReceived {
			t.Fatalf("the delete answered %d: %s", deleted.Status, deleted.Body)
		}
		if testFeedbackColumn(t, world.ctx, entry, "body") != "" || testFeedbackColumn(t, world.ctx, entry, "removed_by") != feedbackRemovedBySender {
			t.Fatal("the delete kept the body")
		}
		if world.blobs.count() != 0 {
			t.Fatal("the delete kept the bundle's bytes")
		}
		// the id and status stay readable, and the events say what happened with no body left
		if status := world.call(device, http.MethodGet, "/v1/entries/"+entry+"/status", nil, nil); status.Status != http.StatusOK || status.entry(t).Status != FeedbackStatusReceived {
			t.Fatalf("the status after the delete answered %d", status.Status)
		}
		events, _ := world.events(device, "member", "", "body")
		last := events[len(events)-1].Event
		if last.Type != FeedbackEventDeleted || events[0].Event.Body != "" {
			t.Fatalf("after the delete the events read %+v and %+v", events[0].Event, last)
		}
		if again := world.call(device, http.MethodDelete, "/v1/entries/"+entry, nil, nil); again.Status != http.StatusOK || !again.entry(t).Replayed {
			t.Fatalf("a second delete answered %d", again.Status)
		}
	})
}

func TestFeedbackLimits429WithRetryAfter(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultFeedbackSettings()
		settings.PersonHourMaxCount = 2
		settings.TokenReadMinuteMaxCount = 2
		world := newTestFeedbackWorld(t, settings, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)

		firstBody := testFeedbackBody(testFeedbackClientRef(), "", "One.", "")
		entry := world.postMessage(device, "", firstBody).entry(t).Id
		world.clock.Advance(10 * time.Minute)
		world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "Two.", ""))
		limited := world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "Three.", ""))
		if limited.Status != http.StatusTooManyRequests {
			t.Fatalf("a third message in the hour answered %d", limited.Status)
		}
		// the window frees when the first leaves it, 50 minutes on
		if retryAfter := limited.Header.Get("Retry-After"); retryAfter != strconv.Itoa(50*60) || limited.fields(t)["retry_after"] != float64(50*60) {
			t.Fatalf("the refusal says retry after %q: %s", retryAfter, limited.Body)
		}
		// a replay answers what was filed, whatever the limits say now
		if replay := world.postMessage(device, "", firstBody); replay.Status != http.StatusOK || replay.entry(t).Id != entry {
			t.Fatalf("a replay under the limit answered %d", replay.Status)
		}
		world.clock.Advance(50 * time.Minute)
		if freed := world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "Three, later.", "")); freed.Status != http.StatusCreated {
			t.Fatalf("a message once the window freed answered %d", freed.Status)
		}

		// reads: 2 a minute a token here
		for i := 0; i < 2; i += 1 {
			if read := world.call(device, http.MethodGet, "/v1/entries/"+entry+"/status", nil, nil); read.Status != http.StatusOK {
				t.Fatalf("read %d answered %d", i, read.Status)
			}
		}
		if read := world.call(device, http.MethodGet, "/v1/entries/"+entry+"/status", nil, nil); read.Status != http.StatusTooManyRequests || read.Header.Get("Retry-After") == "" {
			t.Fatalf("a third read in the minute answered %d", read.Status)
		}

		// the salted source bucket: its own count, the address never kept
		bucketSettings := DefaultFeedbackSettings()
		bucketSettings.SourceBucketDayMaxCount = 1
		bucketWorld := newTestFeedbackWorld(t, bucketSettings, true)
		bucketWorld.postMessage(bucketWorld.device(server.NewId(), server.NewId()), "", testFeedbackBody(testFeedbackClientRef(), "", "From one /24.", ""))
		bucketWorld.setAddress(netip.MustParseAddr("192.0.2.200"))
		sameBucket := bucketWorld.postMessage(bucketWorld.device(server.NewId(), server.NewId()), "", testFeedbackBody(testFeedbackClientRef(), "", "The same /24.", ""))
		if sameBucket.Status != http.StatusTooManyRequests {
			t.Fatalf("a second message from the bucket answered %d", sameBucket.Status)
		}
		bucketWorld.setAddress(netip.MustParseAddr("198.51.100.7"))
		if otherBucket := bucketWorld.postMessage(bucketWorld.device(server.NewId(), server.NewId()), "", testFeedbackBody(testFeedbackClientRef(), "", "Another /24.", "")); otherBucket.Status != http.StatusCreated {
			t.Fatalf("a message from another bucket answered %d", otherBucket.Status)
		}
	})
}

func TestFeedbackRetentionSweep(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)

		bundle := []byte("the log")
		closedRef := testFeedbackClientRef()
		closedBody := testFeedbackBody(closedRef, "", "Answered long ago.", "")
		testFeedbackDeclareBundle(closedBody, bundle)
		closed := world.postMessage(device, "", closedBody).entry(t).Id
		world.postAttachment(device, closed, closedRef, 0, feedbackBundleContentType, bundle)
		openRef := testFeedbackClientRef()
		open := world.postMessage(device, "", testFeedbackBody(openRef, "", "Still open.", "")).entry(t).Id
		testFeedbackClose(t, world.ctx, closed, world.clock.Now())

		// 8 days on: the bundle and the client_refs go, the bodies stay
		world.clock.Advance(8 * 24 * time.Hour)
		sweep, err := world.service.Sweep(world.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if sweep.BundleCount != 1 || sweep.BodyCount != 0 || sweep.ClientRefCount < 2 || world.blobs.count() != 0 {
			t.Fatalf("the first pass removed %+v", sweep)
		}
		if testFeedbackColumn(t, world.ctx, closed, "body") == "" || testFeedbackColumn(t, world.ctx, open, "client_ref") != "" {
			t.Fatal("the first pass took a body or kept a client_ref")
		}
		if lookup := world.call(device, http.MethodGet, "/v1/entries?client_ref="+openRef, nil, nil); lookup.Status != http.StatusNotFound {
			t.Fatalf("a cleared client_ref answered %d", lookup.Status)
		}

		// 180 days after it was final, the closed item's bodies go; the open one keeps its own
		world.clock.Advance(173 * 24 * time.Hour)
		sweep, err = world.service.Sweep(world.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if sweep.BodyCount != 1 {
			t.Fatalf("the second pass removed %+v", sweep)
		}
		if testFeedbackColumn(t, world.ctx, closed, "body") != "" || testFeedbackColumn(t, world.ctx, closed, "removed_by") != feedbackRemovedByRetention {
			t.Fatal("the closed item kept its body")
		}
		if testFeedbackColumn(t, world.ctx, open, "body") == "" {
			t.Fatal("the open item lost its body")
		}
		if status := world.call(device, http.MethodGet, "/v1/entries/"+closed+"/status", nil, nil); status.Status != http.StatusOK || status.entry(t).Status != FeedbackStatusClosed {
			t.Fatalf("the swept item's status answered %d", status.Status)
		}
	})
}

func TestFeedbackHintCarriesNoContent(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		phone, laptop := world.device(networkId, memberId), world.device(networkId, memberId)
		tagged := world.tagged(networkId, memberId)
		text := "A sentence that must never ride a hint."

		entry := world.postMessage(phone, "", testFeedbackBody(testFeedbackClientRef(), "", text, "")).entry(t).Id
		hints := world.hints()
		if len(hints) != 1 {
			t.Fatalf("%d hints for one message", len(hints))
		}
		wantIds := []connect.Id{connect.Id(phone.SidecarId), connect.Id(laptop.SidecarId)}
		if !slices.Equal(hints[0].SidecarIds, wantIds) {
			t.Fatalf("the hint went to %v", hints[0].SidecarIds)
		}
		hint := testFeedbackHintOf(t, hints[0].Hint)
		if hint.Product != FeedbackProductUrnetwork || hint.Entry != entry || hint.Seq != 1 {
			t.Fatalf("the hint names %+v", hint)
		}
		if bytes.Contains(hints[0].Hint.Body, []byte("sentence")) || 256 < len(hints[0].Hint.Body) {
			t.Fatal("the hint carries content")
		}

		// a tagged sender's own sidecar is hinted beside the member's devices
		world.postMessage(tagged, "", testFeedbackBody(testFeedbackClientRef(), "", text, "ci-agent"))
		hints = world.hints()
		if len(hints) != 1 || !slices.Contains(hints[0].SidecarIds, connect.Id(tagged.SidecarId)) || len(hints[0].SidecarIds) != 3 {
			t.Fatalf("the tagged sender's hint went to %v", hints[0].SidecarIds)
		}
		// a replay is no new event and hints nothing
		replayed := testFeedbackBody(testFeedbackClientRef(), "", "Once.", "")
		world.postMessage(phone, "", replayed)
		world.hints()
		world.postMessage(phone, "", replayed)
		if again := world.hints(); len(again) != 0 {
			t.Fatalf("a replay hinted %d times", len(again))
		}
	})
}

// FB section 4's sig is gone (QD-1485, §28.16): the conversation is read in full by the platform and a reply is
// information, never an instruction (§28.10), so no event carries a signature and the device verifies none.
func TestFeedbackEventsCarryNoSignature(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		networkId, memberId := server.NewId(), server.NewId()
		device := world.device(networkId, memberId)
		world.postMessage(device, "", testFeedbackBody(testFeedbackClientRef(), "", "<script>alert(1)</script>", ""))
		events, response := world.events(device, "member", "", "note,body")
		if len(events) != 1 || response.Header.Get("X-Content-Type-Options") != "nosniff" || response.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatalf("the read answered %d events, %q", len(events), response.Header)
		}
		fields := map[string]any{}
		if err := json.Unmarshal([]byte(events[0].Data), &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["sig"]; ok {
			t.Fatal("an event carries a signature")
		}
		// the text is data, JSON-escaped, never markup on the wire
		if strings.Contains(events[0].Data, "<script>") || events[0].Event.Body != "<script>alert(1)</script>" {
			t.Fatalf("the body went as %q", events[0].Data)
		}
	})
}
