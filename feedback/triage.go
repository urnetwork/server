// Human support reads the conversation as data. The operator's name and the write id
// belong to this view alone. None of these routes accepts a device bearer.
package feedback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/server"
)

// A distinct authorization scheme prevents a customer bearer from crossing into triage.
// The mounted digest covers 32 bytes of entropy, encoded as unpadded base64url on the wire.
const TriageAuthorizationPrefix = "Triage "

// An absent or malformed digest closes triage without changing customer authentication.
func (self *FeedbackService) triageRoute(serve http.HandlerFunc) http.HandlerFunc {
	return self.triageRouteWithin(self.settings.RequestTimeout, serve)
}

// triageRoute with a bound of its own.
func (self *FeedbackService) triageRouteWithin(timeout time.Duration, serve http.HandlerFunc) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		if !self.enter() {
			feedbackWriteError(writer, http.StatusServiceUnavailable, "unavailable", nil)
			return
		}
		defer self.inFlight.Done()
		token, scheme := strings.CutPrefix(request.Header.Get("Authorization"), TriageAuthorizationPrefix)
		key, err := base64.RawURLEncoding.Strict().DecodeString(token)
		digest := sha256.Sum256(key)
		if len(request.Header.Values("Authorization")) != 1 || !scheme || err != nil || len(key) != sha256.Size ||
			subtle.ConstantTimeCompare(self.deps.TriageDigest, digest[:]) != 1 {
			feedbackWriteError(writer, http.StatusUnauthorized, "unauthorized", nil)
			return
		}
		ctx, cancel := context.WithTimeout(request.Context(), timeout)
		defer cancel()
		serve(writer, request.WithContext(ctx))
	}
}

// Each page advances by the last id (list) or sequence (show).
func (self *FeedbackService) triageCursor(writer http.ResponseWriter, request *http.Request) (int64, bool) {
	value := request.URL.Query().Get("after")
	if value == "" {
		return 0, true
	}
	after, err := strconv.ParseInt(value, 10, 64)
	if err != nil || after < 0 {
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_cursor", nil)
		return 0, false
	}
	return after, true
}

// The rota first reads a bounded page of summaries. Only show returns customer text.
type triageSummary struct {
	Id      string    `json:"id"`
	Status  string    `json:"status"`
	Seq     int       `json:"seq"`
	Tier    string    `json:"tier"`
	Updated time.Time `json:"updated"`
	// a report that came again from a release at or past its fix (feedbackRegressedSql)
	Regressed bool `json:"regressed,omitempty"`
}

// List by status and product without accepting an arbitrary product name or status expression. regressed=true lists
// only the fixed items whose failure came back, which wait for a developer though their status says nothing.
func (self *FeedbackService) serveTriageList(writer http.ResponseWriter, request *http.Request) {
	after, ok := self.triageCursor(writer, request)
	if !ok {
		return
	}
	query := request.URL.Query()
	if product := query.Get("product"); product != "" && product != FeedbackProductUrnetwork {
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_product", nil)
		return
	}
	status := query.Get("status")
	switch status {
	case "", FeedbackStatusReceived, FeedbackStatusInProgress, FeedbackStatusFixed, FeedbackStatusWontFix, FeedbackStatusClosed:
	default:
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_status", nil)
		return
	}
	regressed := query.Get("regressed")
	if regressed != "" && regressed != "true" {
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_regressed", nil)
		return
	}
	ctx := request.Context()
	entries := []*triageSummary{}
	err := feedbackDb(ctx, func(conn server.PgConn) {
		rows, err := conn.Query(ctx, `
			SELECT entry_id::text, status, seq, tier, update_time, `+feedbackRegressedSql+` FROM feedback_entry
			WHERE product = $1 AND entry_id > $2 AND ($3 = '' OR status = $3) AND (NOT $5 OR `+feedbackRegressedSql+`)
			ORDER BY entry_id LIMIT $4
		`, FeedbackProductUrnetwork, after, status, self.settings.LookupMaxCount, regressed == "true")
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				entry := &triageSummary{}
				server.Raise(rows.Scan(&entry.Id, &entry.Status, &entry.Seq, &entry.Tier, &entry.Updated, &entry.Regressed))
				entries = append(entries, entry)
			}
		})
	})
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	feedbackWriteJson(writer, http.StatusOK, map[string]any{"product": FeedbackProductUrnetwork, "entries": entries})
}

