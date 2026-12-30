package model

// Cases about a name (sidecar DESIGN-NAMES.md sections 2 to 5): an X claim that a person decides, a claim by a right to
// the name (a mark, or one's own name), and what people reported about a name.
//
//	state       who acts                                                    until
//	checking    the team checks a claim at its source, or reads reports     -
//	incomplete  the claimant completes a claim, asked in the last entry      14 days, then it closes and the holder never hears of it
//	answering   the holder may answer                                       20 days and one time 7 more; an X claim's 7 days
//	deciding    a person decides                                            5 business days
//	decided     the name moves on its day, or the case is over              7 days; then 6 months for an appeal
//	appealed    another person decides, and nothing moves meanwhile         5 business days
//	closed      nothing is left to do                                       deleted 13 months after it was over
//
// The holder is told of a claim by right only once it is complete and checked (network_name_staff_model.go). Each side
// reads its own words, the team's words to it and the public evidence, never the other side's words or address. Somebody
// without an account here reads its case with the key in the mails' links, which is derived from the case's id and kept
// nowhere.

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

const (
	NetworkNameCaseX      = "x_claim"
	NetworkNameCaseRights = "rights"
	NetworkNameCaseReport = "report"
)

const (
	NetworkNameCaseChecking   = "checking"
	NetworkNameCaseIncomplete = "incomplete"
	NetworkNameCaseAnswering  = "answering"
	NetworkNameCaseDeciding   = "deciding"
	NetworkNameCaseDecided    = "decided"
	NetworkNameCaseAppealed   = "appealed"
	NetworkNameCaseClosed     = "closed"
)

const (
	NetworkNameGroundRegistered   = "registered"
	NetworkNameGroundUnregistered = "unregistered"
	NetworkNameGroundLikeness     = "likeness"
)

const (
	NetworkNameDecisionUpheld    = "upheld"
	NetworkNameDecisionRefused   = "refused"
	NetworkNameDecisionDismissed = "dismissed"
	NetworkNameDecisionRename    = "rename"
	NetworkNameDecisionReversed  = "reversed"
)

// Who is who in a case. A report's sender is no side.
const (
	NetworkNameCaseRoleHolder   = "holder"
	NetworkNameCaseRoleClaimant = "claimant"
)

// Who wrote an entry.
const (
	NetworkNameCaseAuthorHolder   = "holder"
	NetworkNameCaseAuthorClaimant = "claimant"
	NetworkNameCaseAuthorTeam     = "team"
	// the agent that helps the team: the sides see the team
	NetworkNameCaseAuthorAgent = "agent"
)

// Who reads an entry. Of a side's own words the other side sees that there are some, and their links.
const (
	NetworkNameCaseAudienceBoth     = "both"
	NetworkNameCaseAudienceHolder   = "holder"
	NetworkNameCaseAudienceClaimant = "claimant"
	NetworkNameCaseAudienceStaff    = "staff"
)

const (
	NetworkNameCaseEntryOpened    = "opened"
	NetworkNameCaseEntryMessage   = "message"
	NetworkNameCaseEntryAsk       = "ask"
	NetworkNameCaseEntryNotice    = "notice"
	NetworkNameCaseEntryAnswer    = "answer"
	NetworkNameCaseEntryObjection = "objection"
	NetworkNameCaseEntryExtended  = "extended"
	NetworkNameCaseEntryWithdrawn = "withdrawn"
	NetworkNameCaseEntryFrozen    = "frozen"
	NetworkNameCaseEntryHidden    = "hidden"
	NetworkNameCaseEntryShown     = "shown"
	NetworkNameCaseEntryMoved     = "moved"
	// the team's alone: the result of a check at its source, and a draft of a decision
	NetworkNameCaseEntryRightOk     = "right_ok"
	NetworkNameCaseEntryRightNo     = "right_no"
	NetworkNameCaseEntryAuthorityOk = "authority_ok"
	NetworkNameCaseEntryAuthorityNo = "authority_no"
	NetworkNameCaseEntryDraft       = "draft"
	NetworkNameCaseEntryNote        = "note"
)

// The categories of a report, and where the name was seen.
var networkNameReportCategories = []string{"impersonation", "phishing", "hate", "other"}
var networkNameReportPlaces = []string{"leaderboard", "invite", "share", "consent", "mail", "site"}

// What a form takes. The sdk's forms hold people to the same.
const (
	networkNameTextMaxLength  = 4000
	networkNameFieldMaxLength = 200
	networkNameLinkMaxLength  = 500
	networkNameLinkMaxCount   = 10
)

type NetworkNameCase struct {
	CaseId             server.Id
	Kind               string
	NetworkName        string
	HolderNetworkId    *server.Id
	ClaimantNetworkId  *server.Id
	ClaimantUserId     *server.Id
	ClaimId            *server.Id
	State              string
	Reason             string
	Ground             string
	Mark               string
	MarkOffice         string
	MarkNumber         string
	Links              []string
	ClaimantName       string
	Represents         string
	ContactEmail       string
	ContactLocale      string
	ProfileToken       string
	Category           string
	CreateTime         time.Time
	NoticeTime         *time.Time
	AnswerTime         *time.Time
	Extended           bool
	DecideTime         *time.Time
	Decision           string
	DecisionReason     string
	DecisionBy         *server.Id
	DecisionTime       *time.Time
	MoveTime           *time.Time
	MovedTime          *time.Time
	AppealTime         *time.Time
	AppealBy           string
	AppealText         string
	AppealDecision     string
	AppealReason       string
	AppealDecisionBy   *server.Id
	AppealDecisionTime *time.Time
	ReviewTime         *time.Time
	ReviewBy           *server.Id
	CloseTime          *time.Time
	// when the case's key was first used: whoever has the mail of ContactEmail sent the claim, or knows of it
	KeyTime *time.Time
}

const networkNameCaseColumns = `
	case_id, kind, network_name, holder_network_id, claimant_network_id, claimant_user_id, claim_id, state, reason, ground,
	mark, mark_office, mark_number, links, COALESCE(claimant_name, ''), COALESCE(represents, ''),
	COALESCE(contact_email, ''), contact_locale, COALESCE(profile_token, ''), category, create_time, notice_time,
	answer_time, extended, decide_time, decision, decision_reason, decision_by, decision_at, move_time, moved_time,
	appeal_time, appeal_by, appeal_text, appeal_decision, appeal_reason, appeal_decision_by, appeal_decision_at,
	review_time, review_by, close_time, key_time
`

