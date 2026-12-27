package feedback

// The service's rows in server's Postgres, MG-F1's tables (db_migrations_feedback.go; QD-1690): FEEDBACK-SYSTEM.md
// (FB) section 4's append-only log, for the support conversation of `product: urnetwork` (DESIGN-COMPUTE §28.5).
//
//	feedback_entry       one item: FB section 3's six-digit id from feedback_entry_id_seq (100001 on), its network,
//	                     the thread it is filed in (the member; none for the indexer's reports), its sender sidecar,
//	                     tier and agent, the message's SupportBody as posted or the auto tier's report, the
//	                     support:urnetwork version, its status derived from its events, and seq, its last event's
//	feedback_event       the item's events in order (submitted, status, fixed_in, note, followup, linked, merged,
//	                     attachment, deleted), each with the status it left and thread_seq, its place in the member's
//	                     whole conversation, which /v1/events reads by cursor, and who on duty read it (duty.go)
//	feedback_thread      each member's conversation's last thread_seq: its row lock orders the conversation's events,
//	                     so a reader past a cursor never misses one committed later at a lower place
//	feedback_attachment  a message's bundle and files: their sizes, SHA-256 and where the bytes are, in the bucket ops
//	                     names (FeedbackBlobs)
//	feedback_coalesced_ref the sender's retry key for an auto report folded into an existing item
//	feedback_blob_cleanup attachment keys awaiting adoption or confirmed removal (attachment_cleanup.go)
//
// Events carry no signature: QD-1485 (§28.16, the owner's own answer) took FB section 4's sig away, the conversation
// being read in full by the platform and its replies information, never an instruction (§28.10). An entry's text is
// kept only in its row and never reaches a log line: an error here names ids and classes alone.
//
// Every time is the caller's clock, passed in, so a test's fake clock moves retention (FB section 10.4).

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The one product v1 carries (QD-1692): FB section 5's URnetwork thread.
const FeedbackProductUrnetwork = "urnetwork"

// FB section 4's event types: identifiers both ends spell alike (sidecar's supportEventTypes).
const (
	FeedbackEventSubmitted  = "submitted"
	FeedbackEventStatus     = "status"
	FeedbackEventFixedIn    = "fixed_in"
	FeedbackEventNote       = "note"
	FeedbackEventFollowup   = "followup"
	FeedbackEventLinked     = "linked"
	FeedbackEventMerged     = "merged"
	FeedbackEventAttachment = "attachment"
	FeedbackEventDeleted    = "deleted"
)

// FB section 6's statuses.
const (
	FeedbackStatusReceived   = "received"
	FeedbackStatusInProgress = "in_progress"
	FeedbackStatusFixed      = "fixed"
	FeedbackStatusWontFix    = "wont_fix"
	FeedbackStatusClosed     = "closed"
)

// Who wrote an event, as clients see it (FB section 4's by): the person, an agent, support, or the service itself.
const (
	feedbackByPerson  = "person"
	feedbackByAgent   = "agent"
	feedbackBySupport = "support"
	feedbackByService = "service"
)

// What removed an item's bodies.
const (
	feedbackRemovedBySender    = "sender"
	feedbackRemovedByRetention = "retention"
)

// A message's attachment kinds.
const (
	feedbackAttachmentBundle = "bundle"
	feedbackAttachmentFile   = "file"
)

// No such item, or not the caller's: 404 alike (FB section 11).
var errFeedbackNotFound = errors.New("feedback: not found")

// Whether a status with fixed_in is final (FB section 6): wont_fix and closed, and fixed once fixed_in names more
// than next.
func feedbackStatusFinal(status string, fixedIn string) bool {
	switch status {
	case FeedbackStatusWontFix, FeedbackStatusClosed:
		return true
	case FeedbackStatusFixed:
		return fixedIn != "" && fixedIn != "next"
	}
	return false
}

// A release's numbers in value, an SQL text expression, as four integers SQL compares in order; null for what names no
// release. A build's suffix orders nothing.
func feedbackVersionSql(value string) string {
	return "(CASE WHEN " + value + " ~ '" + feedbackVersionPattern.String() + "' THEN (string_to_array(substring(" + value +
		" FROM '[0-9.]+'), '.')::int[] || '{0,0,0}'::int[])[1:4] END)"
}

// Whether a row of feedback_entry is an enumerated report's that came again from a release at or past the one named as
// its fix (FB section 6, item 6). It is read off the row, so the item keeps its status, and a developer who reopens
// it ends it.
var feedbackRegressedSql = "(status = '" + FeedbackStatusFixed + "' AND body_removed_time IS NULL AND coalesce(" +
	feedbackVersionSql("client_version") + " >= " + feedbackVersionSql("fixed_in") + ", false))"

// An entry id as FB section 3 writes it on the wire.
func feedbackEntryText(entryId int64) string {
	return strconv.FormatInt(entryId, 10)
}

// FB section 8's fingerprint of an enumerated report: f_ and 16 hex of SHA-256 over its enumerated fields alone.
func feedbackFingerprint(product string, component string, code string) string {
	digest := sha256.Sum256([]byte(product + "\x00" + component + "\x00" + code))
	return fmt.Sprintf("f_%x", digest[:8])
}

// What a post, a lookup or a status read answers (FB section 12; the device's supportEntryAnswer).
type FeedbackAnswer struct {
	Id     string `json:"id"`
	Status string `json:"status"`
	// the message's own event, for a post; the entry's last, for a status read
	Seq       int     `json:"seq"`
	Replayed  bool    `json:"replayed"`
	Coalesced bool    `json:"coalesced"`
	FixedIn   *string `json:"fixed_in"`
	Final     bool    `json:"final"`
	Board     *string `json:"board"`
}

// Whom an event's push hint goes to once it is committed.
type feedbackHintTarget struct {
	NetworkId server.Id
	// the thread's member, nil for none
	MemberId *server.Id
	// the item's sender, hinted itself when it is a tagged sidecar
	SenderSidecarId server.Id
	SenderTagged    bool
	EntryId         int64
	Seq             int
}

// A message as the service files it: its sender from the token, its fields from the body.
type feedbackMessage struct {
	Caller    *FeedbackCaller
	Tier      string
	ClientRef string
	Kind      string
	Person    bool
	Agent     string
	Where     string
	Tainted   bool
	Approved  string
	// the support:urnetwork version it went under
	Disclosure int
	// the SupportBody as posted
	Body []byte
}

// An enumerated report as the service files it.
type feedbackReport struct {
	Caller      *FeedbackCaller
	ClientRef   string
	Fingerprint string
	Person      bool
	Agent       string
	Disclosure  int
	// FB section 10.3's report and client fields, as checked
	Report         json.RawMessage
	ClientVersion  string
	ClientOs       string
	ClientArch     string
	Harness        string
	HarnessVersion string
}

