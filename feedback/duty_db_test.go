//go:build sidecar_pending

package feedback

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/urnetwork/server"
)

// The duty's list as the staff command reads it.
type testDutyList struct {
	Waiting  int            `json:"waiting"`
	Messages []*dutyMessage `json:"messages"`
}

func testDuty(t testing.TB, world *testFeedbackWorld) *testDutyList {
	t.Helper()
	response := world.triage(world.triageCredential, "duty", "", nil)
	list := &testDutyList{}
	if response.Status != http.StatusOK || json.Unmarshal(response.Body, list) != nil {
		t.Fatalf("the duty's list answered %d", response.Status)
	}
	return list
}

// Marks messages read and answers how many it marked.
func testDutyRead(t testing.TB, world *testFeedbackWorld, author string, messages ...*dutyMessage) int {
	t.Helper()
	read := &DutyRead{Author: author}
	for _, message := range messages {
		read.Messages = append(read.Messages, &DutyMessage{Entry: message.Entry, Seq: message.Seq})
	}
	response := world.triage(world.triageCredential, "duty/read", "", read)
	if response.Status != http.StatusOK {
		t.Fatalf("the duty's mark answered %d", response.Status)
	}
	return int(response.fields(t)["read"].(float64))
}

// A person is copied on every message: a person's, their agent's, a file, a report with no words, and each answer from
// support wait in the list, oldest first, until somebody on duty read them. A bare change of status never waits.
func TestDutyListHoldsEveryMessageUntilItIsRead(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		sender := world.device(server.NewId(), server.NewId())
		if list := testDuty(t, world); list.Waiting != 0 || len(list.Messages) != 0 {
			t.Fatalf("an empty conversation has %d waiting", list.Waiting)
		}
		first := testFeedbackBody(testFeedbackClientRef(), "", "First question", "")
		data := []byte("synthetic file")
		testFeedbackDeclareFile(first, "sample.txt", data)
		entry := world.postMessage(sender, "", first).entry(t).Id
		world.clock.Advance(time.Second)
		if response := world.postAttachment(sender, entry, first.ClientRef, 1, "text/plain; charset=utf-8", data); response.Status != http.StatusCreated {
			t.Fatalf("the file answered %d", response.Status)
		}
		world.clock.Advance(time.Second)
		if response := world.postMessage(sender, entry, testFeedbackBody(testFeedbackClientRef(), entry, "From an agent", "release-bot")); response.Status != http.StatusCreated {
			t.Fatalf("the agent's message answered %d", response.Status)
		}
		world.clock.Advance(time.Second)
		answer := &TriageWrite{Author: "Support agent", ExpectedSeq: 3, Note: "An answer"}
		if response := world.triage(world.triageCredential, "entries/"+entry+"/notes", testFeedbackClientRef(), answer); response.Status != http.StatusCreated {
			t.Fatalf("the answer returned %d", response.Status)
		}
		status := &TriageWrite{Author: "Support agent", ExpectedSeq: 4, To: FeedbackStatusInProgress}
		if response := world.triage(world.triageCredential, "entries/"+entry+"/status", testFeedbackClientRef(), status); response.Status != http.StatusCreated {
			t.Fatalf("the change of status returned %d", response.Status)
		}
		world.clock.Advance(time.Second)
		reportRef := testFeedbackClientRef()
		if response := world.postReport(sender, reportRef, testFeedbackReport(reportRef, "support_log", "events_dropped")); response.Status != http.StatusCreated {
			t.Fatalf("the report answered %d", response.Status)
		}

		list := testDuty(t, world)
		if list.Waiting != 5 || len(list.Messages) != 5 {
			t.Fatalf("%d waiting and %d listed, want 5", list.Waiting, len(list.Messages))
		}
		for index, want := range []struct {
			kind string
			by   string
			text string
		}{
			{kind: FeedbackEventSubmitted, by: feedbackByPerson, text: "First question"},
			{kind: FeedbackEventAttachment},
			{kind: FeedbackEventFollowup, by: feedbackByAgent, text: "From an agent"},
			{kind: FeedbackEventNote, by: feedbackBySupport, text: "An answer"},
			{kind: FeedbackEventSubmitted, text: "events_dropped"},
		} {
			message := list.Messages[index]
			text := string(message.Body) + string(message.Report)
			if message.Note != nil {
				text += *message.Note
			}
			if message.Type != want.kind || (want.by != "" && message.By != want.by) || !bytes.Contains([]byte(text), []byte(want.text)) {
				t.Fatalf("message %d is %s by %s", index, message.Type, message.By)
			}
		}
		if author := list.Messages[3].Author; author == nil || *author != answer.Author {
			t.Fatal("the answer does not say who wrote it")
		}

		// a message that came while they read stays, and the first reader's name stands
		if read := testDutyRead(t, world, "First reader", list.Messages[:2]...); read != 2 {
			t.Fatalf("marked %d", read)
		}
		if read := testDutyRead(t, world, "Second reader", list.Messages[:3]...); read != 1 {
			t.Fatalf("marked %d of which two were read before", read)
		}
		if rest := testDuty(t, world); rest.Waiting != 2 || rest.Messages[0].Type != FeedbackEventNote {
			t.Fatalf("%d waiting after three were read", rest.Waiting)
		}
		server.Db(world.ctx, func(conn server.PgConn) {
			var author string
			var readTime time.Time
			server.Raise(conn.QueryRow(world.ctx, `SELECT duty_author, duty_time FROM feedback_event WHERE entry_id = $1 AND seq = 1`, entry).Scan(&author, &readTime))
			if author != "First reader" || !readTime.Equal(world.clock.Now().UTC().Truncate(time.Microsecond)) {
				t.Fatalf("read by %q at %s", author, readTime)
			}
		})
		// the person never learns who on duty read it
		if _, response := world.events(sender, "member", "", "note,body"); bytes.Contains(response.Body, []byte("First reader")) {
			t.Fatal("the reader's name reached the device")
		}
	})
}

