package feedback

// GET /v1/events (FEEDBACK-SYSTEM.md section 12, with DESIGN-COMPUTE Appendix J's scope=member): the caller's
// conversation's events past a cursor, server-sent, in their order in the member's conversation (feedback_thread):
//
//	scope=member   a member's device, feedback:read:member: its member's whole conversation, every item its person
//	               and agents filed, a tagged sidecar's of the member's included (§28.5, §28.11)
//	scope=mine     feedback:read:own: the items the token's sidecar sent and their events, a tagged sender's view
//	include=       note, body: support's notes' text and the messages' text, or an enumerated report's fields; a body
//	               in scope=mine only for the caller's own messages, since an agent token never receives a person's
//	               (FB section 12)
//
// Each event is one server-sent event, its id the cursor after it and its data FB section 4's fields as JSON, with no
// signature (QD-1485). A read sends what the store holds past the cursor, at most EventsPageMaxCount, and ends: the
// device reads to the stream's end and takes the next page from its new cursor, woken by the support topic's hint
// (§28.9), so no stream is held open between events. One read a sidecar at a time and 60 a minute a token (FB
// section 11); text is JSON-escaped, so it renders as text, never as markup.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/urnetwork/sidecar"
)

// The scopes /v1/events takes.
const (
	feedbackEventsScopeMember = "member"
	feedbackEventsScopeMine   = "mine"
)

// What include= may name.
const (
	feedbackIncludeNote = "note"
	feedbackIncludeBody = "body"
)

// Serves GET /v1/events for caller.
func (self *FeedbackService) serveEvents(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	query := request.URL.Query()
	member := false
	switch query.Get("scope") {
	case feedbackEventsScopeMember:
		if !caller.Has(sidecar.AclFeedbackScopeReadMember) {
			feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
			return
		}
		member = true
	case feedbackEventsScopeMine:
		if !caller.Has(sidecar.AclFeedbackScopeReadOwn) {
			feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
			return
		}
	default:
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_scope", nil)
		return
	}
	cursor := int64(0)
	if text := query.Get("cursor"); text != "" {
		parsed, err := strconv.ParseInt(text, 10, 64)
		if err != nil || parsed < 0 {
			feedbackWriteError(writer, http.StatusBadRequest, "invalid_cursor", nil)
			return
		}
		cursor = parsed
	}
	includeNote, includeBody := false, false
	if text := query.Get("include"); text != "" {
		for _, part := range strings.Split(text, ",") {
			switch part {
			case feedbackIncludeNote:
				includeNote = true
			case feedbackIncludeBody:
				includeBody = true
			default:
				feedbackWriteError(writer, http.StatusBadRequest, "invalid_include", nil)
				return
			}
		}
	}
	ctx := request.Context()
	if err := self.limits.checkRead(ctx, caller); err != nil {
		self.writeLimitError(writer, err)
		return
	}
	release, err := self.limits.takeStream(ctx, caller)
	if err != nil {
		self.writeLimitError(writer, err)
		return
	}
	defer release()
	events, err := self.store.Events(ctx, caller, member, cursor, self.settings.EventsPageMaxCount, includeNote, includeBody)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	header := writer.Header()
	header.Set("Content-Type", "text/event-stream")
	header.Set("Cache-Control", "no-store")
	header.Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(http.StatusOK)
	flusher, _ := writer.(http.Flusher)
	for _, event := range events {
		data, err := json.Marshal(event)
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(writer, "id: %d\nevent: %s\ndata: %s\n\n", event.ThreadSeq, event.Type, data); err != nil {
			return
		}
	}
	if flusher != nil {
		flusher.Flush()
	}
}
