package model

// An Owner whom their own team's IdP keeps out: the team takes its IdP's
// sign-ins alone, or their access ended since they could not sign in through it,
// and the IdP no longer works. Signing in their own way does not let them in
// (session's RefuseOutsideTeamIdpInTx), and gives them this instead: a repair,
// with which they
//
//	read        the team's IdPs and whether it requires one
//	secret      give an IdP a new client secret
//	remove      remove an IdP
//	not require end the requirement, and with it their own ended access
//
// and nothing else. The repair is no session and no token of the server's: it is
// a random word that only POST /auth/team-repair reads, in its body, so no other
// route, transport or service can take it for a sign-in. It ends RepairTtl after
// the sign-in, does each of the three changes once, and answers nothing of the
// team's people: whom a removal leaves outside is for the full sign-in that
// works again after it.
//
// Removing an IdP and ending the requirement are for the last Owner who can: a
// company takes a person out by deactivating them at its provider, and an Owner
// taken out so must not come back by removing it. While another Owner of the team
// can sign in in full, a repair does neither (owner decision 1453), whatever it
// could do when it was given. Reading and a new secret stay open, since a secret
// lets in nobody whom the provider keeps out.
//
// Ending the requirement lets that Owner in again in their own way, as removing
// the IdP does and under the same condition: their own window, where it has
// ended, goes with it. Nobody else's does. The team's log has it as a member let
// in again, and the others are told so.
//
// Who gets one is a live Owner of the team: in its member rows, and in its
// verified log, where no open proposal is about to remove them, change their
// role or suspend them (sidecar's ConfigState.OwnerStands). An Admin, an Owner
// who was demoted and one whose removal waits for signatures get none. Both are
// read when the repair is given and again at each use, and a log that does not
// read gives nothing.
//
// Each repair is an admin event as it is given, and owes the team's Owners and
// Admins the network authority notice, as does each change made with it.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The admin event of a repair as it is given.
const AdminEventActionIdpRepair = "idp.repair_sign_in"

// What a repair does (NetworkTeamRepairArgs.Action).
const (
	NetworkTeamRepairRead       = "read"
	NetworkTeamRepairSecret     = "secret"
	NetworkTeamRepairRemove     = "remove"
	NetworkTeamRepairNotRequire = "not_require"
)

// Why a repair did nothing: an app words it itself, by the code.
const (
	// the repair ended, or its Owner is none any more: sign in again
	NetworkTeamRepairErrorExpired = "expired"
	// it did this once already: sign in again
	NetworkTeamRepairErrorUsed = "used"
	// another Owner can sign in and do this
	NetworkTeamRepairErrorOtherOwner = "other_owner"
	// what the message says
	NetworkTeamRepairErrorRefused = "refused"
)

const networkTeamRepairExpiredMessage = "This sign-in ended. Sign in again."

type NetworkTeamRepairSettings struct {
	// how long a repair lasts: 10 min
	RepairTtl time.Duration
	// the word's random bytes: 32
	TokenByteCount int
}

func DefaultNetworkTeamRepairSettings() *NetworkTeamRepairSettings {
	return &NetworkTeamRepairSettings{
		RepairTtl:      10 * time.Minute,
		TokenByteCount: 32,
	}
}

// What an Owner is given in place of the sign-in they were refused.
type NetworkTeamRepair struct {
	Token       string    `json:"token"`
	NetworkId   server.Id `json:"network_id"`
	NetworkName string    `json:"network_name"`
	ExpireTime  time.Time `json:"expire_time"`
}

// Never the word.
func (self *NetworkTeamRepair) String() string {
	return "NetworkTeamRepair{" + self.NetworkId.String() + "}"
}

// As String, for %#v.
func (self *NetworkTeamRepair) GoString() string {
	return self.String()
}

type NetworkTeamRepairArgs struct {
	Token string `json:"token"`
	// a NetworkTeamRepair* action
	Action string `json:"action"`
	// secret and remove: which IdP
	IdpId *server.Id `json:"idp_id,omitempty"`
	// secret alone
	ClientSecret string `json:"client_secret,omitempty"`
}

// Never the word or the secret.
func (self *NetworkTeamRepairArgs) String() string {
	return "NetworkTeamRepairArgs{" + self.Action + "}"
}