// One event as /v1/events sends it (FB section 4; the device's SupportServiceEvent).
type FeedbackEventOut struct {
	ThreadSeq int64     `json:"-"`
	Entry     string    `json:"entry"`
	Seq       int       `json:"seq"`
	Type      string    `json:"type"`
	Status    string    `json:"status"`
	FixedIn   string    `json:"fixed_in,omitempty"`
	Final     bool      `json:"final"`
	Note      string    `json:"note,omitempty"`
	Body      string    `json:"body,omitempty"`
	By        string    `json:"by"`
	Agent     string    `json:"agent,omitempty"`
	Tier      string    `json:"tier,omitempty"`
	ClientRef string    `json:"client_ref,omitempty"`
	At        time.Time `json:"at"`
	// an enumerated report's own fields, sent as a message's body is
	Report *sidecar.SupportReportFields `json:"report,omitempty"`
}

// An attachment a message declares, as its body lists it.
type feedbackDeclaredAttachment struct {
	Kind      string
	Sha256Hex string
	ByteCount int64
}

// The service's Postgres rows. The zero value is ready; safe for concurrent use.
type FeedbackStore struct{}

// The store over the process's main pool.
func NewFeedbackStore() *FeedbackStore {
	return &FeedbackStore{}
}

// Runs do in a transaction, answering what it raised as an error. do may run again on a transient error, so it sets
// its results from nothing each time.
func feedbackTx(ctx context.Context, do func(tx server.PgTx), options ...any) (returnErr error) {
	server.HandleError(func() {
		server.Tx(ctx, do, options...)
	}, func(err error) {
		// the store's words, which carry ids and never a body
		returnErr = fmt.Errorf("feedback store: %w", err)
	})
	return
}

// Network limits, a retry and the write that consumes the allowance share one transaction across hosts.
// Read committed lets a waiter see its predecessor after taking the network lock. The callback returns
// a refusal only before changing rows. Any database error aborts the transaction through feedbackTx.
func feedbackSubmissionTx(ctx context.Context, networkId server.Id, submit func(tx server.PgTx) error) error {
	var refusal error
	err := feedbackTx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", "feedback/"+networkId.String()))
		refusal = submit(tx)
	}, server.TxReadCommitted)
	if err != nil {
		return err
	}
	return refusal
}

// Runs do on a connection, answering what it raised as an error.
func feedbackDb(ctx context.Context, do func(conn server.PgConn)) (returnErr error) {
	server.HandleError(func() {
		server.Db(ctx, do)
	}, func(err error) {
		returnErr = fmt.Errorf("feedback store: %w", err)
	})
	return
}

// The next place in member's conversation, holding its row until the transaction ends, so the conversation's events
// commit in their places' order. nil for an item in no thread.
func feedbackNextThreadSeq(ctx context.Context, tx server.PgTx, product string, memberId *server.Id) *int64 {
	if memberId == nil {
		return nil
	}
	var threadSeq int64
	server.Raise(tx.QueryRow(
		ctx,
		`
			INSERT INTO feedback_thread (product, member_id, thread_seq)
			VALUES ($1, $2, 1)
			ON CONFLICT (product, member_id) DO UPDATE
			SET thread_seq = feedback_thread.thread_seq + 1
			RETURNING thread_seq
		`,
		product,
		memberId,
	).Scan(&threadSeq))
	return &threadSeq
}

// The row an event writes.
type feedbackEventRow struct {
	EntryId         int64
	Seq             int
	Product         string
	MemberId        *server.Id
	Type            string
	Status          string
	FromStatus      *string
	FixedIn         *string
	CloseReason     *string
	Final           bool
	By              string
	SenderSidecarId *server.Id
	Tier            *string
	Agent           *string
	ClientRef       *string
	Body            []byte
	Note            *string
	TriageAuthor    *string
	TriageWriteId   *string
	Time            time.Time
}

