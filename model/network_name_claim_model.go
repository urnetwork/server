package model

// Claiming a name with X (sidecar DESIGN-NAMES.md section 2). A claim begins with a sign-in at X made for it by this
// network and this person (controller/network_name_x_controller.go), whose result is a NetworkNameXProof: the X user id,
// the handle and the account's age, good for one claim for ten minutes.
//
//	offer    what a claim would do now, and nothing is claimed: free, mine, held, person or no, with the reason
//	claim    a free name is the network's at once. A held one is told to its holder, and moves after 7 days. Where S2, S3,
//	         S5 or a brand asks for a person, the claim opens a case and moves nothing until a person decided it
//	holder   may hand the name over at once, or object, which gives the claim to a person
//	checks   the pass (controller/network_name_task_controller.go) reads each open claim's account at X every day and
//	         right before the name moves, by the X user id. An account that has another handle, is suspended or is gone
//	         ends the claim; three days without an answer of X end it too
//
// One claim is open for a name and one for a network. A claim that would take a name from somebody can be made once in
// 30 days, by X account and by network (S12). Every step is a row that is never rewritten to look like another: the
// claim's own, the history's, and each network's admin events.

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// Where a claim is.
const (
	NetworkNameClaimWaiting   = "waiting"
	NetworkNameClaimPerson    = "person"
	NetworkNameClaimMoved     = "moved"
	NetworkNameClaimLapsed    = "lapsed"
	NetworkNameClaimCancelled = "cancelled"
	NetworkNameClaimRefused   = "refused"
)

// What a claim would do.
const (
	NetworkNameOfferFree   = "free"
	NetworkNameOfferHeld   = "held"
	NetworkNameOfferPerson = "person"
	NetworkNameOfferMine   = "mine"
	NetworkNameOfferNo     = "no"
)

// Why.
const (
	NetworkNameReasonNone       = ""
	NetworkNameReasonXNew       = "x_new"
	NetworkNameReasonXParody    = "x_parody"
	NetworkNameReasonOtherX     = "other_x"
	NetworkNameReasonSameX      = "same_x"
	NetworkNameReasonDecided    = "decided"
	NetworkNameReasonOpenCase   = "open_case"
	NetworkNameReasonBrand      = "brand"
	NetworkNameReasonObjected   = "objected"
	NetworkNameReasonPaused     = "paused"
	NetworkNameReasonShort      = "short"
	NetworkNameReasonShape      = "shape"
	NetworkNameReasonReserved   = "reserved"
	NetworkNameReasonReleased   = "released"
	NetworkNameReasonLimit      = "limit"
	NetworkNameReasonClaimOpen  = "claim_open"
	NetworkNameReasonOtherClaim = "other_claim"
	NetworkNameReasonStanding   = "standing"
	NetworkNameReasonXRenamed   = "x_renamed"
	NetworkNameReasonXGone      = "x_gone"
	NetworkNameReasonXUnread    = "x_unread"
	NetworkNameReasonRefused    = "refused"
	NetworkNameReasonHandedOver = "handed_over"
	NetworkNameReasonTime       = "time"
	NetworkNameReasonOther      = "other"
)

// The reasons a claim waits for a person that its holder's own word settles: whoever has the name gives it away. A
// brand's name, a name a person decided about and a name in a dispute aren't the holder's to give (S5, section 7).
var networkNameHandedReasons = []string{
	NetworkNameReasonXNew,
	NetworkNameReasonXParody,
	NetworkNameReasonOtherX,
	NetworkNameReasonSameX,
	NetworkNameReasonObjected,
	NetworkNameReasonPaused,
	NetworkNameReasonOther,
}

// A sign-in at X made for a claim, by one person of one network.
type NetworkNameXProof struct {
	NetworkId    server.Id `json:"network_id"`
	UserId       server.Id `json:"user_id"`
	XUserId      string    `json:"x_user_id"`
	XHandle      string    `json:"x_handle"`
	XAccountTime time.Time `json:"x_account_time"`
	XParody      bool      `json:"x_parody"`
	ProofTime    time.Time `json:"proof_time"`
}

// What a claim would do now.
type NetworkNameOffer struct {
	Name    string
	Outcome string
	Reason  string
	MoveAt  *time.Time
	RetryAt *time.Time
	// what the network is called now, and until when its address under that name goes on once it has the new one
	CurrentName string

	holderNetworkId *server.Id
}

type NetworkNameClaim struct {
	ClaimId           server.Id
	NetworkName       string
	ClaimantNetworkId server.Id
	ClaimantUserId    server.Id
	HolderNetworkId   *server.Id
	XUserId           string
	XHandle           string
	XAccountTime      time.Time
	State             string
	Reason            string
	NextName          string
	Objected          bool
	CaseId            *server.Id
	CreateTime        time.Time
	MoveTime          *time.Time
	CheckTime         time.Time
	NextCheckTime     *time.Time
	UnreadTime        *time.Time
	RemindTime        *time.Time
	ReviewTime        *time.Time
	EndTime           *time.Time
}

func (self *NetworkNameClaim) open() bool {
	return self.EndTime == nil
}