func getNetworkNameCasesInTx(ctx context.Context, query server.PgCanQuery, where string, args ...any) []*NetworkNameCase {
	cases := []*NetworkNameCase{}
	result, err := query.Query(ctx, `SELECT `+networkNameCaseColumns+` FROM network_name_case `+where, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			nameCase := &NetworkNameCase{}
			var links []byte
			server.Raise(result.Scan(
				&nameCase.CaseId, &nameCase.Kind, &nameCase.NetworkName, &nameCase.HolderNetworkId, &nameCase.ClaimantNetworkId,
				&nameCase.ClaimantUserId, &nameCase.ClaimId, &nameCase.State, &nameCase.Reason, &nameCase.Ground, &nameCase.Mark,
				&nameCase.MarkOffice, &nameCase.MarkNumber, &links, &nameCase.ClaimantName, &nameCase.Represents,
				&nameCase.ContactEmail, &nameCase.ContactLocale, &nameCase.ProfileToken, &nameCase.Category, &nameCase.CreateTime,
				&nameCase.NoticeTime, &nameCase.AnswerTime, &nameCase.Extended, &nameCase.DecideTime, &nameCase.Decision,
				&nameCase.DecisionReason, &nameCase.DecisionBy, &nameCase.DecisionTime, &nameCase.MoveTime, &nameCase.MovedTime,
				&nameCase.AppealTime, &nameCase.AppealBy, &nameCase.AppealText, &nameCase.AppealDecision, &nameCase.AppealReason,
				&nameCase.AppealDecisionBy, &nameCase.AppealDecisionTime, &nameCase.ReviewTime, &nameCase.ReviewBy, &nameCase.CloseTime,
				&nameCase.KeyTime,
			))
			nameCase.Links = networkNameLinksOf(links)
			cases = append(cases, nameCase)
		}
	})
	return cases
}

func networkNameLinksOf(value []byte) []string {
	links := []string{}
	if 0 < len(value) {
		server.Raise(json.Unmarshal(value, &links))
	}
	return links
}

func networkNameLinksJson(links []string) string {
	if links == nil {
		links = []string{}
	}
	value, err := json.Marshal(links)
	server.Raise(err)
	return string(value)
}

func getNetworkNameCaseInTx(ctx context.Context, query server.PgCanQuery, caseId server.Id) *NetworkNameCase {
	if cases := getNetworkNameCasesInTx(ctx, query, `WHERE case_id = $1`, caseId); 0 < len(cases) {
		return cases[0]
	}
	return nil
}

// Reads the case under its name's lock, which every change of a case and of a name holds.
func lockNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, caseId server.Id) *NetworkNameCase {
	nameCase := getNetworkNameCaseInTx(ctx, tx, caseId)
	if nameCase == nil {
		return nil
	}
	lockNetworkNamesInTx(ctx, tx, nameCase.NetworkName)
	return getNetworkNameCaseInTx(ctx, tx, caseId)
}

func addNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, actId string) (added bool) {
	text := func(value string) *string {
		if value == "" {
			return nil
		}
		return &value
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_name_case (
				case_id, kind, network_name, holder_network_id, claimant_network_id, claimant_user_id, claim_id, act_id, state,
				reason, ground, mark, mark_office, mark_number, links, claimant_name, represents, contact_email, contact_locale,
				profile_token, category, create_time, notice_time, answer_time, decide_time, decision, decision_at, move_time,
				moved_time, close_time
			)
			VALUES (
				$1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15::jsonb, $16, $17, $18, $19, $20, $21, $22, $23,
				$24, $25, $26, $27, $28, $29, $30
			)
			ON CONFLICT DO NOTHING
		`,
		nameCase.CaseId, nameCase.Kind, nameCase.NetworkName, nameCase.HolderNetworkId, nameCase.ClaimantNetworkId,
		nameCase.ClaimantUserId, nameCase.ClaimId, text(actId), nameCase.State, nameCase.Reason, nameCase.Ground, nameCase.Mark,
		nameCase.MarkOffice, nameCase.MarkNumber, networkNameLinksJson(nameCase.Links), text(nameCase.ClaimantName),
		text(nameCase.Represents), text(nameCase.ContactEmail), nameCase.ContactLocale, text(nameCase.ProfileToken),
		nameCase.Category, nameCase.CreateTime.UTC(), nameCase.NoticeTime, nameCase.AnswerTime, nameCase.DecideTime,
		nameCase.Decision, nameCase.DecisionTime, nameCase.MoveTime, nameCase.MovedTime, nameCase.CloseTime,
	))
	return tag.RowsAffected() == 1
}

// Writes what a step of a case changes: the columns that move, never what a side or a person wrote before.
func setNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_name_case SET
				claimant_network_id = $2, state = $3, reason = $4, notice_time = $5, answer_time = $6, extended = $7,
				decide_time = $8, decision = $9, decision_reason = $10, decision_by = $11, decision_at = $12, move_time = $13,
				moved_time = $14, appeal_time = $15, appeal_by = $16, appeal_text = $17, appeal_decision = $18,
				appeal_reason = $19, appeal_decision_by = $20, appeal_decision_at = $21, review_time = $22, review_by = $23,
				close_time = $24, category = $25
			WHERE case_id = $1
		`,
		nameCase.CaseId, nameCase.ClaimantNetworkId, nameCase.State, nameCase.Reason, nameCase.NoticeTime, nameCase.AnswerTime,
		nameCase.Extended, nameCase.DecideTime, nameCase.Decision, nameCase.DecisionReason, nameCase.DecisionBy,
		nameCase.DecisionTime, nameCase.MoveTime, nameCase.MovedTime, nameCase.AppealTime, nameCase.AppealBy, nameCase.AppealText,
		nameCase.AppealDecision, nameCase.AppealReason, nameCase.AppealDecisionBy, nameCase.AppealDecisionTime,
		nameCase.ReviewTime, nameCase.ReviewBy, nameCase.CloseTime, nameCase.Category,
	))
}

type networkNameCaseEntry struct {
	author   string
	authorId *server.Id
	kind     string
	audience string
	text     string
	links    []string
	actId    string
}