// Appends row, taking its place in the member's conversation.
func feedbackInsertEvent(ctx context.Context, tx server.PgTx, row *feedbackEventRow) {
	threadSeq := feedbackNextThreadSeq(ctx, tx, row.Product, row.MemberId)
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO feedback_event (
				entry_id,
				seq,
				product,
				member_id,
				thread_seq,
				event_type,
				status,
				from_status,
				fixed_in,
				close_reason,
				final,
				by_role,
				sender_sidecar_id,
				tier,
				agent,
				client_ref,
				body,
				note,
				triage_author,
				triage_write_id,
				create_time,
				duty_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22)
		`,
		row.EntryId,
		row.Seq,
		row.Product,
		row.MemberId,
		threadSeq,
		row.Type,
		row.Status,
		row.FromStatus,
		row.FixedIn,
		row.CloseReason,
		row.Final,
		row.By,
		row.SenderSidecarId,
		row.Tier,
		row.Agent,
		row.ClientRef,
		row.Body,
		row.Note,
		row.TriageAuthor,
		row.TriageWriteId,
		row.Time.UTC(),
		feedbackDutyTime(row),
	))
}

// A nil for an empty string.
func feedbackOptional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// The message a sender's client_ref made, an item or a follow-up of one: its entry, the message's seq and the
// entry's status now. ok is false when the sender posted none under it.
func feedbackReplay(ctx context.Context, tx server.PgTx, senderSidecarId server.Id, clientRef string) (answer *FeedbackAnswer, ok bool) {
	var entryId int64
	var seq int
	var status string
	var fixedIn *string
	var finalTime *time.Time
	result, err := tx.Query(
		ctx,
		`
			SELECT feedback_entry.entry_id, 1, feedback_entry.status, feedback_entry.fixed_in, feedback_entry.final_time
			FROM feedback_entry
			WHERE feedback_entry.sender_sidecar_id = $1 AND feedback_entry.client_ref = $2
			UNION ALL
			SELECT feedback_event.entry_id, feedback_event.seq, feedback_entry.status, feedback_entry.fixed_in, feedback_entry.final_time
			FROM feedback_event
			INNER JOIN feedback_entry ON feedback_entry.entry_id = feedback_event.entry_id
			WHERE feedback_event.sender_sidecar_id = $1 AND feedback_event.client_ref = $2 AND feedback_event.event_type = $3
			UNION ALL
			SELECT replay.entry_id, replay.seq, entry.status, entry.fixed_in, entry.final_time
			FROM feedback_coalesced_ref AS replay
			INNER JOIN feedback_entry AS entry ON entry.entry_id = replay.entry_id
			WHERE replay.sender_sidecar_id = $1 AND replay.client_ref = $2
			LIMIT 1
		`,
		senderSidecarId,
		clientRef,
		FeedbackEventFollowup,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&entryId, &seq, &status, &fixedIn, &finalTime))
			ok = true
		}
	})
	if !ok {
		return nil, false
	}
	return &FeedbackAnswer{
		Id:       feedbackEntryText(entryId),
		Status:   status,
		Seq:      seq,
		Replayed: true,
		FixedIn:  fixedIn,
		Final:    finalTime != nil,
	}, true
}

// Files a new item of the conversation: tiers human, released and agent, in the caller's thread. A client_ref the
// sender posted before answers that message, replayed. target is nil for a replay, which hints nothing.
func (self *FeedbackStore) CreateMessage(ctx context.Context, limits *feedbackLimits, message *feedbackMessage, now time.Time) (answer *FeedbackAnswer, target *feedbackHintTarget, returnErr error) {
	caller := message.Caller
	returnErr = feedbackSubmissionTx(ctx, caller.NetworkId, func(tx server.PgTx) error {
		answer, target = nil, nil
		if replayed, ok := feedbackReplay(ctx, tx, caller.SidecarId, message.ClientRef); ok {
			answer = replayed
			return nil
		}
		if err := limits.checkMessageInTx(ctx, tx, caller, message.Person, message.Agent, now); err != nil {
			return err
		}

		var entryId int64
		server.Raise(tx.QueryRow(ctx, `SELECT nextval('feedback_entry_id_seq')`).Scan(&entryId))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO feedback_entry (
					entry_id,
					product,
					network_id,
					member_id,
					sender_sidecar_id,
					sender_tagged,
					sender_person,
					tier,
					kind,
					agent,
					agent_where,
					tainted,
					approved,
					client_ref,
					body,
					disclosure,
					status,
					seq,
					create_time,
					update_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, 1, $18, $18)
			`,
			entryId,
			FeedbackProductUrnetwork,
			caller.NetworkId,
			caller.MemberId,
			caller.SidecarId,
			caller.Tagged,
			message.Person,
			message.Tier,
			feedbackOptional(message.Kind),
			feedbackOptional(message.Agent),
			feedbackOptional(message.Where),
			message.Tainted,
			feedbackOptional(message.Approved),
			message.ClientRef,
			message.Body,
			message.Disclosure,
			FeedbackStatusReceived,
			now.UTC(),
		))
		by := feedbackByAgent
		if message.Person {
			by = feedbackByPerson
		}
		sidecarId := caller.SidecarId
		feedbackInsertEvent(ctx, tx, &feedbackEventRow{
			EntryId:         entryId,
			Seq:             1,
			Product:         FeedbackProductUrnetwork,
			MemberId:        caller.MemberId,
			Type:            FeedbackEventSubmitted,
			Status:          FeedbackStatusReceived,
			By:              by,
			SenderSidecarId: &sidecarId,
			Tier:            feedbackOptional(message.Tier),
			Agent:           feedbackOptional(message.Agent),
			ClientRef:       feedbackOptional(message.ClientRef),
			Time:            now,
		})
		answer = &FeedbackAnswer{Id: feedbackEntryText(entryId), Status: FeedbackStatusReceived, Seq: 1}
		target = &feedbackHintTarget{
			NetworkId:       caller.NetworkId,
			MemberId:        caller.MemberId,
			SenderSidecarId: caller.SidecarId,
			SenderTagged:    caller.Tagged,
			EntryId:         entryId,
			Seq:             1,
		}
		return nil
	})
	return
}

// Files an enumerated report (FB section 10.3): a client_ref the sender posted before answers that report, replayed;
// a fingerprint the network reported before coalesces into its item, its occurrences counted (FB section 8); else a
// new item, in the caller's thread, or in none for the indexer's.
func (self *FeedbackStore) CreateReport(ctx context.Context, limits *feedbackLimits, report *feedbackReport, now time.Time) (answer *FeedbackAnswer, target *feedbackHintTarget, returnErr error) {
	caller := report.Caller
	returnErr = feedbackSubmissionTx(ctx, caller.NetworkId, func(tx server.PgTx) error {
		answer, target = nil, nil
		if replayed, ok := feedbackReplay(ctx, tx, caller.SidecarId, report.ClientRef); ok {
			answer = replayed
			return nil
		}
		if err := feedbackPauseInTx(ctx, tx, caller.NetworkId, report.Agent); err != nil {
			return err
		}
		var entryId int64
		var seq int
		var status string
		var fixedIn *string
		var finalTime *time.Time
		coalesced := false
		result, err := tx.Query(
			ctx,
			`
				SELECT entry_id, seq, status, fixed_in, final_time
				FROM feedback_entry
				WHERE network_id = $1 AND fingerprint = $2 AND body_removed_time IS NULL
				ORDER BY entry_id DESC
				LIMIT 1
				FOR UPDATE
			`,
			caller.NetworkId,
			report.Fingerprint,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&entryId, &seq, &status, &fixedIn, &finalTime))
				coalesced = true
			}
		})
		if coalesced {
			server.RaisePgResult(tx.Exec(ctx, `
				INSERT INTO feedback_coalesced_ref (sender_sidecar_id, client_ref, entry_id, seq, create_time)
				VALUES ($1, $2, $3, $4, $5)
			`, caller.SidecarId, report.ClientRef, entryId, seq, now.UTC()))
			// the item keeps the latest release that reported it, whichever device is last (feedbackRegressedSql)
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE feedback_entry
					SET occurrence_count = occurrence_count + 1, update_time = $2,
						client_version = CASE
							WHEN coalesce(`+feedbackVersionSql("$3::text")+` > `+feedbackVersionSql("client_version")+`,
								`+feedbackVersionSql("$3::text")+` IS NOT NULL)
							THEN $3::text ELSE client_version END
					WHERE entry_id = $1
				`,
				entryId,
				now.UTC(),
				report.ClientVersion,
			))
			answer = &FeedbackAnswer{
				Id:        feedbackEntryText(entryId),
				Status:    status,
				Seq:       seq,
				Coalesced: true,
				FixedIn:   fixedIn,
				Final:     finalTime != nil,
			}
			return nil
		}
		if err := limits.checkNewReportInTx(ctx, tx, caller, report.Agent, now); err != nil {
			return err
		}
		server.Raise(tx.QueryRow(ctx, `SELECT nextval('feedback_entry_id_seq')`).Scan(&entryId))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO feedback_entry (
					entry_id,
					product,
					network_id,
					member_id,
					sender_sidecar_id,
					sender_tagged,
					sender_person,
					tier,
					agent,
					client_ref,
					report,
					fingerprint,
					occurrence_count,
					disclosure,
					client_version,
					client_os,
					client_arch,
					harness,
					harness_version,
					status,
					seq,
					create_time,
					update_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, 1, $13, $14, $15, $16, $17, $18, $19, 1, $20, $20)
			`,
			entryId,
			FeedbackProductUrnetwork,
			caller.NetworkId,
			caller.MemberId,
			caller.SidecarId,
			caller.Tagged,
			report.Person,
			string(sidecar.SupportTierAuto),
			feedbackOptional(report.Agent),
			report.ClientRef,
			[]byte(report.Report),
			report.Fingerprint,
			report.Disclosure,
			feedbackOptional(report.ClientVersion),
			feedbackOptional(report.ClientOs),
			feedbackOptional(report.ClientArch),
			feedbackOptional(report.Harness),
			feedbackOptional(report.HarnessVersion),
			FeedbackStatusReceived,
			now.UTC(),
		))
		by := feedbackByAgent
		if report.Person {
			by = feedbackByPerson
		}
		sidecarId := caller.SidecarId
		tier := string(sidecar.SupportTierAuto)
		feedbackInsertEvent(ctx, tx, &feedbackEventRow{
			EntryId:         entryId,
			Seq:             1,
			Product:         FeedbackProductUrnetwork,
			MemberId:        caller.MemberId,
			Type:            FeedbackEventSubmitted,
			Status:          FeedbackStatusReceived,
			By:              by,
			SenderSidecarId: &sidecarId,
			Tier:            &tier,
			Agent:           feedbackOptional(report.Agent),
			ClientRef:       feedbackOptional(report.ClientRef),
			Time:            now,
		})
		answer = &FeedbackAnswer{Id: feedbackEntryText(entryId), Status: FeedbackStatusReceived, Seq: 1}
		target = &feedbackHintTarget{
			NetworkId:       caller.NetworkId,
			MemberId:        caller.MemberId,
			SenderSidecarId: caller.SidecarId,
			SenderTagged:    caller.Tagged,
			EntryId:         entryId,
			Seq:             1,
		}
		return nil
	})
	return
}

