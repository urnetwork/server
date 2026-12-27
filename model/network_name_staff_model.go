package model

// What the team and the agent that helps it do about names (sidecar DESIGN-NAMES.md sections 3 to 5), by the staff route
// (controller/network_name_staff_controller.go), and what a case does by itself when a day comes.
//
// The agent looks up, notes a check's result, asks for what is missing, tells the holder of a complete claim, freezes a
// name, hides one for the three reasons section 4 gives, and drafts. A person reviews, keeps or lifts, pauses a claim,
// and decides; another person decides an appeal. The guards are here and not with the agent: a holder is told only of a
// claim whose right and whose claimant were both checked, a decision needs a person's id and reasons, and what the agent
// set alone ends after 24 hours.

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/urnetwork/server"
)

// Why a staff act was refused. The text is for the staff alone.
var ErrNetworkNameStaff = errors.New("names")

type networkNameStaffError struct {
	text string
}

func (self *networkNameStaffError) Error() string {
	return "names: " + self.text
}

func (self *networkNameStaffError) Unwrap() error {
	return ErrNetworkNameStaff
}

func refuseNetworkNameStaff(text string) error {
	return &networkNameStaffError{text: text}
}

type NetworkNameStaff struct {
	ReviewerId server.Id
	// a person's credential, not the agent's
	Person bool
}

func (self *NetworkNameStaff) author() string {
	if self.Person {
		return NetworkNameCaseAuthorTeam
	}
	return NetworkNameCaseAuthorAgent
}

// ----- reading -----

type NetworkNameStaffEntry struct {
	CreateTime time.Time
	Author     string
	AuthorId   *server.Id
	Kind       string
	Audience   string
	Text       string
	Links      []string
}

type NetworkNameStaffReport struct {
	CreateTime time.Time
	Category   string
	Place      string
	Text       string
	Links      []string
	HasAddress bool
}

type NetworkNameStaffRestriction struct {
	Kind       string
	SetBy      string
	CreateTime time.Time
	ExpireTime *time.Time
}

type NetworkNameStaffHistory struct {
	CreateTime    time.Time
	Cause         string
	FromNetworkId *server.Id
	ToNetworkId   *server.Id
}

type NetworkNameStaffCase struct {
	*NetworkNameCase
	Claim        *NetworkNameClaim
	Entries      []*NetworkNameStaffEntry
	Reports      []*NetworkNameStaffReport
	Restrictions []*NetworkNameStaffRestriction
	History      []*NetworkNameStaffHistory
	// the network that has the name now
	CurrentNetworkId *server.Id
}

// The day's review: every open case, every open claim, each claim that moved a name and nobody has looked at, and what
// the agent holds or hides until a person says so.
type NetworkNameStaffQueue struct {
	Cases  []*NetworkNameCase
	Claims []*NetworkNameClaim
	Moved  []*NetworkNameClaim
	// by case
	Interim []*NetworkNameStaffInterim
}

type NetworkNameStaffInterim struct {
	CaseId      server.Id
	NetworkName string
	NetworkNameStaffRestriction
}

const networkNameStaffQueueLimit = 500

// The note that a member of staff read a case.
const networkNameStaffRead = "Read the case."

func GetNetworkNameStaffQueue(ctx context.Context, now time.Time) (*NetworkNameStaffQueue, error) {
	if !server.NetworkNamesLinked() {
		return nil, refuseNetworkNameStaff("the tables are not linked")
	}
	queue := &NetworkNameStaffQueue{Interim: []*NetworkNameStaffInterim{}}
	server.Db(ctx, func(conn server.PgConn) {
		queue.Cases = getNetworkNameCasesInTx(ctx, conn, `WHERE close_time IS NULL ORDER BY COALESCE(decide_time, answer_time, create_time), case_id LIMIT $1`, networkNameStaffQueueLimit)
		queue.Claims = getNetworkNameClaimsInTx(ctx, conn, `WHERE end_time IS NULL ORDER BY COALESCE(move_time, create_time), claim_id LIMIT $1`, networkNameStaffQueueLimit)
		queue.Moved = getNetworkNameClaimsInTx(
			ctx, conn,
			`WHERE state = $1 AND holder_network_id IS NOT NULL AND review_time IS NULL ORDER BY end_time, claim_id LIMIT $2`,
			NetworkNameClaimMoved, networkNameStaffQueueLimit,
		)
		result, err := conn.Query(
			ctx,
			`
				SELECT case_id, network_name, kind, set_by, create_time, expire_time FROM network_name_restriction
				WHERE $1 < expire_time
				ORDER BY expire_time, network_name, kind
				LIMIT $2
			`,
			now.UTC(),
			networkNameStaffQueueLimit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				interim := &NetworkNameStaffInterim{}
				server.Raise(result.Scan(&interim.CaseId, &interim.NetworkName, &interim.Kind, &interim.SetBy, &interim.CreateTime, &interim.ExpireTime))
				queue.Interim = append(queue.Interim, interim)
			}
		})
	})
	return queue, nil
}