// Adds an entry, false where the same press added it before.
func addNetworkNameCaseEntryInTx(ctx context.Context, tx server.PgTx, caseId server.Id, entry *networkNameCaseEntry, now time.Time) bool {
	var actId *string
	if entry.actId != "" {
		actId = &entry.actId
	}
	tag := server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_name_case_entry (
				entry_id, case_id, act_id, author, author_id, kind, audience, text, links, create_time
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::jsonb, $10)
			ON CONFLICT DO NOTHING
		`,
		server.NewId(), caseId, actId, entry.author, entry.authorId, entry.kind, entry.audience, entry.text,
		networkNameLinksJson(entry.links), now.UTC(),
	))
	return tag.RowsAffected() == 1
}

func networkNameCaseActDoneInTx(ctx context.Context, query server.PgCanQuery, caseId server.Id, actId string) bool {
	return actId != "" && networkNameExistsInTx(
		ctx,
		query,
		`SELECT EXISTS (SELECT 1 FROM network_name_case_entry WHERE case_id = $1 AND act_id = $2)`,
		caseId,
		actId,
	)
}

// The case of a claim that goes to a person.
func newNetworkNameXCase(claim *NetworkNameClaim, now time.Time) *NetworkNameCase {
	settings := DefaultNetworkNamesSettings()
	nameCase := &NetworkNameCase{
		CaseId: server.NewId(), Kind: NetworkNameCaseX, NetworkName: claim.NetworkName, HolderNetworkId: claim.HolderNetworkId,
		ClaimantNetworkId: &claim.ClaimantNetworkId, ClaimantUserId: &claim.ClaimantUserId, ClaimId: &claim.ClaimId,
		State: NetworkNameCaseDeciding, Reason: claim.Reason, CreateTime: now,
	}
	decideTime := afterBusinessDays(now, settings.DecideDays)
	if claim.HolderNetworkId != nil {
		nameCase.NoticeTime = &now
		if claim.Reason != NetworkNameReasonObjected {
			// the seven days that every X claim gives its holder
			answerTime := now.Add(settings.NoticeWindow)
			nameCase.State, nameCase.AnswerTime = NetworkNameCaseAnswering, &answerTime
			decideTime = afterBusinessDays(answerTime, settings.DecideDays)
		}
	}
	nameCase.DecideTime = &decideTime
	return nameCase
}

func openNetworkNameXCaseInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, now time.Time) {
	addNetworkNameCaseInTx(ctx, tx, nameCase, "")
	addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, &networkNameCaseEntry{
		author: NetworkNameCaseAuthorTeam, kind: NetworkNameCaseEntryOpened, audience: NetworkNameCaseAudienceBoth,
	}, now)
	if nameCase.Reason != NetworkNameReasonObjected {
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{
			Kind: NetworkNameNoticeClaimedPerson, DateMs: unixMilliOfPointer(nameCase.AnswerTime),
		}, "opened")
	}
	oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{
		Kind: NetworkNameNoticeCasePerson, Reason: nameCase.Reason, DateMs: unixMilliOfPointer(nameCase.DecideTime),
	}, "opened")
}

func unixMilliOfPointer(t *time.Time) int64 {
	if t == nil {
		return 0
	}
	return t.UnixMilli()
}

// The record of a claim that nobody objected to, once the name moved: what its last holder appeals (S11).
func addMovedNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, claim *NetworkNameClaim, now time.Time) {
	nameCase := &NetworkNameCase{
		CaseId: server.NewId(), Kind: NetworkNameCaseX, NetworkName: claim.NetworkName, HolderNetworkId: claim.HolderNetworkId,
		ClaimantNetworkId: &claim.ClaimantNetworkId, ClaimantUserId: &claim.ClaimantUserId, ClaimId: &claim.ClaimId,
		State: NetworkNameCaseDecided, Reason: NetworkNameReasonTime, CreateTime: now, NoticeTime: &claim.CreateTime,
		Decision: NetworkNameDecisionUpheld, DecisionTime: &now, MovedTime: &now, CloseTime: &now,
	}
	addNetworkNameCaseInTx(ctx, tx, nameCase, "")
	addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, &networkNameCaseEntry{
		author: NetworkNameCaseAuthorTeam, kind: NetworkNameCaseEntryMoved, audience: NetworkNameCaseAudienceBoth,
	}, now)
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_claim SET case_id = $2 WHERE claim_id = $1`, claim.ClaimId, nameCase.CaseId))
	claim.CaseId = &nameCase.CaseId
}

// The name of a claim moved. Its case is done, or a case begins that only an appeal goes on with.
func movedNetworkNameCaseOfClaimInTx(ctx context.Context, tx server.PgTx, claim *NetworkNameClaim, now time.Time) {
	if claim.CaseId == nil {
		if claim.HolderNetworkId != nil && claim.Reason == NetworkNameReasonTime {
			addMovedNetworkNameCaseInTx(ctx, tx, claim, now)
		}
		return
	}
	nameCase := getNetworkNameCaseInTx(ctx, tx, *claim.CaseId)
	if nameCase == nil {
		return
	}
	if nameCase.Decision == "" {
		// its holder gave the name away, which is no decision of ours
		nameCase.State = NetworkNameCaseClosed
	}
	nameCase.MovedTime, nameCase.CloseTime = &now, &now
	if nameCase.AppealDecision != "" {
		nameCase.State = NetworkNameCaseClosed
	}
	setNetworkNameCaseInTx(ctx, tx, nameCase)
	addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, &networkNameCaseEntry{
		author: NetworkNameCaseAuthorTeam, kind: NetworkNameCaseEntryMoved, audience: NetworkNameCaseAudienceBoth,
	}, now)
	endNetworkNameRestrictionsInTx(ctx, tx, nameCase.CaseId)
}

// The claim ended without the name, so there is nothing to decide.
func withdrawNetworkNameCaseOfClaimInTx(ctx context.Context, tx server.PgTx, claim *NetworkNameClaim, author string, now time.Time) {
	if claim.CaseId == nil {
		return
	}
	nameCase := getNetworkNameCaseInTx(ctx, tx, *claim.CaseId)
	if nameCase == nil || nameCase.CloseTime != nil {
		return
	}
	closeNetworkNameCaseInTx(ctx, tx, nameCase, author, now)
}

func closeNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, author string, now time.Time) {
	nameCase.State, nameCase.CloseTime, nameCase.MoveTime = NetworkNameCaseClosed, &now, nil
	setNetworkNameCaseInTx(ctx, tx, nameCase)
	addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, &networkNameCaseEntry{
		author: author, kind: NetworkNameCaseEntryWithdrawn, audience: NetworkNameCaseAudienceBoth,
	}, now)
	endNetworkNameRestrictionsInTx(ctx, tx, nameCase.CaseId)
}