// An item's row as a caller's read and write see it.
type feedbackEntryHead struct {
	EntryId         int64
	Product         string
	NetworkId       server.Id
	MemberId        *server.Id
	SenderSidecarId server.Id
	SenderTagged    bool
	Tier            string
	Status          string
	FixedIn         *string
	FinalTime       *time.Time
	CloseReason     *string
	Seq             int
	Body            []byte
	BodyRemoved     bool
}

// The item's head, locked for this transaction when lock is set; ok is false for no such item.
func feedbackEntryHeadOf(ctx context.Context, tx server.PgTx, entryId int64, lock bool) (head *feedbackEntryHead, ok bool) {
	query := `
		SELECT entry_id, product, network_id, member_id, sender_sidecar_id, sender_tagged, tier, status, fixed_in,
			final_time, close_reason, seq, body, body_removed_time IS NOT NULL
		FROM feedback_entry
		WHERE entry_id = $1
	`
	if lock {
		query += ` FOR UPDATE`
	}
	result, err := tx.Query(ctx, query, entryId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			head = &feedbackEntryHead{}
			server.Raise(result.Scan(
				&head.EntryId,
				&head.Product,
				&head.NetworkId,
				&head.MemberId,
				&head.SenderSidecarId,
				&head.SenderTagged,
				&head.Tier,
				&head.Status,
				&head.FixedIn,
				&head.FinalTime,
				&head.CloseReason,
				&head.Seq,
				&head.Body,
				&head.BodyRemoved,
			))
			ok = true
		}
	})
	return
}

// The route checks send or read permission. Every operation on someone
// else's entry also requires explicit member scope, even for a partial grant.
func feedbackCallerOwnsEntry(caller *FeedbackCaller, head *feedbackEntryHead) bool {
	if head.SenderSidecarId == caller.SidecarId {
		return true
	}
	return caller.MemberId != nil && head.MemberId != nil && *caller.MemberId == *head.MemberId &&
		caller.Has(sidecar.AclFeedbackScopeReadMember)
}