// Everything of a case. That it was read is written first, once a day for each reader.
func GetNetworkNameStaffCase(ctx context.Context, staff *NetworkNameStaff, caseId server.Id, now time.Time) (staffCase *NetworkNameStaffCase, returnErr error) {
	if !server.NetworkNamesLinked() {
		return nil, refuseNetworkNameStaff("the tables are not linked")
	}
	if err := changeNetworkNameCase(ctx, caseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		if networkNameExistsInTx(
			ctx, tx,
			`SELECT EXISTS (SELECT 1 FROM network_name_case_entry WHERE case_id = $1 AND author_id = $2 AND kind = $3 AND text = $4 AND $5 < create_time)`,
			caseId, staff.ReviewerId, NetworkNameCaseEntryNote, networkNameStaffRead, now.Add(-24*time.Hour).UTC(),
		) {
			return nil
		}
		addNetworkNameCaseEntryInTx(ctx, tx, caseId, &networkNameCaseEntry{
			author: staff.author(), authorId: &staff.ReviewerId, kind: NetworkNameCaseEntryNote, audience: NetworkNameCaseAudienceStaff,
			text: networkNameStaffRead,
		}, now)
		return nil
	}); err != nil {
		return nil, err
	}
	server.Db(ctx, func(conn server.PgConn) {
		nameCase := getNetworkNameCaseInTx(ctx, conn, caseId)
		if nameCase == nil {
			returnErr = refuseNetworkNameStaff("no such case")
			return
		}
		staffCase = &NetworkNameStaffCase{
			NetworkNameCase: nameCase, Entries: []*NetworkNameStaffEntry{}, Reports: []*NetworkNameStaffReport{},
			Restrictions: []*NetworkNameStaffRestriction{}, History: []*NetworkNameStaffHistory{},
			CurrentNetworkId: getNetworkIdOfNameInTx(ctx, conn, nameCase.NetworkName),
		}
		if nameCase.ClaimId != nil {
			staffCase.Claim = getNetworkNameClaimInTx(ctx, conn, `WHERE claim_id = $1`, *nameCase.ClaimId)
		}
		result, err := conn.Query(
			ctx,
			`
				SELECT create_time, author, author_id, kind, audience, text, links FROM network_name_case_entry
				WHERE case_id = $1 ORDER BY create_time, entry_id
			`,
			caseId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				entry := &NetworkNameStaffEntry{}
				var links []byte
				server.Raise(result.Scan(&entry.CreateTime, &entry.Author, &entry.AuthorId, &entry.Kind, &entry.Audience, &entry.Text, &links))
				entry.Links = networkNameLinksOf(links)
				staffCase.Entries = append(staffCase.Entries, entry)
			}
		})
		result, err = conn.Query(
			ctx,
			`
				SELECT create_time, category, place, COALESCE(text, ''), links, contact_email IS NOT NULL FROM network_name_report
				WHERE case_id = $1 ORDER BY create_time, report_id
			`,
			caseId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				report := &NetworkNameStaffReport{}
				var links []byte
				server.Raise(result.Scan(&report.CreateTime, &report.Category, &report.Place, &report.Text, &links, &report.HasAddress))
				report.Links = networkNameLinksOf(links)
				staffCase.Reports = append(staffCase.Reports, report)
			}
		})
		result, err = conn.Query(
			ctx,
			`SELECT kind, set_by, create_time, expire_time FROM network_name_restriction WHERE case_id = $1 ORDER BY kind`,
			caseId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				restriction := &NetworkNameStaffRestriction{}
				server.Raise(result.Scan(&restriction.Kind, &restriction.SetBy, &restriction.CreateTime, &restriction.ExpireTime))
				staffCase.Restrictions = append(staffCase.Restrictions, restriction)
			}
		})
		result, err = conn.Query(
			ctx,
			`
				SELECT create_time, cause, from_network_id, to_network_id FROM network_name_history
				WHERE network_name = $1 ORDER BY create_time DESC LIMIT 100
			`,
			nameCase.NetworkName,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				row := &NetworkNameStaffHistory{}
				server.Raise(result.Scan(&row.CreateTime, &row.Cause, &row.FromNetworkId, &row.ToNetworkId))
				staffCase.History = append(staffCase.History, row)
			}
		})
	})
	return
}

// ----- the steps of a case -----

// Runs one staff step on a case under its name's lock.
func changeNetworkNameCase(ctx context.Context, caseId server.Id, change func(tx server.PgTx, nameCase *NetworkNameCase) error) error {
	if !server.NetworkNamesLinked() {
		return refuseNetworkNameStaff("the tables are not linked")
	}
	return networkNamesTx(ctx, func(tx server.PgTx) error {
		nameCase := lockNetworkNameCaseInTx(ctx, tx, caseId)
		if nameCase == nil {
			return refuseNetworkNameStaff("no such case")
		}
		return change(tx, nameCase)
	})
}

func checkNetworkNameStaffText(text string) (string, error) {
	text = strings.TrimSpace(text)
	switch {
	case text == "":
		return "", refuseNetworkNameStaff("words are missing")
	case networkNameTextMaxLength < utf8.RuneCountInString(text):
		return "", refuseNetworkNameStaff("the text is too long")
	}
	return text, nil
}

// Keeps what a check at its source said: of the right to the name, or of who claims it. A note is anything else.
func NoteNetworkNameCase(ctx context.Context, staff *NetworkNameStaff, caseId server.Id, kind string, text string, links []string, now time.Time) error {
	switch kind {
	case NetworkNameCaseEntryRightOk, NetworkNameCaseEntryRightNo, NetworkNameCaseEntryAuthorityOk, NetworkNameCaseEntryAuthorityNo,
		NetworkNameCaseEntryDraft, NetworkNameCaseEntryNote:
	default:
		return refuseNetworkNameStaff("no such note")
	}
	text, err := checkNetworkNameStaffText(text)
	if err != nil {
		return err
	}
	links, err = checkNetworkNameLinks(links)
	if err != nil {
		return refuseNetworkNameStaff("a link is wrong")
	}
	return changeNetworkNameCase(ctx, caseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		addNetworkNameCaseEntryInTx(ctx, tx, caseId, &networkNameCaseEntry{
			author: staff.author(), authorId: &staff.ReviewerId, kind: kind, audience: NetworkNameCaseAudienceStaff, text: text, links: links,
		}, now)
		return nil
	})
}

// Asks the claimant for what is missing: 14 days, after which the claim closes.
func AskNetworkNameClaimant(ctx context.Context, staff *NetworkNameStaff, caseId server.Id, text string, now time.Time) error {
	text, err := checkNetworkNameStaffText(text)
	if err != nil {
		return err
	}
	return changeNetworkNameCase(ctx, caseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		if nameCase.Kind != NetworkNameCaseRights || (nameCase.State != NetworkNameCaseChecking && nameCase.State != NetworkNameCaseIncomplete) {
			return refuseNetworkNameStaff("the case is past its checks")
		}
		answerTime := now.Add(DefaultNetworkNamesSettings().IncompleteWindow)
		nameCase.State, nameCase.AnswerTime = NetworkNameCaseIncomplete, &answerTime
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		entryKey := server.NewId().String()
		addNetworkNameCaseEntryInTx(ctx, tx, caseId, &networkNameCaseEntry{
			author: staff.author(), authorId: &staff.ReviewerId, kind: NetworkNameCaseEntryAsk, audience: NetworkNameCaseAudienceClaimant, text: text,
		}, now)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{
			Kind: NetworkNameNoticeAsk, Text: text, DateMs: answerTime.UnixMilli(),
		}, entryKey)
		return nil
	})
}