const networkNameClaimColumns = `
	claim_id, network_name, claimant_network_id, claimant_user_id, holder_network_id, x_user_id, x_handle, x_account_time,
	state, reason, COALESCE(next_name, ''), objected, case_id, create_time, move_time, check_time, next_check_time,
	unread_time, remind_time, review_time, end_time
`

func getNetworkNameClaimsInTx(ctx context.Context, query server.PgCanQuery, where string, args ...any) []*NetworkNameClaim {
	claims := []*NetworkNameClaim{}
	result, err := query.Query(ctx, `SELECT `+networkNameClaimColumns+` FROM network_name_claim `+where, args...)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			claim := &NetworkNameClaim{}
			server.Raise(result.Scan(
				&claim.ClaimId, &claim.NetworkName, &claim.ClaimantNetworkId, &claim.ClaimantUserId, &claim.HolderNetworkId,
				&claim.XUserId, &claim.XHandle, &claim.XAccountTime, &claim.State, &claim.Reason, &claim.NextName, &claim.Objected,
				&claim.CaseId, &claim.CreateTime, &claim.MoveTime, &claim.CheckTime, &claim.NextCheckTime, &claim.UnreadTime,
				&claim.RemindTime, &claim.ReviewTime, &claim.EndTime,
			))
			claims = append(claims, claim)
		}
	})
	return claims
}

func getNetworkNameClaimInTx(ctx context.Context, query server.PgCanQuery, where string, args ...any) *NetworkNameClaim {
	if claims := getNetworkNameClaimsInTx(ctx, query, where+` LIMIT 1`, args...); 0 < len(claims) {
		return claims[0]
	}
	return nil
}