// As String, for %#v.
func (self *NetworkTeamRepairArgs) GoString() string {
	return self.String()
}

type NetworkTeamRepairError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type NetworkTeamRepairResult struct {
	Idp *NetworkTeamIdpState `json:"idp,omitempty"`
	// the actions this repair has done, which it does not do again
	Done []string `json:"done,omitempty"`
	// the actions it can still do now, of secret, remove and not_require
	Open  []string                `json:"open,omitempty"`
	Error *NetworkTeamRepairError `json:"error,omitempty"`
}

// A repair as Redis keeps it, under its word's hash.
type networkTeamRepairRecord struct {
	NetworkId  server.Id `json:"network_id"`
	UserId     server.Id `json:"user_id"`
	MemberId   server.Id `json:"member_id"`
	ExpireTime time.Time `json:"expire_time"`
}

func networkTeamRepairKey(token string) string {
	digest := sha256.Sum256([]byte(token))
	return "{teamrepair_" + hex.EncodeToString(digest[:]) + "}"
}

// A network's verified state at its log's tip, as repairs read it
// (*sidecar.ConfigState).
type networkTeamRepairLog interface {
	OwnerStands(memberId sidecar.Id, timeMs int64) bool
	Pin() *bridge.AuthPin
}

// How often a repair reads the log again that moved before its change.
const networkTeamRepairLogReads = 3

// What repairs depend on apart from the stores, so tests can replace it.
type networkTeamRepairs struct {
	settings *NetworkTeamRepairSettings
	now      func() time.Time
	// nil before the log begins
	tipLog func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error)
}

func newNetworkTeamRepairs() *networkTeamRepairs {
	return &networkTeamRepairs{
		settings: DefaultNetworkTeamRepairSettings(),
		now:      server.NowUtc,
		tipLog:   networkTeamRepairTipLog,
	}
}

// Whether the log, where it has begun, names the member as an Owner about whom
// nothing is open.
func (self *networkTeamRepairs) stands(log networkTeamRepairLog, memberId server.Id) bool {
	return log == nil || log.OwnerStands(sidecar.Id(memberId), self.now().UnixMilli())
}

// Whether the network's log went on since log was read.
func networkTeamRepairLogMovedInTx(ctx context.Context, tx server.PgTx, networkId server.Id, log networkTeamRepairLog) bool {
	if !server.SidecarMg2Linked() {
		return false
	}
	head, err := getNetworkAclHeadInTx(ctx, tx, networkId)
	server.Raise(err)
	return head != nil && (log == nil || log.Pin().GetVersion() < head.Version)
}

// The user's live Owner membership of a team that keeps them out now, or nil:
// the team requires its IdP, or the window of their last sign-in through it
// ended. The row and the team's stay to the end of tx.
func networkTeamRepairOwnerInTx(ctx context.Context, tx server.PgTx, networkId server.Id, userId server.Id, now time.Time) (memberId *server.Id) {
	result, err := tx.Query(
		ctx,
		`
			SELECT network_member.member_id
			FROM network_member
			INNER JOIN network_team ON network_team.network_id = network_member.network_id
			WHERE
				network_member.network_id = $1 AND
				network_member.user_id = $2 AND
				network_member.role = $3 AND
				NOT network_member.pending AND
				(network_team.sso_required OR network_member.reauth_deadline <= $4)
			FOR UPDATE OF network_team
			FOR SHARE OF network_member
		`,
		networkId,
		userId,
		string(NetworkMemberRoleOwner),
		now,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			memberId = &server.Id{}
			server.Raise(result.Scan(memberId))
		}
	})
	return
}

// The membership of the Owner who gets a repair of the team at now, by its row
// and by its log, or nil. An error is a log that does not read, which gives none.
func (self *networkTeamRepairs) owner(ctx context.Context, networkId server.Id, userId server.Id, now time.Time) (memberId *server.Id, returnErr error) {
	if !server.SidecarMg6Linked() || !server.SidecarMg1Linked() {
		return nil, nil
	}
	server.Tx(ctx, func(tx server.PgTx) {
		memberId = networkTeamRepairOwnerInTx(ctx, tx, networkId, userId, now)
	}, server.TxReadCommitted)
	if memberId == nil {
		return nil, nil
	}
	// the log is read with no connection held
	if log, err := self.tipLog(ctx, networkId); err != nil || !self.stands(log, *memberId) {
		return nil, err
	}
	return memberId, nil
}

