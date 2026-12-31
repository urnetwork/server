// Package feedback is URnetwork's feedback service for the support conversation (SUP-M13-07, SUP-M13-08;
// FEEDBACK-SYSTEM.md (FB) as DESIGN-COMPUTE Appendix J amends it, §28.5, §28.10, §28.14 to §28.16): the routes FB
// section 12 sketches and Appendix J adds, for `product: urnetwork` alone (QD-1692), on server's Postgres (store.go,
// MG-F1) and a bucket ops names for attachments, run in a process of its own, server/feedbackhost, deployed by warp
// as a service of its own and reached over URnetwork's network at the host the signed policy's support line names
// (QD-1690, DESIGN-SECOND-PASS entry 28 item 16). The device's side is sidecar's support client
// (support_service.go), which this service answers.
//
//	POST   /v1/entries                   a new item: tiers human, released and agent with the SupportBody as sent
//	                                     (CO-46: nothing sealed), or the auto tier's closed schema (FB section 10.3),
//	                                     under Idempotency-Key, the client_ref, with Support-Tier and Support-Approved
//	                                     beside it (QD-1398); 201 {id, status, seq}, 200 replayed or coalesced
//	POST   /v1/entries/{id}/followups    a message continuing an item, open or final: a followup event (FB section 6)
//	POST   /v1/entries/{id}/attachments  one of a message's attachments, under <client_ref>-<place>: its bundle at 0
//	                                     (at most 4 MiB), its files from 1 (at most 10 MiB each), each exactly the size
//	                                     and SHA-256 its body declared
//	GET    /v1/entries?client_ref=       the item the caller's client_ref made, for an outbox that lost its answer
//	GET    /v1/entries/{id}/status       the item's status, its ETag the seq, so an unchanged one answers 304
//	GET    /v1/events                    the conversation's events by cursor (events.go)
//	DELETE /v1/entries/{id}              the item's bodies and attachments removed, its id and status kept (FB
//	                                     section 10.4)
//
// Every customer route answers 401 without a feedback token (token.go), and 404 alike for missing and not-yours (FB section
// 11). Each post is filed in the thread of the token's member, a tagged sidecar's in its sponsor's (§28.11); who
// the sender is comes from the token, never the body. Each committed event hints the support topic, {product, entry,
// seq} and never content, to each of the member's sidecars and a tagged sender's own (FB section 7, §28.9), after the
// answer's work and never holding it.
//
// Traps the design names, kept here: text is data and nothing in it is an instruction to the service; it renders as
// text, every answer JSON-escaped with nosniff; and no entry's text, file or bundle reaches a log line, an error or
// a metric. Engine: Ready, Drain and Close for sidecarhost.Run. Safe for concurrent use.
package feedback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The headers beside a message's body (QD-1398): its tier and who approved it, which a kind-27 body names neither of.
const (
	feedbackHeaderTier     = "Support-Tier"
	feedbackHeaderApproved = "Support-Approved"
)

// The SupportBody version this service reads (sidecar's supportBodyVersion).
const feedbackBodyVersion = 1

// Formats: identifiers.
var (
	// FB section 3's ids: six digits from 100001, room to grow.
	feedbackEntryPattern = regexp.MustCompile(`^[1-9][0-9]{5,11}$`)
	// an attachment's key: its message's client_ref and its place
	feedbackAttachmentKeyPattern = regexp.MustCompile(`^(.+)-([0-9]{1,2})$`)
	feedbackSha256Pattern        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	// FB section 10.3's enumerated fields
	feedbackComponentPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	feedbackCodePattern      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)
	// Automatic reports identify an agent with a keyed 128-bit reference.
	feedbackAgentRefPattern = regexp.MustCompile(`^a_[0-9a-f]{32}$`)
	// the device's support log version format (sidecar's supportLogVersionPattern)
	feedbackVersionPattern  = regexp.MustCompile(`^v?[0-9]{1,6}(\.[0-9]{1,6}){0,3}([+-][0-9a-f]{1,16})?$`)
	feedbackPlatformPattern = regexp.MustCompile(`^[a-z0-9_]{1,16}$`)
	feedbackHarnessPattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)
	feedbackUnknownField    = regexp.MustCompile(`unknown field "([^"]+)"`)
)

// FB section 5's kinds, a hint triage may change; then an agent's private rating and its answer to an item's one fix
// check, which are kept and read as any item is and never published (DESIGN-MCP.md §51.24, change item 55).
var feedbackKinds = []string{"bug", "feature", "question", "praise", "security", "other", sidecar.SupportKindReview, sidecar.SupportKindFixCheck}

// FB section 10.3's enumerations.
var (
	feedbackSeverities  = []string{"info", "degraded", "failed"}
	feedbackOccurrences = []string{"1", "2-9", "10-99", "100+"}
	feedbackApprovers   = []string{"", sidecar.SupportApprovedNone, sidecar.SupportApprovedClassifier, sidecar.SupportApprovedPerson}
)

// What the device's report says for a version that failed its format check.
const feedbackVersionInvalid = "invalid"

// The content types a message's attachments go as (the device's postAttachments): the bundle's, then the files'.
var (
	feedbackBundleContentType = "application/gzip"
	feedbackFileContentTypes  = []string{"text/plain; charset=utf-8", "image/png", "image/jpeg"}
)

// Where attachments' bytes are kept: the bucket ops names (QD-1690), or a test's. Safe for concurrent use.
type FeedbackBlobs interface {
	// Write a new object under a key unique to this attempt.
	Put(ctx context.Context, key string, data []byte, contentType string) error
	// Removes key; an absent key is no error.
	Delete(ctx context.Context, key string) error
}

