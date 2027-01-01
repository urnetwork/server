package model

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Self-serve Embed (owner decisions 2026-12-08: "Anyone can request, we
// approve", and "accepting the embed terms is just visit ur.io/embed and
// accept the terms, which are stored in the db"; EMBED1.md §7).
//
// A network asks for an Embed starter pack with POST /network/embed/request:
// its app, website, use case, and expected monthly users and data. The
// request is editable while pending. The first one owes support@ur.io one
// notification, added to the account message outbox in the request's
// transaction; the support loop files it for the owner. The owner approves it
// with an offer (bringyourctl network embed-approve: the client allowance,
// the monthly data and the term, with the version of the terms) or declines
// it (embed-decline). The network then accepts the offered terms with POST
// /network/embed/accept. In one transaction that records the acceptance (the
// version, the SHA-256 of the exact markdown served, who accepted it and from
// what address) and starts the pack from the offer as bringyourctl network
// embed-starter does: it enables Embed, sets the client allowance and the
// monthly data, and grants the current month; the taskworker's sweep grants
// each later month. An accepted term holds at least its months in full
// (NetworkEmbedAcceptedTermEnd).
//
// A declined network may request again once the decline's cooldown ends
// (NetworkEmbedRequestSettings, 30 days; owner 2026-12-08, "Yes, after 30
// days"): the new request replaces the declined one, which is kept in
// embed_request_history. GET /network/embed reports where the network is
// (networkEmbedStatus), with the request, the offer, the grant, the time the
// terms were accepted and, while declined, when it may request again. Each
// POST answers the same body, and each refusal carries a stable error.code.

// GET /network/embed's status.
const (
	NetworkEmbedStatusNone      = "none"
	NetworkEmbedStatusRequested = "requested"
	NetworkEmbedStatusApproved  = "approved"
	NetworkEmbedStatusDeclined  = "declined"
	NetworkEmbedStatusActive    = "active"
	NetworkEmbedStatusEnded     = "ended"
)

// embed_request.status: the request's own state, which networkEmbedStatus
// folds together with the network's Embed flag and grant.
const (
	EmbedRequestPending  = "pending"
	EmbedRequestApproved = "approved"
	EmbedRequestDeclined = "declined"
	EmbedRequestAccepted = "accepted"
)

// The offer an approval makes unless the owner names another (owner,
// 2026-12-08): 100,000 monthly active users and 10 TB a month (decimal, the
// terms' "no billing or cutoff up to 10 TB a month"), for 3 months.
const (
	DefaultEmbedOfferClientLimit      = 100_000
	DefaultEmbedOfferMonthlyByteCount = ByteCount(10_000_000_000_000)
	DefaultEmbedOfferMonths           = 3
)

// The bounds of a request's fields.
const (
	embedRequestMaxAppNameLength            = 128
	embedRequestMaxWebsiteLength            = 256
	embedRequestMaxUseCaseLength            = 4000
	embedRequestMaxExpectedMonthlyUsers     = 1_000_000_000
	embedRequestMaxExpectedMonthlyByteCount = ByteCount(1_000_000_000_000_000_000)
	embedRequestMaxContactEmailLength       = 254
)

// The refusals of a request without a country or a contact email. A page
// loaded before the fields existed sends neither, and shows these.
const (
	networkEmbedCountryMessage      = "Please choose your country. If you don't see the field, reload the page."
	networkEmbedContactEmailMessage = "Please enter a contact email address. If you don't see the field, reload the page."
	networkEmbedInvalidEmailMessage = "Enter a valid email address, such as name@example.com."
)

// The account message support gets of a network's request (controller
// EmbedRequestTemplate renders it), and its address.
const (
	EmbedRequestTemplateName  = "embed_request"
	EmbedRequestNotifyAddress = "support@ur.io"
)

// The audit_network_event types of the owner's decisions.
const (
	AuditEventTypeNetworkEmbedApprove AuditEventType = "embed_approve"
	AuditEventTypeNetworkEmbedDecline AuditEventType = "embed_decline"
)

const networkEmbedUserSessionMessage = "Requires the network's sign-in token."

// The error.code of each self-serve Embed refusal, stable for the ur.io page;
// error.message is for people and may change.
const (
	// POST /network/embed/request and /accept take only the network's
	// sign-in token
	NetworkEmbedErrorNotSignInToken = "not_sign_in_token"
	// GET /network/embed takes the network's sign-in token or an API key
	NetworkEmbedErrorNotNetworkToken = "not_network_token"
	// a request's field is out of its bounds; error.field names it
	NetworkEmbedErrorInvalidField = "invalid_field"
	// a declined network requests before request_again_at
	NetworkEmbedErrorDeclineCooldown = "decline_cooldown"
	// a request while the offer waits for its acceptance
	NetworkEmbedErrorAlreadyApproved = "already_approved"
	// a request or an acceptance while Embed is active
	NetworkEmbedErrorAlreadyActive = "already_active"
	// a request after the starter pack ended
	NetworkEmbedErrorPackEnded = "pack_ended"
	// an acceptance without an approved offer
	NetworkEmbedErrorNotApproved = "not_approved"
	// an acceptance of another terms version than the offer's
	NetworkEmbedErrorTermsOutdated = "terms_outdated"
)

// A refusal with its code.
func networkEmbedRefusal(code string, message string) *NetworkEmbedError {
	return &NetworkEmbedError{
		Message: message,
		Code:    code,
	}
}

// The tunables of self-serve Embed.
type NetworkEmbedRequestSettings struct {
	// How long a declined network waits, from the decline, before it may
	// request again: 30 days (owner 2026-12-08, "Yes, after 30 days"). Zero or
	// less: at once.
	DeclineCooldown time.Duration
}

func DefaultNetworkEmbedRequestSettings() *NetworkEmbedRequestSettings {
	return &NetworkEmbedRequestSettings{
		DeclineCooldown: 30 * 24 * time.Hour,
	}
}

// When a network whose request was declined at decisionTime may request
// again.
func (self *NetworkEmbedRequestSettings) requestAgainTime(decisionTime time.Time) time.Time {
	return decisionTime.Add(max(0, self.DeclineCooldown))
}

var ErrNetworkEmbedDecisionRefused = errors.New("embed decision: refused; nothing was written")

var ErrNetworkEmbedDecisionDigestMismatch = errors.New("embed decision: --expect is not the digest of this decision and the request's state now; nothing was written; run the dry run again")

// A network's request as it filled it in (GET /network/embed's request).
type NetworkEmbedRequest struct {
	AppName              string    `json:"app_name"`
	Website              string    `json:"website"`
	UseCase              string    `json:"use_case"`
	ExpectedMonthlyUsers int64     `json:"expected_monthly_users"`
	ExpectedMonthlyBytes ByteCount `json:"expected_monthly_bytes"`
	RequestedAt          time.Time `json:"requested_at"`
	// ISO 3166-1 alpha-2, lowercase. It and ContactEmail are empty on a request
	// made before the fields existed.
	CountryCode  string `json:"country_code"`
	ContactEmail string `json:"contact_email"`
}

// The owner's offer (GET /network/embed's offer), set once approved.
type NetworkEmbedOffer struct {
	ClientLimit   int       `json:"client_limit"`
	MonthlyBytes  ByteCount `json:"monthly_bytes"`
	Months        int       `json:"months"`
	TermsVersion  string    `json:"terms_version"`
	TermsMarkdown string    `json:"terms_markdown"`
}

// The network's starter pack (GET /network/embed's grant), set once active.
// While active, its client_limit and active_clients are authoritative; the
// top-level client_limit and active_client_count mirror them.
type NetworkEmbedGrantSummary struct {
	// the term: [StartTime, EndTime), EndTime exclusive, the start of a UTC
	// month
	StartTime    time.Time `json:"start_time"`
	EndTime      time.Time `json:"end_time"`
	ClientLimit  int       `json:"client_limit"`
	MonthlyBytes ByteCount `json:"monthly_bytes"`
	// what this month's grant has spent; the network's daily free data is
	// spent before it each day
	UsedBytesThisMonth ByteCount `json:"used_bytes_this_month"`
	ActiveClients      int       `json:"active_clients"`
}

// One embed_request row, with the network's name and the requester's login
// for the owner's list.
type NetworkEmbedRequestRecord struct {
	NetworkId server.Id
	// the owner's list only
	NetworkName string
	// the requester's email or phone login, empty without one; the owner's
	// list only
	AccountUserAuth string
	UserId          server.Id
	Request         NetworkEmbedRequest
	// embed_request.status
	Status       string
	UpdateTime   time.Time
	DecisionTime *time.Time
	Offer        *NetworkEmbedOffer
	AcceptTime   *time.Time
	// the requests this one replaced (embed_request_history)
	EarlierRequestCount int
}

// POST /network/embed/request
type NetworkEmbedRequestArgs struct {
	AppName              string    `json:"app_name"`
	Website              string    `json:"website"`
	UseCase              string    `json:"use_case"`
	ExpectedMonthlyUsers int64     `json:"expected_monthly_users"`
	ExpectedMonthlyBytes ByteCount `json:"expected_monthly_bytes"`
	// the country the requester or their company is based in, ISO 3166-1
	// alpha-2 in either case
	CountryCode string `json:"country_code"`
	// where to ask a question about the request; used for nothing else
	ContactEmail string `json:"contact_email"`
}

// POST /network/embed/accept
type NetworkEmbedAcceptArgs struct {
	TermsVersion string `json:"terms_version"`
}

// The fields of support's notification of a request (controller
// EmbedRequestTemplate).
type EmbedRequestNotice struct {
	NetworkId            server.Id `json:"network_id"`
	NetworkName          string    `json:"network_name"`
	AccountUserAuth      string    `json:"account_user_auth"`
	AppName              string    `json:"app_name"`
	Website              string    `json:"website"`
	UseCase              string    `json:"use_case"`
	ExpectedMonthlyUsers int64     `json:"expected_monthly_users"`
	ExpectedMonthlyBytes ByteCount `json:"expected_monthly_bytes"`
	RequestTime          time.Time `json:"request_time"`
	CountryCode          string    `json:"country_code"`
	ContactEmail         string    `json:"contact_email"`
}

// networkEmbedUserSession reports whether the session is the network's own
// sign-in token: no client, no API key. Requesting Embed and accepting its
// terms are the account holder's acts, recorded with their user.
func networkEmbedUserSession(clientSession *session.ClientSession) bool {
	return clientDataCapNetworkSession(clientSession) &&
		!clientSession.ApiKeyAuthenticated &&
		!clientSession.UnsignedIdentity &&
		clientSession.ByJwt.UserId != (server.Id{})
}

// networkEmbedStatus folds the network's Embed flag, its monthly allowance
// row (nil without one) and its request's state (empty without one) into GET
// /network/embed's status at now. Embed on with a running term, or on without
// any allowance (enabled by the team before self-serve), is active. Otherwise
// the request decides while it is pending, approved or declined. A network
// whose Embed or term ended, or whose accepted pack ended, is ended; every
// other network is none.
func networkEmbedStatus(enabled bool, everEnabled bool, grant *NetworkEmbedGrant, requestStatus string, now time.Time) string {
	running := grant != nil && !now.Before(grant.StartTime) && now.Before(grant.EndTime)
	if enabled && (grant == nil || running) {
		return NetworkEmbedStatusActive
	}
	switch requestStatus {
	case EmbedRequestPending:
		return NetworkEmbedStatusRequested
	case EmbedRequestApproved:
		return NetworkEmbedStatusApproved
	case EmbedRequestDeclined:
		return NetworkEmbedStatusDeclined
	}
	if everEnabled || grant != nil || requestStatus == EmbedRequestAccepted {
		return NetworkEmbedStatusEnded
	}
	return NetworkEmbedStatusNone
}

// The refusal of a request in a status that takes none; requestAgainAt is
// when a declined network may request again.
func networkEmbedRequestRefusal(status string, requestAgainAt *time.Time) *NetworkEmbedError {
	switch status {
	case NetworkEmbedStatusApproved:
		return networkEmbedRefusal(NetworkEmbedErrorAlreadyApproved, "Your Embed request is approved. Review and accept the terms to start, or write to support@ur.io to change it.")
	case NetworkEmbedStatusDeclined:
		message := "Your Embed request was declined. Write to support@ur.io if your plans have changed."
		if requestAgainAt != nil {
			message = fmt.Sprintf("Your Embed request was declined. You can request again from %s, or write to support@ur.io if your plans have changed.", requestAgainAt.UTC().Format("January 2, 2006"))
		}
		return networkEmbedRefusal(NetworkEmbedErrorDeclineCooldown, message)
	case NetworkEmbedStatusActive:
		return networkEmbedRefusal(NetworkEmbedErrorAlreadyActive, "Embed is already active for this network.")
	default:
		return networkEmbedRefusal(NetworkEmbedErrorPackEnded, "Your Embed starter period has ended. Write to support@ur.io about the Embed agreement or an extension.")
	}
}

// Whether a request's text holds only printable characters, with line breaks
// and tabs allowed in multiline text.
func embedRequestText(value string, multiline bool) bool {
	for _, r := range value {
		if multiline && (r == '\n' || r == '\r' || r == '\t') {
			continue
		}
		if unicode.IsControl(r) {
			return false
		}
	}
	return utf8.ValidString(value)
}

// The stored form of a request's country code, and whether it names a
// country: the ISO 3166-1 alpha-2 codes, and xk for Kosovo, which has no
// assigned code and is where people are all the same. No country is left out.
func embedRequestCountryCode(value string) (string, bool) {
	countryCode := strings.ToLower(strings.TrimSpace(value))
	if countryCode == "xk" {
		return countryCode, true
	}
	_, ok := ISOCountryName(countryCode)
	return countryCode, ok
}

// A request's country as the owner reads it, "Germany (DE)".
func EmbedRequestCountryText(countryCode string) string {
	if countryCode == "" {
		return "not given"
	}
	name, ok := ISOCountryName(countryCode)
	if !ok {
		if strings.EqualFold(countryCode, "xk") {
			name = "Kosovo"
		} else {
			return strings.ToUpper(countryCode)
		}
	}
	return fmt.Sprintf("%s (%s)", name, strings.ToUpper(countryCode))
}

// The stored form of a contact email, or false for what is not one address
// with a domain.
func embedRequestContactEmail(value string) (string, bool) {
	if !embedRequestText(value, false) {
		return "", false
	}
	email, userAuthType := NormalUserAuth(value)
	if userAuthType != UserAuthTypeEmail || embedRequestMaxContactEmailLength < utf8.RuneCountInString(email) {
		return "", false
	}
	_, domain, ok := strings.Cut(email, "@")
	if !ok || !strings.Contains(domain, ".") || strings.ContainsAny(email, " \t") {
		return "", false
	}
	return email, true
}

// The country code of the network's request, empty without a request or
// without a country.
func GetNetworkEmbedRequestCountryCode(ctx context.Context, networkId server.Id) (countryCode string) {
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(ctx, `SELECT country_code FROM embed_request WHERE network_id = $1`, networkId)
		server.WithPgResult(result, err, func() {
			if result.Next() {
				server.Raise(result.Scan(&countryCode))
			}
		})
	})
	return
}

