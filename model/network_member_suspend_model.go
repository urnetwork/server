package model

// Ending a member's access without ending the membership (owner decision 1446;
// DESIGN §7.10's Suspended members). api may refuse to end the membership of an
// Owner or Admin whose signature a change of the team's admins still needs
// (network_member_own_leave_model.go), and a refusal never keeps the access of
// somebody who was let go. So the access ends at once and the membership stays,
// and the team can bring the person back, whose signature it may still need.
//
//	who       suspend_time is a person's doing, POST /network/member-suspend;
//	          removal_wait_time the identity provider's, whose end of the
//	          membership waits (scim). Either suspends, and each is taken back
//	          by who set it: a person who brings somebody back takes back both,
//	          since the team decides over its members, while the provider that
//	          says active again leaves alone what a person did
//	access    pending is set, which every credential check asks (session,
//	          apikey, connect): the member's sign-ins, devices, API keys and
//	          auth keys reach nothing from the commit on, and work again once
//	          they are brought back. The member's rev/ object voids the service
//	          tokens they hold, and their devices' open contracts are closed
//	ended     what a renewal or a site asks no membership for ends for good, as
//	          a removal ends it: the applications they approved and the charges
//	          they let the team pay for. They approve them again
//	kept      the row, the role, the seat, the devices, the keys and what the
//	          team's own state says of the member. Members still encrypt to
//	          their devices, which reach nothing at our servers, as after a
//	          removal nobody signed yet
//	signs     nothing that counts at api (checkConfigSuspendedSignatures)
//	last      the team's last live Owner is suspended by the provider alone, and
//	          an Admin may bring an Owner back while no live Owner is left
//	          (network_member_suspend_controller.go)
//	goes on   EndWaitingNetworkMemberRemovals ends a membership whose end waited
//	          once the team is not stranded by it any more
//
// Who is suspended was admitted before: a member who is pending for another
// reason, an admission or a seat, reaches nothing already and signs nothing, so
// their membership ends as any other's. So bringing back clears pending.
//
// Nothing here reads or writes the two columns unless the binary links their
// group (server.SidecarMemberSuspensionLinked).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/task"
)

// The admin event words of a suspension and of its end.
const (
	AdminEventActionMemberSuspend = "member.suspend"
	AdminEventActionMemberRestore = "member.restore"
)

// Refused: a member who is not admitted yet reaches nothing that could end.
var ErrNetworkMemberNotAdmitted = errors.New("The person is not admitted to the team yet.")

// How a member stands suspended.
type NetworkMemberSuspension struct {
	// a person ended their access
	Suspended bool
	// the identity provider ended the membership, and its end waits
	RemovalWaits bool
}

func (self NetworkMemberSuspension) Any() bool {
	return self.Suspended || self.RemovalWaits
}

// SQL of whether a network_member row is suspended.
func networkMemberSuspendedSql() string {
	if !server.SidecarMemberSuspensionLinked() {
		return "false"
	}
	return "(network_member.suspend_time IS NOT NULL OR network_member.removal_wait_time IS NOT NULL)"
}

// The team's suspended members by member_id, on query.
func networkMemberSuspensionsWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id) map[server.Id]NetworkMemberSuspension {
	suspensions := map[server.Id]NetworkMemberSuspension{}
	if !server.SidecarMemberSuspensionLinked() {
		return suspensions
	}
	result, err := query.Query(
		ctx,
		`
			SELECT member_id, suspend_time IS NOT NULL, removal_wait_time IS NOT NULL
			FROM network_member
			WHERE network_id = $1 AND `+networkMemberSuspendedSql(),
		networkId,
	)
	server.WithPgResult(result, err, func() {
		for result.Next() {
			var memberId server.Id
			suspension := NetworkMemberSuspension{}
			server.Raise(result.Scan(&memberId, &suspension.Suspended, &suspension.RemovalWaits))
			suspensions[memberId] = suspension
		}
	})
	return suspensions
}

// The team's suspended members by member_id, in tx.
func GetNetworkMemberSuspensionsInTx(ctx context.Context, tx server.PgTx, networkId server.Id) map[server.Id]NetworkMemberSuspension {
	return networkMemberSuspensionsWithQuery(ctx, tx, networkId)
}

// One suspension.
type NetworkMemberSuspend struct {
	NetworkId server.Id
	MemberId  server.Id
	Time      time.Time
	// the identity provider ended the membership and its end waits; else a
	// person ended the access
	RemovalWaits bool
	// the act's own admin event of the network, recorded last
	Event *AdminEvent
}