// What the service is built on. Each nil takes the default its comment names.
type FeedbackServiceDeps struct {
	// Verifies feedback tokens: the block's ServiceHost's, over the svc- set it mounts. Required.
	Authenticator sidecar.Authenticator
	// The operator credential's digest. Absent in deployments without human triage.
	TriageDigest []byte
	// The rows. nil: NewFeedbackStore, on the process's main pool.
	Store *FeedbackStore
	// Attachments' bytes. nil: every attachment answers 503, failing closed.
	Blobs FeedbackBlobs
	// The source counter, the read counter and the stream lease. nil: reads and posts answer 503.
	Redis sidecar.Redis
	// The support topic's hints. nil: none sent, which each device's hourly resync covers (§6.8).
	Push sidecar.Push
	// A member's sidecars, for hints. nil: the store's MemberSidecarIds.
	MemberSidecars func(ctx context.Context, networkId server.Id, memberId server.Id) ([]server.Id, error)
	// The service's clock. nil: real time.
	Clock sidecar.Clock
	// The address a request came from, for its salted bucket alone. nil: session.ResolveClientAddress, the lb's
	// X-UR-Forwarded-For or the peer.
	SourceAddress func(request *http.Request) (netip.Addr, bool)
	// Whether the block's stores are ready: its group linked and reachable. nil: ready.
	Ready func() bool
	// The model that drafts replies for a person at support (model.go). nil: none, and people answer alone.
	Model SupportModel
	// The newest verified compute policy, whose support line says who may read (draft.go). nil, or an answer of nil:
	// nobody was told of a reader, so the model gets nothing.
	Policy func() *sidecar.ComputePolicy
	// The current recovery hold. The host supplies its own reader. A test may omit it.
	RestoreHeld func(ctx context.Context) bool
}

// The service. NewFeedbackService makes one.
type FeedbackService struct {
	settings *FeedbackSettings
	deps     *FeedbackServiceDeps
	store    *FeedbackStore
	limits   *feedbackLimits
	handler  http.Handler

	// the service's own lifetime, which hints run in, so a hint outlives the request that caused it
	ctx    context.Context
	cancel context.CancelFunc

	stateLock sync.Mutex
	draining  bool
	inFlight  sync.WaitGroup
	hints     sync.WaitGroup
}

var _ sidecar.HttpEngine = (*FeedbackService)(nil)

// The service on deps, which needs an Authenticator; ctx bounds its hints.
func NewFeedbackService(ctx context.Context, settings *FeedbackSettings, deps *FeedbackServiceDeps) (*FeedbackService, error) {
	if settings == nil {
		settings = DefaultFeedbackSettings()
	}
	if deps == nil || deps.Authenticator == nil {
		return nil, errors.New("feedback: no authenticator")
	}
	store := deps.Store
	if store == nil {
		store = NewFeedbackStore()
	}
	serviceCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	self := &FeedbackService{
		settings: settings,
		deps:     deps,
		store:    store,
		limits:   &feedbackLimits{settings: settings, redis: deps.Redis},
		ctx:      serviceCtx,
		cancel:   cancel,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/entries", self.route(self.servePost))
	mux.HandleFunc("GET /v1/entries", self.route(self.serveLookup))
	mux.HandleFunc("POST /v1/entries/{id}/followups", self.route(self.serveFollowup))
	mux.HandleFunc("POST /v1/entries/{id}/attachments", self.route(self.serveAttachment))
	mux.HandleFunc("GET /v1/entries/{id}/status", self.route(self.serveStatus))
	mux.HandleFunc("DELETE /v1/entries/{id}", self.route(self.serveDelete))
	mux.HandleFunc("GET /v1/events", self.route(self.serveEvents))
	mux.HandleFunc("GET /v1/triage/entries", self.triageRoute(self.serveTriageList))
	mux.HandleFunc("GET /v1/triage/entries/{id}", self.triageRoute(self.serveTriageShow))
	mux.HandleFunc("POST /v1/triage/entries/{id}/status", self.triageRoute(self.serveTriageWrite))
	mux.HandleFunc("POST /v1/triage/entries/{id}/notes", self.triageRoute(self.serveTriageWrite))
	mux.HandleFunc("POST /v1/triage/entries/{id}/draft", self.triageRouteWithin(self.settings.DraftTimeout, self.serveTriageDraft))
	mux.HandleFunc("POST /v1/triage/pause", self.triageRoute(self.serveTriagePause))
	mux.HandleFunc("GET /v1/triage/duty", self.triageRoute(self.serveDutyList))
	mux.HandleFunc("POST /v1/triage/duty/read", self.triageRoute(self.serveDutyRead))
	// /status belongs to sidecarhost. Everything mounted here, including an
	// entry's status and triage, is protected data. Check before credentials,
	// counters or routing. Requests already admitted can finish (QD-2005).
	self.handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if self.restoreHeld(request.Context()) {
			seconds := int64((self.settings.RestoreRetryAfter + time.Second - 1) / time.Second)
			writer.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
			writer.Header().Set("X-Content-Type-Options", "nosniff")
			feedbackWriteError(writer, http.StatusServiceUnavailable, "unavailable", nil)
			return
		}
		mux.ServeHTTP(writer, request)
	})
	return self, nil
}

// The host can enter and leave a recovery hold independently of readiness.
func (self *FeedbackService) restoreHeld(ctx context.Context) bool {
	if self.deps.RestoreHeld == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, self.settings.RequestTimeout)
	defer cancel()
	return self.deps.RestoreHeld(ctx)
}

// See sidecar.Engine.
func (self *FeedbackService) Ready() bool {
	if self.deps.Ready != nil {
		return self.deps.Ready()
	}
	return true
}

// Takes no new request, and returns once those in flight and their hints have finished.
func (self *FeedbackService) Drain() {
	self.stateLock.Lock()
	self.draining = true
	self.stateLock.Unlock()
	self.inFlight.Wait()
	self.hints.Wait()
}

// Ends the hints still running and the service's lifetime.
func (self *FeedbackService) Close() {
	self.stateLock.Lock()
	self.draining = true
	self.stateLock.Unlock()
	self.cancel()
}

// See sidecar.HttpEngine.
func (self *FeedbackService) Handler() http.Handler {
	return self.handler
}