// Event and available attachment metadata. No object key or upload capability leaves the service.
type triageEvent struct {
	Seq         int             `json:"seq"`
	Type        string          `json:"type"`
	By          string          `json:"by"`
	Author      *string         `json:"author,omitempty"`
	Body        json.RawMessage `json:"body,omitempty"`
	Note        *string         `json:"note,omitempty"`
	Status      string          `json:"status"`
	FixedIn     *string         `json:"fixed_in,omitempty"`
	Reason      *string         `json:"reason,omitempty"`
	Attachment  *string         `json:"attachment,omitempty"`
	ContentType *string         `json:"content_type,omitempty"`
	ByteCount   *int64          `json:"bytes,omitempty"`
	Sha256      *string         `json:"sha256,omitempty"`
	Time        time.Time       `json:"at"`
}

// Read a single snapshot, including follow-ups and only the still available manifests.
func (self *FeedbackService) serveTriageShow(writer http.ResponseWriter, request *http.Request) {
	entryId, ok := feedbackEntryOfPath(request)
	if !ok {
		self.writeStoreError(writer, errFeedbackNotFound)
		return
	}
	after, ok := self.triageCursor(writer, request)
	if !ok {
		return
	}
	ctx := request.Context()
	var answer map[string]any
	err := feedbackTx(ctx, func(tx server.PgTx) {
		answer = nil
		head, found := feedbackEntryHeadOf(ctx, tx, entryId, false)
		if !found || head.Product != FeedbackProductUrnetwork {
			return
		}
		var report []byte
		var disclosure int
		var regressed bool
		server.Raise(tx.QueryRow(ctx, `
			SELECT report, disclosure, `+feedbackRegressedSql+` FROM feedback_entry WHERE entry_id = $1
		`, entryId).Scan(&report, &disclosure, &regressed))
		events := []*triageEvent{}
		rows, err := tx.Query(ctx, `
			SELECT e.seq, e.event_type, e.by_role, e.triage_author, e.body, e.note, e.status,
				e.fixed_in, e.close_reason, a.attachment_kind, a.content_type, a.byte_count,
				encode(a.sha256, 'hex'), e.create_time
			FROM feedback_event e LEFT JOIN feedback_attachment a
				ON a.entry_id = e.entry_id AND a.seq = e.seq AND a.removed_time IS NULL
			WHERE e.entry_id = $1 AND e.seq > $2::bigint ORDER BY e.seq LIMIT $3
		`, entryId, after, self.settings.TriagePageMaxCount)
		server.WithPgResult(rows, err, func() {
			for rows.Next() {
				var body []byte
				event := &triageEvent{}
				server.Raise(rows.Scan(&event.Seq, &event.Type, &event.By, &event.Author, &body, &event.Note,
					&event.Status, &event.FixedIn, &event.Reason, &event.Attachment, &event.ContentType,
					&event.ByteCount, &event.Sha256, &event.Time))
				event.Body = body
				events = append(events, event)
			}
		})
		answer = map[string]any{"id": feedbackEntryText(entryId), "network": head.NetworkId.String(), "product": head.Product,
			"tier": head.Tier, "status": head.Status, "seq": head.Seq, "disclosure": disclosure, "events": events}
		if len(head.Body) != 0 {
			answer["body"] = json.RawMessage(head.Body)
		}
		if len(report) != 0 {
			answer["report"] = json.RawMessage(report)
		}
		if regressed {
			answer["regressed"] = true
		}
	})
	if err != nil {
		self.writeStoreError(writer, err)
	} else if answer == nil {
		self.writeStoreError(writer, errFeedbackNotFound)
	} else {
		feedbackWriteJson(writer, http.StatusOK, answer)
	}
}

// The operator supplies a name on every write. Never reflect invalid fields or customer text.
func (self *FeedbackService) readTriageWrite(writer http.ResponseWriter, request *http.Request, input any, author *string) bool {
	data, err := feedbackReadBody(request, self.settings.BodyMaxByteCount)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err != nil || !utf8.Valid(data) || decoder.Decode(input) != nil || decoder.Decode(new(any)) != io.EOF ||
		strings.TrimSpace(*author) == "" || !feedbackPlainField(*author, self.settings.TriageAuthorMaxLength) {
		feedbackWriteError(writer, http.StatusUnprocessableEntity, "invalid_write", nil)
		return false
	}
	return true
}