// Gives the user a repair of the team, nil for anybody who gets none. The caller
// has just seen the user sign in their own way.
func (self *networkTeamRepairs) give(ctx context.Context, networkId server.Id, userId server.Id) (*NetworkTeamRepair, error) {
	now := self.now().UTC()
	memberId, err := self.owner(ctx, networkId, userId, now)
	if err != nil || memberId == nil {
		return nil, err
	}
	b := make([]byte, self.settings.TokenByteCount)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	repair := &NetworkTeamRepair{
		Token:      base64.RawURLEncoding.EncodeToString(b),
		NetworkId:  networkId,
		ExpireTime: now.Add(self.settings.RepairTtl),
	}
	recordJson, err := json.Marshal(&networkTeamRepairRecord{
		NetworkId: networkId, UserId: userId, MemberId: *memberId, ExpireTime: repair.ExpireTime,
	})
	if err != nil {
		return nil, err
	}
	given := false
	server.Tx(ctx, func(tx server.PgTx) {
		given = false
		if held := networkTeamRepairOwnerInTx(ctx, tx, networkId, userId, now); held == nil || *held != *memberId {
			return
		}
		event := &AdminEvent{
			NetworkId:  networkId,
			ActorKind:  AdminEventActorUser,
			ActorId:    &userId,
			Action:     AdminEventActionIdpRepair,
			TargetKind: AdminEventTargetMember,
			TargetId:   memberId,
			Result:     AdminEventResultOk,
		}
		if requestId, ok := session.RequestIdFromContext(ctx); ok {
			event.RequestId = &requestId
		}
		AddAdminEventInTx(ctx, tx, event)
		oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
			ChangeTime: now,
			Action:     SecurityNetworkAuthorityIdpRepair,
			Via:        securityNoticeVia(ctx),
		})
		given = true
	}, server.TxReadCommitted)
	if !given {
		return nil, nil
	}
	// after the event, so no repair stands that the log does not hold
	stored := false
	err = networkSsoFlowRedis(ctx, func(r server.RedisClient) error {
		var err error
		stored, err = r.SetNX(ctx, networkTeamRepairKey(repair.Token), recordJson, self.settings.RepairTtl).Result()
		return err
	})
	if err != nil || !stored {
		return nil, errors.New("a team's repair was not kept")
	}
	repair.NetworkName = GetNetworkNameOf(ctx, networkId)
	return repair, nil
}

func (self *networkTeamRepairs) record(ctx context.Context, token string) (*networkTeamRepairRecord, error) {
	if b, err := base64.RawURLEncoding.DecodeString(token); err != nil || len(b) != self.settings.TokenByteCount {
		return nil, nil
	}
	var recordJson []byte
	err := networkSsoFlowRedis(ctx, func(r server.RedisClient) error {
		var err error
		recordJson, err = r.Get(ctx, networkTeamRepairKey(token)).Bytes()
		if errors.Is(err, server.RedisNil) {
			recordJson = nil
			return nil
		}
		return err
	})
	if err != nil || recordJson == nil {
		return nil, err
	}
	record := &networkTeamRepairRecord{}
	if err := json.Unmarshal(recordJson, record); err != nil {
		return nil, errors.New("a team's repair that does not parse")
	}
	if !self.now().Before(record.ExpireTime) {
		return nil, nil
	}
	return record, nil
}

// The one use of an action by a repair, as admin_token_use keeps an admin
// token's.
func networkTeamRepairUse(token string, action string, memberId server.Id) *session.AdminCommandUse {
	digest := sha256.Sum256([]byte("team-repair/" + action + "/" + token))
	return &session.AdminCommandUse{Jti: hex.EncodeToString(digest[:]), MemberId: memberId, Cmd: "team-repair/" + action}
}