// Ends the member's access in the caller's transaction (the file header) and
// answers the member as they were. ErrNetworkMemberNotFound for no such
// membership, ErrNetworkMemberNotAdmitted for one that reaches nothing for
// another reason. Of somebody suspended already only what is new is written.
func SuspendNetworkMemberInTx(ctx context.Context, tx server.PgTx, suspend *NetworkMemberSuspend) (*NetworkMember, error) {
	if !server.SidecarMemberSuspensionLinked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if suspend.Time.IsZero() || suspend.Event == nil || suspend.Event.NetworkId != suspend.NetworkId {
		return nil, errors.New("a suspension with no time or no admin event of its network")
	}
	member, suspension := lockNetworkMemberSuspensionInTx(ctx, tx, suspend.NetworkId, suspend.MemberId)
	switch {
	case member == nil:
		return nil, ErrNetworkMemberNotFound
	case member.Pending && !suspension.Any():
		return nil, ErrNetworkMemberNotAdmitted
	case suspend.RemovalWaits && suspension.RemovalWaits, !suspend.RemovalWaits && suspension.Suspended:
		return member, nil
	}
	at := suspend.Time.UTC()
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_member
			SET
				pending = true,
				suspend_time = CASE WHEN $4 THEN suspend_time ELSE $3 END,
				removal_wait_time = CASE WHEN $4 THEN $3 ELSE removal_wait_time END
			WHERE network_id = $1 AND member_id = $2
		`,
		suspend.NetworkId,
		suspend.MemberId,
		at,
		suspend.RemovalWaits,
	))
	if !suspension.Any() {
		endNetworkMemberApplicationsInTx(ctx, tx, suspend.NetworkId, member.UserId, at)
		endNetworkMemberChargeGrantsInTx(ctx, tx, suspend.NetworkId, member.UserId, member.MemberId)
		// not the removal's effects, which end for good what the person comes
		// back to
		WriteRevocation(ctx, tx, &SidecarRevocation{
			NetworkId: suspend.NetworkId,
			Kind:      sidecar.RevocationKindMember,
			SubjectId: suspend.MemberId,
			NotBefore: SidecarRevocationNotBefore(at, DefaultSidecarRevSettings()),
			Reason:    sidecar.RevocationReasonSuspended,
		})
		scheduleCloseSuspendedMemberContractsInTx(ctx, tx, suspend.NetworkId, suspend.MemberId)
		// whose own network became this team has another to sign in to, as after
		// a removal (network_member_leave_model.go)
		keepNetworkOfLeftUserInTx(ctx, tx, member.UserId, at)
	}
	AddAdminEventInTx(ctx, tx, suspend.Event)
	return member, nil
}

// Brings a suspended member back in the caller's transaction, and says whether
// it did anything: the provider takes back only the end that waits, so somebody
// whom a person suspended too stays suspended.
func RestoreNetworkMemberInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, byProvider bool, event *AdminEvent) (bool, error) {
	if !server.SidecarMemberSuspensionLinked() {
		return false, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if event == nil || event.NetworkId != networkId {
		return false, errors.New("an end of a suspension with no admin event of its network")
	}
	member, suspension := lockNetworkMemberSuspensionInTx(ctx, tx, networkId, memberId)
	if member == nil {
		return false, ErrNetworkMemberNotFound
	}
	if !suspension.Any() || byProvider && !suspension.RemovalWaits {
		return false, nil
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_member
			SET
				pending = $3 AND suspend_time IS NOT NULL,
				suspend_time = CASE WHEN $3 THEN suspend_time ELSE NULL END,
				removal_wait_time = NULL
			WHERE network_id = $1 AND member_id = $2
		`,
		networkId,
		memberId,
		byProvider,
	))
	AddAdminEventInTx(ctx, tx, event)
	return true, nil
}

// Owes the network authority notice for a suspension, or its end, of a member
// who may manage the network, and nothing for any other. code is why the
// removal waits, "" where a person ended or gave back the access.
func OweNetworkMemberSuspensionNoticeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, access NetworkMemberAccess, suspended bool, code string, at time.Time) {
	if !access.Protected() {
		return
	}
	action := SecurityNetworkAuthorityMemberSuspended
	switch {
	case !suspended:
		action = SecurityNetworkAuthorityMemberRestored
	case code == NetworkMemberEndLastOwner:
		action = SecurityNetworkAuthorityOwnerRemovalWaits
	case code != "":
		action = SecurityNetworkAuthorityRemovalWaits
	}
	oweSecurityNetworkAuthorityNoticeInTx(ctx, tx, networkId, &SecurityNetworkAuthorityChange{
		ChangeTime: at,
		Action:     action,
		Via:        securityNoticeVia(ctx),
	})
}

func lockNetworkMemberSuspensionInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id) (member *NetworkMember, suspension NetworkMemberSuspension) {
	result, err := tx.Query(
		ctx,
		`SELECT `+networkMemberColumns+` FROM network_member WHERE member_id = $1 AND network_id = $2 FOR UPDATE`,
		memberId,
		networkId,
	)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			member = scanNetworkMember(result)
		}
	})
	if member != nil && member.Pending {
		suspension = GetNetworkMemberSuspensionsInTx(ctx, tx, networkId)[memberId]
	}
	return
}