// The expected sequence protects an operator working from an old list.
// A note has no destination status.
type TriageWrite struct {
	Author      string `json:"author"`
	ExpectedSeq int    `json:"expected_seq"`
	Note        string `json:"note,omitempty"`
	To          string `json:"to,omitempty"`
	FixedIn     string `json:"fixed_in,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// The transition table in feedback section 6. Reopening and reconsidering need an explanation.
func (self *TriageWrite) transition(from string, previous *string, maxLength int) (string, bool) {
	explained := strings.TrimSpace(self.Note) != ""
	if self.To == FeedbackStatusFixed {
		valid := self.FixedIn == "next" || feedbackVersionPattern.MatchString(self.FixedIn)
		if date, ok := strings.CutPrefix(self.FixedIn, "server:"); ok {
			_, err := time.Parse(time.DateOnly, date)
			valid = err == nil
		}
		if !valid || len(self.FixedIn) > maxLength {
			return "", false
		}
	} else if self.FixedIn != "" {
		return "", false
	}
	if self.To == FeedbackStatusClosed {
		switch self.Reason {
		case "answered", "thanks":
		case "not_actionable":
			if self.Note != "" {
				return "", false
			}
		default:
			return "", false
		}
	} else if self.Reason != "" {
		return "", false
	}
	if self.To == FeedbackStatusWontFix && !explained {
		return "", false
	}
	switch from {
	case FeedbackStatusReceived:
		return FeedbackEventStatus, self.To == FeedbackStatusInProgress || self.To == FeedbackStatusFixed ||
			self.To == FeedbackStatusWontFix || self.To == FeedbackStatusClosed
	case FeedbackStatusInProgress:
		return FeedbackEventStatus, self.To == FeedbackStatusFixed || self.To == FeedbackStatusWontFix ||
			(self.To == FeedbackStatusReceived && explained)
	case FeedbackStatusFixed:
		if self.To == FeedbackStatusFixed {
			return FeedbackEventFixedIn, previous != nil && *previous == "next" && self.FixedIn != "next"
		}
		return FeedbackEventStatus, self.To == FeedbackStatusInProgress && explained
	case FeedbackStatusWontFix:
		return FeedbackEventStatus, explained && (self.To == FeedbackStatusInProgress || self.To == FeedbackStatusFixed)
	case FeedbackStatusClosed:
		return FeedbackEventStatus, self.To == FeedbackStatusReceived
	}
	return "", false
}

// Each write key belongs to one entry. The entry lock orders concurrent replies and status changes.
func (self *FeedbackService) serveTriageWrite(writer http.ResponseWriter, request *http.Request) {
	entryId, ok := feedbackEntryOfPath(request)
	if !ok {
		self.writeStoreError(writer, errFeedbackNotFound)
		return
	}
	write := &TriageWrite{}
	if !self.readTriageWrite(writer, request, write, &write.Author) {
		return
	}
	writeId := request.Header.Get("Idempotency-Key")
	reply := strings.HasSuffix(request.URL.Path, "/notes")
	if !feedbackClientRefPattern.MatchString(writeId) || write.ExpectedSeq < 1 || len(write.Note) > self.settings.TextMaxByteCount ||
		strings.ContainsRune(write.Note, 0) || (reply && (strings.TrimSpace(write.Note) == "" || write.To != "" || write.FixedIn != "" || write.Reason != "")) ||
		(!reply && write.To == "") {
		feedbackWriteError(writer, http.StatusUnprocessableEntity, "invalid_write", nil)
		return
	}
	ctx := request.Context()
	var answer *FeedbackAnswer
	var target *feedbackHintTarget
	var refusal int
	err := feedbackTx(ctx, func(tx server.PgTx) {
		answer, target, refusal = nil, nil, 0
		head, found := feedbackEntryHeadOf(ctx, tx, entryId, true)
		if !found || head.BodyRemoved || head.Product != FeedbackProductUrnetwork {
			refusal = http.StatusNotFound
			return
		}
		rows, err := tx.Query(ctx, `
			SELECT seq, status, fixed_in, final, triage_author, coalesce(note, ''), coalesce(close_reason, ''), event_type
			FROM feedback_event WHERE entry_id = $1 AND triage_write_id = $2
		`, entryId, writeId)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				var author, note, reason, eventType string
				answer = &FeedbackAnswer{Id: feedbackEntryText(entryId), Replayed: true}
				server.Raise(rows.Scan(&answer.Seq, &answer.Status, &answer.FixedIn, &answer.Final, &author, &note, &reason, &eventType))
				fixedIn := ""
				if answer.FixedIn != nil {
					fixedIn = *answer.FixedIn
				}
				if write.ExpectedSeq != answer.Seq-1 || author != write.Author || note != write.Note || reply != (eventType == FeedbackEventNote) ||
					(!reply && (answer.Status != write.To || reason != write.Reason || fixedIn != write.FixedIn)) {
					refusal = http.StatusConflict
				}
			}
		})
		if answer != nil {
			return
		}
		if head.Seq != write.ExpectedSeq {
			refusal = http.StatusConflict
			return
		}
		row := &feedbackEventRow{Type: FeedbackEventNote, By: feedbackBySupport, Time: self.now(), Note: feedbackOptional(write.Note),
			Status: head.Status, FixedIn: head.FixedIn, Final: head.FinalTime != nil, CloseReason: head.CloseReason,
			TriageAuthor: &write.Author, TriageWriteId: &writeId}
		if !reply {
			kind, valid := write.transition(head.Status, head.FixedIn, self.settings.FixedInMaxLength)
			if !valid {
				refusal = http.StatusUnprocessableEntity
				return
			}
			from := head.Status
			row.Type, row.FromStatus, row.Status = kind, &from, write.To
			row.FixedIn, row.CloseReason = feedbackOptional(write.FixedIn), feedbackOptional(write.Reason)
			row.Final = feedbackStatusFinal(row.Status, write.FixedIn)
		}
		seq := feedbackAppend(ctx, tx, head, row)
		answer = &FeedbackAnswer{Id: feedbackEntryText(entryId), Seq: seq, Status: row.Status, FixedIn: row.FixedIn, Final: row.Final}
		if write.Reason != "not_actionable" {
			target = feedbackTargetOf(head, seq)
		}
	}, server.TxReadCommitted)
	switch {
	case err != nil:
		self.writeStoreError(writer, err)
	case refusal == http.StatusNotFound:
		self.writeStoreError(writer, errFeedbackNotFound)
	case refusal == http.StatusConflict:
		feedbackWriteError(writer, refusal, "stale_or_conflicting_write", nil)
	case refusal != 0:
		feedbackWriteError(writer, refusal, "invalid_transition", nil)
	default:
		self.hint(target)
		feedbackWriteAnswer(writer, answer)
	}
}

// An empty agent addresses the entire network. A registered name is scoped to its network.
type TriagePause struct {
	Network string `json:"network"`
	Agent   string `json:"agent,omitempty"`
	Author  string `json:"author"`
}

// A pause is naturally idempotent by sender. Repeat submissions leave the original attribution and time intact.
func (self *FeedbackService) serveTriagePause(writer http.ResponseWriter, request *http.Request) {
	pause := &TriagePause{}
	if !self.readTriageWrite(writer, request, pause, &pause.Author) {
		return
	}
	networkId, err := server.ParseId(pause.Network)
	if err != nil || networkId == (server.Id{}) || !feedbackPlainField(pause.Agent, self.settings.AgentNameMaxLength) ||
		strings.TrimSpace(pause.Agent) != pause.Agent {
		feedbackWriteError(writer, http.StatusUnprocessableEntity, "invalid_sender", nil)
		return
	}
	ctx := request.Context()
	err = feedbackSubmissionTx(ctx, networkId, func(tx server.PgTx) error {
		var found bool
		server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1 FOR KEY SHARE)`, networkId).Scan(&found))
		if !found {
			return errFeedbackNotFound
		}
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO feedback_pause (network_id, agent, author, create_time) VALUES ($1, $2, $3, $4)
			ON CONFLICT (network_id, agent) DO NOTHING
		`, networkId, pause.Agent, pause.Author, self.now().UTC()))
		return nil
	})
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	feedbackWriteJson(writer, http.StatusOK, map[string]bool{"paused": true})
}

// Return a single closed refusal to the submitting device.
var errFeedbackPaused = errors.New("feedback: support paused")

// Reads in the committing transaction after replay resolution. The network lock also orders pauses.
func feedbackPauseInTx(ctx context.Context, tx server.PgTx, networkId server.Id, agent string) error {
	var paused bool
	server.Raise(tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM feedback_pause WHERE network_id = $1 AND agent IN ('', $2))
	`, networkId, agent).Scan(&paused))
	if paused {
		return errFeedbackPaused
	}
	return nil
}

// The host mounts only the digest. Malformed configuration must never open the operator routes.
func TriageDigest(value string) []byte {
	digest, err := hex.DecodeString(value)
	if err != nil || len(digest) != sha256.Size {
		return nil
	}
	return digest
}

// A file is sent by the original message's author, including follow-ups by a different agent.
func feedbackAttachmentAgent(ctx context.Context, tx server.PgTx, networkId server.Id, body []byte) (string, error) {
	var input struct {
		Sender *struct {
			Agent string `json:"agent"`
		} `json:"sender"`
	}
	if json.Unmarshal(body, &input) != nil || input.Sender == nil {
		return "", errFeedbackAttachment
	}
	return input.Sender.Agent, feedbackPauseInTx(ctx, tx, networkId, input.Sender.Agent)
}
