package model

// A Team's paid seats where the config repo gives a member a role that takes one (DESIGN.md 20.9; team_seat_model.go).
// An Auditor and a Billing admin hold no seat, so a change of roles that needs more seats than the Team has free is
// refused before it is sequenced, by the count that keeps a join waiting and as the same QuotaRefusal.
//
//	where    api's sequencer, at the state each append is judged at: the statement itself, the proposal of one, each
//	         cosign of it, and the tick that activates one after its window. A proposal that found a seat free and lands
//	         when none is left is refused there, and stays open as it was
//	holds    a member holds a seat by the role the log signs at that state, whether network_member mirrors it yet or not,
//	         so two changes for one seat never both land; and by the role an invitation named, until the mirror clears
//	         it. Whoever the log does not name yet counts by its row
//	passes   a role lowered, and one changed for another that takes a seat too, in a Team over its seats as well: it keeps
//	         everyone and only gets no larger
//
// A join counts the rows alone, so one that is accepted between a change's entry and its mirror, some seconds, can still
// take the same seat. The Team is then one over, as after an x402 seat that ends, and takes nobody until that is settled.

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/urnetwork/glog"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol/bridge"

	"github.com/urnetwork/server"
)

// The members of a Team that are in it, each with whether it holds a seat at state, the log's tip; by the rows alone for
// a nil state.
func teamSeatHoldersWithQuery(ctx context.Context, query server.PgCanQuery, networkId server.Id, state *sidecar.ConfigState) map[server.Id]bool {
	holds := map[server.Id]bool{}
	rows, err := query.Query(ctx, `SELECT member_id, role, invited_role FROM network_member WHERE network_id = $1 AND NOT pending`, networkId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var memberId server.Id
			var role string
			var invitedRole *string
			server.Raise(rows.Scan(&memberId, &role, &invitedRole))
			held := invitedRole != nil && TeamSeatRole(NetworkMemberRole(*invitedRole))
			if signedRole := signedTeamSeatRole(state, memberId); signedRole != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED {
				held = held || sidecar.MemberRoleTakesSeat(signedRole)
			} else if invitedRole == nil {
				held = TeamSeatRole(NetworkMemberRole(role))
			}
			holds[memberId] = held
		}
	})
	return holds
}

// The member's role as the log signs it at state, none for a nil state or a member it does not name.
func signedTeamSeatRole(state *sidecar.ConfigState, memberId server.Id) bridge.MemberRole {
	if state == nil {
		return bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED
	}
	return state.Member(sidecar.Id(memberId)).GetRole()
}

func countTeamSeatHolders(holds map[server.Id]bool) (count int64) {
	for _, held := range holds {
		if held {
			count += 1
		}
	}
	return
}

// The refusal of moves at state for want of a paid seat, nil where the Team has them.
func teamSeatMovesRefusal(ctx context.Context, query server.PgCanQuery, networkId server.Id, state *sidecar.ConfigState, moves []sidecar.MemberRoleMove, now time.Time) *sidecar.QuotaRefusal {
	seats := GetTeamSeatsWithQuery(ctx, query, networkId, now)
	if !seats.Bounded {
		return nil
	}
	holds := teamSeatHoldersWithQuery(ctx, query, networkId, state)
	used := countTeamSeatHolders(holds)
	for _, move := range moves {
		if _, ok := holds[server.Id(move.MemberId)]; ok {
			holds[server.Id(move.MemberId)] = sidecar.MemberRoleTakesSeat(move.NewRole)
		}
	}
	if after := countTeamSeatHolders(holds); after <= used || after <= seats.RenewCount() {
		return nil
	}
	return &sidecar.QuotaRefusal{LimitKey: TeamSeatLimitKey, Limit: seats.RenewCount(), Used: used, Upgrade: true}
}

// Refuses moves, the changes of members' roles that an append at state makes, where they need more paid seats than the
// Team has free, with a *QuotaRefusalError. Postgres is read only where a role that takes a seat comes to a member whose
// signed one takes none.
func CheckTeamSeatMoves(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, moves []sidecar.MemberRoleMove) (returnErr error) {
	if !server.SidecarTeamSeatLinked() || !slices.ContainsFunc(moves, func(move sidecar.MemberRoleMove) bool {
		return sidecar.MemberRoleTakesSeat(move.NewRole) && !sidecar.MemberRoleTakesSeat(move.Role)
	}) {
		return nil
	}
	var refusal *sidecar.QuotaRefusal
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			refusal = teamSeatMovesRefusal(ctx, tx, networkId, state, moves, server.NowUtc())
		}, server.TxReadCommitted)
	}, func(err error) {
		returnErr = fmt.Errorf("the Team's paid seats: %w", err)
	})
	if returnErr == nil && refusal != nil {
		glog.Infof("[quota][team]%s seats: a change of roles needs a seat past the %d paid\n", networkId, refusal.Limit)
		return NewQuotaRefusalError(refusal)
	}
	return
}

// The sequencer's check of the Team's paid seats for a statement that passed at state, the tip api appends at.
func CheckTeamSeatStatement(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, signedBytes []byte, verdict sidecar.ConfigVerdict) error {
	if !server.SidecarTeamSeatLinked() || !verdict.Accepted() {
		return nil
	}
	moves, err := state.StatementRoleMoves(signedBytes)
	if err != nil {
		return err
	}
	return CheckTeamSeatMoves(ctx, networkId, state, moves)
}

// The same check for the proposals a tick activates at state.
func CheckTeamSeatActivations(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, proposalIds [][]byte) error {
	moves := []sidecar.MemberRoleMove{}
	for _, proposalId := range proposalIds {
		proposalMoves, err := state.ProposalRoleMoves(proposalId)
		if err != nil {
			return err
		}
		moves = append(moves, proposalMoves...)
	}
	return CheckTeamSeatMoves(ctx, networkId, state, moves)
}

// A Team's paid seats for the device that is about to sign a change of roles: those that renew, and those held.
type TeamSeatRoom struct {
	Limit int64 `json:"limit"`
	Used  int64 `json:"used"`
}

// The Team's paid seats now for the device behind clientId, whose person changes members' roles (an Owner or an Admin);
// nil for every other caller, for a Team held to no number, and where they do not read. The device asks before it signs;
// CheckTeamSeatMoves is what holds.
func TeamSeatRoomForClient(ctx context.Context, networkId server.Id, clientId *server.Id) (room *TeamSeatRoom) {
	if !server.SidecarTeamSeatLinked() || clientId == nil || !clientPersonPermits(ctx, networkId, *clientId, RolePermissionMembers) {
		return nil
	}
	var state *sidecar.ConfigState
	if sequencer, err := CurrentConfigLogSequencer(); err == nil {
		// without the log's tip the rows alone count, seconds behind it
		state, _ = sequencer.CaughtUpState(ctx, networkId)
	}
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			room = nil
			if seats := GetTeamSeatsWithQuery(ctx, tx, networkId, server.NowUtc()); seats.Bounded {
				room = &TeamSeatRoom{Limit: seats.RenewCount(), Used: countTeamSeatHolders(teamSeatHoldersWithQuery(ctx, tx, networkId, state))}
			}
		}, server.TxReadCommitted)
	}, func() {
		room = nil
	})
	return
}