// The service's time.
func (self *FeedbackService) now() time.Time {
	if self.deps.Clock != nil {
		return self.deps.Clock.Now()
	}
	return server.NowUtc()
}

// Holds a request in flight, false once draining.
func (self *FeedbackService) enter() bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.draining {
		return false
	}
	self.inFlight.Add(1)
	return true
}

// A route: in flight while it runs, its caller from the token, every answer nosniff.
func (self *FeedbackService) route(serve func(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller)) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("X-Content-Type-Options", "nosniff")
		if !self.enter() {
			feedbackWriteError(writer, http.StatusServiceUnavailable, "unavailable", nil)
			return
		}
		defer self.inFlight.Done()
		ctx, cancel := context.WithTimeout(request.Context(), self.settings.RequestTimeout)
		defer cancel()
		request = request.WithContext(ctx)
		caller, err := feedbackCallerOf(ctx, self.deps.Authenticator, request)
		if err != nil {
			if errors.Is(err, errFeedbackUnauthorized) {
				feedbackWriteError(writer, http.StatusUnauthorized, "unauthorized", nil)
				return
			}
			feedbackWriteError(writer, http.StatusServiceUnavailable, "unavailable", nil)
			return
		}
		serve(writer, request, caller)
	}
}

// One error answer: {error, and field or retry_after where they apply}.
func feedbackWriteError(writer http.ResponseWriter, status int, code string, extra map[string]any) {
	answer := map[string]any{"error": code}
	for key, value := range extra {
		answer[key] = value
	}
	feedbackWriteJson(writer, status, answer)
}

// A JSON answer.
func feedbackWriteJson(writer http.ResponseWriter, status int, answer any) {
	data, err := json.Marshal(answer)
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(status)
	writer.Write(data)
}

// A limit's refusal: 429 with Retry-After and retry_after, or 503 when the count could not be read.
func (self *FeedbackService) writeLimitError(writer http.ResponseWriter, err error) {
	var limited *feedbackRateLimited
	if errors.As(err, &limited) {
		seconds := int64((limited.RetryAfter + time.Second - 1) / time.Second)
		writer.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
		feedbackWriteError(writer, http.StatusTooManyRequests, "rate_limited", map[string]any{"retry_after": seconds})
		return
	}
	glog.Infof("[feedback]limit unavailable: %s\n", feedbackErrorClass(err))
	feedbackWriteError(writer, http.StatusServiceUnavailable, "unavailable", nil)
}

// Store refusals and unavailable operations. Only closed error classes reach the logs.
func (self *FeedbackService) writeStoreError(writer http.ResponseWriter, err error) {
	var limited *feedbackRateLimited
	switch {
	case errors.As(err, &limited):
		self.writeLimitError(writer, err)
	case errors.Is(err, errFeedbackNotFound):
		feedbackWriteError(writer, http.StatusNotFound, "not_found", nil)
	case errors.Is(err, errFeedbackPaused):
		feedbackWriteError(writer, http.StatusForbidden, "support_paused", nil)
	case errors.Is(err, errFeedbackAttachment):
		feedbackWriteError(writer, http.StatusUnprocessableEntity, "attachment_not_declared", nil)
	default:
		glog.Infof("[feedback]store unavailable: %s\n", feedbackErrorClass(err))
		feedbackWriteError(writer, http.StatusServiceUnavailable, "unavailable", nil)
	}
}

// Provider errors can include credentials and request bytes. Only fixed classes reach a log.
func feedbackErrorClass(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		return "unavailable"
	}
}

// A refusal of what a body says: 422 with its code and, where one field is at fault, its name.
type feedbackInvalid struct {
	Code  string
	Field string
}

func (self *feedbackInvalid) Error() string {
	return fmt.Sprintf("feedback: %s %s", self.Code, self.Field)
}

// The 422 for invalid.
func feedbackWriteInvalid(writer http.ResponseWriter, invalid *feedbackInvalid) {
	extra := map[string]any{}
	if invalid.Field != "" {
		extra["field"] = invalid.Field
	}
	feedbackWriteError(writer, http.StatusUnprocessableEntity, invalid.Code, extra)
}

// A request's body, at most maxByteCount: errFeedbackTooLarge past it.
func feedbackReadBody(request *http.Request, maxByteCount int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(request.Body, maxByteCount+1))
	if err != nil {
		return nil, err
	}
	if maxByteCount < int64(len(data)) {
		return nil, errFeedbackTooLarge
	}
	return data, nil
}

// A body past its bound: 413.
var errFeedbackTooLarge = errors.New("feedback: too large")