func addNetworkNameClaimInTx(ctx context.Context, tx server.PgTx, claim *NetworkNameClaim) {
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			INSERT INTO network_name_claim (
				claim_id, network_name, claimant_network_id, claimant_user_id, holder_network_id, x_user_id, x_handle,
				x_account_time, state, reason, case_id, create_time, move_time, check_time, next_check_time, remind_time,
				end_time, next_name
			)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $12, $14, $15, $16, NULLIF($17, ''))
		`,
		claim.ClaimId, claim.NetworkName, claim.ClaimantNetworkId, claim.ClaimantUserId, claim.HolderNetworkId, claim.XUserId,
		claim.XHandle, claim.XAccountTime.UTC(), claim.State, claim.Reason, claim.CaseId, claim.CreateTime.UTC(), claim.MoveTime,
		claim.NextCheckTime, claim.RemindTime, claim.EndTime, claim.NextName,
	))
}

// What a claim reads before its transaction: the standing and the brand screen have connections of their own.
type networkNameClaimFacts struct {
	// restricted or suspended: neither claims (S12)
	barred bool
	// §21.6 doesn't let this network have the name without a person
	brand bool
}

func readNetworkNameClaimFacts(ctx context.Context, networkId server.Id, name string, now time.Time) *networkNameClaimFacts {
	facts := &networkNameClaimFacts{barred: networkNameClaimantBarred(ctx, networkId, now)}
	if name != "" && networkCreateScreened() {
		server.Db(ctx, func(conn server.PgConn) {
			screenFacts := &NetworkScreenFacts{
				VerifiedDomains: getNetworkVerifiedDomainsInTx(ctx, conn, networkId),
				AllowedNames:    GetNetworkScreenAllowedNamesInTx(ctx, conn, networkId, DefaultAbuseScreenSettings()),
			}
			// the pure screen: an offer opens no review of its own, since the claim's case is the review
			facts.brand = ScreenWithNetworkFacts(networkId, AbuseScreenSubjectName, name, screenFacts) != nil
		})
	}
	return facts
}

func networkNameClaimantBarred(ctx context.Context, networkId server.Id, now time.Time) bool {
	standing, found := GetNetworkAbuseStanding(ctx, networkId, now)
	return !found || standing.Standing == AbuseStanding(sidecar.AbuseStandingSuspended) || standing.Standing == AbuseStanding(sidecar.AbuseStandingRestricted)
}

// What a claim with the proof would do now. In a claim's own transaction the name's lock is held, and the claim does
// what this answers.
func offerNetworkNameClaimInTx(
	ctx context.Context,
	query server.PgCanQuery,
	proof *NetworkNameXProof,
	facts *networkNameClaimFacts,
	now time.Time,
) *NetworkNameOffer {
	settings := DefaultNetworkNamesSettings()
	networkId := proof.NetworkId
	name, reason := NetworkNameOfXHandle(proof.XHandle)
	offer := &NetworkNameOffer{Name: name, Outcome: NetworkNameOfferNo, Reason: reason, CurrentName: getNetworkNameInTx(ctx, query, networkId)}
	no := func(reason string, retryAt *time.Time) *NetworkNameOffer {
		offer.Outcome, offer.Reason, offer.RetryAt = NetworkNameOfferNo, reason, retryAt
		return offer
	}
	person := func(reason string) *NetworkNameOffer {
		offer.Outcome, offer.Reason = NetworkNameOfferPerson, reason
		return offer
	}
	brand := facts.brand || reason == NetworkNameReasonBrand
	if name == "" || (reason != "" && reason != NetworkNameReasonBrand) {
		return offer
	}
	if networkNameExistsInTx(ctx, query, `SELECT EXISTS (SELECT 1 FROM network_name_reserved WHERE network_name = $1)`, name) {
		return no(NetworkNameReasonReserved, nil)
	}
	if facts.barred {
		return no(NetworkNameReasonStanding, nil)
	}
	if getNetworkNameClaimInTx(ctx, query, `WHERE claimant_network_id = $1 AND end_time IS NULL`, networkId) != nil {
		return no(NetworkNameReasonClaimOpen, nil)
	}
	if getNetworkNameClaimInTx(ctx, query, `WHERE network_name = $1 AND end_time IS NULL`, name) != nil {
		return no(NetworkNameReasonOtherClaim, nil)
	}

	var holderNetworkId *server.Id
	result, err := query.Query(ctx, `SELECT network_id FROM network WHERE network_name = $1`, name)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&holderNetworkId))
		}
	})
	binding := getNetworkNameBindingInTx(ctx, query, name, now)
	caseOpen := networkNameCaseOpenInTx(ctx, query, name, nil, now)

	if holderNetworkId != nil && *holderNetworkId == networkId {
		switch {
		case brand:
			return person(NetworkNameReasonBrand)
		case caseOpen:
			// tying the name to an X account in the middle of a dispute about it would change the dispute
			return person(NetworkNameReasonOpenCase)
		}
		offer.Outcome, offer.Reason = NetworkNameOfferMine, NetworkNameReasonNone
		return offer
	}

	displaces := holderNetworkId != nil
	if holderNetworkId == nil {
		if until, releaser, held := networkNameHoldInTx(ctx, query, name, now); held && (releaser == nil || *releaser != networkId) && binding == nil {
			return no(NetworkNameReasonReleased, &until)
		}
		// nobody's name, and still somebody's live address: the network that has the address is asked as a holder is
		for _, alias := range getNetworkNameAliasesInTx(ctx, query, name) {
			switch {
			case alias.kind != DnsLabelKindAlias || alias.networkId == nil:
				return no(NetworkNameReasonReserved, nil)
			case alias.state == DnsLabelStateLive && *alias.networkId != networkId && alias.networkFound:
				holderNetworkId = alias.networkId
				displaces = true
			}
		}
	}
	if displaces {
		if retryAt := networkNameClaimLimitInTx(ctx, query, proof, now); retryAt != nil {
			return no(NetworkNameReasonLimit, retryAt)
		}
	}
	offer.holderNetworkId = holderNetworkId
	switch {
	case caseOpen:
		return person(NetworkNameReasonOpenCase)
	case binding != nil && binding.Kind == NetworkNameBindingDecision:
		return person(NetworkNameReasonDecided)
	case brand:
		return person(NetworkNameReasonBrand)
	case !displaces:
		offer.Outcome, offer.Reason = NetworkNameOfferFree, NetworkNameReasonNone
		return offer
	case binding != nil && binding.XUserId == proof.XUserId:
		return person(NetworkNameReasonSameX)
	case binding != nil && binding.Kind == NetworkNameBindingX:
		return person(NetworkNameReasonOtherX)
	case now.Before(proof.XAccountTime.Add(settings.XAccountMinAge)):
		return person(NetworkNameReasonXNew)
	case proof.XParody:
		return person(NetworkNameReasonXParody)
	case getNetworkIdOfNameInTx(ctx, query, name) == nil:
		// an address without its name
		return person(NetworkNameReasonOther)
	}
	moveAt := now.Add(settings.NoticeWindow)
	offer.Outcome, offer.Reason, offer.MoveAt = NetworkNameOfferHeld, NetworkNameReasonNone, &moveAt
	return offer
}

func getNetworkIdOfNameInTx(ctx context.Context, query server.PgCanQuery, name string) (networkId *server.Id) {
	result, err := query.Query(ctx, `SELECT network_id FROM network WHERE network_name = $1`, name)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkId))
		}
	})
	return
}

// When this X account or this network may ask for a held name again, nil for now (S12): 30 days after the last claim
// that would have displaced somebody, and 90 days after the last of several refused ones. A claim that ended because X
// didn't answer counts for nothing.
func networkNameClaimLimitInTx(ctx context.Context, query server.PgCanQuery, proof *NetworkNameXProof, now time.Time) *time.Time {
	settings := DefaultNetworkNamesSettings()
	var last *time.Time
	refused := []time.Time{}
	result, err := query.Query(
		ctx,
		`
			SELECT create_time, state = $4 FROM network_name_claim
			WHERE (claimant_network_id = $1 OR x_user_id = $2) AND holder_network_id IS NOT NULL AND
				$3 < create_time AND reason <> $5
			ORDER BY create_time DESC
		`,
		proof.NetworkId,
		proof.XUserId,
		now.Add(-max(settings.ClaimWindow, settings.RefusedWindow)).UTC(),
		NetworkNameClaimRefused,
		NetworkNameReasonXUnread,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var createTime time.Time
			var isRefused bool
			server.Raise(result.Scan(&createTime, &isRefused))
			if last == nil {
				last = &createTime
			}
			if isRefused {
				refused = append(refused, createTime)
			}
		}
	})
	var retryAt *time.Time
	if last != nil {
		if until := last.Add(settings.ClaimWindow); now.Before(until) {
			retryAt = &until
		}
	}
	if settings.RefusedLimit <= len(refused) {
		if until := refused[0].Add(settings.RefusedWindow); now.Before(until) && (retryAt == nil || retryAt.Before(until)) {
			retryAt = &until
		}
	}
	return retryAt
}

// What a claim with the proof would do now. Nothing is claimed.
func OfferNetworkNameClaim(ctx context.Context, proof *NetworkNameXProof, now time.Time) *NetworkNameOffer {
	name, _ := NetworkNameOfXHandle(proof.XHandle)
	facts := readNetworkNameClaimFacts(ctx, proof.NetworkId, name, now)
	var offer *NetworkNameOffer
	server.Db(ctx, func(conn server.PgConn) {
		offer = offerNetworkNameClaimInTx(ctx, conn, proof, facts, now)
	})
	return offer
}

// The open claim on the proof's name that another X account made, whose account is read again at X before the new one is
// answered (S1): a handle has one account at a time, so the earlier one may have lost it.
func OtherNetworkNameClaim(ctx context.Context, proof *NetworkNameXProof) *NetworkNameClaim {
	name, _ := NetworkNameOfXHandle(proof.XHandle)
	if name == "" {
		return nil
	}
	var claim *NetworkNameClaim
	server.Db(ctx, func(conn server.PgConn) {
		claim = getNetworkNameClaimInTx(ctx, conn, `WHERE network_name = $1 AND end_time IS NULL AND x_user_id <> $2`, name, proof.XUserId)
	})
	return claim
}

// Claims what the person was shown: another name, outcome or reason than now changes nothing and answers the offer
// anew with "changed". The caller has checked that the session may change the network's name.
func ClaimNetworkName(
	clientSession *session.ClientSession,
	proof *NetworkNameXProof,
	shown *NetworkNameOffer,
	now time.Time,
) (claim *NetworkNameClaim, offer *NetworkNameOffer, returnErr error) {
	ctx := clientSession.Ctx
	name, _ := NetworkNameOfXHandle(proof.XHandle)
	facts := readNetworkNameClaimFacts(ctx, proof.NetworkId, name, now)
	settings := DefaultNetworkNamesSettings()
	var done *networkNameMoveDone
	returnErr = networkNamesTx(ctx, func(tx server.PgTx) error {
		claim, done = nil, nil
		lockNetworkNamesInTx(ctx, tx, name)
		// one claim of a network at a time, also for two names
		server.RaisePgResult(tx.Exec(ctx, `SELECT 1 FROM network WHERE network_id = $1 FOR UPDATE`, proof.NetworkId))
		offer = offerNetworkNameClaimInTx(ctx, tx, proof, facts, now)
		if offer.Name != shown.Name || offer.Outcome != shown.Outcome || offer.Reason != shown.Reason {
			return networkNameRefusal(NetworkNameErrorChanged)
		}
		if offer.Outcome == NetworkNameOfferNo {
			return &NetworkNameError{Code: NetworkNameErrorNotAllowed, RetryAt: offer.RetryAt}
		}
		nextCheckTime := now.Add(settings.CheckInterval)
		claim = &NetworkNameClaim{
			ClaimId: server.NewId(), NetworkName: name, ClaimantNetworkId: proof.NetworkId, ClaimantUserId: proof.UserId,
			HolderNetworkId: offer.holderNetworkId, XUserId: proof.XUserId, XHandle: proof.XHandle, XAccountTime: proof.XAccountTime,
			Reason: offer.Reason, CreateTime: now, CheckTime: now, NextCheckTime: &nextCheckTime,
		}
		event := NewSessionAdminEvent(clientSession, AdminEventActionNetworkNameClaim, AdminEventTargetNetwork, &proof.NetworkId)
		addAdminEventInTxAt(ctx, tx, event, now)
		switch offer.Outcome {
		case NetworkNameOfferFree, NetworkNameOfferMine:
			claim.State, claim.EndTime, claim.NextCheckTime = NetworkNameClaimMoved, &now, nil
			addNetworkNameClaimInTx(ctx, tx, claim)
			if offer.Outcome == NetworkNameOfferMine {
				// a decision's word about the name stays, and says more than a handle
				if binding := getNetworkNameBindingInTx(ctx, tx, name, now); binding == nil || binding.Kind == NetworkNameBindingX {
					setNetworkNameBindingInTx(ctx, tx, claim.binding(), now)
				}
				return nil
			}
			var err error
			done, err = moveNetworkNameInTx(ctx, tx, &networkNameMove{
				name: name, toNetworkId: &proof.NetworkId, cause: NetworkNameCauseXFree, binding: claim.binding(), claimId: &claim.ClaimId,
				actorKind: event.ActorKind, actorId: event.ActorId,
			}, now)
			return err
		case NetworkNameOfferHeld:
			remindTime := offer.MoveAt.Add(-settings.RemindBefore)
			claim.State, claim.MoveTime, claim.RemindTime = NetworkNameClaimWaiting, offer.MoveAt, &remindTime
			// drawn now, so that the holder reads what its network is called if it picks nothing
			var err error
			if claim.NextName, err = nextNetworkNameInTx(ctx, tx, *claim.HolderNetworkId, "", now); err != nil {
				return err
			}
			addNetworkNameClaimInTx(ctx, tx, claim)
			oweNetworkNameNoticeInTx(ctx, tx, claim.HolderNetworkId, &NetworkNameNotice{
				Kind: NetworkNameNoticeClaimed, Name: name, NextName: claim.NextName, DateMs: offer.MoveAt.UnixMilli(),
			}, claim.ClaimId.String())
			return nil
		default:
			claim.State = NetworkNameClaimPerson
			nameCase := newNetworkNameXCase(claim, now)
			claim.CaseId = &nameCase.CaseId
			addNetworkNameClaimInTx(ctx, tx, claim)
			openNetworkNameXCaseInTx(ctx, tx, nameCase, now)
			return nil
		}
	})
	if returnErr != nil {
		claim = nil
		return
	}
	done.post(ctx)
	return
}

// What the claim ties the name to.
func (self *NetworkNameClaim) binding() *NetworkNameBinding {
	accountTime := self.XAccountTime.UTC()
	return &NetworkNameBinding{NetworkName: self.NetworkName, Kind: NetworkNameBindingX, XUserId: self.XUserId, XHandle: self.XHandle, XAccountTime: &accountTime}
}

// Reads the claim and holds it and its name to the transaction's end. nil where it isn't there, or a side's own.
func lockNetworkNameClaimInTx(ctx context.Context, tx server.PgTx, claimId server.Id) *NetworkNameClaim {
	claim := getNetworkNameClaimInTx(ctx, tx, `WHERE claim_id = $1`, claimId)
	if claim == nil {
		return nil
	}
	lockNetworkNamesInTx(ctx, tx, claim.NetworkName)
	return getNetworkNameClaimInTx(ctx, tx, `WHERE claim_id = $1`, claimId)
}

func endNetworkNameClaimInTx(ctx context.Context, tx server.PgTx, claim *NetworkNameClaim, state string, reason string, now time.Time) {
	claim.State, claim.Reason, claim.EndTime = state, reason, &now
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_name_claim SET state = $2, reason = $3, end_time = $4, next_check_time = NULL, remind_time = NULL
			WHERE claim_id = $1
		`,
		claim.ClaimId,
		state,
		reason,
		now.UTC(),
	))
}

