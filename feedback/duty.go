// The list of the person on duty at support (DESIGN-COMPUTE §28.13): a person is copied on every support message. Each
// message, file and log that a person or their agent sends, and each answer from support, whoever wrote it, waits in
// this list until somebody on duty has read it, and then says who read it and when.
//
// The list is the conversation itself, not a second copy of it: an event waits while its duty_time is NULL. So it keeps
// nothing longer than the conversation does, and what removes a message takes it off the list. No text of it goes into
// a mailbox. An event with nothing to read, as a bare change of status, never waits (feedbackDutyTime).
package feedback

import (
	"encoding/json"
	"math"
	"net/http"
	"time"

	"github.com/urnetwork/server"
)

// When a new event leaves the list: its own time for one that never waits, nil for one that waits.
func feedbackDutyTime(row *feedbackEventRow) *time.Time {
	switch row.Type {
	case FeedbackEventSubmitted, FeedbackEventFollowup, FeedbackEventAttachment:
		return nil
	}
	if row.Note != nil {
		return nil
	}
	return new(row.Time.UTC())
}

// One message as the person on duty reads it.
type dutyMessage struct {
	Entry string `json:"entry"`
	triageEvent
	// an enumerated report's fields, for one that carries no words
	Report json.RawMessage `json:"report,omitempty"`
}

// The oldest messages that nobody on duty read yet, and how many wait in all.
func (self *FeedbackService) serveDutyList(writer http.ResponseWriter, request *http.Request) {
	ctx := request.Context()
	var waiting int64
	var messages []*dutyMessage
	err := feedbackTx(ctx, func(tx server.PgTx) {
		messages = []*dutyMessage{}
		server.Raise(tx.QueryRow(ctx, `SELECT count(*) FROM feedback_event WHERE duty_time IS NULL`).Scan(&waiting))
		rows, err := tx.Query(ctx, `
			SELECT e.entry_id, e.seq, e.event_type, e.by_role, e.triage_author,
				CASE WHEN e.event_type = $1 THEN n.body ELSE e.body END, CASE WHEN e.event_type = $1 THEN n.report END,
				e.note, e.status, e.fixed_in, e.close_reason, a.attachment_kind, a.content_type, a.byte_count,
				encode(a.sha256, 'hex'), e.create_time
			FROM feedback_event e JOIN feedback_entry n ON n.entry_id = e.entry_id
			LEFT JOIN feedback_attachment a ON a.entry_id = e.entry_id AND a.seq = e.seq AND a.removed_time IS NULL
			WHERE e.duty_time IS NULL ORDER BY e.create_time, e.entry_id, e.seq LIMIT $2
		`, FeedbackEventSubmitted, self.settings.TriagePageMaxCount)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var entryId int64
				var body, report []byte
				message := &dutyMessage{}
				server.Raise(rows.Scan(&entryId, &message.Seq, &message.Type, &message.By, &message.Author, &body, &report,
					&message.Note, &message.Status, &message.FixedIn, &message.Reason, &message.Attachment, &message.ContentType,
					&message.ByteCount, &message.Sha256, &message.Time))
				message.Entry, message.Body, message.Report = feedbackEntryText(entryId), body, report
				messages = append(messages, message)
			}
		})
	})
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	feedbackWriteJson(writer, http.StatusOK, map[string]any{"waiting": waiting, "messages": messages})
}

// What the person on duty has read: each message by its entry and sequence, so one that came since is never among them.
type DutyRead struct {
	Author   string         `json:"author"`
	Messages []*DutyMessage `json:"messages"`
}

type DutyMessage struct {
	Entry string `json:"entry"`
	Seq   int    `json:"seq"`
}

// Marks messages read. One that was read or removed before stays as it is, so the first reader's name stands.
func (self *FeedbackService) serveDutyRead(writer http.ResponseWriter, request *http.Request) {
	read := &DutyRead{}
	if !self.readTriageWrite(writer, request, read, &read.Author) {
		return
	}
	entryIds, sequences := []int64{}, []int32{}
	for _, message := range read.Messages {
		if message == nil {
			break
		}
		if entryId, ok := feedbackEntryIdOf(message.Entry); ok && 0 < message.Seq && message.Seq <= math.MaxInt32 {
			entryIds, sequences = append(entryIds, entryId), append(sequences, int32(message.Seq))
		}
	}
	if len(entryIds) == 0 || len(entryIds) != len(read.Messages) || self.settings.TriagePageMaxCount < len(entryIds) {
		feedbackWriteError(writer, http.StatusUnprocessableEntity, "invalid_write", nil)
		return
	}
	ctx := request.Context()
	var count, waiting int64
	err := feedbackTx(ctx, func(tx server.PgTx) {
		count = server.RaisePgResult(tx.Exec(ctx, `
			UPDATE feedback_event e SET duty_author = $3, duty_time = $4
			FROM unnest($1::bigint[], $2::integer[]) AS k(entry_id, seq)
			WHERE e.entry_id = k.entry_id AND e.seq = k.seq AND e.duty_time IS NULL
		`, entryIds, sequences, read.Author, self.now().UTC())).RowsAffected()
		server.Raise(tx.QueryRow(ctx, `SELECT count(*) FROM feedback_event WHERE duty_time IS NULL`).Scan(&waiting))
	}, server.TxReadCommitted)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	feedbackWriteJson(writer, http.StatusOK, map[string]any{"read": count, "waiting": waiting})
}