// newNetworkEmbedRequest validates and normalizes a request. A refusal is
// invalid_field, naming the field, with the message shown to the person
// filling in the form.
func newNetworkEmbedRequest(args *NetworkEmbedRequestArgs) (*NetworkEmbedRequest, *NetworkEmbedError) {
	invalid := func(field string, message string) (*NetworkEmbedRequest, *NetworkEmbedError) {
		refusal := networkEmbedRefusal(NetworkEmbedErrorInvalidField, message)
		refusal.Field = field
		return nil, refusal
	}
	appName := strings.TrimSpace(args.AppName)
	website := strings.TrimSpace(args.Website)
	useCase := strings.TrimSpace(args.UseCase)
	if appName == "" || embedRequestMaxAppNameLength < utf8.RuneCountInString(appName) || !embedRequestText(appName, false) {
		return invalid("app_name", fmt.Sprintf("Please enter your app's name, at most %d characters.", embedRequestMaxAppNameLength))
	}
	if website == "" || embedRequestMaxWebsiteLength < utf8.RuneCountInString(website) || !embedRequestText(website, false) || strings.ContainsAny(website, " \t") || !strings.Contains(website, ".") {
		return invalid("website", fmt.Sprintf("Please enter your website, at most %d characters.", embedRequestMaxWebsiteLength))
	}
	if useCase == "" || embedRequestMaxUseCaseLength < utf8.RuneCountInString(useCase) || !embedRequestText(useCase, true) {
		return invalid("use_case", fmt.Sprintf("Please describe your use case in at most %d characters.", embedRequestMaxUseCaseLength))
	}
	if args.ExpectedMonthlyUsers < 1 || embedRequestMaxExpectedMonthlyUsers < args.ExpectedMonthlyUsers {
		return invalid("expected_monthly_users", fmt.Sprintf("Expected monthly users must be between 1 and %d.", embedRequestMaxExpectedMonthlyUsers))
	}
	if args.ExpectedMonthlyBytes < 0 || embedRequestMaxExpectedMonthlyByteCount < args.ExpectedMonthlyBytes {
		return invalid("expected_monthly_bytes", fmt.Sprintf("Expected monthly data must be between 0 and %d bytes.", embedRequestMaxExpectedMonthlyByteCount))
	}
	countryCode, ok := embedRequestCountryCode(args.CountryCode)
	if !ok {
		return invalid("country_code", networkEmbedCountryMessage)
	}
	if strings.TrimSpace(args.ContactEmail) == "" {
		return invalid("contact_email", networkEmbedContactEmailMessage)
	}
	contactEmail, ok := embedRequestContactEmail(args.ContactEmail)
	if !ok {
		return invalid("contact_email", networkEmbedInvalidEmailMessage)
	}
	return &NetworkEmbedRequest{
		CountryCode:          countryCode,
		ContactEmail:         contactEmail,
		AppName:              appName,
		Website:              website,
		UseCase:              useCase,
		ExpectedMonthlyUsers: args.ExpectedMonthlyUsers,
		ExpectedMonthlyBytes: args.ExpectedMonthlyBytes,
	}, nil
}