// The claimant takes its claim back.
func CancelNetworkNameClaim(clientSession *session.ClientSession, claimId server.Id, now time.Time) error {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	return networkNamesTx(ctx, func(tx server.PgTx) error {
		claim := lockNetworkNameClaimInTx(ctx, tx, claimId)
		if claim == nil || claim.ClaimantNetworkId != networkId || !claim.open() {
			return networkNameRefusal(NetworkNameErrorSettled)
		}
		addAdminEventInTxAt(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionNetworkNameClaimCancel, AdminEventTargetNetwork, &networkId), now)
		endNetworkNameClaimInTx(ctx, tx, claim, NetworkNameClaimCancelled, NetworkNameReasonNone, now)
		withdrawNetworkNameCaseOfClaimInTx(ctx, tx, claim, NetworkNameCaseAuthorClaimant, now)
		oweNetworkNameNoticeInTx(ctx, tx, claim.HolderNetworkId, &NetworkNameNotice{Kind: NetworkNameNoticeClaimEnded, Name: claim.NetworkName}, claim.ClaimId.String())
		return nil
	})
}

// What handing over does, for the person to see before they press.
type NetworkNameHandOver struct {
	NewName string
	// until when mail to the address under the old name arrives, zero without one
	MailUntil time.Time
}