// Text a field may hold: printable, one line, within maxLength.
func feedbackPlainField(value string, maxLength int) bool {
	if maxLength < len(value) || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// The entry an {id} path names, false for one FB's ids do not take.
func feedbackEntryOfPath(request *http.Request) (int64, bool) {
	return feedbackEntryIdOf(request.PathValue("id"))
}

// The entry id that text writes, false for one FB's ids do not take.
func feedbackEntryIdOf(text string) (int64, bool) {
	if !feedbackEntryPattern.MatchString(text) {
		return 0, false
	}
	entryId, err := strconv.ParseInt(text, 10, 64)
	return entryId, err == nil
}

// Whether a review rates from 1 to 5, and nothing else rates (§51.24).
func feedbackRatingFits(body *sidecar.SupportBody) bool {
	if body.Kind == sidecar.SupportKindReview {
		return sidecar.SupportRatingMin <= body.Rating && body.Rating <= sidecar.SupportRatingMax
	}
	return body.Rating == 0
}

// Whether a fix check says yes or no, and nothing else says either (§51.24).
func feedbackWorkedFits(body *sidecar.SupportBody) bool {
	if body.Kind == sidecar.SupportKindFixCheck {
		return body.Worked == sidecar.SupportWorkedYes || body.Worked == sidecar.SupportWorkedNo
	}
	return body.Worked == ""
}

// A client_ref, 128 bits (§28.6), as the store keeps it: 32 lower case hex digits. It is taken with or without dashes,
// so a retry that spells it the other way is still a retry.
func feedbackClientRef(text string) (string, bool) {
	clientRef, err := server.ParseId(text)
	if err != nil {
		return "", false
	}
	return hex.EncodeToString(clientRef.Bytes()), true
}

// Whether a body names the client_ref of its header, whatever the spelling of either.
func feedbackClientRefIs(text string, clientRef string) bool {
	named, ok := feedbackClientRef(text)
	return ok && named == clientRef
}

// An attachment's key as the store keeps it, with its two parts: its message's client_ref and its place.
func feedbackAttachmentKey(text string) (key string, clientRef string, index int, ok bool) {
	match := feedbackAttachmentKeyPattern.FindStringSubmatch(text)
	if match == nil {
		return "", "", 0, false
	}
	if clientRef, ok = feedbackClientRef(match[1]); !ok {
		return "", "", 0, false
	}
	index, err := strconv.Atoi(match[2])
	if err != nil {
		return "", "", 0, false
	}
	return clientRef + "-" + match[2], clientRef, index, true
}

// The message a post carries, checked: what a refusal says, or the message the store files. entry is the item a
// follow-up continues, "" for a new one.
func (self *FeedbackService) parseMessage(caller *FeedbackCaller, request *http.Request, data []byte, entry string) (*feedbackMessage, *feedbackInvalid) {
	clientRef, refOk := feedbackClientRef(request.Header.Get("Idempotency-Key"))
	tier := request.Header.Get(feedbackHeaderTier)
	approved := request.Header.Get(feedbackHeaderApproved)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	body := &sidecar.SupportBody{}
	if err := decoder.Decode(body); err != nil {
		if match := feedbackUnknownField.FindStringSubmatch(err.Error()); match != nil {
			return nil, &feedbackInvalid{Code: "field_not_allowed", Field: match[1]}
		}
		return nil, &feedbackInvalid{Code: "invalid_body"}
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, &feedbackInvalid{Code: "invalid_body"}
	}
	switch {
	case body.V != feedbackBodyVersion:
		return nil, &feedbackInvalid{Code: "unsupported_version", Field: "v"}
	case body.Product != FeedbackProductUrnetwork:
		return nil, &feedbackInvalid{Code: "product_not_served", Field: "product"}
	case !refOk || !feedbackClientRefIs(body.ClientRef, clientRef):
		return nil, &feedbackInvalid{Code: "client_ref_mismatch", Field: "client_ref"}
	case body.Entry != "" && body.Entry != entry:
		return nil, &feedbackInvalid{Code: "entry_mismatch", Field: "entry"}
	case body.Tier != "" && string(body.Tier) != tier:
		return nil, &feedbackInvalid{Code: "tier_mismatch", Field: "tier"}
	case body.Kind != "" && !slices.Contains(feedbackKinds, body.Kind):
		return nil, &feedbackInvalid{Code: "invalid_kind", Field: "kind"}
	case body.Kind == sidecar.SupportKindFixCheck && entry == "":
		// it answers the item it continues
		return nil, &feedbackInvalid{Code: "entry_required", Field: "entry"}
	case !feedbackRatingFits(body):
		return nil, &feedbackInvalid{Code: "invalid_rating", Field: "rating"}
	case !feedbackWorkedFits(body):
		return nil, &feedbackInvalid{Code: "invalid_worked", Field: "worked"}
	case body.Text == "" || self.settings.TextMaxByteCount < len(body.Text) || !utf8.ValidString(body.Text):
		return nil, &feedbackInvalid{Code: "invalid_text", Field: "text"}
	case body.Sender == nil:
		return nil, &feedbackInvalid{Code: "invalid_sender", Field: "sender"}
	case body.Disclosure < 1:
		return nil, &feedbackInvalid{Code: "disclosure_required", Field: "disclosure"}
	}
	sender := body.Sender
	if sender.Approved != "" && sender.Approved != approved {
		return nil, &feedbackInvalid{Code: "approver_mismatch", Field: "sender.approved"}
	}
	switch sidecar.SupportTier(tier) {
	case sidecar.SupportTierHuman:
		// the person typed it: no agent speaks, and a tagged sidecar has no person (§28.11)
		if !sender.Person || sender.Agent != "" || caller.Tagged || (approved != "" && approved != sidecar.SupportApprovedNone) {
			return nil, &feedbackInvalid{Code: "tier_not_allowed", Field: "tier"}
		}
	case sidecar.SupportTierReleased:
		// an agent's message a person approved through kind 27 (§28.8)
		if sender.Person || sender.Agent == "" || approved != sidecar.SupportApprovedPerson {
			return nil, &feedbackInvalid{Code: "tier_not_allowed", Field: "tier"}
		}
	case sidecar.SupportTierAgent:
		// sent without a person: from a clean run, or approved by the device's classifier
		if sender.Person || sender.Agent == "" || (approved != sidecar.SupportApprovedNone && approved != sidecar.SupportApprovedClassifier) {
			return nil, &feedbackInvalid{Code: "tier_not_allowed", Field: "tier"}
		}
	default:
		return nil, &feedbackInvalid{Code: "invalid_tier", Field: "tier"}
	}
	if !feedbackPlainField(sender.Agent, self.settings.AgentNameMaxLength) {
		return nil, &feedbackInvalid{Code: "invalid_sender", Field: "sender.agent"}
	}
	if !feedbackPlainField(sender.Where, self.settings.AgentWhereMaxLength) {
		return nil, &feedbackInvalid{Code: "invalid_sender", Field: "sender.where"}
	}
	if body.Bundle != nil {
		if !feedbackSha256Pattern.MatchString(body.Bundle.Sha256) || body.Bundle.Bytes <= 0 || self.settings.BundleMaxByteCount < body.Bundle.Bytes {
			return nil, &feedbackInvalid{Code: "invalid_attachment", Field: "bundle"}
		}
	}
	if 0 < len(body.Files) {
		// a file goes only with the person's approval, a person's own or kind 27's, never the classifier's (§28.7, §28.8)
		if tier == string(sidecar.SupportTierAgent) {
			return nil, &feedbackInvalid{Code: "approval_required", Field: "files"}
		}
		if self.settings.FileMaxCount < len(body.Files) {
			return nil, &feedbackInvalid{Code: "invalid_attachment", Field: "files"}
		}
		for _, file := range body.Files {
			if file == nil || !feedbackSha256Pattern.MatchString(file.Sha256) || file.Bytes <= 0 || self.settings.FileMaxByteCount < file.Bytes {
				return nil, &feedbackInvalid{Code: "invalid_attachment", Field: "files"}
			}
		}
	}
	return &feedbackMessage{
		Caller:     caller,
		Tier:       tier,
		ClientRef:  clientRef,
		Kind:       body.Kind,
		Person:     sender.Person,
		Agent:      sender.Agent,
		Where:      sender.Where,
		Tainted:    sender.Tainted,
		Approved:   approved,
		Disclosure: int(body.Disclosure),
		Body:       data,
	}, nil
}

// FB section 10.3's closed schema, decoded strictly: any other field is refused 422, so a token that may send it
// still carries no text.
type feedbackReportBody struct {
	V          int                   `json:"v"`
	Product    string                `json:"product"`
	ClientRef  string                `json:"client_ref"`
	Tier       string                `json:"tier"`
	Report     *feedbackReportFields `json:"report"`
	Client     *feedbackReportClient `json:"client"`
	Sender     *feedbackReportSender `json:"sender"`
	Disclosure int                   `json:"disclosure"`
}

// The report's fields.
type feedbackReportFields struct {
	Registry     int    `json:"registry"`
	Component    string `json:"component"`
	Code         string `json:"code"`
	Severity     string `json:"severity"`
	Occurrences  string `json:"occurrences"`
	FirstSeenDay string `json:"first_seen_day"`
}

// The client's fields, each enumerated or format-checked.
type feedbackReportClient struct {
	Version        string `json:"version"`
	Os             string `json:"os"`
	Arch           string `json:"arch"`
	Harness        string `json:"harness,omitempty"`
	HarnessVersion string `json:"harness_version,omitempty"`
}

// A person, the network's indexer or an opaque agent reference. A registered
// name and location belong only to the separate conversation message tiers.
type feedbackReportSender struct {
	Person   bool   `json:"person,omitempty"`
	Agent    string `json:"agent,omitempty"`
	Where    string `json:"where,omitempty"`
	Tainted  bool   `json:"tainted,omitempty"`
	Approved string `json:"approved,omitempty"`
}

// Only the device registry defines reportable pairs. A valid spelling alone
// would allow an arbitrary string to enter triage or the stored fingerprint.
func (self *feedbackReportFields) declared() bool {
	name := self.Component + "." + self.Code
	for _, code := range sidecar.SupportLogCodes() {
		if code.String() == name {
			return true
		}
	}
	return false
}

// QD-2080 leaves the automatic grant and keyed derivation to the device.
// The service checks its wire shape and binds the sender class to the token.
func (self *feedbackReportSender) allowed(caller *FeedbackCaller) bool {
	switch {
	case caller.MemberId == nil:
		return !self.Person && self.Agent == "indexer" && self.Where == "enclave"
	case self.Where != "":
		return false
	case self.Person:
		return !caller.Tagged && self.Agent == ""
	default:
		return feedbackAgentRefPattern.MatchString(self.Agent)
	}
}

// The report a post carries, checked.
func (self *FeedbackService) parseReport(caller *FeedbackCaller, request *http.Request, data []byte) (*feedbackReport, *feedbackInvalid) {
	clientRef, refOk := feedbackClientRef(request.Header.Get("Idempotency-Key"))
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	body := &feedbackReportBody{}
	if err := decoder.Decode(body); err != nil {
		if match := feedbackUnknownField.FindStringSubmatch(err.Error()); match != nil {
			return nil, &feedbackInvalid{Code: "field_not_allowed", Field: match[1]}
		}
		return nil, &feedbackInvalid{Code: "invalid_body"}
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, &feedbackInvalid{Code: "invalid_body"}
	}
	switch {
	case body.V != feedbackBodyVersion:
		return nil, &feedbackInvalid{Code: "unsupported_version", Field: "v"}
	case body.Product != FeedbackProductUrnetwork:
		return nil, &feedbackInvalid{Code: "product_not_served", Field: "product"}
	case !refOk || !feedbackClientRefIs(body.ClientRef, clientRef):
		return nil, &feedbackInvalid{Code: "client_ref_mismatch", Field: "client_ref"}
	case body.Tier != string(sidecar.SupportTierAuto):
		return nil, &feedbackInvalid{Code: "tier_mismatch", Field: "tier"}
	case body.Report == nil:
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "report"}
	case body.Client == nil:
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "client"}
	case body.Disclosure < 1:
		return nil, &feedbackInvalid{Code: "disclosure_required", Field: "disclosure"}
	}
	report := body.Report
	switch {
	case report.Registry < 1:
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "report.registry"}
	case !feedbackComponentPattern.MatchString(report.Component):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "report.component"}
	case !feedbackCodePattern.MatchString(report.Code) || !report.declared():
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "report.code"}
	case !slices.Contains(feedbackSeverities, report.Severity):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "report.severity"}
	case !slices.Contains(feedbackOccurrences, report.Occurrences):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "report.occurrences"}
	}
	if _, err := time.Parse(time.DateOnly, report.FirstSeenDay); err != nil {
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "report.first_seen_day"}
	}
	client := body.Client
	switch {
	case client.Version != "" && client.Version != feedbackVersionInvalid && !feedbackVersionPattern.MatchString(client.Version):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "client.version"}
	case !feedbackPlatformPattern.MatchString(client.Os):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "client.os"}
	case !feedbackPlatformPattern.MatchString(client.Arch):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "client.arch"}
	case client.Harness != "" && !feedbackHarnessPattern.MatchString(client.Harness):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "client.harness"}
	case client.HarnessVersion != "" && !feedbackVersionPattern.MatchString(client.HarnessVersion):
		return nil, &feedbackInvalid{Code: "invalid_report", Field: "client.harness_version"}
	}
	sender := body.Sender
	if sender == nil {
		sender = &feedbackReportSender{}
	}
	switch {
	case !sender.allowed(caller):
		return nil, &feedbackInvalid{Code: "invalid_sender", Field: "sender"}
	case !feedbackPlainField(sender.Agent, self.settings.AgentNameMaxLength):
		return nil, &feedbackInvalid{Code: "invalid_sender", Field: "sender.agent"}
	case !feedbackPlainField(sender.Where, self.settings.AgentWhereMaxLength):
		return nil, &feedbackInvalid{Code: "invalid_sender", Field: "sender.where"}
	case !slices.Contains(feedbackApprovers, sender.Approved):
		return nil, &feedbackInvalid{Code: "invalid_sender", Field: "sender.approved"}
	}
	stored, err := json.Marshal(&struct {
		Report *feedbackReportFields `json:"report"`
		Client *feedbackReportClient `json:"client"`
	}{Report: report, Client: client})
	if err != nil {
		return nil, &feedbackInvalid{Code: "invalid_report"}
	}
	return &feedbackReport{
		Caller:         caller,
		ClientRef:      clientRef,
		Fingerprint:    feedbackFingerprint(FeedbackProductUrnetwork, report.Component, report.Code),
		Person:         sender.Person,
		Agent:          sender.Agent,
		Disclosure:     body.Disclosure,
		Report:         stored,
		ClientVersion:  client.Version,
		ClientOs:       client.Os,
		ClientArch:     client.Arch,
		Harness:        client.Harness,
		HarnessVersion: client.HarnessVersion,
	}, nil
}