// The offer stored on a request, with its terms' markdown; nil without one.
func embedRequestOffer(clientLimit *int, monthlyByteCount *ByteCount, months *int, termsVersion *string) *NetworkEmbedOffer {
	if clientLimit == nil || monthlyByteCount == nil || months == nil || termsVersion == nil {
		return nil
	}
	markdown, _ := EmbedTermsMarkdown(*termsVersion)
	return &NetworkEmbedOffer{
		ClientLimit:   *clientLimit,
		MonthlyBytes:  *monthlyByteCount,
		Months:        *months,
		TermsVersion:  *termsVersion,
		TermsMarkdown: markdown,
	}
}

const networkEmbedRequestColumns = `
	embed_request.network_id,
	embed_request.user_id,
	embed_request.app_name,
	embed_request.website,
	embed_request.use_case,
	embed_request.expected_monthly_users,
	embed_request.expected_monthly_byte_count,
	embed_request.request_time,
	embed_request.update_time,
	embed_request.status,
	embed_request.decision_time,
	embed_request.offer_client_limit,
	embed_request.offer_monthly_byte_count,
	embed_request.offer_months,
	embed_request.offer_terms_version,
	embed_request.accept_time,
	network.network_name,
	network_user.user_auth,
	(
		SELECT count(*)
		FROM embed_request_history
		WHERE embed_request_history.network_id = embed_request.network_id
	),
	embed_request.country_code,
	embed_request.contact_email
`