// An end of a membership by the team's identity provider, in the caller's
// transaction: the denial, its MemberRevoke queued for an admin's device
// (network_scim_model.go), and the notice an admin's end owes. The invitations
// the person could still accept end with it, each with an event by event's
// actor. deleted is that the provider deleted the person, and did not only
// switch them off.
func RemoveProvidedNetworkMemberInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, event *AdminEvent, deleted bool, now time.Time) (*NetworkScimChange, error) {
	denied, err := DenyNetworkMemberInTx(ctx, tx, &NetworkMemberDenial{
		NetworkId: networkId,
		MemberId:  memberId,
		Time:      now,
		Event:     event,
	})
	if err != nil {
		return nil, err
	}
	change, err := AddNetworkScimChangeInTx(ctx, tx, networkId, &memberId, NetworkScimChangeKindMemberRevoke, &NetworkScimMemberRevokeDetail{
		Email:   denied.Member.Email,
		Role:    denied.Member.Role,
		Rights:  denied.Member.Access().RightNames(),
		Deleted: deleted,
	}, now)
	if err != nil {
		return nil, err
	}
	for _, invite := range denied.EndedInvites {
		withdrawn := *event
		withdrawn.Action, withdrawn.TargetKind, withdrawn.TargetId = AdminEventActionScimUserWithdraw, AdminEventTargetMemberInvite, &invite.InviteId
		AddAdminEventInTx(ctx, tx, &withdrawn)
	}
	OweNetworkMemberDeniedNoticeInTx(ctx, tx, networkId, denied.Member.Access(), now)
	return change, nil
}

// Tunables of the ends that wait.
type WaitingNetworkMemberRemovalSettings struct {
	// Between two passes. Five minutes: the access ended when the end began to
	// wait, so nobody waits for the rest.
	RunInterval time.Duration
	// The teams one read of a pass takes.
	NetworkPageCount int
	// One pass's bound.
	MaxTime time.Duration
}

// The defaults, a fresh value each call.
func DefaultWaitingNetworkMemberRemovalSettings() *WaitingNetworkMemberRemovalSettings {
	return &WaitingNetworkMemberRemovalSettings{
		RunInterval:      5 * time.Minute,
		NetworkPageCount: 500,
		MaxTime:          10 * time.Minute,
	}
}

// Ends each membership of the team whose end waited and strands the team no
// longer, in member_id order, each in a transaction of its own and by the
// signatures the log asks as that member's turn comes. Answers whom it ended.
func EndWaitingNetworkMemberRemovals(
	ctx context.Context,
	networkId server.Id,
	readSignatures func(ctx context.Context, networkId server.Id) (*NetworkAdminSignatures, error),
	now time.Time,
) (endedMemberIds []server.Id, returnErr error) {
	if !server.SidecarMemberSuspensionLinked() {
		return nil, nil
	}
	waitingMemberIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		waitingMemberIds = waitingMemberIds[:0]
		for memberId, suspension := range networkMemberSuspensionsWithQuery(ctx, conn, networkId) {
			if suspension.RemovalWaits {
				waitingMemberIds = append(waitingMemberIds, memberId)
			}
		}
	})
	slices.SortFunc(waitingMemberIds, func(a server.Id, b server.Id) int { return a.Cmp(b) })
	for _, memberId := range waitingMemberIds {
		signatures, err := readSignatures(ctx, networkId)
		if err != nil {
			return endedMemberIds, err
		}
		ended := false
		var endErr error
		server.Tx(ctx, func(tx server.PgTx) {
			ended, endErr = false, nil
			member := GetNetworkMemberInTx(ctx, tx, memberId)
			if member == nil || !GetNetworkMemberSuspensionsInTx(ctx, tx, networkId)[memberId].RemovalWaits {
				return
			}
			if NetworkAdminsLeftInTx(ctx, tx, member, signatures).Waits(member, signatures) != "" {
				return
			}
			_, endErr = RemoveProvidedNetworkMemberInTx(ctx, tx, networkId, memberId, &AdminEvent{
				NetworkId:  networkId,
				ActorKind:  AdminEventActorScim,
				Action:     AdminEventActionScimDeactivate,
				TargetKind: AdminEventTargetMember,
				TargetId:   &memberId,
				Result:     AdminEventResultOk,
			}, false, now)
			if errors.Is(endErr, ErrNetworkMemberNotFound) {
				endErr = nil
				return
			}
			server.Raise(endErr)
			ended = true
		})
		if endErr != nil {
			return endedMemberIds, endErr
		}
		if ended {
			endedMemberIds = append(endedMemberIds, memberId)
			glog.Infof("[team]%s an end that waited went on\n", networkId)
		}
	}
	return endedMemberIds, nil
}