// Writes to one side.
func WriteNetworkNameCase(ctx context.Context, staff *NetworkNameStaff, caseId server.Id, role string, text string, now time.Time) error {
	text, err := checkNetworkNameStaffText(text)
	if err != nil {
		return err
	}
	if role != NetworkNameCaseRoleHolder && role != NetworkNameCaseRoleClaimant {
		return refuseNetworkNameStaff("no such side")
	}
	return changeNetworkNameCase(ctx, caseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		if role == NetworkNameCaseRoleHolder && nameCase.NoticeTime == nil {
			return refuseNetworkNameStaff("the holder has not been told of the case")
		}
		if role == NetworkNameCaseRoleClaimant && nameCase.Kind == NetworkNameCaseReport {
			return refuseNetworkNameStaff("a report has no claimant")
		}
		addNetworkNameCaseEntryInTx(ctx, tx, caseId, &networkNameCaseEntry{
			author: staff.author(), authorId: &staff.ReviewerId, kind: NetworkNameCaseEntryMessage, audience: role, text: text,
		}, now)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, role, &NetworkNameNotice{Kind: NetworkNameNoticeMessage, Text: text}, server.NewId().String())
		return nil
	})
}

// The last result of a check in the case, of the two kinds.
func networkNameCheckedInTx(ctx context.Context, query server.PgCanQuery, caseId server.Id, okKind string, noKind string) bool {
	return networkNameExistsInTx(
		ctx,
		query,
		`
			SELECT COALESCE((
				SELECT kind = $2 FROM network_name_case_entry
				WHERE case_id = $1 AND kind IN ($2, $3)
				ORDER BY create_time DESC, entry_id DESC
				LIMIT 1
			), false)
		`,
		caseId,
		okKind,
		noKind,
	)
}

// Tells the holder of a claim by right that is complete and checked: 20 days to answer. A name nobody has goes on to a
// person at once.
func TellNetworkNameHolder(ctx context.Context, staff *NetworkNameStaff, caseId server.Id, now time.Time) error {
	settings := DefaultNetworkNamesSettings()
	return changeNetworkNameCase(ctx, caseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		switch {
		case nameCase.Kind != NetworkNameCaseRights || nameCase.State != NetworkNameCaseChecking:
			return refuseNetworkNameStaff("the case isn't at its checks")
		case !networkNameCheckedInTx(ctx, tx, caseId, NetworkNameCaseEntryRightOk, NetworkNameCaseEntryRightNo):
			return refuseNetworkNameStaff("the right was not checked at its source (right_ok)")
		case !networkNameCheckedInTx(ctx, tx, caseId, NetworkNameCaseEntryAuthorityOk, NetworkNameCaseEntryAuthorityNo):
			return refuseNetworkNameStaff("who claims was not checked at its source (authority_ok)")
		}
		holderNetworkId := getNetworkIdOfNameInTx(ctx, tx, nameCase.NetworkName)
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_case SET holder_network_id = $2 WHERE case_id = $1`, caseId, holderNetworkId))
		nameCase.HolderNetworkId = holderNetworkId
		if holderNetworkId == nil {
			decideTime := afterBusinessDays(now, settings.DecideDays)
			nameCase.State, nameCase.DecideTime = NetworkNameCaseDeciding, &decideTime
			setNetworkNameCaseInTx(ctx, tx, nameCase)
			return nil
		}
		answerTime := now.Add(settings.AnswerWindow)
		decideTime := afterBusinessDays(answerTime, settings.DecideDays)
		nameCase.State, nameCase.NoticeTime, nameCase.AnswerTime, nameCase.DecideTime = NetworkNameCaseAnswering, &now, &answerTime, &decideTime
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		addNetworkNameCaseEntryInTx(ctx, tx, caseId, &networkNameCaseEntry{
			author: staff.author(), authorId: &staff.ReviewerId, kind: NetworkNameCaseEntryNotice, audience: NetworkNameCaseAudienceBoth, links: nameCase.Links,
		}, now)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{
			Kind: NetworkNameNoticeCaseNotice, DateMs: answerTime.UnixMilli(), Ground: nameCase.Ground, Mark: nameCase.Mark,
			MarkOffice: nameCase.MarkOffice, MarkNumber: nameCase.MarkNumber, Links: nameCase.Links,
		}, "notice")
		return nil
	})
}

// Holds a name still or hides it, under an open case. The agent's word ends after 24 hours unless a person keeps it
// (ReviewNetworkNameCase), and it hides only what section 4 names.
func RestrictNetworkName(ctx context.Context, staff *NetworkNameStaff, caseId server.Id, kind string, now time.Time) error {
	if kind != NetworkNameRestrictionFreeze && kind != NetworkNameRestrictionHide {
		return refuseNetworkNameStaff("no such restriction")
	}
	return changeNetworkNameCase(ctx, caseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		if nameCase.CloseTime != nil {
			return refuseNetworkNameStaff("the case is over")
		}
		if kind == NetworkNameRestrictionHide && !staff.Person {
			switch nameCase.Category {
			case "impersonation", "phishing", "hate":
			default:
				return refuseNetworkNameStaff("the agent hides a name only for impersonation, phishing or hate")
			}
		}
		var expireTime *time.Time
		if !staff.Person {
			expire := now.Add(DefaultNetworkNamesSettings().InterimWindow)
			expireTime = &expire
		}
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`
				INSERT INTO network_name_restriction (network_name, kind, case_id, set_by, set_by_id, create_time, expire_time)
				VALUES ($1, $2, $3, $4, $5, $6, $7)
				ON CONFLICT (network_name, kind, case_id) DO UPDATE SET
					set_by = EXCLUDED.set_by, set_by_id = EXCLUDED.set_by_id, expire_time = NULL
				WHERE EXCLUDED.expire_time IS NULL
			`,
			nameCase.NetworkName, kind, caseId, staff.author(), staff.ReviewerId, now.UTC(), expireTime,
		))
		if tag.RowsAffected() == 0 {
			// the agent's second press gives it no second day
			return nil
		}
		entryKind := NetworkNameCaseEntryFrozen
		if kind == NetworkNameRestrictionHide {
			entryKind = NetworkNameCaseEntryHidden
			if nameCase.NoticeTime == nil {
				nameCase.NoticeTime = &now
				setNetworkNameCaseInTx(ctx, tx, nameCase)
			}
			oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{
				Kind: NetworkNameNoticeHidden, Category: nameCase.Category,
			}, "hidden")
		}
		addNetworkNameCaseEntryInTx(ctx, tx, caseId, &networkNameCaseEntry{
			author: staff.author(), authorId: &staff.ReviewerId, kind: entryKind, audience: NetworkNameCaseAudienceHolder,
		}, now)
		return nil
	})
}

// A person's look at a case. What the agent set stays, or ends now. The first look deletes the reports' own words.
func ReviewNetworkNameCase(ctx context.Context, staff *NetworkNameStaff, caseId server.Id, keep bool, category string, now time.Time) error {
	if !staff.Person {
		return refuseNetworkNameStaff("a person reviews")
	}
	if category != "" && !slices.Contains(networkNameReportCategories, category) {
		return refuseNetworkNameStaff("no such category")
	}
	return changeNetworkNameCase(ctx, caseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		if category != "" && nameCase.Kind == NetworkNameCaseReport {
			nameCase.Category = category
		}
		reviewNetworkNameCaseInTx(ctx, tx, staff, nameCase, now)
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		if keep {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_restriction SET expire_time = NULL WHERE case_id = $1`, caseId))
			return nil
		}
		showNetworkNameInTx(ctx, tx, staff, nameCase, now)
		return nil
	})
}

func reviewNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, staff *NetworkNameStaff, nameCase *NetworkNameCase, now time.Time) {
	nameCase.ReviewTime, nameCase.ReviewBy = &now, &staff.ReviewerId
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_report SET text = NULL, links = NULL WHERE case_id = $1`, nameCase.CaseId))
}

func showNetworkNameInTx(ctx context.Context, tx server.PgTx, staff *NetworkNameStaff, nameCase *NetworkNameCase, now time.Time) {
	hidden := networkNameExistsInTx(
		ctx, tx,
		`SELECT EXISTS (SELECT 1 FROM network_name_restriction WHERE case_id = $1 AND kind = $2)`, nameCase.CaseId, NetworkNameRestrictionHide,
	)
	endNetworkNameRestrictionsInTx(ctx, tx, nameCase.CaseId)
	if hidden {
		addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, &networkNameCaseEntry{
			author: staff.author(), authorId: &staff.ReviewerId, kind: NetworkNameCaseEntryShown, audience: NetworkNameCaseAudienceHolder,
		}, now)
	}
}

// A person pauses a claim that waits, or marks one as looked at.
func ReviewNetworkNameClaim(ctx context.Context, staff *NetworkNameStaff, claimId server.Id, pause bool, now time.Time) error {
	if !staff.Person {
		return refuseNetworkNameStaff("a person reviews")
	}
	if !server.NetworkNamesLinked() {
		return refuseNetworkNameStaff("the tables are not linked")
	}
	return networkNamesTx(ctx, func(tx server.PgTx) error {
		claim := lockNetworkNameClaimInTx(ctx, tx, claimId)
		if claim == nil {
			return refuseNetworkNameStaff("no such claim")
		}
		if pause {
			if !claim.open() || claim.State != NetworkNameClaimWaiting {
				return refuseNetworkNameStaff("the claim doesn't wait")
			}
			if _, err := pauseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonPaused, now); err != nil {
				return err
			}
		}
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_claim SET review_time = $2 WHERE claim_id = $1`, claimId, now.UTC()))
		return nil
	})
}

// ----- decisions -----

type NetworkNameDecision struct {
	CaseId server.Id
	// upheld or refused for a claim, dismissed or rename for a report. For an appeal: kept or reversed
	Outcome string
	// what both sides read
	Reason string
	// a report's rename: nobody has the name again
	Reserve bool
}

