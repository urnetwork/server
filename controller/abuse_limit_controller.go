package controller

// §21.7's tightening as the staff route and the effects run it (ABUSE-M5-19; D-ABUSE-1, D-QUOTA-7, FS-47). A
// tightening is an action of kind limit_tighten on §21's one path (abuse_action_controller.go): recorded under its
// case, its notice owed unless the case is barred, its effect writing the network_sidecar_limit row that cites the
// case (model.SetAbuseLimitRow), its record mailed. A lift through the case, by LiftNetworkLimit or the staff
// route's lift and review kinds alike, runs the lift's effect, which clears the row while it still cites the case.
// model.RecordAbuseActionInTx refuses a tightening ValidateAbuseLimitTighten refuses before anything is recorded:
// a key §21 does not tighten, a fixed key, a value under the floor.
//
// POST /abuse/action's limit_tighten kind is the reviewer's: a tightening follows review, never a machine (§21.7,
// plan-ABUSE-small-readings #17).

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// Tightens one of the network's limits under a case for a reviewer: the key and value pass
// model.ValidateAbuseLimitTighten, then the action rides ApplyAbuseAction, whose effect writes the row. The case
// must name its network.
func TightenNetworkLimit(
	ctx context.Context,
	reviewerId server.Id,
	caseId server.Id,
	actionId server.Id,
	limitKey string,
	limitValue int64,
	reason string,
) (*AbuseActionResult, error) {
	if err := model.ValidateAbuseLimitTighten(limitKey, limitValue, caseId); err != nil {
		return nil, err
	}
	return ApplyAbuseAction(ctx, &model.AbuseActionArgs{
		ActionId:     actionId,
		CaseId:       caseId,
		Kind:         model.AbuseActionKindLimitTighten,
		Target:       model.AbuseLimitTightenTarget(limitKey, limitValue),
		ReviewerId:   &reviewerId,
		ReviewReason: reason,
	})
}

// Lifts a tightening through its case for a reviewer: LiftAbuseAction with the lift's own id, whose effect clears
// the row. wrong takes the tightening out of every count.
func LiftNetworkLimit(
	ctx context.Context,
	reviewerId server.Id,
	caseId server.Id,
	tightenActionId server.Id,
	liftId server.Id,
	wrong bool,
	reason string,
) (*AbuseActionResult, error) {
	tighten := model.GetAbuseAction(ctx, tightenActionId)
	if tighten == nil || tighten.CaseId != caseId || tighten.Kind != model.AbuseActionKindLimitTighten {
		return nil, model.ErrAbuseActionNotFound
	}
	reviewState := model.AbuseReviewStateLifted
	if wrong {
		reviewState = model.AbuseReviewStateLiftedWrong
	}
	return LiftAbuseAction(ctx, &model.AbuseLiftArgs{
		ActionId:       liftId,
		CaseId:         caseId,
		LiftedActionId: tightenActionId,
		ReviewState:    reviewState,
		ReviewerId:     &reviewerId,
		ReviewReason:   reason,
	})
}

// The effect of a limit_tighten action: its row. Idempotent, as every effect is. A network has one row a key, which is
// the newest standing tightening's: one whose effect was owed until a newer one came writes the newer one's, so the
// pass never puts an older limit over it. Where the newer one's own effect has run, the row is its, or what support made
// of it since, and stays.
func applyAbuseLimitTightenEffect(ctx context.Context, action *model.AbuseAction) error {
	if action.NetworkId == nil {
		return fmt.Errorf("%w: a tightening with no network", ErrAbuseEffectTarget)
	}
	limitKey, _, err := model.ParseAbuseLimitTightenTarget(action.Target)
	if err != nil {
		return err
	}
	newest := func() *model.AbuseAction {
		return newestStandingAbuseLimitTighten(ctx, *action.NetworkId, limitKey, server.Id{})
	}
	if standing := newest(); standing != nil && standing.ActionId != action.ActionId && standing.AppliedTime != nil {
		return nil
	}
	return settleAbuseLimitTighten(ctx, *action.NetworkId, nil, newest)
}