const networkEmbedRequestFrom = `
	FROM embed_request
	LEFT JOIN network ON network.network_id = embed_request.network_id
	LEFT JOIN network_user ON network_user.user_id = embed_request.user_id
`

// Scans one row of networkEmbedRequestColumns.
func scanNetworkEmbedRequest(result server.PgResult) *NetworkEmbedRequestRecord {
	record := &NetworkEmbedRequestRecord{}
	var offerClientLimit *int
	var offerMonthlyByteCount *ByteCount
	var offerMonths *int
	var offerTermsVersion *string
	var networkName *string
	var userAuth *string
	server.Raise(result.Scan(
		&record.NetworkId,
		&record.UserId,
		&record.Request.AppName,
		&record.Request.Website,
		&record.Request.UseCase,
		&record.Request.ExpectedMonthlyUsers,
		&record.Request.ExpectedMonthlyBytes,
		&record.Request.RequestedAt,
		&record.UpdateTime,
		&record.Status,
		&record.DecisionTime,
		&offerClientLimit,
		&offerMonthlyByteCount,
		&offerMonths,
		&offerTermsVersion,
		&record.AcceptTime,
		&networkName,
		&userAuth,
		&record.EarlierRequestCount,
		&record.Request.CountryCode,
		&record.Request.ContactEmail,
	))
	record.Offer = embedRequestOffer(offerClientLimit, offerMonthlyByteCount, offerMonths, offerTermsVersion)
	if networkName != nil {
		record.NetworkName = *networkName
	}
	if userAuth != nil {
		record.AccountUserAuth = *userAuth
	}
	return record
}

// The network's request, or nil. forUpdate locks the request's row for the
// rest of the transaction.
func readNetworkEmbedRequest(ctx context.Context, query server.PgCanQuery, networkId server.Id, forUpdate bool) (record *NetworkEmbedRequestRecord) {
	sql := `SELECT ` + networkEmbedRequestColumns + networkEmbedRequestFrom + `WHERE embed_request.network_id = $1`
	if forUpdate {
		sql += ` FOR UPDATE OF embed_request`
	}
	result, err := query.Query(ctx, sql, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			record = scanNetworkEmbedRequest(result)
		}
	})
	return
}

// The latest acceptance of the Embed terms by the network, or nil.
func readNetworkEmbedAcceptTime(ctx context.Context, query server.PgCanQuery, networkId server.Id) (acceptTime *time.Time) {
	result, err := query.Query(
		ctx,
		`SELECT max(accept_time) FROM embed_terms_acceptance WHERE network_id = $1`,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&acceptTime))
		}
	})
	return
}

// What the grant of the month containing now has spent: zero before the
// month is granted, or once its balance is gone.
func readNetworkEmbedMonthUsedByteCount(ctx context.Context, query server.PgCanQuery, grant *NetworkEmbedGrant, now time.Time) (used ByteCount) {
	monthStartTime, _ := EmbedGrantMonth(now)
	if grant.BalanceId == nil || grant.CycleStartTime == nil || !grant.CycleStartTime.Equal(monthStartTime) {
		return 0
	}
	result, err := query.Query(
		ctx,
		`SELECT start_balance_byte_count, balance_byte_count FROM transfer_balance WHERE balance_id = $1`,
		*grant.BalanceId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			var startBalanceByteCount ByteCount
			var balanceByteCount ByteCount
			server.Raise(result.Scan(&startBalanceByteCount, &balanceByteCount))
			used = max(0, startBalanceByteCount-balanceByteCount)
		}
	})
	return
}