// Appends the next event to a locked item, raising its seq and moving its status as row says; answers the event's
// seq.
func feedbackAppend(ctx context.Context, tx server.PgTx, head *feedbackEntryHead, row *feedbackEventRow) int {
	// A follow-up, attachment or deletion carries a final item's reason forward.
	if row.Status == head.Status && row.CloseReason == nil {
		row.CloseReason = head.CloseReason
	}
	seq := head.Seq + 1
	finalTime := head.FinalTime
	if row.Final && finalTime == nil {
		finalTime = &row.Time
	} else if !row.Final {
		finalTime = nil
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE feedback_entry
			SET seq = $2, status = $3, fixed_in = $4, close_reason = $5, final_time = $6, update_time = $7
			WHERE entry_id = $1
		`,
		head.EntryId,
		seq,
		row.Status,
		row.FixedIn,
		row.CloseReason,
		finalTime,
		row.Time.UTC(),
	))
	row.EntryId = head.EntryId
	row.Seq = seq
	row.Product = head.Product
	row.MemberId = head.MemberId
	feedbackInsertEvent(ctx, tx, row)
	head.Seq = seq
	head.Status = row.Status
	head.FixedIn = row.FixedIn
	head.CloseReason = row.CloseReason
	head.FinalTime = finalTime
	return seq
}

// The target of a hint for an event of head.
func feedbackTargetOf(head *feedbackEntryHead, seq int) *feedbackHintTarget {
	return &feedbackHintTarget{
		NetworkId:       head.NetworkId,
		MemberId:        head.MemberId,
		SenderSidecarId: head.SenderSidecarId,
		SenderTagged:    head.SenderTagged,
		EntryId:         head.EntryId,
		Seq:             seq,
	}
}

// Appends a message continuing an item, open or final, as a followup event that leaves its status (FB section 6):
// its member's devices continue any item of the thread, a tagged sidecar its own. A client_ref the sender posted
// before answers that message, replayed.
func (self *FeedbackStore) Followup(ctx context.Context, limits *feedbackLimits, entryId int64, message *feedbackMessage, now time.Time) (answer *FeedbackAnswer, target *feedbackHintTarget, returnErr error) {
	caller := message.Caller
	returnErr = feedbackSubmissionTx(ctx, caller.NetworkId, func(tx server.PgTx) error {
		answer, target = nil, nil
		if replayed, ok := feedbackReplay(ctx, tx, caller.SidecarId, message.ClientRef); ok {
			if replayed.Id != feedbackEntryText(entryId) {
				return errFeedbackNotFound
			}
			answer = replayed
			return nil
		}
		head, ok := feedbackEntryHeadOf(ctx, tx, entryId, true)
		if !ok || head.BodyRemoved || !feedbackCallerOwnsEntry(caller, head) || head.Tier == string(sidecar.SupportTierAuto) {
			return errFeedbackNotFound
		}
		if err := limits.checkMessageInTx(ctx, tx, caller, message.Person, message.Agent, now); err != nil {
			return err
		}
		by := feedbackByAgent
		if message.Person {
			by = feedbackByPerson
		}
		sidecarId := caller.SidecarId
		seq := feedbackAppend(ctx, tx, head, &feedbackEventRow{
			Type:            FeedbackEventFollowup,
			Status:          head.Status,
			FixedIn:         head.FixedIn,
			Final:           head.FinalTime != nil,
			By:              by,
			SenderSidecarId: &sidecarId,
			Tier:            feedbackOptional(message.Tier),
			Agent:           feedbackOptional(message.Agent),
			ClientRef:       feedbackOptional(message.ClientRef),
			Body:            message.Body,
			Time:            now,
		})
		answer = &FeedbackAnswer{
			Id:      feedbackEntryText(entryId),
			Status:  head.Status,
			Seq:     seq,
			FixedIn: head.FixedIn,
			Final:   head.FinalTime != nil,
		}
		target = feedbackTargetOf(head, seq)
		return nil
	})
	return
}

// The body a sender's message under clientRef went with, on entryId: the item's own or a follow-up's. ok is false for
// none.
func feedbackMessageBody(ctx context.Context, tx server.PgTx, entryId int64, senderSidecarId server.Id, clientRef string) (body []byte, ok bool) {
	result, err := tx.Query(
		ctx,
		`
			SELECT body FROM feedback_entry
			WHERE entry_id = $1 AND sender_sidecar_id = $2 AND client_ref = $3 AND body_removed_time IS NULL
			UNION ALL
			SELECT feedback_event.body FROM feedback_event
			INNER JOIN feedback_entry ON feedback_entry.entry_id = feedback_event.entry_id
			WHERE feedback_event.entry_id = $1 AND feedback_event.sender_sidecar_id = $2 AND feedback_event.client_ref = $3 AND
				feedback_event.event_type = $4 AND feedback_entry.body_removed_time IS NULL
			LIMIT 1
		`,
		entryId,
		senderSidecarId,
		clientRef,
		FeedbackEventFollowup,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&body))
			ok = body != nil
		}
	})
	return
}

// The attachment a message's body declares at index: 0 its bundle, from 1 its files.
func feedbackDeclared(body []byte, index int) (*feedbackDeclaredAttachment, bool) {
	parsed := &sidecar.SupportBody{}
	if err := json.Unmarshal(body, parsed); err != nil {
		return nil, false
	}
	if index == 0 {
		if parsed.Bundle == nil {
			return nil, false
		}
		return &feedbackDeclaredAttachment{Kind: feedbackAttachmentBundle, Sha256Hex: parsed.Bundle.Sha256, ByteCount: parsed.Bundle.Bytes}, true
	}
	if len(parsed.Files) < index || parsed.Files[index-1] == nil {
		return nil, false
	}
	file := parsed.Files[index-1]
	return &feedbackDeclaredAttachment{Kind: feedbackAttachmentFile, Sha256Hex: file.Sha256, ByteCount: file.Bytes}, true
}

// What an attachment's post brings.
type feedbackAttachmentPost struct {
	Caller    *FeedbackCaller
	EntryId   int64
	Key       string
	ClientRef string
	Index     int
	// From the stored message, never the upload request.
	Agent       string
	ContentType string
	ByteCount   int64
	Sha256      []byte
}

// The declared attachment a post names, checked as the store holds the message: errFeedbackNotFound for no such item
// or message of the caller's, errFeedbackAttachment for one the message did not declare. replayed answers a key the
// item holds already.
func (self *FeedbackStore) AttachmentDeclared(ctx context.Context, post *feedbackAttachmentPost) (declared *feedbackDeclaredAttachment, replayed *FeedbackAnswer, returnErr error) {
	var refusal error
	returnErr = feedbackTx(ctx, func(tx server.PgTx) {
		declared, replayed, refusal = nil, nil, nil
		head, ok := feedbackEntryHeadOf(ctx, tx, post.EntryId, false)
		if !ok || !feedbackCallerOwnsEntry(post.Caller, head) {
			refusal = errFeedbackNotFound
			return
		}
		var seq int
		found := false
		result, err := tx.Query(
			ctx,
			`SELECT seq FROM feedback_attachment WHERE entry_id = $1 AND attachment_key = $2`,
			post.EntryId,
			post.Key,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&seq))
				found = true
			}
		})
		if found {
			replayed = &FeedbackAnswer{Id: feedbackEntryText(post.EntryId), Status: head.Status, Seq: seq, Replayed: true, FixedIn: head.FixedIn, Final: head.FinalTime != nil}
			return
		}
		body, ok := feedbackMessageBody(ctx, tx, post.EntryId, post.Caller.SidecarId, post.ClientRef)
		if !ok {
			refusal = errFeedbackNotFound
			return
		}
		post.Agent, refusal = feedbackAttachmentAgent(ctx, tx, post.Caller.NetworkId, body)
		if refusal != nil {
			return
		}
		declared, ok = feedbackDeclared(body, post.Index)
		if !ok {
			declared = nil
			refusal = errFeedbackAttachment
		}
	})
	if returnErr == nil && refusal != nil {
		returnErr = refusal
	}
	return
}

// An attachment a message did not declare, or whose bytes differ from what it declared: 422.
var errFeedbackAttachment = errors.New("feedback: attachment not as declared")

// The newest bundle the network sent after since, nil for none (FB section 9: one a network every 5 minutes).
func feedbackBundleSinceInTx(ctx context.Context, tx server.PgTx, networkId server.Id, since time.Time) *time.Time {
	var last *time.Time
	server.Raise(tx.QueryRow(ctx,
		`
				SELECT max(feedback_attachment.create_time)
				FROM feedback_attachment
				INNER JOIN feedback_entry ON feedback_entry.entry_id = feedback_attachment.entry_id
				WHERE feedback_entry.network_id = $1 AND feedback_attachment.attachment_kind = $2 AND
					$3 < feedback_attachment.create_time
			`,
		networkId,
		feedbackAttachmentBundle,
		since.UTC(),
	).Scan(&last))
	return last
}

// Records an attachment whose bytes are at blobKey, with its attachment event. A key the item holds already answers
// its first event, replayed.
func (self *FeedbackStore) AddAttachment(ctx context.Context, limits *feedbackLimits, post *feedbackAttachmentPost, kind string, blobKey string, now time.Time) (answer *FeedbackAnswer, target *feedbackHintTarget, returnErr error) {
	returnErr = feedbackSubmissionTx(ctx, post.Caller.NetworkId, func(tx server.PgTx) error {
		answer, target = nil, nil
		head, ok := feedbackEntryHeadOf(ctx, tx, post.EntryId, true)
		if !ok || !feedbackCallerOwnsEntry(post.Caller, head) {
			return errFeedbackNotFound
		}
		var seq int
		found := false
		result, err := tx.Query(
			ctx,
			`SELECT seq FROM feedback_attachment WHERE entry_id = $1 AND attachment_key = $2`,
			post.EntryId,
			post.Key,
		)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&seq))
				found = true
			}
		})
		if found {
			answer = &FeedbackAnswer{Id: feedbackEntryText(post.EntryId), Status: head.Status, Seq: seq, Replayed: true, FixedIn: head.FixedIn, Final: head.FinalTime != nil}
			return nil
		}
		// The sender may have deleted the item while the bucket write ran.
		if head.BodyRemoved {
			return errFeedbackNotFound
		}
		// A retention sweep can expire the message key while the bucket upload runs.
		if _, ok := feedbackMessageBody(ctx, tx, post.EntryId, post.Caller.SidecarId, post.ClientRef); !ok {
			return errFeedbackNotFound
		}
		if err := feedbackPauseInTx(ctx, tx, post.Caller.NetworkId, post.Agent); err != nil {
			return err
		}
		if kind == feedbackAttachmentBundle {
			if err := limits.checkBundleInTx(ctx, tx, post.Caller.NetworkId, now); err != nil {
				return err
			}
		}
		if !feedbackAdoptUploadInTx(ctx, tx, blobKey) {
			return errFeedbackNotFound
		}
		sidecarId := post.Caller.SidecarId
		seq = feedbackAppend(ctx, tx, head, &feedbackEventRow{
			Type:            FeedbackEventAttachment,
			Status:          head.Status,
			FixedIn:         head.FixedIn,
			Final:           head.FinalTime != nil,
			By:              feedbackByService,
			SenderSidecarId: &sidecarId,
			ClientRef:       feedbackOptional(post.ClientRef),
			Time:            now,
		})
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO feedback_attachment (
					entry_id,
					attachment_key,
					seq,
					attachment_kind,
					content_type,
					byte_count,
					sha256,
					blob_key,
					create_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			`,
			post.EntryId,
			post.Key,
			seq,
			kind,
			post.ContentType,
			post.ByteCount,
			post.Sha256,
			blobKey,
			now.UTC(),
		))
		answer = &FeedbackAnswer{Id: feedbackEntryText(post.EntryId), Status: head.Status, Seq: seq, FixedIn: head.FixedIn, Final: head.FinalTime != nil}
		target = feedbackTargetOf(head, seq)
		return nil
	})
	return
}