// The teams where an end waits, after after, in network_id order.
func ListNetworksWithWaitingMemberRemovals(ctx context.Context, after *server.Id, limit int) (networkIds []server.Id) {
	if !server.SidecarMemberSuspensionLinked() || limit <= 0 {
		return nil
	}
	server.Db(ctx, func(conn server.PgConn) {
		networkIds = networkIds[:0]
		result, err := conn.Query(
			ctx,
			`
				SELECT DISTINCT network_id
				FROM network_member
				WHERE removal_wait_time IS NOT NULL AND ($1::uuid IS NULL OR $1 < network_id)
				ORDER BY network_id
				LIMIT $2
			`,
			after,
			limit,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var networkId server.Id
				server.Raise(result.Scan(&networkId))
				networkIds = append(networkIds, networkId)
			}
		})
	})
	return
}

// The suspended member whose signature refused a statement or an activation.
var errConfigSuspendedSignature = fmt.Errorf("%w: the signature of a suspended member", sidecar.ErrConfigAuthority)

// Refuses at api what rests on the signature of a member whom the team has
// suspended (the file header's signs): a statement one of their devices or their
// recovery code signs, and the cosign or the activation that would complete what
// they signed before. The log's own rules, which every reader applies, know no
// such member, so nothing another reader takes is changed by it, and a proposal
// refused here is open again once its signer is back.
func checkConfigSuspendedSignatures(ctx context.Context, networkId server.Id, memberIds []sidecar.Id) error {
	if len(memberIds) == 0 || !server.SidecarMemberSuspensionLinked() {
		return nil
	}
	suspended := false
	server.Db(ctx, func(conn server.PgConn) {
		suspended = false
		suspensions := networkMemberSuspensionsWithQuery(ctx, conn, networkId)
		for _, memberId := range memberIds {
			suspended = suspended || suspensions[server.Id(memberId)].Any()
		}
	})
	if suspended {
		return errConfigSuspendedSignature
	}
	return nil
}

type CloseSuspendedMemberContractsArgs struct {
	NetworkId server.Id `json:"network_id"`
	MemberId  server.Id `json:"member_id"`
}

type CloseSuspendedMemberContractsResult struct {
	ContractCount int `json:"contract_count"`
}

func scheduleCloseSuspendedMemberContractsInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id) {
	owner := session.NewLocalClientSession(ctx, "", nil)
	defer owner.Cancel()
	task.ScheduleTaskInTx(
		tx,
		CloseSuspendedMemberContracts,
		&CloseSuspendedMemberContractsArgs{NetworkId: networkId, MemberId: memberId},
		owner,
		task.Priority(task.TaskPriorityFastest),
		task.MaxTime(10*time.Minute),
	)
}

// Closes the open contracts of the member's untagged devices, as the network's
// own suspension of a device does (network_acl_close_model.go), so what they
// reach directly ends too. Nothing for a member who was brought back since: new
// contracts are theirs again. A retry closes nothing twice.
func CloseSuspendedMemberContracts(args *CloseSuspendedMemberContractsArgs, clientSession *session.ClientSession) (*CloseSuspendedMemberContractsResult, error) {
	ctx := clientSession.Ctx
	closed := &CloseSuspendedMemberContractsResult{}
	if !server.SidecarMemberSuspensionLinked() || !server.SidecarMg0Linked() {
		return closed, nil
	}
	clientIds := []server.Id{}
	server.Db(ctx, func(conn server.PgConn) {
		clientIds = clientIds[:0]
		if !networkMemberSuspensionsWithQuery(ctx, conn, args.NetworkId)[args.MemberId].Any() {
			return
		}
		result, err := conn.Query(
			ctx,
			`
				SELECT network_client.client_id
				FROM network_client_owner
				INNER JOIN network_client ON network_client.client_id = network_client_owner.client_id
				WHERE
					network_client.network_id = $1 AND
					network_client.active AND
					network_client_owner.member_id = $2 AND
					NOT network_client_owner.tagged
				ORDER BY network_client.client_id
			`,
			args.NetworkId,
			args.MemberId,
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				var clientId server.Id
				server.Raise(result.Scan(&clientId))
				clientIds = append(clientIds, clientId)
			}
		})
	})
	for _, clientId := range clientIds {
		contracts, err := CloseAclSubjectContracts(ctx, args.NetworkId, clientId)
		if err != nil {
			return nil, err
		}
		closed.ContractCount += len(contracts.ContractIds)
	}
	return closed, nil
}

func CloseSuspendedMemberContractsPost(
	args *CloseSuspendedMemberContractsArgs,
	result *CloseSuspendedMemberContractsResult,
	clientSession *session.ClientSession,
	tx server.PgTx,
) error {
	return nil
}