func endNetworkNameRestrictionsInTx(ctx context.Context, tx server.PgTx, caseId server.Id) {
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_name_restriction WHERE case_id = $1`, caseId))
}

// A side's words come in: a holder's answer gives the case to a person, a claimant's the claim back to its checks.
func answerNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, caseId server.Id, entry *networkNameCaseEntry, now time.Time) error {
	nameCase := getNetworkNameCaseInTx(ctx, tx, caseId)
	if nameCase == nil {
		return networkNameRefusal(NetworkNameErrorNoCase)
	}
	if !addNetworkNameCaseEntryInTx(ctx, tx, caseId, entry, now) {
		return nil
	}
	switch {
	case entry.author == NetworkNameCaseAuthorHolder && nameCase.State == NetworkNameCaseAnswering:
		decideTime := afterBusinessDays(now, DefaultNetworkNamesSettings().DecideDays)
		nameCase.State, nameCase.AnswerTime, nameCase.DecideTime = NetworkNameCaseDeciding, nil, &decideTime
	case entry.author == NetworkNameCaseAuthorClaimant && nameCase.State == NetworkNameCaseIncomplete:
		nameCase.State, nameCase.AnswerTime = NetworkNameCaseChecking, nil
	default:
		return nil
	}
	setNetworkNameCaseInTx(ctx, tx, nameCase)
	return nil
}

// ----- the key of a case -----

// The key that opens a case for the person whose address it was sent to. It is in every mail about the case.
func NetworkNameCaseKey(caseId server.Id) string {
	return networkNameKey(session.DerivedKeyNetworkNameCase, "case", caseId, 0)
}

func NetworkNameCaseKeyOpens(caseId server.Id, caseKey string) bool {
	return networkNameKeyOpens(session.DerivedKeyNetworkNameCase, "case", caseId, 0, caseKey)
}

// The key with which a network that isn't the claimant's gets a name that waits. It is in the one mail that says so, and
// is of no use once the name waits no longer.
func NetworkNameTakeKey(caseId server.Id, holdMs int64) string {
	return networkNameKey(session.DerivedKeyNetworkNameTake, "take", caseId, holdMs)
}

// The key of purpose that the keyring signs with now. Raises where the process holds no signing key.
func networkNameKey(purpose *session.DerivedKeyPurpose, what string, caseId server.Id, untilMs int64) string {
	key, err := session.DerivedSigningKey(purpose)
	server.Raise(err)
	return networkNameKeyWith(key, what, caseId, untilMs)
}

func networkNameKeyWith(key []byte, what string, caseId server.Id, untilMs int64) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "urnetwork network name %s v1\n%s\n%d", what, caseId, untilMs)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func networkNameKeyOpens(purpose *session.DerivedKeyPurpose, what string, caseId server.Id, untilMs int64, sent string) bool {
	return session.VerifyDerived(purpose, func(key []byte) bool {
		return hmac.Equal([]byte(networkNameKeyWith(key, what, caseId, untilMs)), []byte(sent))
	})
}

// ----- reading a case -----

// Who asks about a case: a network's Owner or Admin, or whoever has the case's key.
type NetworkNameCaseReader struct {
	NetworkId *server.Id
	UserId    *server.Id
	// the session may change its network's name (networkNameActs)
	Acts    bool
	CaseKey string
	// from the mail that says the name waits
	TakeKey string
}

// Whether the caller is a person's own sign-in, and not a key or a token made from one. The routes of a case are public, so
// nothing before them looks at what a key may do.
func IsNetworkNameOwnSignIn(clientSession *session.ClientSession) bool {
	return clientSession != nil && clientSession.ByJwt != nil && clientSession.ByJwt.ClientId == nil && clientSession.ByJwt.ApiKeyId == nil &&
		!clientSession.ApiKeyAuthenticated && clientSession.ApiKeyId == nil && !clientSession.UnsignedIdentity
}

// The reader of a session, which may be nil or a member's who decides nothing about the name.
func NewNetworkNameCaseReader(clientSession *session.ClientSession, caseKey string) *NetworkNameCaseReader {
	reader := &NetworkNameCaseReader{CaseKey: caseKey}
	if clientSession != nil && clientSession.ByJwt != nil {
		networkId, userId := clientSession.ByJwt.NetworkId, clientSession.ByJwt.UserId
		reader.NetworkId, reader.UserId = &networkId, &userId
		reader.Acts = IsNetworkNameOwnSignIn(clientSession) && NetworkNameActs(clientSession)
	}
	return reader
}

func NetworkNameActs(clientSession *session.ClientSession) bool {
	return clientSession != nil && networkNameActs(clientSession.Ctx, clientSession)
}

// The reader's side of the case, "" for none: the same answer as for a case that isn't there. keyed: the case's key alone
// let the reader in, and no sign-in of the claimant's network.
func (self *NetworkNameCase) role(reader *NetworkNameCaseReader) (role string, keyed bool) {
	switch {
	case reader.Acts && self.HolderNetworkId != nil && *self.HolderNetworkId == *reader.NetworkId && self.NoticeTime != nil:
		return NetworkNameCaseRoleHolder, false
	case reader.Acts && self.ClaimantNetworkId != nil && *self.ClaimantNetworkId == *reader.NetworkId:
		return NetworkNameCaseRoleClaimant, false
	case self.Kind == NetworkNameCaseRights && reader.CaseKey != "" && NetworkNameCaseKeyOpens(self.CaseId, reader.CaseKey):
		return NetworkNameCaseRoleClaimant, true
	}
	return "", false
}

// Whether the case's key may do more than read: not while the claimant's network is there, which has a sign-in for it.
func (self *NetworkNameCase) keyActsInTx(ctx context.Context, query server.PgCanQuery) bool {
	return self.ClaimantNetworkId == nil ||
		!networkNameExistsInTx(ctx, query, `SELECT EXISTS (SELECT 1 FROM network WHERE network_id = $1)`, *self.ClaimantNetworkId)
}

// Whether the reader's network can have the name that waits for the claimant: the claimant's own, or any that has the key
// of the mail that says so.
func (self *NetworkNameCase) canTake(reader *NetworkNameCaseReader, keyed bool, binding *NetworkNameBinding) bool {
	if !reader.Acts || binding.HoldTime == nil {
		return false
	}
	return !keyed || networkNameKeyOpens(session.DerivedKeyNetworkNameTake, "take", self.CaseId, binding.HoldTime.UnixMilli(), reader.TakeKey)
}

// Keeps that whoever has the mail's key used it.
func useNetworkNameCaseKeyInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, now time.Time) {
	if nameCase.KeyTime == nil {
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_case SET key_time = $2 WHERE case_id = $1 AND key_time IS NULL`, nameCase.CaseId, now.UTC()))
	}
}

type NetworkNameCaseEntryView struct {
	EntryId    server.Id
	CreateTime time.Time
	// you, team or other_side
	By    string
	Kind  string
	Text  string
	Links []string
}

// A case as one side of it sees it.
type NetworkNameCaseView struct {
	*NetworkNameCase
	Role        string
	Entries     []*NetworkNameCaseEntryView
	AppealUntil *time.Time
	CanAnswer   bool
	CanExtend   bool
	CanAppeal   bool
	CanWithdraw bool
	// the name waits for a claimant without a network, and whether the reader's can have it
	TakeUntil *time.Time
	CanTake   bool
}

func (self *NetworkNameCase) appealUntil() *time.Time {
	from := self.DecisionTime
	if self.Decision == "" && self.State == NetworkNameCaseClosed && self.Reason == networkNameCaseReasonIncomplete {
		from = self.CloseTime
	}
	if from == nil || self.AppealTime != nil {
		return nil
	}
	until := from.Add(DefaultNetworkNamesSettings().AppealWindow)
	return &until
}

// A claim that closed because nothing more came.
const networkNameCaseReasonIncomplete = "incomplete"