// The holder gives the claimed name away and takes another one, at once (Q-NAME-1). checkOnly changes nothing.
func HandOverNetworkName(
	clientSession *session.ClientSession,
	claimId server.Id,
	name string,
	newName string,
	checkOnly bool,
	now time.Time,
) (*NetworkNameHandOver, error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	picked, err := checkPickedNetworkName(ctx, networkId, newName, name, now)
	if err != nil {
		return nil, err
	}
	handOver := &NetworkNameHandOver{NewName: picked}
	check := func(query server.PgCanQuery, claim *NetworkNameClaim) error {
		if claim == nil || !claim.open() || claim.HolderNetworkId == nil || *claim.HolderNetworkId != networkId || claim.NetworkName != name {
			return networkNameRefusal(NetworkNameErrorSettled)
		}
		if claim.State == NetworkNameClaimPerson && !slices.Contains(networkNameHandedReasons, claim.Reason) {
			return networkNameRefusal(NetworkNameErrorNotAllowed)
		}
		if networkNameCaseOpenInTx(ctx, query, name, claim.CaseId, now) {
			return networkNameRefusal(NetworkNameErrorNotAllowed)
		}
		if holder := getNetworkIdOfNameInTx(ctx, query, name); holder == nil || *holder != networkId {
			return networkNameRefusal(NetworkNameErrorSettled)
		}
		return nil
	}
	if checkOnly {
		server.Db(ctx, func(conn server.PgConn) {
			if err = check(conn, getNetworkNameClaimInTx(ctx, conn, `WHERE claim_id = $1`, claimId)); err != nil {
				return
			}
			for _, alias := range getNetworkNameAliasesInTx(ctx, conn, name) {
				if alias.networkId != nil && *alias.networkId == networkId && alias.state == DnsLabelStateLive {
					handOver.MailUntil = now.Add(DefaultDnsAliasSettings().RetiringWindow)
				}
			}
		})
		if err != nil {
			return nil, err
		}
		return handOver, nil
	}
	var done *networkNameMoveDone
	err = networkNamesTx(ctx, func(tx server.PgTx) error {
		lockNetworkNamesInTx(ctx, tx, name, picked)
		claim := getNetworkNameClaimInTx(ctx, tx, `WHERE claim_id = $1`, claimId)
		if err := check(tx, claim); err != nil {
			return err
		}
		event := NewSessionAdminEvent(clientSession, AdminEventActionNetworkNameMove, AdminEventTargetNetwork, &networkId)
		var err error
		done, err = finishNetworkNameClaimInTx(ctx, tx, claim, &networkNameMove{
			nextName: picked, cause: NetworkNameCauseXHanded, binding: claim.binding(), actorKind: event.ActorKind, actorId: event.ActorId,
		}, NetworkNameReasonHandedOver, now)
		if err == nil && done.fromName != picked {
			// somebody took the picked name between the check and now: the person picks again, and nothing moved
			return networkNameRefusal(NetworkNameErrorNameTaken)
		}
		return err
	})
	if err != nil {
		if errors.Is(err, errNetworkNameMoved) {
			return nil, networkNameRefusal(NetworkNameErrorSettled)
		}
		return nil, err
	}
	done.post(ctx)
	handOver.MailUntil = done.mailUntil
	return handOver, nil
}

