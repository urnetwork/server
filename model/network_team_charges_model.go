package model

// Whether a team pays for its members' own data at the published sites of other networks (§7.8, §13.7; owner decision
// 1145, which amends 812 and 813). Every member may agree at such a site that the network it signs in with pays, and in
// a team that is the team's data balance. This is the team's switch for it:
//
//	kept     network_team.visitor_charges_allowed, true until the team says otherwise, and visitor_charges_end_time, when
//	         it was last turned off
//	read     GET /network/team-charges, by every member: the sign-in page tells each of them anyway
//	changed  POST /network/team-charges {allowed}, by a role that holds RolePermissionTeamCharges, which is an Owner, an
//	         Admin and a Billing admin. The role is the membership row's, held for the change, so one that is taken away
//	         meanwhile either waits for the change or refuses it. A change writes a team_charges.on or team_charges.off
//	         admin event, and the same value again writes nothing. No plan is asked: a team whose plan has lapsed can
//	         still turn it off
//	off      in the transaction that writes the setting, every charge a member let the team pay for at another network's
//	         site ends as at the end of its membership (tls_charge_grant_model.go's off), and each site asks again. On
//	         brings none of them back: a sign-in agreed to at or before the last turning off writes no charge
//	sign-in  while it is off, a site that asks its visitors to pay signs the member in and pays itself, and one that
//	         requires it refuses the member (oauth/edge_sign_in.go)
//	own      the team's own sites are left alone: the same balance pays there either way
//
// A personal network has no such setting: its owner decides at each site.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// The admin event words of the setting. An event holds no text, so the word is the value.
const (
	AdminEventActionTeamChargesOn  = "team_charges.on"
	AdminEventActionTeamChargesOff = "team_charges.off"
)

// The refusals' codes, which the apps have words for.
const (
	NetworkTeamChargesRoleCode   = "team_charges_role"
	NetworkTeamChargesNoTeamCode = "team_charges_no_team"
	NetworkTeamChargesValueCode  = "team_charges_value"
)

// A refusal: RaiseHttpError answers its status with {"error", "code"}.
type NetworkTeamChargesRefusal struct {
	Status  int
	Message string
	Code    string
}

func (self *NetworkTeamChargesRefusal) Error() string {
	return fmt.Sprintf("%d %s", self.Status, self.Message)
}

func (self *NetworkTeamChargesRefusal) HttpErrorResultBody() any {
	return map[string]string{"error": self.Message, "code": self.Code}
}

func networkTeamChargesNoTeam() error {
	return &NetworkTeamChargesRefusal{
		Status:  http.StatusForbidden,
		Message: "Only a team has this setting.",
		Code:    NetworkTeamChargesNoTeamCode,
	}
}

type GetNetworkTeamChargesResult struct {
	// members may let the team pay at other networks' sites
	Allowed bool `json:"allowed"`
	// the caller's role may change it
	CanChange bool `json:"can_change"`
}

type SetNetworkTeamChargesArgs struct {
	// the value that stands afterwards. Absent is refused, so that an empty body turns nothing off
	Allowed *bool `json:"allowed"`
}

type SetNetworkTeamChargesResult struct {
	Allowed bool `json:"allowed"`
	// the charges it ended, 0 where it was turned on or did not change
	EndedChargeGrantCount int64 `json:"ended_charge_grant_count"`
}

// GET /network/team-charges (the file header).
func GetNetworkTeamCharges(clientSession *session.ClientSession) (*GetNetworkTeamChargesResult, error) {
	if !server.SidecarTeamChargesLinked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requirePersonNetworkSignIn(clientSession); err != nil {
		return nil, err
	}
	var result *GetNetworkTeamChargesResult
	server.Db(clientSession.Ctx, func(conn server.PgConn) {
		result = nil
		rows, err := conn.Query(
			clientSession.Ctx,
			`
				SELECT network_team.visitor_charges_allowed, network_member.role, network_member.rights
				FROM network_team
				INNER JOIN network_member ON network_member.network_id = network_team.network_id
				WHERE network_team.network_id = $1 AND network_member.user_id = $2 AND NOT network_member.pending
			`,
			clientSession.ByJwt.NetworkId,
			clientSession.ByJwt.UserId,
		)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				var access NetworkMemberAccess
				result = &GetNetworkTeamChargesResult{}
				server.Raise(rows.Scan(&result.Allowed, &access.Role, &access.Rights))
				result.CanChange = access.Permits(RolePermissionTeamCharges)
			}
		})
	})
	if result == nil {
		return nil, networkTeamChargesNoTeam()
	}
	return result, nil
}

// POST /network/team-charges (the file header).
func SetNetworkTeamCharges(args *SetNetworkTeamChargesArgs, clientSession *session.ClientSession) (*SetNetworkTeamChargesResult, error) {
	return setNetworkTeamCharges(args, clientSession, nil)
}

// SetNetworkTeamCharges with what a test does once the change is written and not committed.
func Testing_SetNetworkTeamCharges(args *SetNetworkTeamChargesArgs, clientSession *session.ClientSession, beforeCommit func()) (*SetNetworkTeamChargesResult, error) {
	return setNetworkTeamCharges(args, clientSession, beforeCommit)
}