// Whether the side may appeal: the decision went against it, nobody appealed before, and the six months aren't over.
func (self *NetworkNameCase) canAppeal(role string, now time.Time) bool {
	until := self.appealUntil()
	if until == nil || !now.Before(*until) {
		return false
	}
	switch self.Decision {
	case NetworkNameDecisionUpheld, NetworkNameDecisionRename:
		return role == NetworkNameCaseRoleHolder
	case NetworkNameDecisionRefused, "":
		return role == NetworkNameCaseRoleClaimant
	}
	return false
}

func (self *NetworkNameCase) canAnswer(role string, now time.Time) bool {
	inTime := self.AnswerTime != nil && now.Before(*self.AnswerTime)
	switch role {
	case NetworkNameCaseRoleHolder:
		return self.State == NetworkNameCaseAnswering && inTime
	case NetworkNameCaseRoleClaimant:
		return (self.State == NetworkNameCaseIncomplete && inTime) ||
			(self.Kind == NetworkNameCaseX && (self.State == NetworkNameCaseAnswering || self.State == NetworkNameCaseDeciding))
	}
	return false
}

func (self *NetworkNameCase) canExtend(role string, now time.Time) bool {
	return role == NetworkNameCaseRoleHolder && self.Kind == NetworkNameCaseRights && !self.Extended && self.canAnswer(role, now)
}

func (self *NetworkNameCase) canWithdraw(role string) bool {
	return role == NetworkNameCaseRoleClaimant && self.CloseTime == nil && self.MovedTime == nil && self.State != NetworkNameCaseClosed
}

func getNetworkNameCaseViewInTx(ctx context.Context, query server.PgCanQuery, nameCase *NetworkNameCase, reader *NetworkNameCaseReader, now time.Time) *NetworkNameCaseView {
	role, keyed := nameCase.role(reader)
	if role == "" {
		return nil
	}
	acts := !keyed || nameCase.keyActsInTx(ctx, query)
	if role != NetworkNameCaseRoleClaimant {
		// who claims is the holder's to know, where they are written to isn't
		shown := *nameCase
		shown.ContactEmail = ""
		nameCase = &shown
	}
	view := &NetworkNameCaseView{
		NetworkNameCase: nameCase, Role: role, Entries: []*NetworkNameCaseEntryView{},
		CanAnswer: acts && nameCase.canAnswer(role, now), CanExtend: acts && nameCase.canExtend(role, now),
		CanAppeal: acts && nameCase.canAppeal(role, now), CanWithdraw: acts && nameCase.canWithdraw(role),
	}
	if view.CanAppeal {
		view.AppealUntil = nameCase.appealUntil()
	}
	if binding := getNetworkNameBindingInTx(ctx, query, nameCase.NetworkName, now); role == NetworkNameCaseRoleClaimant &&
		binding != nil && binding.NetworkId == nil && binding.CaseId != nil && *binding.CaseId == nameCase.CaseId {
		view.TakeUntil = binding.HoldTime
		view.CanTake = nameCase.canTake(reader, keyed, binding)
	}
	result, err := query.Query(
		ctx,
		`
			SELECT entry_id, create_time, author, kind, audience, text, links FROM network_name_case_entry
			WHERE case_id = $1 AND audience IN ($2, $3)
			ORDER BY create_time, entry_id
		`,
		nameCase.CaseId,
		NetworkNameCaseAudienceBoth,
		role,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			entry := &NetworkNameCaseEntryView{}
			var author, audience string
			var links []byte
			server.Raise(result.Scan(&entry.EntryId, &entry.CreateTime, &author, &entry.Kind, &audience, &entry.Text, &links))
			entry.Links = networkNameLinksOf(links)
			switch author {
			case role:
				entry.By = "you"
			case NetworkNameCaseAuthorTeam, NetworkNameCaseAuthorAgent:
				entry.By = NetworkNameCaseAuthorTeam
			default:
				// the other side's words are for the team; that there are some, and their links, are public to the case
				entry.By, entry.Text = "other_side", ""
			}
			view.Entries = append(view.Entries, entry)
		}
	})
	return view
}

// The case as the reader's side of it sees it, nil for one that isn't there or isn't the reader's.
func GetNetworkNameCase(ctx context.Context, caseId server.Id, reader *NetworkNameCaseReader, now time.Time) (view *NetworkNameCaseView) {
	if !server.NetworkNamesLinked() {
		return nil
	}
	firstUse := false
	server.Db(ctx, func(conn server.PgConn) {
		if nameCase := getNetworkNameCaseInTx(ctx, conn, caseId); nameCase != nil {
			view = getNetworkNameCaseViewInTx(ctx, conn, nameCase, reader, now)
			_, keyed := nameCase.role(reader)
			firstUse = keyed && nameCase.KeyTime == nil
		}
	})
	if firstUse {
		server.Tx(ctx, func(tx server.PgTx) {
			useNetworkNameCaseKeyInTx(ctx, tx, view.NetworkNameCase, now)
		})
	}
	return
}

// The cases of the network, newest first, each with the network's side of it.
func getNetworkNameCaseViewsInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id, now time.Time) []*NetworkNameCaseView {
	views := []*NetworkNameCaseView{}
	reader := &NetworkNameCaseReader{NetworkId: &networkId, Acts: true}
	for _, nameCase := range getNetworkNameCasesInTx(
		ctx,
		query,
		`WHERE holder_network_id = $1 OR claimant_network_id = $1 ORDER BY create_time DESC LIMIT 50`,
		networkId,
	) {
		if role, _ := nameCase.role(reader); role != "" {
			views = append(views, &NetworkNameCaseView{NetworkNameCase: nameCase, Role: role, CanAnswer: nameCase.canAnswer(role, now)})
		}
	}
	return views
}

// ----- what a side does -----

type NetworkNameCaseAct struct {
	CaseId server.Id
	// answer, extend, appeal, withdraw or take
	Act   string
	ActId string
	Text  string
	Links []string
}