// A person decides a case, or, where the case is appealed, another person the appeal.
func DecideNetworkNameCase(ctx context.Context, staff *NetworkNameStaff, decision *NetworkNameDecision, now time.Time) error {
	if !staff.Person {
		return refuseNetworkNameStaff("a person decides")
	}
	reason, err := checkNetworkNameStaffText(decision.Reason)
	if err != nil {
		return err
	}
	return changeNetworkNameCase(ctx, decision.CaseId, func(tx server.PgTx, nameCase *NetworkNameCase) error {
		reviewNetworkNameCaseInTx(ctx, tx, staff, nameCase, now)
		if nameCase.State == NetworkNameCaseAppealed {
			return decideNetworkNameAppealInTx(ctx, tx, staff, nameCase, decision.Outcome, reason, now)
		}
		if nameCase.Decision != "" || nameCase.CloseTime != nil {
			return refuseNetworkNameStaff("the case is decided")
		}
		nameCase.Decision, nameCase.DecisionReason, nameCase.DecisionBy, nameCase.DecisionTime = decision.Outcome, reason, &staff.ReviewerId, &now
		switch {
		case nameCase.Kind == NetworkNameCaseReport && decision.Outcome == NetworkNameDecisionDismissed && nameCase.State == NetworkNameCaseChecking:
			nameCase.State, nameCase.CloseTime = NetworkNameCaseClosed, &now
			setNetworkNameCaseInTx(ctx, tx, nameCase)
			showNetworkNameInTx(ctx, tx, staff, nameCase, now)
			tellNetworkNameReportersInTx(ctx, tx, nameCase)
			return nil
		case nameCase.Kind == NetworkNameCaseReport && decision.Outcome == NetworkNameDecisionRename && nameCase.State == NetworkNameCaseChecking:
			moveTime := now.Add(DefaultNetworkNamesSettings().RenameWindow)
			nameCase.State, nameCase.MoveTime = NetworkNameCaseDecided, &moveTime
			if nameCase.NoticeTime == nil {
				nameCase.NoticeTime = &now
			}
			setNetworkNameCaseInTx(ctx, tx, nameCase)
			if decision.Reserve {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network_name_reserved (network_name, case_id, create_time) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`,
					nameCase.NetworkName, nameCase.CaseId, now.UTC(),
				))
			}
			oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{
				Kind: NetworkNameNoticeRename, Text: reason, DateMs: moveTime.UnixMilli(), Category: nameCase.Category,
				AppealMs: unixMilliOfPointer(nameCase.appealUntil()),
			}, "decided")
			tellNetworkNameReportersInTx(ctx, tx, nameCase)
			return nil
		case nameCase.Kind == NetworkNameCaseReport:
			return refuseNetworkNameStaff("a report is dismissed, or asks for another name")
		case decision.Outcome == NetworkNameDecisionUpheld:
			if nameCase.State != NetworkNameCaseDeciding {
				return refuseNetworkNameStaff("the holder may still answer, or the claim isn't checked")
			}
			return upholdNetworkNameCaseInTx(ctx, tx, nameCase, reason, "decided", now)
		case decision.Outcome == NetworkNameDecisionRefused:
			if nameCase.State == NetworkNameCaseAnswering && nameCase.Kind == NetworkNameCaseRights {
				return refuseNetworkNameStaff("the holder may still answer")
			}
			return refuseNetworkNameCaseInTx(ctx, tx, nameCase, reason, "decided", now)
		}
		return refuseNetworkNameStaff("a claim is upheld or refused")
	})
}

// The claimant gets the name: in seven days where somebody has it, else with the next pass.
func upholdNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, reason string, key string, now time.Time) error {
	moveTime := now
	if getNetworkIdOfNameInTx(ctx, tx, nameCase.NetworkName) != nil {
		moveTime = now.Add(DefaultNetworkNamesSettings().MoveWindow)
	}
	nameCase.State, nameCase.MoveTime, nameCase.MovedTime, nameCase.CloseTime = NetworkNameCaseDecided, &moveTime, nil, nil
	setNetworkNameCaseInTx(ctx, tx, nameCase)
	if nameCase.Kind == NetworkNameCaseX {
		claim := getNetworkNameClaimInTx(ctx, tx, `WHERE claim_id = $1`, *nameCase.ClaimId)
		if claim == nil {
			return refuseNetworkNameStaff("the claim is gone")
		}
		if !claim.open() && networkNameExistsInTx(
			ctx, tx,
			`SELECT EXISTS (SELECT 1 FROM network_name_claim WHERE end_time IS NULL AND (network_name = $1 OR claimant_network_id = $2))`,
			claim.NetworkName, claim.ClaimantNetworkId,
		) {
			return refuseNetworkNameStaff("another claim on the name or of the network is open: decide that one first")
		}
		// the claim's own checks go on, so that the name never goes to an account that lost the handle meanwhile
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_name_claim SET state = $2, end_time = NULL, move_time = $3, next_check_time = $4
				WHERE claim_id = $1
			`,
			claim.ClaimId, NetworkNameClaimPerson, moveTime.UTC(), now.UTC(),
		))
	}
	for _, role := range []string{NetworkNameCaseRoleHolder, NetworkNameCaseRoleClaimant} {
		notice := &NetworkNameNotice{Kind: NetworkNameNoticeUpheld, Text: reason, DateMs: moveTime.UnixMilli()}
		if role == NetworkNameCaseRoleHolder {
			notice.AppealMs = unixMilliOfPointer(nameCase.appealUntil())
		}
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, role, notice, key)
	}
	return nil
}

// The name stays. Its holder has it by a decision now, which no X claim takes (S5).
func refuseNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, reason string, key string, now time.Time) error {
	told := nameCase.NoticeTime != nil
	nameCase.State, nameCase.MoveTime, nameCase.CloseTime = NetworkNameCaseDecided, nil, &now
	if nameCase.AppealDecision != "" {
		nameCase.State = NetworkNameCaseClosed
	}
	setNetworkNameCaseInTx(ctx, tx, nameCase)
	endNetworkNameRestrictionsInTx(ctx, tx, nameCase.CaseId)
	if claim := openNetworkNameClaimOfCaseInTx(ctx, tx, nameCase); claim != nil {
		endNetworkNameClaimInTx(ctx, tx, claim, NetworkNameClaimRefused, NetworkNameReasonRefused, now)
	}
	if told {
		bindNetworkNameToHolderInTx(ctx, tx, nameCase, now)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{Kind: NetworkNameNoticeKept, Text: reason}, key)
	}
	oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{
		Kind: NetworkNameNoticeRefused, Text: reason, AppealMs: unixMilliOfPointer(nameCase.appealUntil()),
	}, key)
	return nil
}

func bindNetworkNameToHolderInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, now time.Time) {
	holderNetworkId := getNetworkIdOfNameInTx(ctx, tx, nameCase.NetworkName)
	if holderNetworkId == nil || nameCase.HolderNetworkId == nil || *holderNetworkId != *nameCase.HolderNetworkId {
		return
	}
	binding := &NetworkNameBinding{NetworkName: nameCase.NetworkName, NetworkId: holderNetworkId, Kind: NetworkNameBindingDecision, CaseId: &nameCase.CaseId}
	setNetworkNameBindingInTx(ctx, tx, binding, now)
}