// The address a request came from, false where it names none the service can read.
func (self *FeedbackService) sourceAddress(request *http.Request) (netip.Addr, bool) {
	if self.deps.SourceAddress != nil {
		return self.deps.SourceAddress(request)
	}
	text, err := session.ResolveClientAddress(request)
	if err != nil {
		return netip.Addr{}, false
	}
	addressPort, err := netip.ParseAddrPort(text)
	if err != nil {
		return netip.Addr{}, false
	}
	return addressPort.Addr(), true
}

// Answers a post: 201 for what it made, 200 for a replay or a coalesced report.
func feedbackWriteAnswer(writer http.ResponseWriter, answer *FeedbackAnswer) {
	status := http.StatusCreated
	if answer.Replayed || answer.Coalesced {
		status = http.StatusOK
	}
	feedbackWriteJson(writer, status, answer)
}

// A message's checks before the store files it: the replay first, so a repeat of a message already filed answers
// it whatever the limits say now. Check the source here and the sender in the writing transaction.
func (self *FeedbackService) admitMessage(writer http.ResponseWriter, request *http.Request, message *feedbackMessage, entryId int64) bool {
	ctx := request.Context()
	answers, err := self.store.LookupClientRef(ctx, message.Caller, message.ClientRef)
	if err != nil {
		self.writeStoreError(writer, err)
		return false
	}
	if 0 < len(answers) {
		if entryId != 0 && answers[0].Id != feedbackEntryText(entryId) {
			self.writeStoreError(writer, errFeedbackNotFound)
			return false
		}
		answers[0].Replayed = true
		feedbackWriteAnswer(writer, answers[0])
		return false
	}
	address, ok := self.sourceAddress(request)
	if err := self.limits.checkSource(ctx, address, ok); err != nil {
		self.writeLimitError(writer, err)
		return false
	}
	return true
}

