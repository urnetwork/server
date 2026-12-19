// QD-2003. The retry receipt is short-lived even when the conversation is open.
// Its copies in the original JSON and in upload keys have the same deadline.
package feedback

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/urnetwork/server"
)

// After the upload window the body still holds the text and file manifests.
// Discard every casing the original decoder could have read as a short-lived key.
func feedbackRetainedBody(body []byte) []byte {
	if len(body) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil || fields == nil {
		server.Raise(errors.New("feedback: invalid stored message"))
	}
	for name := range fields {
		if strings.EqualFold(name, "client_ref") || strings.EqualFold(name, "bundle") {
			delete(fields, name)
		}
	}
	kept, err := json.Marshal(fields)
	server.Raise(err)
	return kept
}

// Select and lock one bounded page. Removing the embedded receipt and clearing
// its lookup column together ensures the sweep never skips the embedded copy.
// A NULL body stays NULL for automatic reports, attachments and deleted items.
func feedbackExpireReferencesInTx(ctx context.Context, tx server.PgTx, before time.Time, limit int, events bool) int {
	selectRows := `
		SELECT entry_id, 0, client_ref, body FROM feedback_entry
		WHERE client_ref IS NOT NULL AND create_time < $1
		ORDER BY create_time LIMIT $2 FOR UPDATE SKIP LOCKED
	`
	if events {
		// The entry lock serializes expiry of a follow-up's retry key with
		// AddAttachment's final check, even when the entry itself is older.
		selectRows = `
			SELECT e.entry_id, e.seq, e.client_ref, e.body FROM feedback_event e
			JOIN feedback_entry parent ON parent.entry_id = e.entry_id
			WHERE e.client_ref IS NOT NULL AND e.create_time < $1
			ORDER BY e.create_time LIMIT $2 FOR UPDATE OF e, parent SKIP LOCKED
		`
	}
	ids := []int64{}
	sequences := []int32{}
	refs := []string{}
	bodies := [][]byte{}
	rows, err := tx.Query(ctx, selectRows, before, limit)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var id int64
			var seq int32
			var ref string
			var body []byte
			server.Raise(rows.Scan(&id, &seq, &ref, &body))
			ids = append(ids, id)
			sequences = append(sequences, seq)
			refs = append(refs, ref)
			bodies = append(bodies, feedbackRetainedBody(body))
		}
	})
	if len(ids) == 0 {
		return 0
	}
	if events {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE feedback_event e SET client_ref = NULL, body = k.body
			FROM unnest($1::bigint[], $2::integer[], $3::bytea[]) AS k(entry_id,seq,body)
			WHERE e.entry_id = k.entry_id AND e.seq = k.seq
		`, ids, sequences, bodies))
	} else {
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE feedback_entry e SET client_ref = NULL, body = k.body
			FROM unnest($1::bigint[], $2::bytea[]) AS k(entry_id,body)
			WHERE e.entry_id = k.entry_id
		`, ids, bodies))
	}
	// An attachment uploaded late still refers to its message's original key.
	// Its event sequence is unique within this entry and cannot be a wire key.
	server.RaisePgResult(tx.Exec(ctx, `
		UPDATE feedback_attachment a SET attachment_key = a.attachment_kind || '-' || a.seq::text
		FROM unnest($1::bigint[], $2::text[]) AS k(entry_id,ref)
		WHERE a.entry_id = k.entry_id AND split_part(a.attachment_key, '-', 1) = k.ref
	`, ids, refs))
	extra := server.RaisePgResult(tx.Exec(ctx, `
		UPDATE feedback_event e SET client_ref = NULL
		FROM unnest($1::bigint[], $2::text[]) AS k(entry_id,ref)
		WHERE e.entry_id = k.entry_id AND e.client_ref = k.ref AND e.event_type = $3
	`, ids, refs, FeedbackEventAttachment))
	return len(ids) + int(extra.RowsAffected())
}
