package controller

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
	"github.com/urnetwork/server/v2026/task"
)

// The Authorization values a Brevo webhook may carry, lower cased: each
// configured user as a Basic credential with an empty password (a webhook
// url's userinfo, or a custom header), and the same user as a Bearer token (a
// webhook's `auth` bearer, which Brevo sends as "Authorization: Bearer
// <token>"; the account's transactional webhook was registered that way in
// the Brevo console). A blank user would add "Basic Og==" or "Bearer ", which
// anyone can send, so it adds nothing. Without a usable user the error says
// why, and every webhook is refused.
func brevoWebhookExpectedAuths() (map[string]bool, error) {
	brevo, err := server.Vault.SimpleResource("brevo.yml")
	if err != nil {
		return nil, err
	}
	// String panics on a malformed resource
	if _, err := brevo.ParseE(); err != nil {
		return nil, err
	}
	// each entry is a user for Basic and a token for Bearer
	bearers := brevo.String("brevo", "webhook_bearers")
	expectedAuths := map[string]bool{}
	for _, bearer := range bearers {
		if strings.TrimSpace(bearer) == "" {
			continue
		}
		expectedAuth := strings.ToLower(fmt.Sprintf(
			"Basic %s",
			base64.StdEncoding.EncodeToString([]byte(
				fmt.Sprintf("%s:", bearer),
			)),
		))
		expectedAuths[expectedAuth] = true
		expectedAuths[strings.ToLower(fmt.Sprintf("Bearer %s", bearer))] = true
	}
	if len(expectedAuths) == 0 {
		return nil, errors.New("brevo.yml: brevo.webhook_bearers names no user")
	}
	return expectedAuths, nil
}

var brevoApiKey = sync.OnceValue(func() string {
	brevo := server.Vault.RequireSimpleResource("brevo.yml")
	return brevo.RequireString("brevo", "api_key")
})

var newNetworksListId = sync.OnceValue(func() int {
	brevo := server.Config.RequireSimpleResource("brevo.yml")
	return brevo.RequireInt("brevo", "list_ids", "new_networks")
})

var productUpdatesListId = sync.OnceValue(func() int {
	brevo := server.Config.RequireSimpleResource("brevo.yml")
	return brevo.RequireInt("brevo", "list_ids", "network_users")
})

// brevoApiBaseUrl is replaceable only by hermetic protocol tests.
var brevoApiBaseUrl = "https://api.brevo.com/v3"

// brevoApiUrl joins an endpoint to the configurable base used by hermetic
// protocol tests. Production never mutates brevoApiBaseUrl.
func brevoApiUrl(path string) string {
	return strings.TrimRight(brevoApiBaseUrl, "/") + "/" + strings.TrimLeft(path, "/")
}

// brevoPathSegment percent-encodes a value for one path segment of a Brevo
// URL: every byte but RFC 3986's unreserved characters, so an address's "@"
// and "+" reach Brevo as %40 and %2B, as its docs ask. A raw "+" in the path
// is read as a space, and DELETE /contacts/a+b@example then names no contact:
// Brevo answers document_not_found, which reads as already removed, and the
// contact stays (the 2026-11-13 review).
func brevoPathSegment(value string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(value); i += 1 {
		c := value[i]
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '-', c == '.', c == '_', c == '~':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
	}
	return b.String()
}

func brevoHeader(header http.Header) {
	header.Add("api-key", brevoApiKey())
}

// An email as a log line may name it: its keyed hash, the token the process's
// log scrubber gives the address (server.ProcessLogIdHasher), so its lines can
// still be found by the address. The first and last characters of the mailbox
// and the whole domain, which this used to keep, identify a person on a
// domain of their own.
func maskEmail(userEmail string) string {
	return server.ProcessLogIdHasher().HashEmail(userEmail, server.NowUtc())
}