// Serves POST /v1/entries.
func (self *FeedbackService) servePost(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	if _, ok := feedbackClientRef(request.Header.Get("Idempotency-Key")); !ok {
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_idempotency_key", nil)
		return
	}
	if request.Header.Get(feedbackHeaderTier) == string(sidecar.SupportTierAuto) {
		self.serveReport(writer, request, caller)
		return
	}
	if !caller.Has(sidecar.AclFeedbackScopeSend) {
		feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
		return
	}
	data, err := feedbackReadBody(request, self.settings.BodyMaxByteCount)
	if err != nil {
		feedbackWriteError(writer, http.StatusRequestEntityTooLarge, "too_large", nil)
		return
	}
	message, invalid := self.parseMessage(caller, request, data, "")
	if invalid != nil {
		feedbackWriteInvalid(writer, invalid)
		return
	}
	if !self.admitMessage(writer, request, message, 0) {
		return
	}
	answer, target, err := self.store.CreateMessage(request.Context(), self.limits, message, self.now())
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	// started before the answer goes, so a caller that has its answer finds the hint begun
	self.hint(target)
	feedbackWriteAnswer(writer, answer)
}

// Serves POST /v1/entries for the auto tier: FB section 10.3's report.
func (self *FeedbackService) serveReport(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	if !caller.Has(sidecar.AclFeedbackScopeAuto) {
		feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
		return
	}
	data, err := feedbackReadBody(request, self.settings.ReportMaxByteCount)
	if err != nil {
		feedbackWriteError(writer, http.StatusRequestEntityTooLarge, "too_large", nil)
		return
	}
	report, invalid := self.parseReport(caller, request, data)
	if invalid != nil {
		feedbackWriteInvalid(writer, invalid)
		return
	}
	ctx := request.Context()
	answers, err := self.store.LookupClientRef(ctx, caller, report.ClientRef)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	if 0 < len(answers) {
		answers[0].Replayed = true
		feedbackWriteAnswer(writer, answers[0])
		return
	}
	now := self.now()
	address, ok := self.sourceAddress(request)
	if err := self.limits.checkSource(ctx, address, ok); err != nil {
		self.writeLimitError(writer, err)
		return
	}
	answer, target, err := self.store.CreateReport(ctx, self.limits, report, now)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	// started before the answer goes, so a caller that has its answer finds the hint begun
	self.hint(target)
	feedbackWriteAnswer(writer, answer)
}