// Fills GET /network/embed's self-serve fields at now from what the embed
// fields already hold (the flag, the client allowance and the counted
// clients).
func fillNetworkEmbedSelfServe(ctx context.Context, query server.PgCanQuery, embed *NetworkEmbed, networkId server.Id, settings *NetworkEmbedRequestSettings, now time.Time) {
	record := readNetworkEmbedRequest(ctx, query, networkId, false)
	grant := readNetworkEmbedGrant(ctx, query, networkId, false)
	requestStatus := ""
	if record != nil {
		requestStatus = record.Status
		request := record.Request
		embed.Request = &request
		if record.Status == EmbedRequestApproved || record.Status == EmbedRequestAccepted {
			embed.Offer = record.Offer
		}
	}
	embed.Status = networkEmbedStatus(embed.Enabled, embed.EverEnabled, grant, requestStatus, now)
	if embed.Status == NetworkEmbedStatusDeclined && record.DecisionTime != nil {
		requestAgainAt := settings.requestAgainTime(*record.DecisionTime)
		embed.RequestAgainAt = &requestAgainAt
	}
	if grant != nil && (embed.Status == NetworkEmbedStatusActive || embed.Status == NetworkEmbedStatusEnded) {
		embed.Grant = &NetworkEmbedGrantSummary{
			StartTime:          grant.StartTime,
			EndTime:            grant.EndTime,
			ClientLimit:        embed.ClientLimit,
			MonthlyBytes:       grant.MonthlyByteCount,
			UsedBytesThisMonth: readNetworkEmbedMonthUsedByteCount(ctx, query, grant, now),
			ActiveClients:      embed.ActiveClientCount,
		}
	}
	embed.AcceptedAt = readNetworkEmbedAcceptTime(ctx, query, networkId)
}

// RequestNetworkEmbed stores or edits the network's request for an Embed
// starter pack (POST /network/embed/request), and owes support@ur.io one
// notification of each new request. Only the network's sign-in token may
// request, while the network has no request, a pending one, or a declined one
// whose cooldown ended, and Embed is not active. An edit keeps the request's
// time and owes no second notification; a request after a decline replaces
// it and keeps it in the history. It answers GET /network/embed's body, with
// `error` when it refused.
func RequestNetworkEmbed(args *NetworkEmbedRequestArgs, clientSession *session.ClientSession) (*NetworkEmbedResult, error) {
	return requestNetworkEmbed(args, clientSession, DefaultNetworkEmbedRequestSettings(), server.NowUtc())
}