/*
	{
		"event":"unsubscribed",
	  "email": "example@domain.com",
	  "id": xxxxx,
	  "date": "2020-10-09 00:00:00",
	  "ts":1604933619,
	  "message-id": "201798300811.5787683@relay.domain.com",
	  "ts_event": 1604933654,
	  "subject": "My first Transactional",
		"X-Mailin-custom": "some_custom_header",
	  "template_id": 22,
	  "tag":"[\"transactionalTag\"]",
	  "user_agent": "Mozilla/5.0 (Windows NT 5.1; rv:11.0) Gecko Firefox/11.0 (via ggpht.com GoogleImageProxy)",
	  "device_used": "MOBILE",
	  "mirror_link": "https://app-smtp.brevo.com/log/preview/1a2000f4-4e33-23aa-ab68-900dxxx9152c",
	  "contact_id": 8,
	  "ts_epoch": 1604933623,
	  "sending_ip": "xxx.xxx.xxx.xxx"
	}
*/
type BrevoWebhookArgs struct {
	Event     string `json:"event"`
	Email     string `json:"email"`
	MessageId string `json:"message-id"`
	// the send's tags: Brevo posts either `tags` (array) or the legacy `tag`
	// (a JSON-encoded array in a string); the onboarding campaign sends carry
	// [onboarding, <template>, <variant>]
	Tags       []string `json:"tags,omitempty"`
	Tag        string   `json:"tag,omitempty"`
	TemplateId int      `json:"template_id,omitempty"`
	// X-Mailin-custom is the custom header the campaign sets per send
	Custom  string `json:"X-Mailin-custom,omitempty"`
	Link    string `json:"link,omitempty"`
	TsEvent int64  `json:"ts_event,omitempty"`
}

type BrevoWebhookResult struct {
}

// https://developers.brevo.com/docs/transactional-webhooks
func BrevoWebhook(
	webhookArgs *BrevoWebhookArgs,
	clientSession *session.ClientSession,
) (*BrevoWebhookResult, error) {
	// glog.Infof("[product_updates]brevo webhook: (%v) %v\n", clientSession.Header, webhookArgs)

	// fails closed: without a usable configured user nothing is accepted. A
	// refusal is counted by reason (urnetwork_brevo_webhook_requests_total) and
	// logged at most once a minute (brevo_webhook_auth.go).
	if err := verifyBrevoWebhookAuthorization(clientSession.Header); err != nil {
		return nil, err
	}

	if webhookArgs.Event == "unsubscribe" || webhookArgs.Event == "unsubscribed" {
		glog.Infof("[product_updates]unsubscribe %s\n", maskEmail(webhookArgs.Email))
		unsubscribeProductUpdates(clientSession.Ctx, webhookArgs.Email, server.NowUtc())
	}

	// the campaigns' delivery events (attributed by message id)
	handleOnboardingBrevoWebhook(clientSession.Ctx, webhookArgs)
	handleReengagementBrevoWebhook(clientSession.Ctx, webhookArgs)

	return &BrevoWebhookResult{}, nil
}

type BrevoListArgs struct {
	Emails []string `json:"emails,omitempty"`
}

// {"contacts":{"success":["brien@ur.io"],"failure":[]}}%
type BrevoListResult struct {
	Contacts *BrevoListResultContacts `json:"contacts"`
	Code     string                   `json:"code"`
	Message  string                   `json:"message"`
}

type BrevoListResultContacts struct {
	Success []string `json:"success"`
	Failure []string `json:"failure"`
}

type BrevoContactArgs struct {
	Email         string `json:"email"`
	UpdateEnabled bool   `json:"updateEnabled"`
}