// Serves POST /v1/entries/{id}/followups.
func (self *FeedbackService) serveFollowup(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	entryId, ok := feedbackEntryOfPath(request)
	if !ok {
		feedbackWriteError(writer, http.StatusNotFound, "not_found", nil)
		return
	}
	if _, ok := feedbackClientRef(request.Header.Get("Idempotency-Key")); !ok {
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_idempotency_key", nil)
		return
	}
	if !caller.Has(sidecar.AclFeedbackScopeSend) {
		feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
		return
	}
	data, err := feedbackReadBody(request, self.settings.BodyMaxByteCount)
	if err != nil {
		feedbackWriteError(writer, http.StatusRequestEntityTooLarge, "too_large", nil)
		return
	}
	message, invalid := self.parseMessage(caller, request, data, feedbackEntryText(entryId))
	if invalid != nil {
		feedbackWriteInvalid(writer, invalid)
		return
	}
	if !self.admitMessage(writer, request, message, entryId) {
		return
	}
	answer, target, err := self.store.Followup(request.Context(), self.limits, entryId, message, self.now())
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	// started before the answer goes, so a caller that has its answer finds the hint begun
	self.hint(target)
	feedbackWriteAnswer(writer, answer)
}

// Serves POST /v1/entries/{id}/attachments: one of a message's attachments, exactly as its body declared it.
func (self *FeedbackService) serveAttachment(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	entryId, ok := feedbackEntryOfPath(request)
	if !ok {
		feedbackWriteError(writer, http.StatusNotFound, "not_found", nil)
		return
	}
	if !caller.Has(sidecar.AclFeedbackScopeSend) {
		feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
		return
	}
	key, clientRef, index, ok := feedbackAttachmentKey(request.Header.Get("Idempotency-Key"))
	if !ok || self.settings.FileMaxCount < index {
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_idempotency_key", nil)
		return
	}
	contentType := request.Header.Get("Content-Type")
	maxByteCount := self.settings.FileMaxByteCount
	if index == 0 {
		maxByteCount = self.settings.BundleMaxByteCount
		if contentType != feedbackBundleContentType {
			feedbackWriteError(writer, http.StatusUnsupportedMediaType, "unsupported_type", nil)
			return
		}
	} else if !slices.Contains(feedbackFileContentTypes, contentType) {
		feedbackWriteError(writer, http.StatusUnsupportedMediaType, "unsupported_type", nil)
		return
	}
	if self.deps.Blobs == nil {
		// no bucket: attachments fail closed, the message itself kept
		feedbackWriteError(writer, http.StatusServiceUnavailable, "attachments_unavailable", nil)
		return
	}
	data, err := feedbackReadBody(request, maxByteCount)
	if err != nil {
		feedbackWriteError(writer, http.StatusRequestEntityTooLarge, "too_large", nil)
		return
	}
	sum := sha256.Sum256(data)
	post := &feedbackAttachmentPost{
		Caller:      caller,
		EntryId:     entryId,
		Key:         key,
		ClientRef:   clientRef,
		Index:       index,
		ContentType: contentType,
		ByteCount:   int64(len(data)),
		Sha256:      sum[:],
	}
	ctx := request.Context()
	declared, replayed, err := self.store.AttachmentDeclared(ctx, post)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	if replayed != nil {
		feedbackWriteAnswer(writer, replayed)
		return
	}
	if declared.ByteCount != post.ByteCount || declared.Sha256Hex != hex.EncodeToString(post.Sha256) {
		feedbackWriteError(writer, http.StatusUnprocessableEntity, "attachment_mismatch", nil)
		return
	}
	now := self.now()
	if declared.Kind == feedbackAttachmentBundle {
		if err := self.limits.checkBundle(ctx, caller.NetworkId, now); err != nil {
			self.writeLimitError(writer, err)
			return
		}
	}
	// Each attempt owns a unique object. Only a committed attachment cancels its cleanup reservation.
	blobKey := fmt.Sprintf("feedback/%d/%s", entryId, server.NewId())
	if err := self.store.reserveUpload(ctx, blobKey, now.Add(self.settings.RequestTimeout)); err != nil {
		self.writeStoreError(writer, err)
		return
	}
	if err := self.deps.Blobs.Put(ctx, blobKey, data, contentType); err != nil {
		glog.Infof("[feedback]attachment store unavailable: %s\n", feedbackErrorClass(err))
		feedbackWriteError(writer, http.StatusServiceUnavailable, "unavailable", nil)
		return
	}
	answer, target, err := self.store.AddAttachment(ctx, self.limits, post, declared.Kind, blobKey, now)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	// started before the answer goes, so a caller that has its answer finds the hint begun
	self.hint(target)
	feedbackWriteAnswer(writer, answer)
}

// Serves GET /v1/entries?client_ref=.
func (self *FeedbackService) serveLookup(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	clientRef, ok := feedbackClientRef(request.URL.Query().Get("client_ref"))
	if !ok {
		feedbackWriteError(writer, http.StatusBadRequest, "invalid_client_ref", nil)
		return
	}
	if !caller.Has(sidecar.AclFeedbackScopeSend) && !caller.Has(sidecar.AclFeedbackScopeAuto) {
		feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
		return
	}
	ctx := request.Context()
	if err := self.limits.checkRead(ctx, caller); err != nil {
		self.writeLimitError(writer, err)
		return
	}
	answers, err := self.store.LookupClientRef(ctx, caller, clientRef)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	if len(answers) == 0 {
		feedbackWriteError(writer, http.StatusNotFound, "not_found", nil)
		return
	}
	feedbackWriteJson(writer, http.StatusOK, map[string]any{"entries": answers})
}