// One act of a side in its case. The same act_id again changes nothing and answers the case.
func ActInNetworkNameCase(clientSession *session.ClientSession, act *NetworkNameCaseAct, reader *NetworkNameCaseReader, now time.Time) (view *NetworkNameCaseView, returnErr error) {
	if !server.NetworkNamesLinked() {
		return nil, networkNameRefusal(NetworkNameErrorUnavailable)
	}
	if act.ActId == "" || 64 < len(act.ActId) {
		return nil, networkNameRefusal(NetworkNameErrorFailed)
	}
	links, err := checkNetworkNameLinks(act.Links)
	if err != nil {
		return nil, err
	}
	text := strings.TrimSpace(act.Text)
	if networkNameTextMaxLength < utf8.RuneCountInString(text) {
		return nil, networkNameRefusal(NetworkNameErrorLong)
	}
	ctx := clientSession.Ctx
	var done *networkNameMoveDone
	returnErr = networkNamesTx(ctx, func(tx server.PgTx) error {
		view, done = nil, nil
		nameCase := lockNetworkNameCaseInTx(ctx, tx, act.CaseId)
		if nameCase == nil {
			return networkNameRefusal(NetworkNameErrorNoCase)
		}
		role, keyed := nameCase.role(reader)
		if role == "" {
			return networkNameRefusal(NetworkNameErrorNoCase)
		}
		if keyed {
			if !nameCase.keyActsInTx(ctx, tx) {
				return networkNameRefusal(NetworkNameErrorNotAllowed)
			}
			useNetworkNameCaseKeyInTx(ctx, tx, nameCase, now)
		}
		if !networkNameCaseActDoneInTx(ctx, tx, nameCase.CaseId, act.ActId) {
			var err error
			done, err = actInNetworkNameCaseInTx(ctx, tx, clientSession, nameCase, role, keyed, act, text, links, reader, now)
			if err != nil {
				return err
			}
			if keyed {
				// whoever has the mail's link did it: the person whose address it is hears of each
				oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, role, &NetworkNameNotice{Kind: NetworkNameNoticeActed, Reason: act.Act}, "acted:"+act.ActId)
			}
		}
		view = getNetworkNameCaseViewInTx(ctx, tx, getNetworkNameCaseInTx(ctx, tx, nameCase.CaseId), reader, now)
		return nil
	})
	if returnErr != nil {
		if errors.Is(returnErr, errNetworkNameMoved) {
			returnErr = networkNameRefusal(NetworkNameErrorSettled)
		}
		return nil, returnErr
	}
	done.post(ctx)
	return
}

func actInNetworkNameCaseInTx(
	ctx context.Context,
	tx server.PgTx,
	clientSession *session.ClientSession,
	nameCase *NetworkNameCase,
	role string,
	keyed bool,
	act *NetworkNameCaseAct,
	text string,
	links []string,
	reader *NetworkNameCaseReader,
	now time.Time,
) (done *networkNameMoveDone, returnErr error) {
	settings := DefaultNetworkNamesSettings()
	entry := &networkNameCaseEntry{author: role, authorId: reader.UserId, audience: NetworkNameCaseAudienceBoth, text: text, links: links, actId: act.ActId}
	event := func(action string) {
		if reader.NetworkId != nil && reader.Acts {
			addAdminEventInTxAt(ctx, tx, NewSessionAdminEvent(clientSession, action, AdminEventTargetNetwork, reader.NetworkId), now)
		}
	}
	settled := networkNameRefusal(NetworkNameErrorSettled)
	switch act.Act {
	case "answer":
		if !nameCase.canAnswer(role, now) {
			return nil, settled
		}
		if text == "" && len(links) == 0 {
			return nil, networkNameRefusal(NetworkNameErrorMissing)
		}
		entry.kind = NetworkNameCaseEntryAnswer
		event(AdminEventActionNetworkNameAnswer)
		return nil, answerNetworkNameCaseInTx(ctx, tx, nameCase.CaseId, entry, now)

	case "extend":
		if !nameCase.canExtend(role, now) {
			return nil, settled
		}
		answerTime := nameCase.AnswerTime.Add(settings.AnswerExtension)
		decideTime := afterBusinessDays(answerTime, settings.DecideDays)
		nameCase.AnswerTime, nameCase.DecideTime, nameCase.Extended = &answerTime, &decideTime, true
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		entry.kind, entry.text, entry.links = NetworkNameCaseEntryExtended, "", nil
		addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, entry, now)
		event(AdminEventActionNetworkNameAnswer)
		return nil, nil

	case "withdraw":
		if !nameCase.canWithdraw(role) {
			return nil, settled
		}
		if claim := openNetworkNameClaimOfCaseInTx(ctx, tx, nameCase); claim != nil {
			endNetworkNameClaimInTx(ctx, tx, claim, NetworkNameClaimCancelled, NetworkNameReasonNone, now)
		}
		event(AdminEventActionNetworkNameClaimCancel)
		closeNetworkNameCaseInTx(ctx, tx, nameCase, role, now)
		if nameCase.NoticeTime != nil {
			oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{Kind: NetworkNameNoticeClaimEnded}, "withdrawn")
		}
		return nil, nil

	case "appeal":
		if !nameCase.canAppeal(role, now) {
			return nil, settled
		}
		if text == "" {
			return nil, networkNameRefusal(NetworkNameErrorMissing)
		}
		decideTime := afterBusinessDays(now, settings.DecideDays)
		nameCase.AppealTime, nameCase.AppealBy, nameCase.AppealText = &now, role, text
		nameCase.State, nameCase.DecideTime, nameCase.CloseTime = NetworkNameCaseAppealed, &decideTime, nil
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		// the words are in the case's own appeal; the entry holds its links, and the press
		entry.kind, entry.text = NetworkNameCaseEntryMessage, ""
		addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, entry, now)
		event(AdminEventActionNetworkNameAppeal)
		other := NetworkNameCaseRoleClaimant
		if role == NetworkNameCaseRoleClaimant {
			other = NetworkNameCaseRoleHolder
		}
		if other == NetworkNameCaseRoleClaimant || nameCase.NoticeTime != nil {
			oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, other, &NetworkNameNotice{Kind: NetworkNameNoticeAppealed}, "appealed")
		}
		return nil, nil

	case "take":
		if role != NetworkNameCaseRoleClaimant || !reader.Acts {
			return nil, networkNameRefusal(NetworkNameErrorNotAllowed)
		}
		binding := getNetworkNameBindingInTx(ctx, tx, nameCase.NetworkName, now)
		if binding == nil || binding.NetworkId != nil || binding.CaseId == nil || *binding.CaseId != nameCase.CaseId {
			return nil, settled
		}
		if !nameCase.canTake(reader, keyed, binding) {
			return nil, networkNameRefusal(NetworkNameErrorNotAllowed)
		}
		if networkNameExistsInTx(
			ctx, tx,
			`SELECT EXISTS (SELECT 1 FROM network_name_claim WHERE network_name = $1 AND end_time IS NULL)`, nameCase.NetworkName,
		) {
			return nil, settled
		}
		networkId := *reader.NetworkId
		sessionEvent := NewSessionAdminEvent(clientSession, AdminEventActionNetworkNameMove, AdminEventTargetNetwork, &networkId)
		done, returnErr = moveNetworkNameInTx(ctx, tx, &networkNameMove{
			name: nameCase.NetworkName, toNetworkId: &networkId, cause: NetworkNameCauseDecision, caseId: &nameCase.CaseId,
			binding:   &NetworkNameBinding{Kind: NetworkNameBindingDecision, CaseId: &nameCase.CaseId},
			actorKind: sessionEvent.ActorKind, actorId: sessionEvent.ActorId,
		}, now)
		if returnErr != nil {
			return nil, returnErr
		}
		nameCase.ClaimantNetworkId = &networkId
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		entry.kind, entry.text, entry.links = NetworkNameCaseEntryMoved, "", nil
		addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, entry, now)
		return done, nil
	}
	return nil, networkNameRefusal(NetworkNameErrorFailed)
}