// Another person than the one who decided decides the appeal: the decision is kept, or reversed.
func decideNetworkNameAppealInTx(ctx context.Context, tx server.PgTx, staff *NetworkNameStaff, nameCase *NetworkNameCase, outcome string, reason string, now time.Time) error {
	if nameCase.DecisionBy != nil && *nameCase.DecisionBy == staff.ReviewerId {
		return refuseNetworkNameStaff("another person than the one who decided decides the appeal")
	}
	if outcome != NetworkNameNoticeKept && outcome != NetworkNameDecisionReversed {
		return refuseNetworkNameStaff("an appeal is kept or reversed")
	}
	reversed := outcome == NetworkNameDecisionReversed
	nameCase.AppealReason, nameCase.AppealDecisionBy, nameCase.AppealDecisionTime = reason, &staff.ReviewerId, &now
	switch nameCase.Decision {
	case "":
		// a claim that closed because nothing more came: it is checked again, or stays closed
		if reversed {
			noticeTime := afterBusinessDays(now, DefaultNetworkNamesSettings().NoticeDays)
			nameCase.State, nameCase.Reason, nameCase.DecideTime, nameCase.CloseTime = NetworkNameCaseChecking, "", &noticeTime, nil
			nameCase.AppealTime, nameCase.AppealBy, nameCase.AppealText = nil, "", ""
			nameCase.AppealReason, nameCase.AppealDecisionBy, nameCase.AppealDecisionTime = "", nil, nil
			setNetworkNameCaseInTx(ctx, tx, nameCase)
			oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{Kind: NetworkNameNoticeMessage, Text: reason}, "appeal")
			return nil
		}
		nameCase.AppealDecision, nameCase.State, nameCase.CloseTime = NetworkNameDecisionRefused, NetworkNameCaseClosed, &now
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{Kind: NetworkNameNoticeRefused, Text: reason}, "appeal")
		return nil

	case NetworkNameDecisionRefused:
		if reversed {
			nameCase.AppealDecision = NetworkNameDecisionUpheld
			return upholdNetworkNameCaseInTx(ctx, tx, nameCase, reason, "appeal", now)
		}
		nameCase.AppealDecision = NetworkNameDecisionRefused
		return refuseNetworkNameCaseInTx(ctx, tx, nameCase, reason, "appeal", now)
	}

	// the name went to the claimant, or a report took it, or it is about to
	moved := nameCase.MovedTime != nil
	if !reversed {
		nameCase.AppealDecision = nameCase.Decision
		if moved {
			nameCase.State, nameCase.CloseTime = NetworkNameCaseClosed, &now
		} else {
			moveTime := now
			if nameCase.MoveTime != nil {
				moveTime = laterTime(moveTime, *nameCase.MoveTime)
			}
			nameCase.State, nameCase.MoveTime = NetworkNameCaseDecided, &moveTime
			if claim := openNetworkNameClaimOfCaseInTx(ctx, tx, nameCase); claim != nil {
				server.RaisePgResult(tx.Exec(
					ctx,
					`UPDATE network_name_claim SET move_time = $2, next_check_time = $3 WHERE claim_id = $1`,
					claim.ClaimId, moveTime.UTC(), now.UTC(),
				))
			}
		}
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{
			Kind: NetworkNameNoticeRefused, Text: reason,
		}, "appeal")
		if nameCase.Kind != NetworkNameCaseReport {
			oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{Kind: NetworkNameNoticeKept, Text: reason}, "appeal")
		}
		return nil
	}
	nameCase.AppealDecision = NetworkNameDecisionReversed
	server.RaisePgResult(tx.Exec(ctx, `DELETE FROM network_name_reserved WHERE case_id = $1`, nameCase.CaseId))
	if moved {
		// the next pass gives the name back
		nameCase.State, nameCase.MoveTime, nameCase.MovedTime, nameCase.CloseTime = NetworkNameCaseDecided, &now, nil, nil
	} else {
		nameCase.State, nameCase.MoveTime, nameCase.CloseTime = NetworkNameCaseClosed, nil, &now
		if claim := openNetworkNameClaimOfCaseInTx(ctx, tx, nameCase); claim != nil {
			endNetworkNameClaimInTx(ctx, tx, claim, NetworkNameClaimRefused, NetworkNameReasonRefused, now)
		}
		endNetworkNameRestrictionsInTx(ctx, tx, nameCase.CaseId)
		bindNetworkNameToHolderInTx(ctx, tx, nameCase, now)
	}
	setNetworkNameCaseInTx(ctx, tx, nameCase)
	oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{Kind: NetworkNameNoticeReversed, Text: reason}, "appeal")
	if nameCase.Kind != NetworkNameCaseReport {
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{Kind: NetworkNameNoticeReversed, Text: reason}, "appeal")
	}
	return nil
}