// A mark needs a name and real messages, and takes nothing where one of them is no message.
func TestDutyMarkNeedsANameAndMessages(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		sender := world.device(server.NewId(), server.NewId())
		entry := world.postMessage(sender, "", testFeedbackBody(testFeedbackClientRef(), "", "A question", "")).entry(t).Id
		message := &DutyMessage{Entry: entry, Seq: 1}
		for _, read := range []*DutyRead{
			{Author: " ", Messages: []*DutyMessage{message}},
			{Author: "Reader"},
			{Author: "Reader", Messages: []*DutyMessage{message, nil}},
			{Author: "Reader", Messages: []*DutyMessage{message, {Entry: "other", Seq: 1}}},
			{Author: "Reader", Messages: []*DutyMessage{message, {Entry: entry}}},
		} {
			if response := world.triage(world.triageCredential, "duty/read", "", read); response.Status != http.StatusUnprocessableEntity {
				t.Fatalf("%+v answered %d", read, response.Status)
			}
		}
		if list := testDuty(t, world); list.Waiting != 1 {
			t.Fatalf("%d waiting after refused marks", list.Waiting)
		}
	})
}

// The copy goes with the conversation: a deletion by the person takes what waits off the list, and the reader's name
// from what was read.
func TestDutyListGoesWithTheConversation(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		sender := world.device(server.NewId(), server.NewId())
		entry := world.postMessage(sender, "", testFeedbackBody(testFeedbackClientRef(), "", "A question", "")).entry(t).Id
		testDutyRead(t, world, "Reader", testDuty(t, world).Messages...)
		if response := world.postMessage(sender, entry, testFeedbackBody(testFeedbackClientRef(), entry, "More", "")); response.Status != http.StatusCreated {
			t.Fatalf("follow-up answered %d", response.Status)
		}
		if response := world.call(sender, http.MethodDelete, "/v1/entries/"+entry, nil, nil); response.Status != http.StatusOK {
			t.Fatalf("delete answered %d", response.Status)
		}
		if list := testDuty(t, world); list.Waiting != 0 || len(list.Messages) != 0 {
			t.Fatalf("%d waiting after the deletion", list.Waiting)
		}
		server.Db(world.ctx, func(conn server.PgConn) {
			var names int
			server.Raise(conn.QueryRow(world.ctx, `SELECT count(duty_author) FROM feedback_event WHERE entry_id = $1`, entry).Scan(&names))
			if names != 0 {
				t.Fatal("a reader's name outlived the conversation")
			}
		})
	})
}

