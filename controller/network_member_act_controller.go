package controller

// The four acts of a team that a sign-in alone doesn't do (§7.10; owner decision 1590): ending a person's access for good
// or for now, giving it back, and removing clients that are not the caller's own. Each takes a statement that a device of
// the caller's signed about exactly that (model/network_member_act_model.go). The first three are in
// network_member_remove_controller.go and network_member_suspend_controller.go; the clients are here:
//
//	POST /network/remove-client {client_id, statement}
//	POST /network/remove-clients {client_ids, statement}
//
//	outside a team   as before: the network is one person's
//	client token     its own client and children, as before, with no statement
//	own clients      the caller's own devices, those that this session opened, and what this API key opened: with no
//	                 statement, so whoever lost a phone ends it at once from any sign-in
//	everything else  the right to the team's devices and the statement, which names every client of the call. An API key
//	                 or an OAuth client of the team sends one as a person's program does. A limited sign-in never does
//	Community        POST /network/remove-client {signed} is a statement itself (model/network_client_remove_signed.go)

import (
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

const networkClientsRemoveRefusedMessage = "Only the team's Owners and Admins, and those who may manage its devices, may remove other people's devices."

// The statement of clientSession's call about the person, checked before the call's transaction. A caller who is no member
// gets one that no transaction takes.
func checkNetworkMemberAct(clientSession *session.ClientSession, kind protocol.MemberActKind, memberId server.Id, statement []byte, now time.Time) *model.NetworkMemberAct {
	caller := model.GetNetworkMemberOfUser(clientSession.Ctx, clientSession.ByJwt.NetworkId, clientSession.ByJwt.UserId)
	if caller == nil {
		return &model.NetworkMemberAct{}
	}
	return model.CheckNetworkMemberAct(clientSession.Ctx, caller, &sidecar.MemberActSubject{Kind: kind, MemberId: sidecar.Id(memberId)}, statement, now)
}

// POST /network/remove-client (see the file header).
func RemoveNetworkClient(args *model.RemoveNetworkClientArgs, clientSession *session.ClientSession) (*model.RemoveNetworkClientResult, error) {
	if 0 < len(args.Signed) {
		return model.RemoveNetworkClient(args, clientSession)
	}
	return removeNetworkClientsByAct([]server.Id{args.ClientId}, args.Statement, clientSession, func() (*model.RemoveNetworkClientResult, error) {
		return model.RemoveNetworkClient(args, clientSession)
	}, func(refusal *model.RemoveNetworkClientError) *model.RemoveNetworkClientResult {
		return &model.RemoveNetworkClientResult{Error: refusal}
	})
}

// POST /network/remove-clients (see the file header).
func RemoveNetworkClients(args *model.RemoveNetworkClientsArgs, clientSession *session.ClientSession) (*model.RemoveNetworkClientsResult, error) {
	return removeNetworkClientsByAct(args.ClientIds, args.Statement, clientSession, func() (*model.RemoveNetworkClientsResult, error) {
		return model.RemoveNetworkClients(args, clientSession)
	}, func(refusal *model.RemoveNetworkClientError) *model.RemoveNetworkClientsResult {
		return &model.RemoveNetworkClientsResult{Error: refusal}
	})
}

// Runs remove, the removal of clientIds, once the caller may do it. The statement is taken before it in a transaction of
// its own, since a large removal runs in many; one that ended with no answer kept answers statement_used.
func removeNetworkClientsByAct[R any](
	clientIds []server.Id,
	statement []byte,
	clientSession *session.ClientSession,
	remove func() (*R, error),
	refuse func(refusal *model.RemoveNetworkClientError) *R,
) (*R, error) {
	ctx := clientSession.Ctx
	byJwt := clientSession.ByJwt
	if byJwt.ClientId != nil || len(clientIds) == 0 || model.MaxRemoveNetworkClientsCount < len(clientIds) || !model.NetworkIsTeam(ctx, byJwt.NetworkId) {
		return remove()
	}
	refused := fmt.Errorf("%d %s", http.StatusForbidden, networkClientsRemoveRefusedMessage)
	caller := model.GetNetworkMemberOfUser(ctx, byJwt.NetworkId, byJwt.UserId)
	if caller == nil || caller.Pending {
		return nil, refused
	}
	if !model.HasOtherNetworkClients(ctx, caller, clientSession, clientIds) {
		return remove()
	}
	switch {
	case clientSession.LimitedSignIn():
		return nil, session.SignInAgainRequired()
	case !caller.Access().Permits(model.RolePermissionDevices):
		return nil, refused
	}
	subject := &sidecar.MemberActSubject{Kind: protocol.MemberActKind_MEMBER_ACT_KIND_REMOVE_CLIENTS}
	for _, clientId := range clientIds {
		subject.ClientIds = append(subject.ClientIds, sidecar.Id(clientId))
	}
	now := server.NowUtc().Truncate(time.Microsecond)
	act := model.CheckNetworkMemberAct(ctx, caller, subject, statement, now)
	replayed := new(R)
	var taken bool
	var refusal *model.NetworkMemberActRefusal
	server.Tx(ctx, func(tx server.PgTx) {
		var err error
		current := model.GetNetworkMemberOfUserInTx(ctx, tx, byJwt.NetworkId, byJwt.UserId)
		if current == nil || current.Pending || !current.Access().Permits(model.RolePermissionDevices) {
			taken, refusal = false, &model.NetworkMemberActRefusal{Code: model.NetworkMemberActCodeRight, Message: networkClientsRemoveRefusedMessage}
			return
		}
		taken, refusal, err = act.ClaimInTx(ctx, tx, current, now, replayed)
		server.Raise(err)
	})
	switch {
	case refusal != nil:
		return refuse(&model.RemoveNetworkClientError{Code: refusal.Code, Message: refusal.Message}), nil
	case !taken:
		return replayed, nil
	}
	answer, err := remove()
	if err != nil {
		return nil, err
	}
	server.Tx(ctx, func(tx server.PgTx) {
		server.Raise(act.StoreAnswerInTx(ctx, tx, answer))
	})
	return answer, nil
}