// Tells who reported the name what was decided, and forgets their addresses with it.
func tellNetworkNameReportersInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase) {
	type reporter struct {
		address string
		locale  string
	}
	reporters := []*reporter{}
	result, err := tx.Query(
		ctx,
		`
			SELECT DISTINCT ON (lower(contact_email)) contact_email, contact_locale FROM network_name_report
			WHERE case_id = $1 AND contact_email IS NOT NULL
			ORDER BY lower(contact_email)
		`,
		nameCase.CaseId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			row := &reporter{}
			server.Raise(result.Scan(&row.address, &row.locale))
			reporters = append(reporters, row)
		}
	})
	for _, row := range reporters {
		addNetworkNameNoticeInTx(ctx, tx, nil, []string{row.address}, &NetworkNameNotice{
			Kind: NetworkNameNoticeReportDecided, Name: nameCase.NetworkName, Reason: nameCase.Decision, Locale: row.locale,
		}, nameCase.CaseId.String())
	}
	server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_report SET contact_email = NULL WHERE case_id = $1`, nameCase.CaseId))
}

// ----- what a day brings -----

// What the decision is after an appeal.
func (self *NetworkNameCase) outcome() string {
	if self.AppealDecision != "" {
		return self.AppealDecision
	}
	return self.Decision
}

// Runs the cases whose day came, each in a transaction of its own: answers that are over, claims nobody completed,
// decided names that move or come back, and cases nobody can appeal any more. A case that fails is reported and left
// for the next pass. more is whether a batch was full.
func RunNetworkNameCases(ctx context.Context, now time.Time) (more bool, returnErr error) {
	if !server.NetworkNamesLinked() {
		return false, nil
	}
	settings := DefaultNetworkNamesSettings()
	var caseIds []server.Id
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT case_id FROM network_name_case
				WHERE
					(close_time IS NULL AND state IN ('answering', 'incomplete') AND answer_time <= $1) OR
					(close_time IS NULL AND state = 'decided' AND moved_time IS NULL AND move_time <= $1 AND
						(kind <> 'x_claim' OR appeal_decision = 'reversed')) OR
					(close_time IS NOT NULL AND state = 'decided' AND COALESCE(decision_at, close_time) <= $2) OR
					(close_time <= $2 AND contact_email IS NOT NULL)
				ORDER BY create_time
				LIMIT $3
			`,
			now.UTC(),
			now.Add(-settings.AppealWindow).UTC(),
			settings.PassBatchCount,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var caseId server.Id
				server.Raise(result.Scan(&caseId))
				caseIds = append(caseIds, caseId)
			}
		})
	})
	errs := []error{}
	for _, caseId := range caseIds {
		var done *networkNameMoveDone
		err := networkNamesTx(ctx, func(tx server.PgTx) error {
			done = nil
			nameCase := lockNetworkNameCaseInTx(ctx, tx, caseId)
			if nameCase == nil {
				return nil
			}
			var err error
			done, err = runNetworkNameCaseInTx(ctx, tx, nameCase, now)
			return err
		})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		done.post(ctx)
	}
	return len(caseIds) == settings.PassBatchCount && len(errs) == 0, errors.Join(errs...)
}

func runNetworkNameCaseInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, now time.Time) (done *networkNameMoveDone, returnErr error) {
	settings := DefaultNetworkNamesSettings()
	due := func(t *time.Time) bool {
		return t != nil && !now.Before(*t)
	}
	switch {
	case nameCase.CloseTime == nil && nameCase.State == NetworkNameCaseAnswering && due(nameCase.AnswerTime):
		decideTime := afterBusinessDays(now, settings.DecideDays)
		nameCase.State, nameCase.AnswerTime, nameCase.DecideTime = NetworkNameCaseDeciding, nil, &decideTime
		setNetworkNameCaseInTx(ctx, tx, nameCase)

	case nameCase.CloseTime == nil && nameCase.State == NetworkNameCaseIncomplete && due(nameCase.AnswerTime):
		nameCase.State, nameCase.Reason, nameCase.CloseTime = NetworkNameCaseClosed, networkNameCaseReasonIncomplete, &now
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, &NetworkNameNotice{
			Kind: NetworkNameNoticeIncomplete, AppealMs: unixMilliOfPointer(nameCase.appealUntil()),
		}, "incomplete")

	case nameCase.CloseTime == nil && nameCase.State == NetworkNameCaseDecided && nameCase.MovedTime == nil && due(nameCase.MoveTime):
		if nameCase.Kind == NetworkNameCaseX && nameCase.outcome() != NetworkNameDecisionReversed {
			// the claim's check moves it (CheckNetworkNameClaim)
			return nil, nil
		}
		return moveDecidedNetworkNameInTx(ctx, tx, nameCase, now)

	case nameCase.CloseTime != nil && !now.Before(nameCase.CloseTime.Add(settings.AppealWindow)):
		// nobody can appeal any more, so nobody is written to any more
		nameCase.State = NetworkNameCaseClosed
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_case SET contact_email = NULL WHERE case_id = $1`, nameCase.CaseId))
	}
	return nil, nil
}

// A decision's day: the name goes to the claimant, away from its holder, or back to it.
func moveDecidedNetworkNameInTx(ctx context.Context, tx server.PgTx, nameCase *NetworkNameCase, now time.Time) (done *networkNameMoveDone, returnErr error) {
	settings := DefaultNetworkNamesSettings()
	currentNetworkId := getNetworkIdOfNameInTx(ctx, tx, nameCase.NetworkName)
	isNetwork := func(networkId *server.Id) bool {
		return networkId != nil && currentNetworkId != nil && *networkId == *currentNetworkId
	}
	networkExists := func(networkId *server.Id) bool {
		return networkId != nil && getNetworkNameInTx(ctx, tx, *networkId) != ""
	}
	move := &networkNameMove{name: nameCase.NetworkName, fromNetworkId: currentNetworkId, cause: NetworkNameCauseDecision, caseId: &nameCase.CaseId}
	binding := &NetworkNameBinding{Kind: NetworkNameBindingDecision, CaseId: &nameCase.CaseId}
	finish := func() {
		nameCase.MovedTime, nameCase.CloseTime = &now, &now
		if nameCase.AppealDecision != "" {
			nameCase.State = NetworkNameCaseClosed
		}
		setNetworkNameCaseInTx(ctx, tx, nameCase)
		endNetworkNameRestrictionsInTx(ctx, tx, nameCase.CaseId)
		addNetworkNameCaseEntryInTx(ctx, tx, nameCase.CaseId, &networkNameCaseEntry{
			author: NetworkNameCaseAuthorTeam, kind: NetworkNameCaseEntryMoved, audience: NetworkNameCaseAudienceBoth,
		}, now)
	}

	switch nameCase.outcome() {
	case NetworkNameDecisionUpheld:
		if networkExists(nameCase.ClaimantNetworkId) {
			move.toNetworkId, move.binding = nameCase.ClaimantNetworkId, binding
			if isNetwork(nameCase.ClaimantNetworkId) {
				move.fromNetworkId = nameCase.ClaimantNetworkId
			}
		} else {
			holdTime := now.Add(settings.TakeWindow)
			binding.HoldTime = &holdTime
			move.binding = binding
		}
		if done, returnErr = moveNetworkNameInTx(ctx, tx, move, now); returnErr != nil {
			return nil, returnErr
		}
		finish()
		if currentNetworkId != nil && !isNetwork(nameCase.ClaimantNetworkId) {
			oweNetworkNameNoticeInTx(ctx, tx, currentNetworkId, &NetworkNameNotice{
				Kind: NetworkNameNoticeMovedFrom, Role: NetworkNameCaseRoleHolder, Name: nameCase.NetworkName, NextName: done.fromName,
				DateMs: unixMilliOf(done.mailUntil), CaseId: nameCase.CaseId.String(),
			}, nameCase.CaseId.String())
		}
		notice := &NetworkNameNotice{Kind: NetworkNameNoticeMovedTo, DateMs: unixMilliOf(done.mailUntil)}
		if move.toNetworkId == nil {
			notice.Kind, notice.DateMs = NetworkNameNoticeTake, binding.HoldTime.UnixMilli()
		}
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleClaimant, notice, "moved")
		return done, nil

	case NetworkNameDecisionRename:
		if !isNetwork(nameCase.HolderNetworkId) {
			// it took another name itself, and can't have this one back
			server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_reclaim SET network_id = NULL WHERE old_name = $1`, nameCase.NetworkName))
			finish()
			return nil, nil
		}
		if done, returnErr = moveNetworkNameInTx(ctx, tx, move, now); returnErr != nil {
			return nil, returnErr
		}
		finish()
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{
			Kind: NetworkNameNoticeRenamed, NextName: done.fromName,
		}, "moved")
		return done, nil

	case NetworkNameDecisionReversed:
		if !networkExists(nameCase.HolderNetworkId) || (currentNetworkId != nil && !isNetwork(nameCase.ClaimantNetworkId) && !isNetwork(nameCase.HolderNetworkId)) {
			// the network it would go back to is gone, or the name went on to somebody who has no part in this
			finish()
			return nil, nil
		}
		move.toNetworkId, move.binding, move.cause = nameCase.HolderNetworkId, binding, NetworkNameCauseReversal
		if currentNetworkId != nil && nameCase.ClaimantNetworkId != nil {
			move.nextName = networkNameBeforeInTx(ctx, tx, *nameCase.ClaimantNetworkId, nameCase.NetworkName)
		}
		if done, returnErr = moveNetworkNameInTx(ctx, tx, move, now); returnErr != nil {
			return nil, returnErr
		}
		finish()
		oweNetworkNameCaseNoticeInTx(ctx, tx, nameCase, NetworkNameCaseRoleHolder, &NetworkNameNotice{Kind: NetworkNameNoticeMovedTo}, "back")
		if isNetwork(nameCase.ClaimantNetworkId) {
			oweNetworkNameNoticeInTx(ctx, tx, nameCase.ClaimantNetworkId, &NetworkNameNotice{
				Kind: NetworkNameNoticeMovedFrom, Role: NetworkNameCaseRoleClaimant, Name: nameCase.NetworkName, NextName: done.fromName,
				DateMs: unixMilliOf(done.mailUntil), CaseId: nameCase.CaseId.String(),
			}, nameCase.CaseId.String()+":back")
		}
		return done, nil
	}
	return nil, nil
}