// 180 days after its item closed a conversation goes with its copy, and a log after 7 days. A network under a live hold
// keeps both until the hold ends.
func TestDutyListAndRetentionWaitForAHold(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		world := newTestFeedbackWorld(t, nil, true)
		closed := func(networkId server.Id) string {
			sender := world.device(networkId, server.NewId())
			body := testFeedbackBody(testFeedbackClientRef(), "", "A question", "")
			data := []byte("synthetic bundle")
			testFeedbackDeclareBundle(body, data)
			entry := world.postMessage(sender, "", body).entry(t).Id
			if response := world.postAttachment(sender, entry, body.ClientRef, 0, feedbackBundleContentType, data); response.Status != http.StatusCreated {
				t.Fatalf("the log answered %d", response.Status)
			}
			write := &TriageWrite{Author: "Operator", ExpectedSeq: 2, To: FeedbackStatusClosed, Reason: "answered", Note: "Answered."}
			if response := world.triage(world.triageCredential, "entries/"+entry+"/status", testFeedbackClientRef(), write); response.Status != http.StatusCreated {
				t.Fatalf("the close answered %d", response.Status)
			}
			return entry
		}
		heldNetworkId := server.NewId()
		free, held := closed(server.NewId()), closed(heldNetworkId)
		holdEndTime := world.clock.Now().Add(world.settings.BodyRetentionAfterFinal + 30*24*time.Hour)
		server.Tx(world.ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(world.ctx, `
				INSERT INTO abuse_legal_hold (network_id, case_id, part, kind, scope, place_time, expire_time, copy_state)
				VALUES ($1, $2, 0, 'preserve_2703f', '"network"', $3, $4, 'copied')
			`, heldNetworkId, server.NewId(), world.clock.Now().UTC(), holdEndTime.UTC()))
		})

		world.clock.Advance(world.settings.BundleRetention + time.Hour)
		sweep, err := world.service.Sweep(world.ctx)
		if err != nil || sweep.BodyCount != 0 || sweep.BundleCount != 1 || world.blobs.count() != 1 {
			t.Fatalf("the pass over the logs under the hold: %+v, %v", sweep, err)
		}
		// the log that went left the list, and the held one still waits there
		logs := []string{}
		for _, message := range testDuty(t, world).Messages {
			if message.Type == FeedbackEventAttachment {
				logs = append(logs, message.Entry)
			}
		}
		if len(logs) != 1 || logs[0] != held {
			t.Fatalf("the logs of %v wait", logs)
		}
		world.clock.Advance(world.settings.BodyRetentionAfterFinal - world.settings.BundleRetention)
		sweep, err = world.service.Sweep(world.ctx)
		if err != nil || sweep.BodyCount != 1 || sweep.BundleCount != 0 || world.blobs.count() != 1 {
			t.Fatalf("the pass under the hold: %+v, %v", sweep, err)
		}
		list := testDuty(t, world)
		if list.Waiting != 3 {
			t.Fatalf("%d waiting under the hold, want the held conversation's 3", list.Waiting)
		}
		for _, message := range list.Messages {
			if message.Entry != held || message.Entry == free {
				t.Fatalf("entry %s waits", message.Entry)
			}
		}
		world.clock.Advance(31 * 24 * time.Hour)
		sweep, err = world.service.Sweep(world.ctx)
		if err != nil || sweep.BodyCount != 1 || world.blobs.count() != 0 {
			t.Fatalf("the pass after the hold: %+v, %v", sweep, err)
		}
		if list := testDuty(t, world); list.Waiting != 0 {
			t.Fatalf("%d waiting after the hold", list.Waiting)
		}
	})
}