func openNetworkNameClaimOfCaseInTx(ctx context.Context, query server.PgCanQuery, nameCase *NetworkNameCase) *NetworkNameClaim {
	if nameCase.ClaimId == nil {
		return nil
	}
	return getNetworkNameClaimInTx(ctx, query, `WHERE claim_id = $1 AND end_time IS NULL`, *nameCase.ClaimId)
}

// ----- a claim by right, and a report -----

// The links of a form, trimmed: https addresses of real hosts, at most ten.
func checkNetworkNameLinks(links []string) ([]string, error) {
	checked := []string{}
	for _, link := range links {
		link = strings.TrimSpace(link)
		if link == "" {
			continue
		}
		parsed, err := url.Parse(link)
		if err != nil || parsed.Scheme != "https" && parsed.Scheme != "http" || !strings.Contains(parsed.Hostname(), ".") ||
			parsed.User != nil || networkNameLinkMaxLength < len(link) || strings.ContainsAny(link, " \t\r\n<>\"") {
			return nil, networkNameRefusal(NetworkNameErrorLink)
		}
		checked = append(checked, link)
	}
	if networkNameLinkMaxCount < len(checked) {
		return nil, networkNameRefusal(NetworkNameErrorLong)
	}
	return checked, nil
}

func checkNetworkNameEmail(text string) (string, error) {
	text = strings.TrimSpace(text)
	address, err := mail.ParseAddress(text)
	if err != nil || address.Address != text || 256 < len(text) || !strings.Contains(text[strings.LastIndex(text, "@")+1:], ".") {
		return "", networkNameRefusal(NetworkNameErrorEmail)
	}
	return text, nil
}

type NetworkNameRightsArgs struct {
	ActId        string
	Name         string
	Ground       string
	Mark         string
	MarkOffice   string
	MarkNumber   string
	Text         string
	Links        []string
	ClaimantName string
	Represents   string
	ContactEmail string
	Locale       string
}