// The actions of the repair that are done.
func networkTeamRepairDoneInTx(ctx context.Context, tx server.PgTx, token string, memberId server.Id) (done []string) {
	for _, action := range []string{NetworkTeamRepairSecret, NetworkTeamRepairRemove, NetworkTeamRepairNotRequire} {
		var used bool
		server.Raise(tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM admin_token_use WHERE jti = $1)`, networkTeamRepairUse(token, action, memberId).Jti).Scan(&used))
		if used {
			done = append(done, action)
		}
	}
	return
}

// POST /auth/team-repair (the file header). It reads no credential but the
// repair in its body.
func RepairNetworkTeam(args *NetworkTeamRepairArgs, clientSession *session.ClientSession) (*NetworkTeamRepairResult, error) {
	return newNetworkTeamRepairs().repair(args, clientSession.Ctx)
}

func (self *networkTeamRepairs) repair(args *NetworkTeamRepairArgs, ctx context.Context) (*NetworkTeamRepairResult, error) {
	if !server.SidecarMg6Linked() || !server.SidecarMg1Linked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	refuse := func(code string, message string) *NetworkTeamRepairResult {
		return &NetworkTeamRepairResult{Error: &NetworkTeamRepairError{Code: code, Message: message}}
	}
	expired := refuse(NetworkTeamRepairErrorExpired, networkTeamRepairExpiredMessage)
	switch args.Action {
	case NetworkTeamRepairRead, NetworkTeamRepairNotRequire:
	case NetworkTeamRepairSecret, NetworkTeamRepairRemove:
		if args.IdpId == nil {
			return nil, fmt.Errorf("%d The repair names no IdP.", http.StatusBadRequest)
		}
	default:
		return nil, fmt.Errorf("%d The repair has no such action.", http.StatusBadRequest)
	}
	record, err := self.record(ctx, args.Token)
	if err != nil {
		return nil, err
	}
	if record == nil {
		return expired, nil
	}
	var sealed []byte
	if args.Action == NetworkTeamRepairSecret {
		var refusal string
		sealed, refusal, err = sealNetworkIdpNewSecret(ctx, record.NetworkId, *args.IdpId, args.ClientSecret)
		if err != nil {
			return nil, err
		}
		if refusal != "" {
			return refuse(NetworkTeamRepairErrorRefused, refusal), nil
		}
	}

	change := &networkIdpChange{
		ctx:       ctx,
		networkId: record.NetworkId,
		userId:    record.UserId,
		now:       self.now().UTC(),
		repair:    true,
		event: func(action string, targetKind string, targetId *server.Id) *AdminEvent {
			event := &AdminEvent{
				NetworkId:  record.NetworkId,
				ActorKind:  AdminEventActorUser,
				ActorId:    &record.UserId,
				Action:     action,
				TargetKind: targetKind,
				TargetId:   targetId,
				Result:     AdminEventResultOk,
			}
			if requestId, ok := session.RequestIdFromContext(ctx); ok {
				event.RequestId = &requestId
			}
			return event
		},
	}
	for range networkTeamRepairLogReads {
		// read with no connection held
		log, err := self.tipLog(ctx, record.NetworkId)
		if err != nil {
			glog.Infof("[idp]%s: the log's tip did not read for a repair: %s\n", record.NetworkId, err)
			break
		}
		if !self.stands(log, record.MemberId) {
			return expired, nil
		}
		if result := self.change(args, record, change, log, sealed, refuse); result != nil {
			return result, nil
		}
	}
	return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, "The authorization log is unavailable.")
}

// One action of a repair in one transaction, or nil where the log went on since
// it was read, which changes nothing.
func (self *networkTeamRepairs) change(
	args *NetworkTeamRepairArgs,
	record *networkTeamRepairRecord,
	change *networkIdpChange,
	log networkTeamRepairLog,
	sealed []byte,
	refuse func(code string, message string) *NetworkTeamRepairResult,
) (result *NetworkTeamRepairResult) {
	ctx := change.ctx
	expired := refuse(NetworkTeamRepairErrorExpired, networkTeamRepairExpiredMessage)
	stands := func(memberId server.Id) bool { return self.stands(log, memberId) }
	server.Tx(ctx, func(tx server.PgTx) {
		result = nil
		// the change this repair made may be what let its Owner in again: they
		// still read what became of it
		member := GetNetworkMemberOfUserInTx(ctx, tx, record.NetworkId, record.UserId)
		if member == nil || member.MemberId != record.MemberId || member.Pending || member.Role != NetworkMemberRoleOwner {
			result = expired
			return
		}
		team, ssoRequired := change.lockTeamInTx(tx)
		if !team {
			result = expired
			return
		}
		if networkTeamRepairLogMovedInTx(ctx, tx, record.NetworkId, log) {
			return
		}
		if args.IdpId != nil && !HoldNetworkIdpInTx(ctx, tx, record.NetworkId, *args.IdpId) {
			// spends nothing
			result = refuse(NetworkTeamRepairErrorRefused, networkIdpGoneMessage)
			return
		}
		if args.Action != NetworkTeamRepairRead && (args.Action != NetworkTeamRepairNotRequire || ssoRequired) {
			if args.Action != NetworkTeamRepairSecret && change.otherOwnerInTx(tx, ssoRequired, stands) {
				// spends nothing
				result = refuse(NetworkTeamRepairErrorOtherOwner, "Another Owner of the Team can sign in and do this now.")
				return
			}
			_, first, err := ClaimAdminTokenUseInTx(ctx, tx, networkTeamRepairUse(args.Token, args.Action, record.MemberId), change.now)
			if errors.Is(err, ErrAdminTokenUseNoResult) {
				first, err = false, nil
			}
			server.Raise(err)
			if !first {
				result = refuse(NetworkTeamRepairErrorUsed, "This sign-in did that already. Sign in again to do it once more.")
				return
			}
			refusal := ""
			switch args.Action {
			case NetworkTeamRepairSecret:
				refusal = change.secretInTx(tx, *args.IdpId, sealed)
			case NetworkTeamRepairRemove:
				// whom it leaves in and out is not the repair's to answer
				refusal = change.removeInTx(tx, &NetworkIdpRemoveArgs{IdpId: *args.IdpId}, ssoRequired, &NetworkIdpRemoveAnswer{})
			case NetworkTeamRepairNotRequire:
				change.setSsoRequiredInTx(tx, false)
				change.readmitOwnerInTx(tx, record.MemberId)
			}
			if refusal != "" {
				result = refuse(NetworkTeamRepairErrorRefused, refusal)
				return
			}
		}
		_, ssoRequired = change.lockTeamInTx(tx)
		result = &NetworkTeamRepairResult{
			Idp:  networkTeamIdpStateInTx(ctx, tx, record.NetworkId, ssoRequired, DefaultNetworkTeamSettingsReadSettings().IdpReadLimit),
			Done: networkTeamRepairDoneInTx(ctx, tx, args.Token, record.MemberId),
		}
		result.Open = networkTeamRepairOpen(result.Idp, result.Done, change.otherOwnerInTx(tx, ssoRequired, stands))
	}, server.TxReadCommitted)
	return
}

// The actions a repair can still do for a team as idp shows it.
func networkTeamRepairOpen(idp *NetworkTeamIdpState, done []string, otherOwner bool) (open []string) {
	takesSecret := slices.ContainsFunc(idp.Providers, func(provider *NetworkTeamIdpProvider) bool {
		return provider.ClientAuth == NetworkIdpClientAuthClientSecret
	})
	for _, action := range []struct {
		name string
		can  bool
	}{
		{NetworkTeamRepairSecret, takesSecret},
		{NetworkTeamRepairRemove, 0 < len(idp.Providers) && !otherOwner},
		{NetworkTeamRepairNotRequire, idp.SsoRequired && !otherOwner},
	} {
		if action.can && !slices.Contains(done, action.name) {
			open = append(open, action.name)
		}
	}
	return
}

// A sign-in that the team's IdP keeps out, with the repair its Owner gets.
type TeamRepairOfferedError struct {
	refusal error
	Repair  *NetworkTeamRepair
}

func (self *TeamRepairOfferedError) Error() string { return self.refusal.Error() }
func (self *TeamRepairOfferedError) Unwrap() error { return self.refusal }

// 403 team_sso_required with the repair beside it: an app that does not know it
// reads the refusal it always got.
func (self *TeamRepairOfferedError) HttpErrorResultBody() any {
	return map[string]any{
		"error":  teamSsoRequiredMessage,
		"code":   session.TeamSsoRequiredCode,
		"repair": self.Repair,
	}
}

func init() {
	// a sign-in with the person's password, code, provider, wallet or seed
	// phrase, refused at the team that their own network became
	session.SetTeamSignInRefusal(func(ctx context.Context, credential *session.ByJwt, refusal error) error {
		repair, err := newNetworkTeamRepairs().give(ctx, credential.NetworkId, credential.UserId)
		if err != nil {
			glog.Infof("[idp]%s: no repair was given: %s\n", credential.NetworkId, err)
		}
		if repair == nil {
			return refusal
		}
		return &TeamRepairOfferedError{refusal: session.TeamSsoRequired(), Repair: repair}
	})
}

// Runs signIn, the transaction of a sign-in of the person's own, which raises a
// refusal. A team's refusal goes to offer, whose answer is returned; one it
// answers nil for, and any other, is raised on.
func withTeamSignInRefusal(signIn func(), offer func(refusal error) error) (offered error) {
	defer func() {
		recovered := recover()
		if recovered == nil {
			return
		}
		if refusal, ok := recovered.(error); ok && session.IsTeamSignInRefusal(refusal) {
			offered = offer(refusal)
		}
		if offered == nil {
			panic(recovered)
		}
	}()
	signIn()
	return
}

// The refusal of a sign-in by a code that an address got, with the repair its
// Owner gets, or nil for anybody who gets none. The refused sign-in left the code
// unused, and a repair spends it, so that a code gives one. Where none can be
// given now, the code stays.
func offerTeamRepairForCode(ctx context.Context, credential *session.ByJwt, userAuthVerifyId server.Id, refusal error) error {
	repairs := newNetworkTeamRepairs()
	memberId, err := repairs.owner(ctx, credential.NetworkId, credential.UserId, repairs.now().UTC())
	if err != nil {
		glog.Infof("[idp]%s: no repair was given: %s\n", credential.NetworkId, err)
	}
	if memberId == nil {
		return nil
	}
	spent := false
	server.Tx(ctx, func(tx server.PgTx) {
		if spent = verifyCodeUnusedInTx(ctx, tx, userAuthVerifyId); spent {
			useVerifyCodeInTx(ctx, tx, userAuthVerifyId)
		}
	}, server.TxReadCommitted)
	if !spent {
		return nil
	}
	var offered *TeamRepairOfferedError
	if errors.As(session.CompleteTeamSignInRefusal(ctx, credential, refusal), &offered) {
		return offered
	}
	return nil
}

// A repair for the caller of POST /auth/network-switch, who asked for one: their
// own full sign-in in another network of theirs. Nil for anybody who gets none.
func OfferNetworkTeamRepair(clientSession *session.ClientSession, networkId server.Id) (*NetworkTeamRepair, error) {
	if clientSession.LimitedSignIn() {
		return nil, session.SignInAgainRequired()
	}
	return newNetworkTeamRepairs().give(clientSession.Ctx, networkId, clientSession.ByJwt.UserId)
}

// Whether the user is an Owner of the team whom it keeps out now, so that an app
// offers them the repair. Giving it still asks the team's log.
func NetworkTeamRepairOpen(ctx context.Context, networkId server.Id, userId server.Id) (open bool) {
	if !server.SidecarMg6Linked() || !server.SidecarMg1Linked() {
		return false
	}
	server.Tx(ctx, func(tx server.PgTx) {
		open = networkTeamRepairOwnerInTx(ctx, tx, networkId, userId, server.NowUtc()) != nil
	}, server.TxReadCommitted)
	return
}

// The log's tip that repairs read. A test replaces it.
var networkTeamRepairTipLog = func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error) {
	state, err := configTipState(ctx, networkId)
	if err != nil || state == nil {
		return nil, err
	}
	return state, nil
}

// Replaces the log's tip for a test, returning a restore function.
func testing_SetNetworkTeamRepairTipLog(tipLog func(ctx context.Context, networkId server.Id) (networkTeamRepairLog, error)) func() {
	previous := networkTeamRepairTipLog
	networkTeamRepairTipLog = tipLog
	return func() {
		networkTeamRepairTipLog = previous
	}
}