// RequestNetworkEmbed with its settings and time (tests use a manual clock).
func requestNetworkEmbed(args *NetworkEmbedRequestArgs, clientSession *session.ClientSession, settings *NetworkEmbedRequestSettings, now time.Time) (*NetworkEmbedResult, error) {
	if !networkEmbedUserSession(clientSession) {
		return &NetworkEmbedResult{Error: networkEmbedRefusal(NetworkEmbedErrorNotSignInToken, networkEmbedUserSessionMessage)}, nil
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	userId := clientSession.ByJwt.UserId
	request, refusal := newNetworkEmbedRequest(args)
	if refusal == nil {
		server.Tx(ctx, func(tx server.PgTx) {
			refusal = requestNetworkEmbedInTx(ctx, tx, networkId, userId, request, settings, now)
		})
	}
	return &NetworkEmbedResult{
		NetworkEmbed: getNetworkEmbedAt(ctx, networkId, settings, now),
		Error:        refusal,
	}, nil
}

// Stores the request in the caller's transaction, or returns why it did not.
func requestNetworkEmbedInTx(
	ctx context.Context,
	tx server.PgTx,
	networkId server.Id,
	userId server.Id,
	request *NetworkEmbedRequest,
	settings *NetworkEmbedRequestSettings,
	now time.Time,
) *NetworkEmbedError {
	existing := readNetworkEmbedRequest(ctx, tx, networkId, true)
	enabled, everEnabled := readNetworkEmbedState(ctx, tx, networkId)
	grant := readNetworkEmbedGrant(ctx, tx, networkId, false)
	requestStatus := ""
	if existing != nil {
		requestStatus = existing.Status
	}
	status := networkEmbedStatus(enabled, everEnabled, grant, requestStatus, now)
	switch status {
	case NetworkEmbedStatusNone, NetworkEmbedStatusRequested:
		// a new request, or an edit of the pending one
	case NetworkEmbedStatusDeclined:
		if existing.DecisionTime != nil {
			if requestAgainAt := settings.requestAgainTime(*existing.DecisionTime); now.Before(requestAgainAt) {
				return networkEmbedRequestRefusal(status, &requestAgainAt)
			}
		}
		// the cooldown ended: the declined request goes to the history, and
		// a fresh pending request replaces it
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO embed_request_history (
					history_id,
					network_id,
					user_id,
					app_name,
					website,
					use_case,
					expected_monthly_users,
					expected_monthly_byte_count,
					request_time,
					update_time,
					status,
					decision_time,
					offer_client_limit,
					offer_monthly_byte_count,
					offer_months,
					offer_terms_version,
					accept_time,
					archive_time,
					country_code,
					contact_email
				)
				SELECT
					$2,
					network_id,
					user_id,
					app_name,
					website,
					use_case,
					expected_monthly_users,
					expected_monthly_byte_count,
					request_time,
					update_time,
					status,
					decision_time,
					offer_client_limit,
					offer_monthly_byte_count,
					offer_months,
					offer_terms_version,
					accept_time,
					$3,
					country_code,
					contact_email
				FROM embed_request
				WHERE network_id = $1
			`,
			networkId,
			server.NewId(),
			now,
		))
		server.RaisePgResult(tx.Exec(ctx, `DELETE FROM embed_request WHERE network_id = $1`, networkId))
	default:
		return networkEmbedRequestRefusal(status, nil)
	}

	var requestTime time.Time
	stored := false
	upsert, err := tx.Query(
		ctx,
		`
			INSERT INTO embed_request (
				network_id,
				user_id,
				app_name,
				website,
				use_case,
				expected_monthly_users,
				expected_monthly_byte_count,
				request_time,
				update_time,
				status,
				country_code,
				contact_email
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $8, $9, $10, $11)
			ON CONFLICT (network_id) DO UPDATE
			SET
				user_id = $2,
				app_name = $3,
				website = $4,
				use_case = $5,
				expected_monthly_users = $6,
				expected_monthly_byte_count = $7,
				update_time = $8,
				country_code = $10,
				contact_email = $11
			WHERE embed_request.status = $9
			RETURNING request_time
		`,
		networkId,
		userId,
		request.AppName,
		request.Website,
		request.UseCase,
		request.ExpectedMonthlyUsers,
		request.ExpectedMonthlyBytes,
		now,
		EmbedRequestPending,
		request.CountryCode,
		request.ContactEmail,
	)
	server.WithPgResult(upsert, err, func() {
		if upsert.Next() {
			server.Raise(upsert.Scan(&requestTime))
			stored = true
		}
	})
	if !stored {
		// decided in between
		return networkEmbedRequestRefusal(NetworkEmbedStatusApproved, nil)
	}

	notice := &EmbedRequestNotice{
		NetworkId:            networkId,
		AppName:              request.AppName,
		Website:              request.Website,
		UseCase:              request.UseCase,
		ExpectedMonthlyUsers: request.ExpectedMonthlyUsers,
		ExpectedMonthlyBytes: request.ExpectedMonthlyBytes,
		RequestTime:          requestTime,
		CountryCode:          request.CountryCode,
		ContactEmail:         request.ContactEmail,
	}
	names, err := tx.Query(
		ctx,
		`
			SELECT network.network_name, network_user.user_auth
			FROM network
			LEFT JOIN network_user ON network_user.user_id = $2
			WHERE network.network_id = $1
		`,
		networkId,
		userId,
	)
	server.WithPgResult(names, err, func() {
		if names.Next() {
			var userAuth *string
			server.Raise(names.Scan(&notice.NetworkName, &userAuth))
			if userAuth != nil {
				notice.AccountUserAuth = *userAuth
			}
		}
	})
	templateJson, err := json.Marshal(notice)
	server.Raise(err)
	// one notification per request: an edit adds the same key, which adds
	// nothing; a request after a decline has a new time and its own
	AddAccountMessageInTx(ctx, tx, &AccountMessageArgs{
		Key:          fmt.Sprintf("%s %s", networkId, requestTime.UTC().Format(time.RFC3339Nano)),
		NetworkId:    &networkId,
		UserAuth:     EmbedRequestNotifyAddress,
		TemplateName: EmbedRequestTemplateName,
		TemplateJson: string(templateJson),
	})
	return nil
}

// The requests in the owner's list: every request, or those whose
// embed_request.status is status, oldest first.
func ListNetworkEmbedRequests(ctx context.Context, status string) (records []*NetworkEmbedRequestRecord) {
	server.Db(ctx, func(conn server.PgConn) {
		records = []*NetworkEmbedRequestRecord{}
		sql := `SELECT ` + networkEmbedRequestColumns + networkEmbedRequestFrom
		args := []any{}
		if status != "" {
			sql += `WHERE embed_request.status = $1 `
			args = append(args, status)
		}
		sql += `ORDER BY embed_request.request_time, embed_request.network_id`
		result, err := conn.Query(ctx, sql, args...)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				records = append(records, scanNetworkEmbedRequest(result))
			}
		})
	})
	return
}

type NetworkEmbedDecisionAction = string

const (
	NetworkEmbedDecisionApprove NetworkEmbedDecisionAction = "approve"
	NetworkEmbedDecisionDecline NetworkEmbedDecisionAction = "decline"
)

// The owner's decision on a request (bringyourctl network embed-approve and
// embed-decline).
type NetworkEmbedDecisionArgs struct {
	NetworkId server.Id
	Action    NetworkEmbedDecisionAction
	// an approval's offer
	ClientLimit      int
	MonthlyByteCount ByteCount
	Months           int
}

// What a decision reads, decides and, for a commit, writes.
type NetworkEmbedDecisionPlan struct {
	Time time.Time
	Args NetworkEmbedDecisionArgs

	// the request now, and GET /network/embed's status
	Request *NetworkEmbedRequestRecord
	Status  string

	// what an approval stores
	Offer *NetworkEmbedOffer

	// why a commit would write nothing; empty when it can write
	Refusals []string
	// set when a commit can write
	Digest string

	// a commit
	Committed    bool
	AuditEventId *server.Id
}

func (self *NetworkEmbedDecisionPlan) refuse(format string, args ...any) {
	self.Refusals = append(self.Refusals, fmt.Sprintf(format, args...))
}

// Reads the request and the network's Embed state at now and decides what a
// commit writes; forUpdate locks the request's row for a commit.
func readNetworkEmbedDecisionPlan(ctx context.Context, query server.PgCanQuery, args NetworkEmbedDecisionArgs, now time.Time, forUpdate bool) *NetworkEmbedDecisionPlan {
	plan := &NetworkEmbedDecisionPlan{
		Time: now,
		Args: args,
	}
	plan.Request = readNetworkEmbedRequest(ctx, query, args.NetworkId, forUpdate)
	enabled, everEnabled := readNetworkEmbedState(ctx, query, args.NetworkId)
	grant := readNetworkEmbedGrant(ctx, query, args.NetworkId, false)
	requestStatus := ""
	if plan.Request != nil {
		requestStatus = plan.Request.Status
	}
	plan.Status = networkEmbedStatus(enabled, everEnabled, grant, requestStatus, now)
	decideNetworkEmbedDecisionPlan(plan)
	return plan
}

// Decides what a commit writes from what the plan read (pure).
func decideNetworkEmbedDecisionPlan(plan *NetworkEmbedDecisionPlan) {
	args := plan.Args
	plan.Refusals = nil
	plan.Offer = nil
	plan.Digest = ""
	switch {
	case plan.Request == nil:
		plan.refuse("the network %s has no Embed request", args.NetworkId)
	case plan.Request.Status == EmbedRequestAccepted:
		plan.refuse("the network accepted its offer already")
	case plan.Status == NetworkEmbedStatusActive:
		plan.refuse("Embed is already active for the network")
	}
	switch args.Action {
	case NetworkEmbedDecisionApprove:
		if plan.Request != nil && plan.Request.Request.CountryCode == "" {
			plan.refuse("the request has no country; it can't be approved until the network adds one")
		}
		if message := networkTopLevelClientLimitMessage(args.ClientLimit); message != "" {
			plan.refuse("client limit %d: %s", args.ClientLimit, message)
		}
		if args.MonthlyByteCount <= 0 || MaxNetworkEmbedGrantMonthlyByteCount < args.MonthlyByteCount {
			plan.refuse("the monthly data must be more than 0 and at most %d bytes, not %d", MaxNetworkEmbedGrantMonthlyByteCount, args.MonthlyByteCount)
		}
		if args.Months < 1 || MaxNetworkEmbedGrantMonths < args.Months {
			plan.refuse("the term must be 1 to %d months, not %d", MaxNetworkEmbedGrantMonths, args.Months)
		}
		clientLimit := args.ClientLimit
		monthlyByteCount := args.MonthlyByteCount
		months := args.Months
		termsVersion := EmbedTermsVersion
		plan.Offer = embedRequestOffer(&clientLimit, &monthlyByteCount, &months, &termsVersion)
	case NetworkEmbedDecisionDecline:
		if plan.Request != nil && plan.Request.Status == EmbedRequestDeclined {
			plan.refuse("the request is declined already")
		}
	default:
		plan.refuse("unknown action %q", args.Action)
	}
	if len(plan.Refusals) == 0 {
		plan.Digest = networkEmbedDecisionDigest(plan)
	}
}

// The sha256, in hex, of the decision's canonical text: the inputs and every
// field of the request's state a commit reads. An edit, another decision or
// an acceptance in between changes it, so a stale dry run or a repeated
// commit writes nothing.
func networkEmbedDecisionDigest(plan *NetworkEmbedDecisionPlan) string {
	formatTime := func(t *time.Time) string {
		if t == nil {
			return "none"
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	args := plan.Args
	lines := []string{
		"urnetwork embed-decision v1",
		"network " + args.NetworkId.String(),
		"action " + args.Action,
		"status " + plan.Status,
	}
	if offer := plan.Offer; offer != nil {
		lines = append(lines, fmt.Sprintf("offer %d %d %d %s", offer.ClientLimit, offer.MonthlyBytes, offer.Months, offer.TermsVersion))
	}
	if request := plan.Request; request != nil {
		requestedAt := request.Request.RequestedAt
		updateTime := request.UpdateTime
		lines = append(lines, fmt.Sprintf(
			"request %s requested=%s updated=%s decided=%s accepted=%s",
			request.Status,
			formatTime(&requestedAt),
			formatTime(&updateTime),
			formatTime(request.DecisionTime),
			formatTime(request.AcceptTime),
		))
		if offer := request.Offer; offer != nil {
			lines = append(lines, fmt.Sprintf("stored offer %d %d %d %s", offer.ClientLimit, offer.MonthlyBytes, offer.Months, offer.TermsVersion))
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])
}

// The dry run of a decision at now: the plan in one read.
func PlanNetworkEmbedDecisionAt(ctx context.Context, args NetworkEmbedDecisionArgs, now time.Time) (plan *NetworkEmbedDecisionPlan) {
	server.Db(ctx, func(conn server.PgConn) {
		plan = readNetworkEmbedDecisionPlan(ctx, conn, args, now, false)
	})
	return
}

// The audit_network_event details of a decision.
type networkEmbedDecisionAudit struct {
	Command          string    `json:"command"`
	Action           string    `json:"action"`
	Digest           string    `json:"digest"`
	ClientLimit      int       `json:"client_limit,omitempty"`
	MonthlyByteCount ByteCount `json:"monthly_byte_count,omitempty"`
	Months           int       `json:"months,omitempty"`
	TermsVersion     string    `json:"terms_version,omitempty"`
}

// Writes the decision when its digest is expect, at now, in one transaction
// that locks the request's row and reads the state again: an approval stores
// the offer, a decline clears any; both record the decision's time and an
// audit_network_event. Returns the plan it read under the lock, and an error
// when it refuses, in which case nothing was written.
func CommitNetworkEmbedDecisionAt(ctx context.Context, args NetworkEmbedDecisionArgs, expect string, now time.Time) (plan *NetworkEmbedDecisionPlan, returnErr error) {
	server.Tx(ctx, func(tx server.PgTx) {
		returnErr = nil
		plan = readNetworkEmbedDecisionPlan(ctx, tx, args, now, true)
		if 0 < len(plan.Refusals) {
			returnErr = ErrNetworkEmbedDecisionRefused
			return
		}
		if plan.Digest != expect {
			returnErr = ErrNetworkEmbedDecisionDigestMismatch
			return
		}
		audit := &networkEmbedDecisionAudit{
			Command: "bringyourctl network embed-" + args.Action,
			Action:  args.Action,
			Digest:  plan.Digest,
		}
		eventType := AuditEventTypeNetworkEmbedDecline
		switch args.Action {
		case NetworkEmbedDecisionApprove:
			offer := plan.Offer
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE embed_request
					SET
						status = $2,
						decision_time = $3,
						offer_client_limit = $4,
						offer_monthly_byte_count = $5,
						offer_months = $6,
						offer_terms_version = $7
					WHERE network_id = $1
				`,
				args.NetworkId,
				EmbedRequestApproved,
				now,
				offer.ClientLimit,
				offer.MonthlyBytes,
				offer.Months,
				offer.TermsVersion,
			))
			audit.ClientLimit = offer.ClientLimit
			audit.MonthlyByteCount = offer.MonthlyBytes
			audit.Months = offer.Months
			audit.TermsVersion = offer.TermsVersion
			eventType = AuditEventTypeNetworkEmbedApprove
		case NetworkEmbedDecisionDecline:
			server.RaisePgResult(tx.Exec(
				ctx,
				`
					UPDATE embed_request
					SET
						status = $2,
						decision_time = $3,
						offer_client_limit = NULL,
						offer_monthly_byte_count = NULL,
						offer_months = NULL,
						offer_terms_version = NULL
					WHERE network_id = $1
				`,
				args.NetworkId,
				EmbedRequestDeclined,
				now,
			))
		}
		details, err := json.Marshal(audit)
		server.Raise(err)
		eventId := server.NewId()
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO audit_network_event (
					event_id,
					event_time,
					network_id,
					event_type,
					event_details
				)
				VALUES ($1, $2, $3, $4, $5)
			`,
			eventId,
			now,
			args.NetworkId,
			eventType,
			string(details),
		))
		plan.Committed = true
		plan.AuditEventId = &eventId
	})
	return
}

// AcceptNetworkEmbedTerms accepts the network's approved offer (POST
// /network/embed/accept). Only the network's sign-in token may accept, only
// while the status is approved, and only the terms version the offer names.
// In one ReadCommitted transaction under the network's lifecycle lock it
// records the acceptance (who, when, and the exact terms; never the caller's
// address: the server stores no user IP, owner 2026-10-13, and
// embed_terms_acceptance_address_schema.go blanks the column) and starts the
// pack from the offer as bringyourctl
// network embed-starter does, with an accepted term
// (NetworkEmbedAcceptedTermEnd); a refusal writes nothing. It answers GET
// /network/embed's body, with `error` when it refused.
func AcceptNetworkEmbedTerms(args *NetworkEmbedAcceptArgs, clientSession *session.ClientSession) (*NetworkEmbedResult, error) {
	return acceptNetworkEmbedTerms(args, clientSession, DefaultNetworkEmbedRequestSettings(), server.NowUtc())
}

// AcceptNetworkEmbedTerms with its settings and time (tests use a manual
// clock).
func acceptNetworkEmbedTerms(args *NetworkEmbedAcceptArgs, clientSession *session.ClientSession, settings *NetworkEmbedRequestSettings, now time.Time) (*NetworkEmbedResult, error) {
	if !networkEmbedUserSession(clientSession) {
		return &NetworkEmbedResult{Error: networkEmbedRefusal(NetworkEmbedErrorNotSignInToken, networkEmbedUserSessionMessage)}, nil
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	userId := clientSession.ByJwt.UserId
	var refusal *NetworkEmbedError
	committed := false
	server.Tx(ctx, func(tx server.PgTx) {
		refusal = nil
		committed = false
		// the network cannot be deleted before this transaction ends
		if err := LockPaymentNetworkInTx(tx, ctx, networkId); err != nil && !errors.Is(err, ErrPaymentNetworkNotFound) {
			server.Raise(err)
		}
		record := readNetworkEmbedRequest(ctx, tx, networkId, true)
		enabled, everEnabled := readNetworkEmbedState(ctx, tx, networkId)
		grant := readNetworkEmbedGrant(ctx, tx, networkId, false)
		requestStatus := ""
		if record != nil {
			requestStatus = record.Status
		}
		switch status := networkEmbedStatus(enabled, everEnabled, grant, requestStatus, now); {
		case status == NetworkEmbedStatusActive:
			refusal = networkEmbedRefusal(NetworkEmbedErrorAlreadyActive, "Embed is already active for this network.")
			return
		case status != NetworkEmbedStatusApproved || record.Offer == nil:
			refusal = networkEmbedRefusal(NetworkEmbedErrorNotApproved, "There is no approved Embed offer to accept.")
			return
		}
		offer := record.Offer
		markdown, ok := EmbedTermsMarkdown(offer.TermsVersion)
		if !ok || args.TermsVersion != offer.TermsVersion {
			refusal = networkEmbedRefusal(NetworkEmbedErrorTermsOutdated, "These are not the terms of your Embed offer. Review the terms again, then accept them.")
			return
		}
		plan := readNetworkEmbedStarterPlan(ctx, tx, NetworkEmbedStarterArgs{
			NetworkId:        networkId,
			Action:           NetworkEmbedStarterSet,
			MonthlyByteCount: offer.MonthlyBytes,
			Months:           offer.Months,
			ClientLimit:      offer.ClientLimit,
			AcceptedTerm:     true,
		}, now, true)
		if 0 < len(plan.Refusals) {
			refusal = networkEmbedRefusal(NetworkEmbedErrorNotApproved, "Your Embed offer can't be started. Write to support@ur.io.")
			return
		}
		applyNetworkEmbedStarterPlanInTx(ctx, tx, plan, "POST /network/embed/accept")
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO embed_terms_acceptance (
					acceptance_id,
					network_id,
					user_id,
					terms_version,
					terms_sha256,
					accept_time
				)
				VALUES ($1, $2, $3, $4, $5, $6)
			`,
			server.NewId(),
			networkId,
			userId,
			offer.TermsVersion,
			EmbedTermsSha256(markdown),
			now,
		))
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE embed_request
				SET
					status = $2,
					accept_time = $3
				WHERE network_id = $1
			`,
			networkId,
			EmbedRequestAccepted,
			now,
		))
		committed = true
	}, server.TxReadCommitted)
	if committed {
		// this process sees the change at once; others within the cache ttls
		networkEmbedLocal.Remove(networkId)
		networkClientLimitLocal.Remove(networkId)
	}
	return &NetworkEmbedResult{
		NetworkEmbed: getNetworkEmbedAt(ctx, networkId, settings, now),
		Error:        refusal,
	}, nil
}

// FormatDecimalByteCount writes a byte count in decimal units, as Embed
// offers state data: 10 TB is 10,000,000,000,000 bytes. A count that is not a
// whole number of the largest unit it reaches keeps up to two decimals.
func FormatDecimalByteCount(byteCount ByteCount) string {
	units := []struct {
		size ByteCount
		name string
	}{
		{size: 1_000_000_000_000_000, name: "PB"},
		{size: 1_000_000_000_000, name: "TB"},
		{size: 1_000_000_000, name: "GB"},
		{size: 1_000_000, name: "MB"},
		{size: 1_000, name: "kB"},
	}
	for _, unit := range units {
		if unit.size <= byteCount {
			if byteCount%unit.size == 0 {
				return fmt.Sprintf("%d %s", byteCount/unit.size, unit.name)
			}
			value := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", float64(byteCount)/float64(unit.size)), "0"), ".")
			return fmt.Sprintf("%s %s", value, unit.name)
		}
	}
	return fmt.Sprintf("%d B", byteCount)
}