// The name goes to the claimant, the claim ends, and both networks are told.
func finishNetworkNameClaimInTx(
	ctx context.Context,
	tx server.PgTx,
	claim *NetworkNameClaim,
	move *networkNameMove,
	reason string,
	now time.Time,
) (*networkNameMoveDone, error) {
	move.name = claim.NetworkName
	move.toNetworkId = &claim.ClaimantNetworkId
	move.fromNetworkId = getNetworkIdOfNameInTx(ctx, tx, claim.NetworkName)
	move.claimId = &claim.ClaimId
	move.caseId = claim.CaseId
	done, err := moveNetworkNameInTx(ctx, tx, move, now)
	if err != nil {
		return nil, err
	}
	endNetworkNameClaimInTx(ctx, tx, claim, NetworkNameClaimMoved, reason, now)
	movedNetworkNameCaseOfClaimInTx(ctx, tx, claim, now)
	if move.fromNetworkId != nil {
		oweNetworkNameNoticeInTx(ctx, tx, move.fromNetworkId, &NetworkNameNotice{
			Kind: NetworkNameNoticeMovedFrom, Name: claim.NetworkName, NextName: done.fromName, DateMs: unixMilliOf(done.mailUntil), CaseId: idText(claim.CaseId),
		}, claim.ClaimId.String())
	} else if claim.HolderNetworkId != nil {
		oweNetworkNameNoticeInTx(ctx, tx, claim.HolderNetworkId, &NetworkNameNotice{
			Kind: NetworkNameNoticeMovedAddress, Name: claim.NetworkName, DateMs: unixMilliOf(done.mailUntil), CaseId: idText(claim.CaseId),
		}, claim.ClaimId.String())
	}
	oweNetworkNameNoticeInTx(ctx, tx, &claim.ClaimantNetworkId, &NetworkNameNotice{
		Kind: NetworkNameNoticeMovedTo, Name: claim.NetworkName, DateMs: unixMilliOf(done.mailUntil), CaseId: idText(claim.CaseId),
	}, claim.ClaimId.String())
	return done, nil
}

func unixMilliOf(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func idText(id *server.Id) string {
	if id == nil {
		return ""
	}
	return id.String()
}

// The holder objects: a person decides, and nothing moves meanwhile. Answers the case.
func ObjectNetworkNameClaim(clientSession *session.ClientSession, claimId server.Id, text string, links []string, now time.Time) (caseId server.Id, returnErr error) {
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	returnErr = networkNamesTx(ctx, func(tx server.PgTx) error {
		claim := lockNetworkNameClaimInTx(ctx, tx, claimId)
		if claim == nil || !claim.open() || claim.HolderNetworkId == nil || *claim.HolderNetworkId != networkId || claim.Objected {
			return networkNameRefusal(NetworkNameErrorSettled)
		}
		addAdminEventInTxAt(ctx, tx, NewSessionAdminEvent(clientSession, AdminEventActionNetworkNameObject, AdminEventTargetNetwork, &networkId), now)
		var err error
		caseId, err = pauseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonObjected, now)
		if err != nil {
			return err
		}
		server.RaisePgResult(tx.Exec(ctx, `UPDATE network_name_claim SET objected = true WHERE claim_id = $1`, claim.ClaimId))
		return answerNetworkNameCaseInTx(ctx, tx, caseId, &networkNameCaseEntry{
			author: NetworkNameCaseAuthorHolder, authorId: &clientSession.ByJwt.UserId, kind: NetworkNameCaseEntryObjection,
			audience: NetworkNameCaseAudienceBoth, text: text, links: links,
		}, now)
	})
	return
}