func setNetworkTeamCharges(args *SetNetworkTeamChargesArgs, clientSession *session.ClientSession, beforeCommit func()) (*SetNetworkTeamChargesResult, error) {
	if !server.SidecarTeamChargesLinked() {
		return nil, fmt.Errorf("%d %s", http.StatusServiceUnavailable, networkTeamsUnavailableMessage)
	}
	if err := requirePersonNetworkSignIn(clientSession); err != nil {
		return nil, err
	}
	if args == nil || args.Allowed == nil {
		return nil, &NetworkTeamChargesRefusal{
			Status:  http.StatusBadRequest,
			Message: "Say whether the team pays: allowed is true or false.",
			Code:    NetworkTeamChargesValueCode,
		}
	}
	ctx := clientSession.Ctx
	networkId := clientSession.ByJwt.NetworkId
	allowed := *args.Allowed
	var result *SetNetworkTeamChargesResult
	var refusal error
	// Read committed: a sign-in that holds the team's row and has written its charge is waited for here, and the
	// statement that ends the charges then sees it. The member's row comes before the team's, as in a sign-in and in a
	// team's deletion, so none of them waits for another in a circle
	server.Tx(ctx, func(tx server.PgTx) {
		result, refusal = nil, nil
		access, member := NetworkMemberAccess{}, false
		rows, err := tx.Query(
			ctx,
			`SELECT role, rights FROM network_member WHERE network_id = $1 AND user_id = $2 AND NOT pending FOR SHARE`,
			networkId,
			clientSession.ByJwt.UserId,
		)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				server.Raise(rows.Scan(&access.Role, &access.Rights))
				member = true
			}
		})
		if member && !access.Permits(RolePermissionTeamCharges) {
			refusal = &NetworkTeamChargesRefusal{
				Status:  http.StatusForbidden,
				Message: "Only an Owner, an Admin or a person who manages billing may change what the team pays for.",
				Code:    NetworkTeamChargesRoleCode,
			}
			return
		}
		team, before := false, false
		rows, err = tx.Query(
			ctx,
			`SELECT visitor_charges_allowed FROM network_team WHERE network_id = $1 FOR UPDATE`,
			networkId,
		)
		server.WithPgResult(rows, err, func() {
			if rows.Next() {
				team = true
				server.Raise(rows.Scan(&before))
			}
		})
		if !member || !team {
			refusal = networkTeamChargesNoTeam()
			return
		}
		result = &SetNetworkTeamChargesResult{Allowed: allowed}
		if before == allowed {
			return
		}
		// the row is held, so the clock is read after every consent given while it was allowed
		server.RaisePgResult(tx.Exec(
			ctx,
			`
				UPDATE network_team
				SET
					visitor_charges_allowed = $2,
					visitor_charges_end_time = CASE WHEN $2 THEN visitor_charges_end_time ELSE clock_timestamp() AT TIME ZONE 'UTC' END
				WHERE network_id = $1
			`,
			networkId,
			allowed,
		))
		action := AdminEventActionTeamChargesOn
		if !allowed {
			action = AdminEventActionTeamChargesOff
			result.EndedChargeGrantCount = endNetworkTeamChargeGrantsInTx(ctx, tx, networkId)
		}
		AddAdminEventInTx(ctx, tx, NewSessionAdminEvent(clientSession, action, AdminEventTargetNetwork, nil))
		if beforeCommit != nil {
			beforeCommit()
		}
	}, server.TxReadCommitted)
	if refusal != nil {
		return nil, refusal
	}
	return result, nil
}

// Whether the network pays for a member's data at a site of endpointNetworkId's: always at its own, always outside a
// team, and in a team while the setting allows it. The sign-in page asks this, and the approval asks again
// (HoldNetworkTeamChargesInTx).
func NetworkPaysAtSitesOf(ctx context.Context, networkId server.Id, endpointNetworkId server.Id) (pays bool) {
	if networkId == endpointNetworkId || !server.SidecarTeamChargesLinked() {
		return true
	}
	server.Db(ctx, func(conn server.PgConn) {
		pays, _ = networkTeamCharges(ctx, conn, networkId, "")
	})
	return
}

// NetworkPaysAtSitesOf, held to the end of the caller's transaction: a change of the setting waits for it, or it waits
// for the change. endTime is the last turning off, nil for none: a consent given at it or before is void.
func HoldNetworkTeamChargesInTx(ctx context.Context, tx server.PgTx, networkId server.Id, endpointNetworkId server.Id) (pays bool, endTime *time.Time) {
	if networkId == endpointNetworkId || !server.SidecarTeamChargesLinked() {
		return true, nil
	}
	return networkTeamCharges(ctx, tx, networkId, "FOR SHARE")
}

// The setting's row under a lock clause. A network without one is no team, so its owner pays for itself.
func networkTeamCharges(ctx context.Context, query server.PgCanQuery, networkId server.Id, lock string) (allowed bool, endTime *time.Time) {
	allowed = true
	rows, err := query.Query(
		ctx,
		`SELECT visitor_charges_allowed, visitor_charges_end_time FROM network_team WHERE network_id = $1 `+lock,
		networkId,
	)
	server.WithPgResult(rows, err, func() {
		if rows.Next() {
			server.Raise(rows.Scan(&allowed, &endTime))
		}
	})
	return
}