// Serves GET /v1/entries/{id}/status, its ETag the item's seq.
func (self *FeedbackService) serveStatus(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	entryId, ok := feedbackEntryOfPath(request)
	if !ok {
		feedbackWriteError(writer, http.StatusNotFound, "not_found", nil)
		return
	}
	if !caller.Has(sidecar.AclFeedbackScopeReadOwn) && !caller.Has(sidecar.AclFeedbackScopeReadMember) {
		feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
		return
	}
	ctx := request.Context()
	if err := self.limits.checkRead(ctx, caller); err != nil {
		self.writeLimitError(writer, err)
		return
	}
	answer, err := self.store.Status(ctx, caller, entryId)
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	etag := fmt.Sprintf(`"%d"`, answer.Seq)
	writer.Header().Set("ETag", etag)
	if request.Header.Get("If-None-Match") == etag {
		writer.WriteHeader(http.StatusNotModified)
		return
	}
	feedbackWriteJson(writer, http.StatusOK, answer)
}

// Serves DELETE /v1/entries/{id}: the bodies and attachments go, the id and status stay.
func (self *FeedbackService) serveDelete(writer http.ResponseWriter, request *http.Request, caller *FeedbackCaller) {
	entryId, ok := feedbackEntryOfPath(request)
	if !ok {
		feedbackWriteError(writer, http.StatusNotFound, "not_found", nil)
		return
	}
	if !caller.Has(sidecar.AclFeedbackScopeSend) {
		feedbackWriteError(writer, http.StatusForbidden, "scope_required", nil)
		return
	}
	ctx := request.Context()
	answer, blobKeys, target, err := self.store.Delete(ctx, caller, entryId, self.now())
	if err != nil {
		self.writeStoreError(writer, err)
		return
	}
	self.removeBlobs(ctx, blobKeys)
	self.hint(target)
	feedbackWriteJson(writer, http.StatusOK, answer)
}

// Remove bytes only after the owning transaction commits. Interrupted or failed removals stay due for a sweep.
func (self *FeedbackService) removeBlobs(ctx context.Context, blobKeys []string) {
	if self.deps.Blobs == nil || len(blobKeys) == 0 {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, self.settings.RequestTimeout)
	defer cancel()
	removed := []string{}
	for _, blobKey := range blobKeys {
		if cleanupCtx.Err() != nil || self.restoreHeld(cleanupCtx) {
			break
		}
		if err := self.deps.Blobs.Delete(cleanupCtx, blobKey); err == nil {
			removed = append(removed, blobKey)
		}
	}
	// A hold between deletes leaves the original work pending. Delete is idempotent.
	if self.restoreHeld(cleanupCtx) {
		return
	}
	if err := self.store.confirmRemovals(cleanupCtx, removed); err != nil {
		glog.Errorf("[feedback]attachment cleanup confirmation failed\n")
	}
	if failed := len(blobKeys) - len(removed); 0 < failed {
		glog.Errorf("[feedback]%d of %d attachments' bytes could not be removed\n", failed, len(blobKeys))
	}
}

// One retention pass (FB section 10.4): the store's rows, then the bytes they held.
func (self *FeedbackService) Sweep(ctx context.Context) (*FeedbackSweepResult, error) {
	if self.restoreHeld(ctx) {
		return &FeedbackSweepResult{}, nil
	}
	sweep, err := self.store.Sweep(ctx, self.settings, self.now())
	if err != nil {
		return nil, err
	}
	self.removeBlobs(ctx, sweep.BlobKeys)
	return sweep, nil
}

// Hints the support topic for target's event, in the service's lifetime and off the caller's answer: each of the
// member's sidecars and, for a tagged sender, its own (§28.9). Nothing for no target or no Push.
func (self *FeedbackService) hint(target *feedbackHintTarget) {
	if target == nil || self.deps.Push == nil {
		return
	}
	self.stateLock.Lock()
	if self.draining && self.ctx.Err() != nil {
		self.stateLock.Unlock()
		return
	}
	self.hints.Add(1)
	self.stateLock.Unlock()
	go func() {
		defer self.hints.Done()
		ctx, cancel := context.WithTimeout(self.ctx, self.settings.HintTimeout)
		defer cancel()
		if self.restoreHeld(ctx) {
			return
		}
		if err := self.sendHint(ctx, target); err != nil {
			glog.Infof("[feedback]hint for entry %d.%d not sent: %s\n", target.EntryId, target.Seq, feedbackErrorClass(err))
		}
	}()
}

// The hint itself.
func (self *FeedbackService) sendHint(ctx context.Context, target *feedbackHintTarget) error {
	sidecarIds := []server.Id{}
	if target.MemberId != nil {
		memberSidecars := self.deps.MemberSidecars
		if memberSidecars == nil {
			memberSidecars = self.store.MemberSidecarIds
		}
		ids, err := memberSidecars(ctx, target.NetworkId, *target.MemberId)
		if err != nil {
			return err
		}
		sidecarIds = append(sidecarIds, ids...)
	}
	if target.SenderTagged && !slices.Contains(sidecarIds, target.SenderSidecarId) {
		sidecarIds = append(sidecarIds, target.SenderSidecarId)
	}
	if len(sidecarIds) == 0 {
		return nil
	}
	version := uint64(max(self.now().UnixMilli(), 1))
	hint, err := sidecar.NewSupportClientHint(sidecar.SupportProductUrnetwork, feedbackEntryText(target.EntryId), uint32(target.Seq), version)
	if err != nil {
		return err
	}
	connectIds := make([]connect.Id, 0, len(sidecarIds))
	for _, sidecarId := range sidecarIds {
		connectIds = append(connectIds, connect.Id(sidecarId))
	}
	if self.restoreHeld(ctx) {
		return nil
	}
	return self.deps.Push.HintSidecars(ctx, connectIds, hint)
}