// Files a claim by right. The holder hears nothing of it before it is complete and checked.
func FileNetworkNameRights(ctx context.Context, args *NetworkNameRightsArgs, reader *NetworkNameCaseReader, now time.Time) (caseId server.Id, returnErr error) {
	if !server.NetworkNamesLinked() {
		return server.Id{}, networkNameRefusal(NetworkNameErrorUnavailable)
	}
	settings := DefaultNetworkNamesSettings()
	for _, field := range []*string{&args.Mark, &args.MarkOffice, &args.MarkNumber, &args.Text, &args.ClaimantName, &args.Represents} {
		*field = strings.TrimSpace(*field)
		limit := networkNameFieldMaxLength
		if field == &args.Text {
			limit = networkNameTextMaxLength
		}
		if limit < utf8.RuneCountInString(*field) {
			return server.Id{}, networkNameRefusal(NetworkNameErrorLong)
		}
	}
	name, err := ValidateNetworkName(args.Name)
	if err != nil {
		return server.Id{}, networkNameRefusal(NetworkNameErrorNameInvalid)
	}
	missing := args.ClaimantName == "" || args.ActId == "" || 64 < len(args.ActId)
	switch args.Ground {
	case NetworkNameGroundRegistered:
		missing = missing || args.Mark == "" || args.MarkOffice == "" || args.MarkNumber == ""
	case NetworkNameGroundUnregistered:
		missing = missing || args.Mark == "" || args.Text == ""
	case NetworkNameGroundLikeness:
		missing = missing || len(args.Links) == 0
		args.Mark = ""
	default:
		missing = true
	}
	if missing {
		return server.Id{}, networkNameRefusal(NetworkNameErrorMissing)
	}
	if args.Ground != NetworkNameGroundRegistered {
		args.MarkOffice, args.MarkNumber = "", ""
	}
	links, err := checkNetworkNameLinks(args.Links)
	if err != nil {
		return server.Id{}, err
	}
	email, err := checkNetworkNameEmail(args.ContactEmail)
	if err != nil {
		return server.Id{}, err
	}
	nameCase := &NetworkNameCase{
		CaseId: server.NewId(), Kind: NetworkNameCaseRights, NetworkName: name, State: NetworkNameCaseChecking, Ground: args.Ground,
		Mark: args.Mark, MarkOffice: args.MarkOffice, MarkNumber: args.MarkNumber, Links: links, ClaimantName: args.ClaimantName,
		Represents: args.Represents, ContactEmail: email, ContactLocale: networkNameLocale(args.Locale), CreateTime: now,
	}
	if reader.Acts {
		nameCase.ClaimantNetworkId, nameCase.ClaimantUserId = reader.NetworkId, reader.UserId
	}
	if args.Ground == NetworkNameGroundLikeness {
		nameCase.ProfileToken = newNetworkNameProfileToken()
	}
	noticeTime := afterBusinessDays(now, settings.NoticeDays)
	nameCase.DecideTime = &noticeTime
	returnErr = networkNamesTx(ctx, func(tx server.PgTx) error {
		// a claimant's own lock, so that the count is right for two sends at once
		claimant := email
		if reader.Acts {
			claimant = reader.NetworkId.String()
		}
		server.RaisePgResult(tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('network_name_rights:' || lower($1::text), 0))`, claimant))
		lockNetworkNamesInTx(ctx, tx, name)
		if earlier := getNetworkNameCasesInTx(ctx, tx, `WHERE act_id = $1`, args.ActId); 0 < len(earlier) {
			if !strings.EqualFold(earlier[0].ContactEmail, email) || earlier[0].NetworkName != name {
				return networkNameRefusal(NetworkNameErrorFailed)
			}
			caseId = earlier[0].CaseId
			return nil
		}
		nameCase.HolderNetworkId = getNetworkIdOfNameInTx(ctx, tx, name)
		if reader.NetworkId != nil && nameCase.HolderNetworkId != nil && *nameCase.HolderNetworkId == *reader.NetworkId {
			return networkNameRefusal(NetworkNameErrorNameSame)
		}
		open, retryAt := networkNameRightsBeforeInTx(ctx, tx, reader, email, name, now)
		if open != nil {
			if reader.Acts {
				return networkNameRefusal(NetworkNameErrorClaimOpen)
			}
			// the answer says nothing of it, since anybody can send this address: the mail does, once a day
			oweNetworkNameCaseNoticeInTx(
				ctx, tx, open, NetworkNameCaseRoleClaimant, &NetworkNameNotice{Kind: NetworkNameNoticeCaseAgain}, "again:"+now.UTC().Format(time.DateOnly),
			)
			caseId = open.CaseId
			return nil
		}
		if retryAt != nil {
			return &NetworkNameError{Code: NetworkNameErrorLimit, RetryAt: retryAt}
		}
		addNetworkNameCaseInTx(ctx, tx, nameCase, args.ActId)
		addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, &networkNameCaseEntry{
			author: NetworkNameCaseAuthorClaimant, authorId: nameCase.ClaimantUserId, kind: NetworkNameCaseEntryOpened,
			audience: NetworkNameCaseAudienceClaimant, text: args.Text, links: links,
		}, now)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{
			Kind: NetworkNameNoticeCaseOpened, Text: nameCase.ProfileToken,
		}, "opened")
		caseId = nameCase.CaseId
		return nil
	})
	return
}

// The claimant's earlier claims by right: the one on this name that is still open, or until when it can send no other. They
// are its network's where it is signed in. Otherwise they are its address's, and only those where the mail's key was used:
// anybody can send somebody else's address, and that must shut nobody out.
func networkNameRightsBeforeInTx(
	ctx context.Context,
	query server.PgCanQuery,
	reader *NetworkNameCaseReader,
	email string,
	name string,
	now time.Time,
) (open *NetworkNameCase, retryAt *time.Time) {
	settings := DefaultNetworkNamesSettings()
	where, claimant := `WHERE lower(contact_email) = lower($1) AND claimant_network_id IS NULL AND key_time IS NOT NULL`, any(email)
	if reader.Acts {
		where, claimant = `WHERE claimant_network_id = $1`, any(*reader.NetworkId)
	}
	dayStart, refusedStart := now.Add(-24*time.Hour), now.Add(-settings.RefusedWindow)
	dayCount, refusedCount := 0, 0
	var firstToday, lastRefused time.Time
	for _, earlier := range getNetworkNameCasesInTx(
		ctx, query,
		where+` AND kind = $2 AND ($3 < create_time OR close_time IS NULL) ORDER BY create_time DESC`,
		claimant, NetworkNameCaseRights, refusedStart.UTC(),
	) {
		if open == nil && earlier.NetworkName == name && earlier.CloseTime == nil {
			open = earlier
		}
		if dayStart.Before(earlier.CreateTime) {
			dayCount += 1
			firstToday = earlier.CreateTime
		}
		if earlier.Decision == NetworkNameDecisionRefused && refusedStart.Before(earlier.CreateTime) {
			if refusedCount == 0 {
				lastRefused = earlier.CreateTime
			}
			refusedCount += 1
		}
	}
	switch {
	case settings.RefusedLimit <= refusedCount:
		until := lastRefused.Add(settings.RefusedWindow)
		retryAt = &until
	case settings.RightsPerClaimant <= dayCount:
		until := firstToday.Add(24 * time.Hour)
		retryAt = &until
	}
	return
}

func newNetworkNameProfileToken() string {
	value := make([]byte, 10)
	_, err := rand.Read(value)
	server.Raise(err)
	return "urnetwork-name-" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(value))
}

func networkNameLocale(locale string) string {
	locale = strings.TrimSpace(locale)
	if 16 < len(locale) || strings.ContainsFunc(locale, func(r rune) bool {
		return r != '-' && r != '_' && (r < '0' || '9' < r) && (r < 'A' || 'Z' < r) && (r < 'a' || 'z' < r)
	}) {
		return ""
	}
	return strings.ReplaceAll(locale, "_", "-")
}

type NetworkNameReportArgs struct {
	ActId        string
	Name         string
	Category     string
	Text         string
	Links        []string
	Place        string
	ContactEmail string
	Locale       string
}

// Takes a report. The answer is the same for a name nobody has, which leaves no trace: a report says nothing about
// which names exist.
func ReportNetworkName(ctx context.Context, args *NetworkNameReportArgs, now time.Time) error {
	if !server.NetworkNamesLinked() {
		return networkNameRefusal(NetworkNameErrorUnavailable)
	}
	name, err := ValidateNetworkName(args.Name)
	if err != nil {
		return networkNameRefusal(NetworkNameErrorNameInvalid)
	}
	text := strings.TrimSpace(args.Text)
	switch {
	case !slices.Contains(networkNameReportCategories, args.Category), args.ActId == "", 64 < len(args.ActId):
		return networkNameRefusal(NetworkNameErrorMissing)
	case networkNameTextMaxLength < utf8.RuneCountInString(text):
		return networkNameRefusal(NetworkNameErrorLong)
	}
	place := args.Place
	if !slices.Contains(networkNameReportPlaces, place) {
		place = "site"
	}
	links, err := checkNetworkNameLinks(args.Links)
	if err != nil {
		return err
	}
	var email *string
	if strings.TrimSpace(args.ContactEmail) != "" {
		checked, err := checkNetworkNameEmail(args.ContactEmail)
		if err != nil {
			return err
		}
		email = &checked
	}
	return networkNamesTx(ctx, func(tx server.PgTx) error {
		lockNetworkNamesInTx(ctx, tx, name)
		holderNetworkId := getNetworkIdOfNameInTx(ctx, tx, name)
		if holderNetworkId == nil || networkNameExistsInTx(ctx, tx, `SELECT EXISTS (SELECT 1 FROM network_name_report WHERE act_id = $1)`, args.ActId) {
			return nil
		}
		var nameCase *NetworkNameCase
		if cases := getNetworkNameCasesInTx(
			ctx, tx,
			`WHERE network_name = $1 AND kind = $2 AND holder_network_id = $3 AND state = $4 ORDER BY create_time DESC LIMIT 1`,
			name, NetworkNameCaseReport, *holderNetworkId, NetworkNameCaseChecking,
		); 0 < len(cases) {
			nameCase = cases[0]
		} else {
			reviewTime := now.Add(24 * time.Hour)
			nameCase = &NetworkNameCase{
				CaseId: server.NewId(), Kind: NetworkNameCaseReport, NetworkName: name, HolderNetworkId: holderNetworkId,
				State: NetworkNameCaseChecking, Category: args.Category, CreateTime: now, DecideTime: &reviewTime,
			}
			addNetworkNameCaseInTx(ctx, tx, nameCase, "")
		}
		full := networkNameExistsInTx(
			ctx, tx,
			`SELECT $2 <= count(*) FROM network_name_report WHERE case_id = $1`, nameCase.CaseId, DefaultNetworkNamesSettings().ReportsPerName,
		)
		if full {
			return nil
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_name_report (
					report_id, case_id, act_id, category, place, text, links, contact_email, contact_locale, create_time
				)
				VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10)
				ON CONFLICT DO NOTHING
			`,
			server.NewId(), nameCase.CaseId, args.ActId, args.Category, place, text, networkNameLinksJson(links), email,
			networkNameLocale(args.Locale), now.UTC(),
		))
		return nil
	})
}