type BrevoContactResult struct {
	Id      uint64 `json:"id"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type brevoProductUpdatesOperation string

const (
	brevoOperationAddContact     brevoProductUpdatesOperation = "add-contact"
	brevoOperationRemoveContact  brevoProductUpdatesOperation = "remove-contact"
	brevoOperationAddToList      brevoProductUpdatesOperation = "add-to-list"
	brevoOperationRemoveFromList brevoProductUpdatesOperation = "remove-from-list"

	brevoProviderCodeUnclassified = "unclassified"
)

type brevoProductUpdatesFailureClass string

const (
	brevoFailureProviderRejection brevoProductUpdatesFailureClass = "provider-rejection"
	brevoFailureResponseContract  brevoProductUpdatesFailureClass = "response-contract"
	brevoFailureResponseDecode    brevoProductUpdatesFailureClass = "response-decode"
	brevoFailureRequestCanceled   brevoProductUpdatesFailureClass = "request-canceled"
	brevoFailureRequestDeadline   brevoProductUpdatesFailureClass = "request-deadline"
	brevoFailureTransport         brevoProductUpdatesFailureClass = "transport"
	brevoFailureProtocol          brevoProductUpdatesFailureClass = "protocol"
	brevoFailureRateLimited       brevoProductUpdatesFailureClass = "rate-limited"
)

// brevoSafeProviderCode returns only codes whose exact spelling is part of
// this client's reviewed protocol contract. Provider-controlled code and
// message fields must never become durable task errors through normalization
// or truncation: an unknown value is represented by one fixed token instead.
func brevoSafeProviderCode(code string) string {
	switch code {
	case "document_not_found", "duplicate_parameter", "invalid_json", "invalid_parameter", "not_found":
		return code
	default:
		return brevoProviderCodeUnclassified
	}
}

// brevoProductUpdatesError renders only local finite labels, the numeric HTTP
// status, and net/http's canonical status text. server.Status.Status is the
// remote status line and is deliberately not used.
func brevoProductUpdatesError(
	operation brevoProductUpdatesOperation,
	status *server.Status,
	providerCode string,
	failureClass brevoProductUpdatesFailureClass,
) error {
	statusLabel := "unavailable"
	if status != nil {
		statusLabel = strconv.Itoa(status.Code)
		if statusText := http.StatusText(status.Code); statusText != "" {
			statusLabel += " " + statusText
		}
	}
	return fmt.Errorf(
		"Brevo %s failed (status=%s; provider_code=%s; failure_class=%s)",
		operation,
		statusLabel,
		brevoSafeProviderCode(providerCode),
		failureClass,
	)
}

// brevoProductUpdatesRequestError intentionally does not wrap the underlying
// error. Transport errors can contain the request URL, while decoder errors
// can contain provider-controlled response fragments.
func brevoProductUpdatesRequestError(
	operation brevoProductUpdatesOperation,
	status *server.Status,
	err error,
) error {
	failureClass := brevoFailureTransport
	switch {
	case errors.Is(err, context.Canceled):
		failureClass = brevoFailureRequestCanceled
	case errors.Is(err, context.DeadlineExceeded):
		failureClass = brevoFailureRequestDeadline
	case status != nil:
		failureClass = brevoFailureResponseDecode
	}
	return brevoProductUpdatesError(operation, status, "", failureClass)
}

// brevoResponseJsonObject accepts the empty success body used by delete
// endpoints while still surfacing malformed non-empty JSON.
func brevoResponseJsonObject[R any](response *http.Response, responseBodyBytes []byte) (R, error) {
	if len(responseBodyBytes) == 0 && 200 <= response.StatusCode && response.StatusCode < 300 {
		var empty R
		return empty, nil
	}
	return server.ResponseJsonObject[R](response, responseBodyBytes)
}

// brevoRateLimitHeaders are the wait headers of a 429 as Brevo sent them, cut
// to brevoRateLimitHeaderLength.
type brevoRateLimitHeaders struct {
	retryAfter string
	reset      string
}

// The longest wait header kept: a number of seconds or an HTTP date is far
// shorter.
const brevoRateLimitHeaderLength = 64

// The longest wait a header can name, so that no value overflows a duration.
const brevoRateLimitHeaderMaxWait = 24 * time.Hour

// brevoResponse decodes a Brevo answer as brevoResponseJsonObject does. A 429
// is not decoded (its body is not the API's JSON); its wait headers go to
// limited.
func brevoResponse[R any](limited *brevoRateLimitHeaders) server.ResponseCallback[R] {
	return func(response *http.Response, responseBodyBytes []byte) (R, error) {
		if response.StatusCode == http.StatusTooManyRequests {
			bounded := func(value string) string {
				if brevoRateLimitHeaderLength < len(value) {
					return value[:brevoRateLimitHeaderLength]
				}
				return value
			}
			limited.retryAfter = bounded(response.Header.Get("Retry-After"))
			limited.reset = bounded(response.Header.Get("x-sib-ratelimit-reset"))
			var empty R
			return empty, nil
		}
		return brevoResponseJsonObject[R](response, responseBodyBytes)
	}
}

// brevoRateLimitError is Brevo's 429: the account's contacts limit (10 calls a
// second, 36,000 an hour) refused the call. It renders like every Brevo error,
// and keeps the wait the provider asked for (wait).
type brevoRateLimitError struct {
	operation brevoProductUpdatesOperation
	headers   brevoRateLimitHeaders
}

func (self *brevoRateLimitError) Error() string {
	return brevoProductUpdatesError(
		self.operation,
		&server.Status{Code: http.StatusTooManyRequests},
		"",
		brevoFailureRateLimited,
	).Error()
}

// wait is the wait the 429 names: its Retry-After, in seconds or as an HTTP
// date, else its x-sib-ratelimit-reset, in seconds; never more than a day. ok
// is false when it names none that parses.
func (self *brevoRateLimitError) wait(now time.Time) (wait time.Duration, ok bool) {
	seconds := func(value string) (time.Duration, bool) {
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || n < 0 {
			return 0, false
		}
		return time.Duration(min(n, int64(brevoRateLimitHeaderMaxWait/time.Second))) * time.Second, true
	}
	if wait, ok := seconds(self.headers.retryAfter); ok {
		return wait, true
	}
	if at, err := http.ParseTime(strings.TrimSpace(self.headers.retryAfter)); err == nil {
		return min(max(0, at.Sub(now)), brevoRateLimitHeaderMaxWait), true
	}
	if wait, ok := seconds(self.headers.reset); ok {
		return wait, true
	}
	return 0, false
}

// brevoRefusedContactError is Brevo's answer that it takes no contact with the
// address: a 400 with the code invalid_parameter to an add-contact, which
// sends nothing else that varies. The answer says nothing about any other
// address, so a sync goes on with the others and asks for this one again later.
// It renders like every Brevo error.
type brevoRefusedContactError struct{}

func (self *brevoRefusedContactError) Error() string {
	return brevoProductUpdatesError(
		brevoOperationAddContact,
		&server.Status{Code: http.StatusBadRequest},
		"invalid_parameter",
		brevoFailureProviderRejection,
	).Error()
}

func isBrevoRefusedContact(err error) bool {
	var refused *brevoRefusedContactError
	return errors.As(err, &refused)
}

var brevoRefusedContactCount = prometheus.NewCounter(prometheus.CounterOpts{
	Namespace: "urnetwork",
	Subsystem: "brevo",
	Name:      "refused_contacts_total",
	Help:      "The add-contact calls Brevo refused because of the address. The syncs go on with the other addresses and ask for it again later, the initial product-updates sync once a pass.",
})

func init() {
	prometheus.MustRegister(brevoRefusedContactCount)
}

// BrevoAddContact makes the address a contact. One that is a contact already
// is done; one Brevo takes no contact for returns a brevoRefusedContactError.
func BrevoAddContact(ctx context.Context, userEmail string) error {
	url := brevoApiUrl("contacts")
	/*
			{
		  "updateEnabled": false,
		  "email": "hey@ur.io"
		}*/

	args := &BrevoContactArgs{
		Email: userEmail,
	}
	var limited brevoRateLimitHeaders
	status, r, err := server.HttpPostWithStatus[BrevoContactResult](
		ctx,
		url,
		args,
		brevoHeader,
		brevoResponse[BrevoContactResult](&limited),
	)
	if status != nil && status.Code == http.StatusTooManyRequests {
		return &brevoRateLimitError{operation: brevoOperationAddContact, headers: limited}
	}
	if err != nil {
		return brevoProductUpdatesRequestError(brevoOperationAddContact, status, err)
	}
	if status == nil {
		return brevoProductUpdatesError(brevoOperationAddContact, nil, "", brevoFailureProtocol)
	}
	if 200 <= status.Code && status.Code < 300 {
		return nil
	}
	if r.Code == "duplicate_parameter" {
		// "Unable to create contact, email is already associated with another Contact"
		return nil
	}
	if status.Code == http.StatusBadRequest && r.Code == "invalid_parameter" {
		brevoRefusedContactCount.Inc()
		return &brevoRefusedContactError{}
	}
	return brevoProductUpdatesError(brevoOperationAddContact, status, r.Code, brevoFailureProviderRejection)
}

func BrevoRemoveContact(ctx context.Context, userEmail string) error {
	url := fmt.Sprintf("%s?identifierType=email_id", brevoApiUrl("contacts/"+brevoPathSegment(userEmail)))

	var limited brevoRateLimitHeaders
	status, r, err := server.HttpDeleteWithStatus[BrevoContactResult](
		ctx,
		url,
		brevoHeader,
		brevoResponse[BrevoContactResult](&limited),
	)
	if status != nil && status.Code == http.StatusTooManyRequests {
		return &brevoRateLimitError{operation: brevoOperationRemoveContact, headers: limited}
	}
	if err != nil {
		return brevoProductUpdatesRequestError(brevoOperationRemoveContact, status, err)
	}
	if status == nil {
		return brevoProductUpdatesError(brevoOperationRemoveContact, nil, "", brevoFailureProtocol)
	}
	if 200 <= status.Code && status.Code < 300 {
		return nil
	}
	if r.Code == "document_not_found" {
		// contact already gone
		return nil
	}
	return brevoProductUpdatesError(brevoOperationRemoveContact, status, r.Code, brevoFailureProviderRejection)
}

func BrevoAddToList(ctx context.Context, userEmail string, listId int) error {
	err := BrevoAddContact(ctx, userEmail)
	if err != nil {
		return err
	}
	return brevoAddContactToList(ctx, userEmail, listId)
}

// brevoAddContactToList adds the contact BrevoAddContact made to the list. An
// address already on the list answers invalid_parameter, which is done.
func brevoAddContactToList(ctx context.Context, userEmail string, listId int) error {
	url := brevoApiUrl(fmt.Sprintf("contacts/lists/%d/contacts/add", listId))

	args := &BrevoListArgs{
		Emails: []string{userEmail},
	}
	var limited brevoRateLimitHeaders
	status, r, err := server.HttpPostWithStatus[BrevoListResult](
		ctx,
		url,
		args,
		brevoHeader,
		brevoResponse[BrevoListResult](&limited),
	)
	if status != nil && status.Code == http.StatusTooManyRequests {
		return &brevoRateLimitError{operation: brevoOperationAddToList, headers: limited}
	}
	if err != nil {
		return brevoProductUpdatesRequestError(brevoOperationAddToList, status, err)
	}
	if status == nil {
		return brevoProductUpdatesError(brevoOperationAddToList, nil, "", brevoFailureProtocol)
	}
	if 200 <= status.Code && status.Code < 300 {
		if r.Contacts == nil {
			return brevoProductUpdatesError(brevoOperationAddToList, status, "", brevoFailureResponseContract)
		}
		if slices.Contains(r.Contacts.Success, userEmail) {
			return nil
		}
		return brevoProductUpdatesError(brevoOperationAddToList, status, "", brevoFailureResponseContract)
	}
	if r.Code == "invalid_parameter" {
		// "Contact already in list and/or does not exist"
		// given the contact is already created, it must be already in the list
		return nil
	}
	return brevoProductUpdatesError(brevoOperationAddToList, status, r.Code, brevoFailureProviderRejection)
}

func BrevoRemoveFromList(ctx context.Context, userEmail string, listId int) error {
	url := brevoApiUrl(fmt.Sprintf("contacts/lists/%d/contacts/remove", listId))

	args := &BrevoListArgs{
		Emails: []string{userEmail},
	}
	var limited brevoRateLimitHeaders
	status, r, err := server.HttpPostWithStatus[BrevoListResult](
		ctx,
		url,
		args,
		brevoHeader,
		brevoResponse[BrevoListResult](&limited),
	)
	if status != nil && status.Code == http.StatusTooManyRequests {
		return &brevoRateLimitError{operation: brevoOperationRemoveFromList, headers: limited}
	}
	if err != nil {
		return brevoProductUpdatesRequestError(brevoOperationRemoveFromList, status, err)
	}
	if status == nil {
		return brevoProductUpdatesError(brevoOperationRemoveFromList, nil, "", brevoFailureProtocol)
	}
	if 200 <= status.Code && status.Code < 300 {
		if r.Contacts == nil {
			return brevoProductUpdatesError(brevoOperationRemoveFromList, status, "", brevoFailureResponseContract)
		}
		if slices.Contains(r.Contacts.Success, userEmail) {
			return nil
		}
		return brevoProductUpdatesError(brevoOperationRemoveFromList, status, "", brevoFailureResponseContract)
	}
	if r.Code == "invalid_parameter" {
		// "Contact already removed from list and/or does not exist"
		// either the contact doesn't exist or doesn't exist in the list is success
		return nil
	}
	return brevoProductUpdatesError(brevoOperationRemoveFromList, status, r.Code, brevoFailureProviderRejection)
}

type SyncProductUpdatesForUserArgs struct {
	// the user whose logins are synced. Rows queued before the args carried
	// it hold the zero id and sync the scheduling session's user.
	UserId server.Id `json:"user_id"`
}

type SyncProductUpdatesForUserResult struct {
}

// ScheduleSyncProductUpdatesForUser queues the sync of the user's logins with
// Brevo's lists. Requests for the same user coalesce, and one made while the
// sync runs gets a successor, so the last change is always read by a later run.
func ScheduleSyncProductUpdatesForUser(clientSession *session.ClientSession, userId server.Id, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		SyncProductUpdatesForUser,
		&SyncProductUpdatesForUserArgs{
			UserId: userId,
		},
		clientSession,
		task.RunOnce("sync_product_updates_for_user", userId),
	)
}

// scheduleSyncProductUpdatesForUserAt is ScheduleSyncProductUpdatesForUser
// from `at` on. A sync already queued for the user keeps the earlier start.
func scheduleSyncProductUpdatesForUserAt(clientSession *session.ClientSession, userId server.Id, at time.Time, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		SyncProductUpdatesForUser,
		&SyncProductUpdatesForUserArgs{
			UserId: userId,
		},
		clientSession,
		task.RunOnce("sync_product_updates_for_user", userId),
		task.RunAt(at),
	)
}

// ProductUpdatesMirrorSettings pace the product-updates syncs one batch
// queues (an operator's suppression, the mirror backfill), so that their
// Brevo calls stay inside the contacts API limit: 10 requests a second and
// 36,000 an hour on the account's plan, shared with every other contacts
// call. A sync that takes an admin off the lists makes two calls for each of
// the admin's email logins (new_networks, then network_users). A 429 fails the
// sync, and the task retries it with its backoff.
type ProductUpdatesMirrorSettings struct {
	// the most syncs a batch starts a second: its i-th sync is scheduled i
	// slots of 1/SyncsPerSecond after the batch began. 2 is about 4 list calls
	// a second for the usual single login, under half the limit, and 7,200
	// syncs an hour. Non-positive starts every sync at once.
	SyncsPerSecond float64
}

func DefaultProductUpdatesMirrorSettings() *ProductUpdatesMirrorSettings {
	return &ProductUpdatesMirrorSettings{
		SyncsPerSecond: 2,
	}
}

// productUpdatesSyncPacer hands a batch's syncs their start times, one slot
// each, in the order it is asked. Not safe for concurrent use.
type productUpdatesSyncPacer struct {
	start    time.Time
	interval time.Duration
	slots    int
}

func newProductUpdatesSyncPacer(start time.Time, settings *ProductUpdatesMirrorSettings) *productUpdatesSyncPacer {
	interval := time.Duration(0)
	if 0 < settings.SyncsPerSecond {
		interval = time.Duration(float64(time.Second) / settings.SyncsPerSecond)
	}
	return &productUpdatesSyncPacer{
		start:    start,
		interval: interval,
	}
}

// next takes the next slot.
func (self *productUpdatesSyncPacer) next() time.Time {
	at := self.start.Add(time.Duration(self.slots) * self.interval)
	self.slots += 1
	return at
}

// SyncProductUpdatesForUser makes Brevo's lists match the state at run time:
// the user's email logins are on network_users while the network's product
// updates are on, its marketing is not suppressed and its sign-up country gets
// marketing (the mail policy's no_marketing_countries), and on neither list
// otherwise. Every Brevo call is idempotent, so a replay or a successor
// converges on the same lists; a provider failure fails the task, which
// retries. An address Brevo takes no contact for fails the task only once every
// other address was added.
func SyncProductUpdatesForUser(
	syncProductUpdatesForUser *SyncProductUpdatesForUserArgs,
	clientSession *session.ClientSession,
) (*SyncProductUpdatesForUserResult, error) {
	userId := syncProductUpdatesForUser.UserId
	if userId == (server.Id{}) {
		if clientSession.ByJwt == nil {
			glog.Warningf("[product_updates]sync names no user\n")
			return &SyncProductUpdatesForUserResult{}, nil
		}
		userId = clientSession.ByJwt.UserId
	}

	productUpdates, marketingSuppressed, noMarketingCountry, userEmails := model.GetProductUpdateUserEmailsForUser(
		clientSession.Ctx,
		userId,
	)
	// the last refusal of an address Brevo takes no contact for: the others go
	// first, then it fails the task, which asks again
	var refusedErr error
	// the network's confirmed product-updates address, for a network with no
	// email login (product_updates_email_controller.go), follows the same rule
	if networkId, ok := model.GetAdminNetworkId(clientSession.Ctx, userId); ok {
		err := syncProductUpdatesEmail(clientSession, networkId, productUpdates && !marketingSuppressed && !noMarketingCountry)
		if isBrevoRefusedContact(err) {
			refusedErr = err
		} else if err != nil {
			return nil, err
		}
	}
	if productUpdates && !marketingSuppressed && !noMarketingCountry {
		for i, userEmail := range userEmails {
			glog.Infof("[product_updates][%d/%d]add to product updates %s\n", i+1, len(userEmails), maskEmail(userEmail))
			err := BrevoAddToList(clientSession.Ctx, userEmail, productUpdatesListId())
			if isBrevoRefusedContact(err) {
				refusedErr = err
				continue
			}
			if err != nil {
				return nil, err
			}
		}
	} else {
		// an opt-out, or a marketing suppression or a country the lists leave out
		reason := "opted out"
		switch {
		case !productUpdates:
		case marketingSuppressed:
			reason = "marketing suppressed"
		default:
			reason = "no marketing to the sign-up country"
		}
		for i, userEmail := range userEmails {
			glog.Infof("[product_updates][%d/%d]remove from new networks %s (%s)\n", i+1, len(userEmails), maskEmail(userEmail), reason)
			err := BrevoRemoveFromList(clientSession.Ctx, userEmail, newNetworksListId())
			if err != nil {
				return nil, err
			}
			glog.Infof("[product_updates][%d/%d]remove from product updates %s (%s)\n", i+1, len(userEmails), maskEmail(userEmail), reason)
			err = BrevoRemoveFromList(clientSession.Ctx, userEmail, productUpdatesListId())
			if err != nil {
				return nil, err
			}
		}
	}

	if refusedErr != nil {
		return nil, refusedErr
	}
	return &SyncProductUpdatesForUserResult{}, nil
}

func SyncProductUpdatesForUserPost(
	syncProductUpdatesForUser *SyncProductUpdatesForUserArgs,
	syncProductUpdatesForUserResult *SyncProductUpdatesForUserResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	return nil
}

// ----- the marketing suppression's Brevo mirror -----

// SuppressNetworkMarketing stops every campaign's mail to the network (the
// first suppression's time stays, and its reason unless a connection lifts
// that reason and not this one; model.SuppressNetworkMarketingInTx) and
// mirrors it to Brevo: the product-updates sync, queued in the same
// transaction, takes the admin's email logins off the lists. Every call queues
// the sync, so a replayed bounce or complaint also mirrors a suppression
// recorded before the mirror existed.
func SuppressNetworkMarketing(ctx context.Context, networkId server.Id, reason string, now time.Time) {
	server.Tx(ctx, func(tx server.PgTx) {
		model.SuppressNetworkMarketingInTx(tx, ctx, networkId, reason, now)
		scheduleSyncProductUpdatesForNetworkInTx(tx, ctx, networkId)
	})
}

// LiftNetworkMarketingSuppression clears a suppression whose reason is in
// `liftable` (the scan's: a "switched" answer, never a bounce or
// complaint) and, when it lifted one, queues the product-updates sync in the
// same transaction. The sync puts the admin's email logins back on
// network_users only if product updates are still on when it runs. Returns
// whether it lifted.
func LiftNetworkMarketingSuppression(ctx context.Context, networkId server.Id, liftable []string) (lifted bool) {
	server.Tx(ctx, func(tx server.PgTx) {
		lifted = model.LiftNetworkMarketingSuppressionInTx(tx, ctx, networkId, liftable)
		if lifted {
			scheduleSyncProductUpdatesForNetworkInTx(tx, ctx, networkId)
		}
	})
	return
}

// scheduleSyncProductUpdatesForNetworkInTx queues the sync of the network
// admin's logins. A network that no longer exists has nothing to sync: its
// removal queued RemoveProductUpdates, which deletes the contacts.
func scheduleSyncProductUpdatesForNetworkInTx(tx server.PgTx, ctx context.Context, networkId server.Id) {
	userId, ok := model.GetNetworkAdminUserIdInTx(tx, ctx, networkId)
	if !ok {
		return
	}
	// an in-process owner of no user and no address: the args name the user.
	// A worker built before they did fails such a task, and it retries until
	// a current worker runs it, rather than syncing the old way (which never
	// removes for a suppression).
	clientSession := session.NewLocalClientSession(ctx, "", nil)
	defer clientSession.Cancel()
	ScheduleSyncProductUpdatesForUser(clientSession, userId, tx)
}

// MirrorNetworkMarketingSuppressions queues the product-updates sync for the
// admin of every network whose marketing is suppressed, for the suppressions
// recorded before the mirror existed, and of every network whose sign-up kept
// the no-marketing outcome, so none is left on the lists (bringyourctl
// reengagement mirror-suppressions). A sign-up keeps its outcomes, not its
// country (owner, 2026-12-10), so a country added to the mail policy's
// no_marketing_countries later reaches only the sign-ups after it. The syncs are paced
// (ProductUpdatesMirrorSettings). Safe to repeat: queued syncs coalesce per
// user, and the sync of a mirrored network changes nothing. Returns how many
// networks it queued, by kind.
func MirrorNetworkMarketingSuppressions(ctx context.Context) (suppressed int, noMarketingCountry int) {
	pacer := newProductUpdatesSyncPacer(server.NowUtc(), DefaultProductUpdatesMirrorSettings())
	suppressed = mirrorNetworkMarketingSuppressions(ctx, pacer, 1000)
	noMarketingCountry = mirrorNoMarketingCountryNetworks(ctx, model.Onboarding().MailPolicy().NoMarketingCountryCodes(), pacer, 1000)
	return
}

func mirrorNetworkMarketingSuppressions(ctx context.Context, pacer *productUpdatesSyncPacer, pageSize int) (queued int) {
	return mirrorProductUpdatesNetworkAdmins(ctx, pacer, func(after *server.Id) []*model.ProductUpdatesNetworkAdmin {
		return model.ListMarketingSuppressedNetworkAdmins(ctx, after, pageSize)
	})
}

func mirrorNoMarketingCountryNetworks(ctx context.Context, countries []string, pacer *productUpdatesSyncPacer, pageSize int) (queued int) {
	return mirrorProductUpdatesNetworkAdmins(ctx, pacer, func(after *server.Id) []*model.ProductUpdatesNetworkAdmin {
		return model.ListNoMarketingCountryNetworkAdmins(ctx, countries, after, pageSize)
	})
}

// mirrorProductUpdatesNetworkAdmins queues the product-updates sync of every
// admin a paged listing returns, one transaction a page, each at the pacer's
// next slot, and returns how many it queued.
func mirrorProductUpdatesNetworkAdmins(ctx context.Context, pacer *productUpdatesSyncPacer, page func(after *server.Id) []*model.ProductUpdatesNetworkAdmin) (queued int) {
	var after *server.Id
	for {
		admins := page(after)
		if len(admins) == 0 {
			return
		}
		runAts := make([]time.Time, len(admins))
		for i := range admins {
			runAts[i] = pacer.next()
		}
		server.Tx(ctx, func(tx server.PgTx) {
			// the owner scheduleSyncProductUpdatesForNetworkInTx uses
			clientSession := session.NewLocalClientSession(ctx, "", nil)
			defer clientSession.Cancel()
			for i, admin := range admins {
				scheduleSyncProductUpdatesForUserAt(clientSession, admin.AdminUserId, runAts[i], tx)
			}
		})
		queued += len(admins)
		after = &admins[len(admins)-1].NetworkId
	}
}

type RemoveProductUpdatesArgs struct {
	// keeps the arguments out of task logs (task.ArgumentsForLog): the user
	// auth is an email or a phone number (owner 2026-12-08: "logs should not
	// include unhashed ids")
	Private  bool   `json:"_private_task_arguments,omitempty"`
	UserAuth string `json:"user_auth"`
}

type RemoveProductUpdatesResult struct {
}

func ScheduleRemoveProductUpdates(clientSession *session.ClientSession, userAuth string, tx server.PgTx) {
	task.ScheduleTaskInTx(
		tx,
		RemoveProductUpdates,
		&RemoveProductUpdatesArgs{
			Private:  true,
			UserAuth: userAuth,
		},
		clientSession,
		task.RunOnce("remove_product_updates", userAuth),
	)
}

func RemoveProductUpdates(
	removeProductUpdates *RemoveProductUpdatesArgs,
	clientSession *session.ClientSession,
) (*RemoveProductUpdatesResult, error) {
	_, authType := model.NormalUserAuthV1(&removeProductUpdates.UserAuth)
	if authType == model.UserAuthTypeEmail {
		glog.Infof("[product_updates]remove email %s\n", maskEmail(removeProductUpdates.UserAuth))
		err := BrevoRemoveContact(clientSession.Ctx, removeProductUpdates.UserAuth)
		if err != nil {
			return nil, err
		}
	}
	return &RemoveProductUpdatesResult{}, nil
}

func RemoveProductUpdatesPost(
	removeProductUpdates *RemoveProductUpdatesArgs,
	removeProductUpdatesResult *RemoveProductUpdatesResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	return nil
}