// The items the caller's client_ref made, its own posts alone, for an outbox that lost its answer (Appendix J).
func (self *FeedbackStore) LookupClientRef(ctx context.Context, caller *FeedbackCaller, clientRef string) (answers []*FeedbackAnswer, returnErr error) {
	returnErr = feedbackTx(ctx, func(tx server.PgTx) {
		answers = []*FeedbackAnswer{}
		if replayed, ok := feedbackReplay(ctx, tx, caller.SidecarId, clientRef); ok {
			replayed.Replayed = false
			answers = append(answers, replayed)
		}
	})
	return
}

// The item's status now, with its last seq, for the caller who reads it (FB section 12's ETag); errFeedbackNotFound
// alike for missing and not-yours.
func (self *FeedbackStore) Status(ctx context.Context, caller *FeedbackCaller, entryId int64) (answer *FeedbackAnswer, returnErr error) {
	missing := false
	returnErr = feedbackTx(ctx, func(tx server.PgTx) {
		answer, missing = nil, false
		head, ok := feedbackEntryHeadOf(ctx, tx, entryId, false)
		if !ok || !feedbackCallerOwnsEntry(caller, head) {
			missing = true
			return
		}
		answer = &FeedbackAnswer{Id: feedbackEntryText(entryId), Status: head.Status, Seq: head.Seq, FixedIn: head.FixedIn, Final: head.FinalTime != nil}
	})
	if returnErr == nil && missing {
		returnErr = errFeedbackNotFound
	}
	return
}

// Removes the item's bodies and attachments, keeping its id and status, with a deleted event (FB section 10.4): its
// member's devices delete any item of their thread, a tagged sidecar its own. Answers the attachments' blob keys,
// which the caller removes once the rows say so. An item deleted before answers as it stands.
func (self *FeedbackStore) Delete(ctx context.Context, caller *FeedbackCaller, entryId int64, now time.Time) (answer *FeedbackAnswer, blobKeys []string, target *feedbackHintTarget, returnErr error) {
	missing := false
	returnErr = feedbackTx(ctx, func(tx server.PgTx) {
		answer, blobKeys, target, missing = nil, []string{}, nil, false
		head, ok := feedbackEntryHeadOf(ctx, tx, entryId, true)
		if !ok || !feedbackCallerOwnsEntry(caller, head) {
			missing = true
			return
		}
		if head.BodyRemoved {
			answer = &FeedbackAnswer{Id: feedbackEntryText(entryId), Status: head.Status, Seq: head.Seq, Replayed: true, FixedIn: head.FixedIn, Final: head.FinalTime != nil}
			return
		}
		blobKeys = feedbackRemoveBodies(ctx, tx, entryId, feedbackRemovedBySender, true, now)
		feedbackQueueRemovalInTx(ctx, tx, blobKeys, now)
		sidecarId := caller.SidecarId
		seq := feedbackAppend(ctx, tx, head, &feedbackEventRow{
			Type:            FeedbackEventDeleted,
			Status:          head.Status,
			FixedIn:         head.FixedIn,
			Final:           head.FinalTime != nil,
			By:              feedbackByService,
			SenderSidecarId: &sidecarId,
			Time:            now,
		})
		answer = &FeedbackAnswer{Id: feedbackEntryText(entryId), Status: head.Status, Seq: seq, FixedIn: head.FixedIn, Final: head.FinalTime != nil}
		target = feedbackTargetOf(head, seq)
	})
	if returnErr == nil && missing {
		returnErr = errFeedbackNotFound
	}
	return
}

