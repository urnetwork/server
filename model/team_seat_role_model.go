package model

// A Team's paid seats where the config repo gives a member a role that takes one (DESIGN.md 20.9; team_seat_model.go).
// An Auditor and a Billing admin hold no seat, so a change of roles that needs more seats than the Team has free is
// refused before it is sequenced, by the count that keeps a join waiting, as a QuotaRefusal.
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
// A Team made before seats were sold is held to no number, and one that stopped paying has no seat to give. A person who
// waits for a seat is before every change of roles: their own admission is signed while they wait, and takes none.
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

// The members of a Team that don't wait for a seat, each with whether it holds one at state, the log's tip; by the rows
// alone for a nil state.
func teamSeatHoldersInTx(ctx context.Context, tx server.PgTx, networkId server.Id, state *sidecar.ConfigState) map[server.Id]bool {
	holds := map[server.Id]bool{}
	rows, err := tx.Query(ctx, `SELECT member_id, role, invited_role FROM network_member WHERE network_id = $1 AND seat_wait_time IS NULL`, networkId)
	server.WithPgResult(rows, err, func() {
		for rows.Next() {
			var memberId server.Id
			var role string
			var invitedRole *string
			server.Raise(rows.Scan(&memberId, &role, &invitedRole))
			held := invitedRole != nil && NetworkMemberRoleTakesSeat(NetworkMemberRole(*invitedRole))
			if signedRole := signedTeamSeatRole(state, memberId); signedRole != bridge.MemberRole_MEMBER_ROLE_UNSPECIFIED {
				held = held || sidecar.MemberRoleTakesSeat(signedRole)
			} else if invitedRole == nil {
				held = NetworkMemberRoleTakesSeat(NetworkMemberRole(role))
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

// The Team's seats for a change of roles at state, and who holds one there. A nil room is no limit: a Team made before
// seats were sold is held to no number, and a network without a member's row is no Team.
func teamSeatRoomInTx(ctx context.Context, tx server.PgTx, networkId server.Id, state *sidecar.ConfigState, now time.Time) (room *TeamSeatRoom, holds map[server.Id]bool) {
	seats := TeamSeatsInTx(ctx, tx, networkId, now)
	if seats.Fixed {
		return nil, nil
	}
	holds = teamSeatHoldersInTx(ctx, tx, networkId, state)
	if len(holds) == 0 {
		return nil, nil
	}
	room = &TeamSeatRoom{Limit: seats.Paid - seats.Leaving, Used: countTeamSeatHolders(holds)}
	// a free seat is the longest wait's, as for a join
	room.Used += min(seats.Waiting, max(room.Limit-room.Used, 0))
	return
}

// The refusal of moves at state for want of a paid seat, nil where the Team has them.
func teamSeatMovesRefusalInTx(ctx context.Context, tx server.PgTx, networkId server.Id, state *sidecar.ConfigState, moves []sidecar.MemberRoleMove, now time.Time) *sidecar.QuotaRefusal {
	room, holds := teamSeatRoomInTx(ctx, tx, networkId, state, now)
	if room == nil {
		return nil
	}
	taken := -countTeamSeatHolders(holds)
	for _, move := range moves {
		if _, ok := holds[server.Id(move.MemberId)]; ok {
			holds[server.Id(move.MemberId)] = sidecar.MemberRoleTakesSeat(move.NewRole)
		}
	}
	taken += countTeamSeatHolders(holds)
	if taken <= 0 || room.Used+taken <= room.Limit {
		return nil
	}
	return &sidecar.QuotaRefusal{LimitKey: TeamSeatLimitKey, Limit: room.Limit, Used: room.Used, Upgrade: true}
}

// Refuses moves, the changes of members' roles that an append at state makes, where they need more paid seats than the
// Team has free, with a *QuotaRefusalError. Postgres is read only where a role that takes a seat comes to a member whose
// signed one takes none.
func CheckTeamSeatMoves(ctx context.Context, networkId server.Id, state *sidecar.ConfigState, moves []sidecar.MemberRoleMove) (returnErr error) {
	if !server.SidecarMg6Linked() || !slices.ContainsFunc(moves, func(move sidecar.MemberRoleMove) bool {
		return sidecar.MemberRoleTakesSeat(move.NewRole) && !sidecar.MemberRoleTakesSeat(move.Role)
	}) {
		return nil
	}
	var refusal *sidecar.QuotaRefusal
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			refusal = teamSeatMovesRefusalInTx(ctx, tx, networkId, state, moves, server.NowUtc())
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
	if !server.SidecarMg6Linked() || !verdict.Accepted() {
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

// A Team's paid seats for the device that is about to sign a change of roles: those that renew, and those held or waited
// for.
type TeamSeatRoom struct {
	Limit int64 `json:"limit"`
	Used  int64 `json:"used"`
}

// The Team's paid seats now for the device behind clientId, whose person changes members' roles (an Owner or an Admin);
// nil for every other caller, for a Team held to no number, and where they do not read. The device asks before it signs;
// CheckTeamSeatMoves is what holds.
func TeamSeatRoomForClient(ctx context.Context, networkId server.Id, clientId *server.Id) (room *TeamSeatRoom) {
	if !server.SidecarMg6Linked() || clientId == nil || !clientPersonPermits(ctx, networkId, *clientId, RolePermissionMembers) {
		return nil
	}
	var state *sidecar.ConfigState
	if sequencer, err := CurrentConfigLogSequencer(); err == nil {
		// without the log's tip the rows alone count, seconds behind it
		state, _ = sequencer.CaughtUpState(ctx, networkId)
	}
	server.HandleError(func() {
		server.Tx(ctx, func(tx server.PgTx) {
			room, _ = teamSeatRoomInTx(ctx, tx, networkId, state, server.NowUtc())
		}, server.TxReadCommitted)
	}, func() {
		room = nil
	})
	return
}