// What the network was called before it got the name, "" where nothing says so.
func networkNameBeforeInTx(ctx context.Context, query server.PgCanQuery, networkId server.Id, name string) (before string) {
	result, err := query.Query(
		ctx,
		`
			SELECT network_name FROM network_name_history
			WHERE from_network_id = $1 AND cause = $3 AND create_time = (
				SELECT max(create_time) FROM network_name_history WHERE network_name = $2 AND to_network_id = $1 AND cause <> $4
			)
			LIMIT 1
		`,
		networkId,
		name,
		NetworkNameCauseRename,
		NetworkNameCauseAddress,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&before))
		}
	})
	return
}

// Deletes what is over: the names' waits and restrictions past their end, and records past their 13 months. Marks the
// networks whose mail an address carries (keepNetworkNameMailInTx), for the two that begin at the same moment.
func SweepNetworkNames(ctx context.Context, now time.Time) {
	if !server.NetworkNamesLinked() {
		return
	}
	settings := DefaultNetworkNamesSettings()
	for _, statement := range []struct {
		sql  string
		time time.Time
	}{
		{`DELETE FROM network_name_binding WHERE network_id IS NULL AND hold_time <= $1`, now},
		{`DELETE FROM network_name_restriction WHERE expire_time <= $1`, now},
		{`DELETE FROM network_name_case WHERE close_time <= $1`, now.Add(-settings.CaseRetention)},
		{`DELETE FROM network_name_claim WHERE end_time <= $1`, now.Add(-settings.HistoryRetention)},
		// that an address came to another network is kept: who saved a login there long ago still has to know
		// (GetMovedNetworkNameAddresses)
		{`DELETE FROM network_name_history WHERE create_time <= $1 AND cause <> '` + NetworkNameCauseAddress + `'`, now.Add(-settings.HistoryRetention)},
	} {
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, statement.sql, statement.time.UTC()))
		}, server.TxReadCommitted)
	}
	if !dnsAliasLinked() || !server.SidecarMg7Linked() {
		return
	}
	networkIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT dns_label.network_id
				FROM dns_label
				INNER JOIN mail_network ON mail_network.network_id = dns_label.network_id
				LEFT JOIN network_name_mail ON network_name_mail.root = dns_label.root AND network_name_mail.alias = dns_label.label
				WHERE dns_label.kind = $1 AND dns_label.state IN ($2, $3) AND dns_label.certified_time IS NOT NULL AND
					network_name_mail.alias IS NULL
				LIMIT $4
			`,
			DnsLabelKindAlias,
			DnsLabelStateLive,
			DnsLabelStateRetiring,
			settings.PassBatchCount,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	for _, networkId := range networkIds {
		server.Tx(ctx, func(tx server.PgTx) {
			keepNetworkNameMailInTx(ctx, tx, networkId, now)
		}, server.TxReadCommitted)
	}
}