// A waiting claim goes to a person. One that is with a person keeps its case and its reason.
func pauseNetworkNameClaimInTx(ctx context.Context, tx server.PgTx, claim *NetworkNameClaim, reason string, now time.Time) (server.Id, error) {
	if claim.State == NetworkNameClaimPerson {
		if claim.CaseId == nil {
			return server.Id{}, networkNameRefusal(NetworkNameErrorSettled)
		}
		return *claim.CaseId, nil
	}
	claim.State, claim.Reason, claim.MoveTime = NetworkNameClaimPerson, reason, nil
	nameCase := newNetworkNameXCase(claim, now)
	claim.CaseId = &nameCase.CaseId
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_name_claim SET state = $2, reason = $3, case_id = $4, move_time = NULL, remind_time = NULL
			WHERE claim_id = $1
		`,
		claim.ClaimId,
		claim.State,
		claim.Reason,
		nameCase.CaseId,
	))
	openNetworkNameXCaseInTx(ctx, tx, nameCase, now)
	return nameCase.CaseId, nil
}

// The network's switch that shows the handle beside its name (Q-NAME-12).
func SetNetworkNameShowsHandle(ctx context.Context, networkId server.Id, show bool) (found bool) {
	if !server.NetworkNamesLinked() {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		tag := server.RaisePgResult(tx.Exec(
			ctx,
			`UPDATE network_name_binding SET show_handle = $2 WHERE network_id = $1 AND kind = $3`,
			networkId,
			show,
			NetworkNameBindingX,
		))
		found = 0 < tag.RowsAffected()
	})
	return
}

// What X said about an account.
type NetworkNameXReading struct {
	// X answered
	Read bool
	// there is no such account, or it is suspended
	Gone   bool
	Handle string
}

// The open claims whose account is to be read at X now, soonest first.
func GetNetworkNameClaimsDue(ctx context.Context, now time.Time, limit int) (claims []*NetworkNameClaim) {
	if !server.NetworkNamesLinked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		claims = getNetworkNameClaimsInTx(ctx, conn, `WHERE end_time IS NULL AND next_check_time <= $1 ORDER BY next_check_time LIMIT $2`, now.UTC(), limit)
	})
	return
}

// The open claim on the network's name, nil for none.
func GetNetworkNameClaimAgainst(ctx context.Context, claimId server.Id, holderNetworkId server.Id) (claim *NetworkNameClaim) {
	if !server.NetworkNamesLinked() {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		claim = getNetworkNameClaimInTx(ctx, conn, `WHERE claim_id = $1 AND holder_network_id = $2 AND end_time IS NULL`, claimId, holderNetworkId)
	})
	return
}

// Whether the claim moves the name now if X still says the handle is the account's: its day came, its holder is gone, or
// a person decided for it.
func (self *NetworkNameClaim) dueInTx(ctx context.Context, query server.PgCanQuery, now time.Time) bool {
	switch self.State {
	case NetworkNameClaimWaiting:
		if self.MoveTime != nil && !now.Before(*self.MoveTime) {
			return true
		}
		holder := getNetworkIdOfNameInTx(ctx, query, self.NetworkName)
		return holder == nil || self.HolderNetworkId == nil || *holder != *self.HolderNetworkId
	case NetworkNameClaimPerson:
		return self.CaseId != nil && networkNameExistsInTx(
			ctx,
			query,
			`
				SELECT EXISTS (
					SELECT 1 FROM network_name_case
					WHERE case_id = $1 AND state = $2 AND moved_time IS NULL AND move_time <= $3
				)
			`,
			*self.CaseId,
			NetworkNameCaseDecided,
			now.UTC(),
		)
	}
	return false
}

// Takes what X said about the claim's account: the claim goes on, ends, or moves the name. A claim that isn't due any
// more, or whose name somebody just moved, is left for the next pass.
func CheckNetworkNameClaim(ctx context.Context, claimId server.Id, reading *NetworkNameXReading, now time.Time) error {
	settings := DefaultNetworkNamesSettings()
	claimantNetworkId := server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		if claim := getNetworkNameClaimInTx(ctx, conn, `WHERE claim_id = $1`, claimId); claim != nil {
			claimantNetworkId = claim.ClaimantNetworkId
		}
	})
	barred := networkNameClaimantBarred(ctx, claimantNetworkId, now)
	var done *networkNameMoveDone
	err := networkNamesTx(ctx, func(tx server.PgTx) error {
		done = nil
		claim := lockNetworkNameClaimInTx(ctx, tx, claimId)
		if claim == nil || !claim.open() {
			return nil
		}
		nextCheckTime := now.Add(settings.CheckInterval)
		if !reading.Read {
			unreadTime := now
			if claim.UnreadTime != nil {
				unreadTime = *claim.UnreadTime
			}
			if !now.Before(unreadTime.Add(settings.UnreadWindow)) {
				lapseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonXUnread, now)
				return nil
			}
			server.RaisePgResult(tx.Exec(
				ctx,
				`UPDATE network_name_claim SET unread_time = $2, next_check_time = $3 WHERE claim_id = $1`,
				claim.ClaimId,
				unreadTime.UTC(),
				now.Add(settings.UnreadRetry).UTC(),
			))
			return nil
		}
		if reading.Gone {
			lapseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonXGone, now)
			return nil
		}
		if name, _ := NetworkNameOfXHandle(reading.Handle); name != claim.NetworkName {
			lapseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonXRenamed, now)
			return nil
		}
		claim.XHandle = reading.Handle
		if claim.dueInTx(ctx, tx, now) {
			binding := getNetworkNameBindingInTx(ctx, tx, claim.NetworkName, now)
			switch {
			case barred:
				lapseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonStanding, now)
				return nil
			case claim.State == NetworkNameClaimWaiting && networkNameCaseOpenInTx(ctx, tx, claim.NetworkName, claim.CaseId, now):
				_, err := pauseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonOpenCase, now)
				return err
			case claim.State == NetworkNameClaimWaiting && binding != nil && (binding.NetworkId == nil || claim.HolderNetworkId == nil || *binding.NetworkId == *claim.HolderNetworkId):
				// it was tied to something since the claim began: that is a person's to weigh (S3, S5)
				reason := NetworkNameReasonDecided
				if binding.Kind == NetworkNameBindingX {
					reason = NetworkNameReasonOtherX
				}
				_, err := pauseNetworkNameClaimInTx(ctx, tx, claim, reason, now)
				return err
			}
			move := &networkNameMove{nextName: claim.NextName, cause: NetworkNameCauseXTime, binding: claim.binding()}
			reason := NetworkNameReasonTime
			if claim.State == NetworkNameClaimPerson {
				move.cause = NetworkNameCauseDecision
				move.binding = &NetworkNameBinding{Kind: NetworkNameBindingDecision, CaseId: claim.CaseId, XUserId: claim.XUserId, XHandle: claim.XHandle}
				reason = NetworkNameReasonDecided
			}
			var err error
			done, err = finishNetworkNameClaimInTx(ctx, tx, claim, move, reason, now)
			return err
		}
		if claim.MoveTime != nil && claim.MoveTime.Before(nextCheckTime) {
			nextCheckTime = *claim.MoveTime
		}
		remindTime := claim.RemindTime
		if claim.State == NetworkNameClaimWaiting && remindTime != nil {
			if !now.Before(*remindTime) {
				remindTime = nil
				oweNetworkNameNoticeInTx(ctx, tx, claim.HolderNetworkId, &NetworkNameNotice{
					Kind: NetworkNameNoticeRemind, Name: claim.NetworkName, NextName: claim.NextName, DateMs: claim.MoveTime.UnixMilli(),
				}, claim.ClaimId.String())
			} else if remindTime.Before(nextCheckTime) {
				nextCheckTime = *remindTime
			}
		}
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_name_claim
				SET x_handle = $2, check_time = $3, unread_time = NULL, next_check_time = $4, remind_time = $5
				WHERE claim_id = $1
			`,
			claim.ClaimId,
			claim.XHandle,
			now.UTC(),
			nextCheckTime.UTC(),
			remindTime,
		))
		return nil
	})
	if errors.Is(err, errNetworkNameMoved) {
		// the claimant's network is gone, or the name changed under the claim: a claim without either side is over
		return networkNamesTx(ctx, func(tx server.PgTx) error {
			claim := lockNetworkNameClaimInTx(ctx, tx, claimId)
			if claim != nil && claim.open() && getNetworkNameInTx(ctx, tx, claim.ClaimantNetworkId) == "" {
				lapseNetworkNameClaimInTx(ctx, tx, claim, NetworkNameReasonOther, now)
			}
			return nil
		})
	}
	if err != nil {
		return err
	}
	done.post(ctx)
	return nil
}