// The effect of a tightening's lift: its row goes, while it still cites the case. A later tightening of the same key
// wrote over an earlier one's: where another still stands, its value takes the row back rather than the tier's.
func liftAbuseLimitTightenEffect(ctx context.Context, lifted *model.AbuseAction) error {
	if lifted.NetworkId == nil {
		return fmt.Errorf("%w: a tightening with no network", ErrAbuseEffectTarget)
	}
	limitKey, _, err := model.ParseAbuseLimitTightenTarget(lifted.Target)
	if err != nil {
		return err
	}
	rows, err := model.GetNetworkSidecarLimitRows(ctx, *lifted.NetworkId)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(rows, func(row *model.NetworkSidecarLimitRow) bool {
		return row.LimitKey == limitKey && row.Reason == model.AbuseLimitReason(lifted.CaseId)
	}) {
		// another case's tightening or support wrote over it
		return nil
	}
	return settleAbuseLimitTighten(ctx, *lifted.NetworkId, lifted, func() *model.AbuseAction {
		return newestStandingAbuseLimitTighten(ctx, *lifted.NetworkId, limitKey, lifted.ActionId)
	})
}

// The network's newest tightening of limitKey that stands, exceptId's aside; nil for none.
func newestStandingAbuseLimitTighten(ctx context.Context, networkId server.Id, limitKey string, exceptId server.Id) (newest *model.AbuseAction) {
	for _, action := range model.GetNetworkStandingAbuseActions(ctx, networkId, server.NowUtc()) {
		if action.ActionId == exceptId || action.Kind != model.AbuseActionKindLimitTighten {
			continue
		}
		if actionKey, _, err := model.ParseAbuseLimitTightenTarget(action.Target); err == nil && actionKey == limitKey {
			// oldest first, so the newest is the last
			newest = action
		}
	}
	return newest
}

// Makes the network's row of one limit what newest answers, and clears written's, the tightening the row is from now or
// nil, once nothing stands. It asks again after each write until the row is what stands: a tightening and a lift each
// commit before their effects run, so of two effects at once the one that asks last sees both.
func settleAbuseLimitTighten(ctx context.Context, networkId server.Id, written *model.AbuseAction, newest func() *model.AbuseAction) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		standing := newest()
		switch {
		case standing == nil && written == nil:
			return nil
		case standing == nil:
			if _, err := model.ClearAbuseLimitRow(ctx, networkId, written.CaseId, written.Target); err != nil {
				return err
			}
		case written != nil && written.ActionId == standing.ActionId:
			return nil
		default:
			if err := model.SetAbuseLimitRow(ctx, networkId, standing.CaseId, standing.Target); err != nil {
				return err
			}
		}
		written = standing
	}
}

// limit_tighten's body.
type abuseStaffLimitTightenArgs struct {
	Kind   string    `json:"kind"`
	CaseId server.Id `json:"case_id"`
	// the caller's id for the action, so a retry records it once; absent draws one
	ActionId   *server.Id `json:"action_id"`
	LimitKey   string     `json:"limit_key"`
	LimitValue int64      `json:"limit_value"`
	Reason     string     `json:"reason"`
}

func init() {
	RegisterAbuseStaffKind(&AbuseStaffKind{
		Name:  "limit_tighten",
		Roles: []AbuseStaffRole{AbuseStaffRoleReviewer},
		Run: func(ctx context.Context, staff *AbuseStaff, body []byte) (any, error) {
			args := &abuseStaffLimitTightenArgs{}
			if err := decodeAbuseStaffArgs(body, args); err != nil {
				return nil, err
			}
			if err := validateAbuseStaffReason(args.Reason, abuseStaffDeps.settings()); err != nil {
				return nil, err
			}
			if strings.TrimSpace(args.LimitKey) == "" {
				return nil, fmt.Errorf("%w: no limit key", ErrAbuseStaffRequestInvalid)
			}
			actionId := server.NewId()
			if args.ActionId != nil {
				actionId = *args.ActionId
			}
			result, err := TightenNetworkLimit(ctx, staff.ReviewerId, args.CaseId, actionId, args.LimitKey, args.LimitValue, args.Reason)
			if err != nil {
				return nil, err
			}
			return abuseStaffActionResultOf(result), nil
		},
	})
}