// Clear the item's messages and support replies, with who on duty read them, and take what still waited off the duty's
// list. When requested, revoke access to its attachments and return their keys.
func feedbackRemoveBodies(ctx context.Context, tx server.PgTx, entryId int64, by string, files bool, now time.Time) []string {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE feedback_entry
			SET body = NULL, report = NULL, body_removed_time = $2, removed_by = $3
			WHERE entry_id = $1
		`,
		entryId,
		now.UTC(),
		by,
	))
	server.RaisePgResult(tx.Exec(
		ctx,
		`UPDATE feedback_event SET body = NULL, note = NULL, triage_author = NULL, triage_write_id = NULL,
			duty_author = NULL, duty_time = coalesce(duty_time, $2)
		 WHERE entry_id = $1`,
		entryId,
		now.UTC(),
	))
	blobKeys := []string{}
	if !files {
		return blobKeys
	}
	result, err := tx.Query(
		ctx,
		`
			UPDATE feedback_attachment
			SET removed_time = $2
			WHERE entry_id = $1 AND removed_time IS NULL
			RETURNING blob_key
		`,
		entryId,
		now.UTC(),
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var blobKey string
			server.Raise(result.Scan(&blobKey))
			blobKeys = append(blobKeys, blobKey)
		}
	})
	return blobKeys
}

// The text of a message's SupportBody, "" for one that holds none or does not parse.
func feedbackBodyText(body []byte) string {
	if len(body) == 0 {
		return ""
	}
	parsed := &struct {
		Text string `json:"text"`
	}{}
	if err := json.Unmarshal(body, parsed); err != nil {
		return ""
	}
	return parsed.Text
}

// An enumerated report's own fields out of what the service keeps of it, nil for a message that is no report.
func feedbackReportFieldsOf(report []byte) *sidecar.SupportReportFields {
	if len(report) == 0 {
		return nil
	}
	parsed := &struct {
		Report *sidecar.SupportReportFields `json:"report"`
	}{}
	if err := json.Unmarshal(report, parsed); err != nil {
		return nil
	}
	return parsed.Report
}

// The events of the caller's conversation past cursor, in their places' order, at most limit: with member, its
// member's whole conversation (scope=member); else its own items' (scope=mine). A body, or an enumerated report's fields
// in its place, is sent only with includeBody,
// and in scope=mine only the caller's own messages' (an agent token never receives a person's body, FB section 12);
// a note's text only with includeNote.
func (self *FeedbackStore) Events(ctx context.Context, caller *FeedbackCaller, member bool, cursor int64, limit int, includeNote bool, includeBody bool) (events []*FeedbackEventOut, returnErr error) {
	if caller.MemberId == nil {
		return []*FeedbackEventOut{}, nil
	}
	returnErr = feedbackDb(ctx, func(conn server.PgConn) {
		events = []*FeedbackEventOut{}
		result, err := conn.Query(
			ctx,
			`
				SELECT
					feedback_event.thread_seq,
					feedback_event.entry_id,
					feedback_event.seq,
					feedback_event.event_type,
					feedback_event.status,
					feedback_event.fixed_in,
					feedback_event.final,
					feedback_event.note,
					CASE WHEN feedback_event.event_type = $6 THEN feedback_entry.body ELSE feedback_event.body END,
					CASE WHEN feedback_event.event_type = $6 THEN feedback_entry.report END,
					feedback_event.by_role,
					feedback_event.agent,
					feedback_event.tier,
					feedback_event.client_ref,
					feedback_event.sender_sidecar_id,
					feedback_event.create_time
				FROM feedback_event
				INNER JOIN feedback_entry ON feedback_entry.entry_id = feedback_event.entry_id
				WHERE
					feedback_event.product = $1 AND
					feedback_event.member_id = $2 AND
					$3 < feedback_event.thread_seq AND
					($4 OR feedback_entry.sender_sidecar_id = $5)
				ORDER BY feedback_event.thread_seq
				LIMIT $7
			`,
			FeedbackProductUrnetwork,
			caller.MemberId,
			cursor,
			member,
			caller.SidecarId,
			FeedbackEventSubmitted,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				event := &FeedbackEventOut{}
				var entryId int64
				var fixedIn, note, agent, tier, clientRef *string
				var body, report []byte
				var senderSidecarId *server.Id
				server.Raise(result.Scan(
					&event.ThreadSeq,
					&entryId,
					&event.Seq,
					&event.Type,
					&event.Status,
					&fixedIn,
					&event.Final,
					&note,
					&body,
					&report,
					&event.By,
					&agent,
					&tier,
					&clientRef,
					&senderSidecarId,
					&event.At,
				))
				event.Entry = feedbackEntryText(entryId)
				event.At = event.At.UTC()
				if fixedIn != nil {
					event.FixedIn = *fixedIn
				}
				if agent != nil {
					event.Agent = *agent
				}
				if tier != nil {
					event.Tier = *tier
				}
				if clientRef != nil {
					event.ClientRef = *clientRef
				}
				if includeNote && note != nil {
					event.Note = *note
				}
				own := senderSidecarId != nil && *senderSidecarId == caller.SidecarId
				if includeBody && (member || own) {
					event.Body = feedbackBodyText(body)
					event.Report = feedbackReportFieldsOf(report)
				}
				events = append(events, event)
			}
		})
	})
	return
}

// What a sender posted in a window, for the limits (FB section 11, §28.14): items and follow-ups, with the oldest's
// time, so a refusal can say when the window frees.
type feedbackCount struct {
	Count  int
	Oldest *time.Time
}

// Messages, new items and follow-ups, after since, so one sent exactly a window ago has left it: a person's in the member's thread, an agent's by name in the
// network, or every agent's in the network.
func feedbackCountMessagesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId *server.Id, person bool, agent string, since time.Time) *feedbackCount {
	count := &feedbackCount{}
	server.Raise(tx.QueryRow(ctx,
		`
				SELECT count(*), min(feedback_event.create_time)
				FROM feedback_event
				INNER JOIN feedback_entry ON feedback_entry.entry_id = feedback_event.entry_id
				WHERE
					feedback_entry.network_id = $1 AND
					feedback_event.event_type IN ($2, $3) AND
					feedback_event.tier IS DISTINCT FROM $4 AND
					$5 < feedback_event.create_time AND
					(
						($6 AND feedback_event.by_role = $7 AND feedback_event.member_id = $8) OR
						(NOT $6 AND feedback_event.by_role = $9 AND ($10 = '' OR feedback_event.agent = $10))
					)
			`,
		networkId,
		FeedbackEventSubmitted,
		FeedbackEventFollowup,
		string(sidecar.SupportTierAuto),
		since.UTC(),
		person,
		feedbackByPerson,
		memberId,
		feedbackByAgent,
		agent,
	).Scan(&count.Count, &count.Oldest))
	return count
}

// New enumerated reports' fingerprints after since: an agent's by reference, or the network's with agent "".
func feedbackCountFingerprintsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, agent string, since time.Time) *feedbackCount {
	count := &feedbackCount{}
	server.Raise(tx.QueryRow(ctx,
		`
				SELECT count(DISTINCT fingerprint), min(create_time)
				FROM feedback_entry
				WHERE
					network_id = $1 AND
					tier = $2 AND
					$3 < create_time AND
					($4 = '' OR agent = $4)
			`,
		networkId,
		string(sidecar.SupportTierAuto),
		since.UTC(),
		agent,
	).Scan(&count.Count, &count.Oldest))
	return count
}

// What one retention pass removed.
type FeedbackSweepResult struct {
	// items whose bodies, follow-ups and files passed BodyRetentionAfterFinal past final
	BodyCount int
	// bundles past BundleRetention
	BundleCount int
	// client_refs past ClientRefRetention
	ClientRefCount int
	// the blobs the removed rows held, for the caller to remove
	BlobKeys []string
}

// One retention pass at now, at most batchCount rows of each kind (FB section 10.4): bodies, follow-ups and files
// 180 days after their item is final, bundles after 7 days, client_refs after 7 days. A row another pass holds is
// skipped, so passes on two hosts do not wait on each other. What a network under a live hold wrote waits for the
// hold's end (§21.9), its bundles too.
func (self *FeedbackStore) Sweep(ctx context.Context, settings *FeedbackSettings, now time.Time) (sweep *FeedbackSweepResult, returnErr error) {
	heldIds := []server.Id{}
	server.HandleError(func() {
		for networkId := range model.HeldNetworkIds(ctx, now) {
			heldIds = append(heldIds, networkId)
		}
	}, func(err error) {
		returnErr = fmt.Errorf("feedback store: %w", err)
	})
	if returnErr != nil {
		return
	}
	returnErr = feedbackTx(ctx, func(tx server.PgTx) {
		sweep = &FeedbackSweepResult{BlobKeys: []string{}}
		pending := feedbackClaimRemovalsInTx(ctx, tx, settings, now)
		entryIds := []int64{}
		result, err := tx.Query(
			ctx,
			`
				SELECT entry_id FROM feedback_entry
				WHERE final_time IS NOT NULL AND final_time < $1 AND body_removed_time IS NULL AND network_id <> ALL($3::uuid[])
				ORDER BY final_time
				LIMIT $2
				FOR UPDATE SKIP LOCKED
			`,
			now.Add(-settings.BodyRetentionAfterFinal).UTC(),
			settings.SweepBatchMaxCount,
			heldIds,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var entryId int64
				server.Raise(result.Scan(&entryId))
				entryIds = append(entryIds, entryId)
			}
		})
		for _, entryId := range entryIds {
			sweep.BlobKeys = append(sweep.BlobKeys, feedbackRemoveBodies(ctx, tx, entryId, feedbackRemovedByRetention, true, now)...)
		}
		sweep.BodyCount = len(entryIds)

		// Once a bundle expires the cleanup queue needs only its object key.
		// Removed files retain a receipt only for the upload retry window.
		// The event sequence remains, without any expired hash or size.
		refBefore := now.Add(-settings.ClientRefRetention).UTC()
		result, err = tx.Query(ctx, `
			DELETE FROM feedback_attachment
			WHERE (entry_id, attachment_key) IN (
				SELECT entry_id, attachment_key FROM feedback_attachment
				WHERE (attachment_kind = $1 AND create_time < $2 AND entry_id NOT IN (SELECT entry_id FROM feedback_entry WHERE network_id = ANY($5::uuid[])))
					OR (removed_time IS NOT NULL AND create_time < $4)
				ORDER BY create_time
				LIMIT $3 FOR UPDATE SKIP LOCKED
			)
			RETURNING blob_key, removed_time IS NULL, entry_id, seq
		`, feedbackAttachmentBundle, now.Add(-settings.BundleRetention).UTC(), settings.SweepBatchMaxCount, refBefore, heldIds)
		bundleEntryIds, bundleSequences := []int64{}, []int32{}
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var blobKey string
				var remove bool
				var entryId int64
				var seq int32
				server.Raise(result.Scan(&blobKey, &remove, &entryId, &seq))
				if remove {
					sweep.BlobKeys = append(sweep.BlobKeys, blobKey)
					sweep.BundleCount++
					bundleEntryIds, bundleSequences = append(bundleEntryIds, entryId), append(bundleSequences, seq)
				}
			}
		})
		// a log that is gone has nothing left to read, so it leaves the duty's list
		server.RaisePgResult(tx.Exec(ctx, `
			UPDATE feedback_event e SET duty_time = $3
			FROM unnest($1::bigint[], $2::integer[]) AS k(entry_id, seq)
			WHERE e.entry_id = k.entry_id AND e.seq = k.seq AND e.duty_time IS NULL
		`, bundleEntryIds, bundleSequences, now.UTC()))

		feedbackQueueRemovalInTx(ctx, tx, sweep.BlobKeys, now)
		sweep.BlobKeys = append(sweep.BlobKeys, pending...)
		sweep.ClientRefCount = feedbackExpireReferencesInTx(ctx, tx, refBefore, settings.SweepBatchMaxCount, false)
		sweep.ClientRefCount += feedbackExpireReferencesInTx(ctx, tx, refBefore, settings.SweepBatchMaxCount, true)
		tag := server.RaisePgResult(tx.Exec(ctx, `
			DELETE FROM feedback_coalesced_ref
			WHERE (sender_sidecar_id, client_ref) IN (
				SELECT sender_sidecar_id, client_ref FROM feedback_coalesced_ref
				WHERE create_time < $1
				LIMIT $2 FOR UPDATE SKIP LOCKED
			)
		`, refBefore, settings.SweepBatchMaxCount))
		sweep.ClientRefCount += int(tag.RowsAffected())
	})
	return
}

// The sidecars of a member, for the support topic's hints alone (§28.9): each sidecar whose client the member owns
// and whose identity is active, from MG0's network_client_owner and MG1's identities. A reading: hint addressing, not
// authorization, so a sidecar this misses catches up at its hourly resync (§6.8). None in a binary without MG0 and
// MG1.
func (self *FeedbackStore) MemberSidecarIds(ctx context.Context, networkId server.Id, memberId server.Id) (sidecarIds []server.Id, returnErr error) {
	sidecarIds = []server.Id{}
	if !server.SidecarMg0Linked() || !server.SidecarMg1Linked() {
		return sidecarIds, nil
	}
	returnErr = feedbackDb(ctx, func(conn server.PgConn) {
		sidecarIds = []server.Id{}
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT sidecar_identity_binding.sidecar_id
				FROM network_client_owner
				INNER JOIN sidecar_identity_binding ON sidecar_identity_binding.client_id = network_client_owner.client_id
				INNER JOIN sidecar_identity ON sidecar_identity.sidecar_id = sidecar_identity_binding.sidecar_id
				WHERE
					network_client_owner.member_id = $1 AND
					sidecar_identity.network_id = $2 AND
					sidecar_identity.status = 'active'
			`,
			memberId,
			networkId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var sidecarId server.Id
				server.Raise(result.Scan(&sidecarId))
				sidecarIds = append(sidecarIds, sidecarId)
			}
		})
	})
	return
}