// The claim ends by itself, and the name stays where it is. Both sides are told.
func lapseNetworkNameClaimInTx(ctx context.Context, tx server.PgTx, claim *NetworkNameClaim, reason string, now time.Time) {
	endNetworkNameClaimInTx(ctx, tx, claim, NetworkNameClaimLapsed, reason, now)
	withdrawNetworkNameCaseOfClaimInTx(ctx, tx, claim, NetworkNameCaseAuthorTeam, now)
	oweNetworkNameNoticeInTx(ctx, tx, claim.HolderNetworkId, &NetworkNameNotice{Kind: NetworkNameNoticeClaimEnded, Name: claim.NetworkName}, claim.ClaimId.String())
	oweNetworkNameNoticeInTx(ctx, tx, &claim.ClaimantNetworkId, &NetworkNameNotice{
		Kind: NetworkNameNoticeLapsed, Name: claim.NetworkName, Reason: reason,
	}, claim.ClaimId.String())
}

// The claims of a network that is being deleted end with it, in the deletion's transaction, and each holder hears it.
func endNetworkNameClaimsOfNetworkInTx(ctx context.Context, tx server.PgTx, networkId server.Id, now time.Time) {
	if !server.NetworkNamesLinked() {
		return
	}
	for _, claim := range getNetworkNameClaimsInTx(ctx, tx, `WHERE claimant_network_id = $1 AND end_time IS NULL`, networkId) {
		endNetworkNameClaimInTx(ctx, tx, claim, NetworkNameClaimCancelled, NetworkNameReasonNone, now)
		withdrawNetworkNameCaseOfClaimInTx(ctx, tx, claim, NetworkNameCaseAuthorClaimant, now)
		oweNetworkNameNoticeInTx(ctx, tx, claim.HolderNetworkId, &NetworkNameNotice{Kind: NetworkNameNoticeClaimEnded, Name: claim.NetworkName}, claim.ClaimId.String())
	}
}
