package model

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/urnetwork/server"
)

// Why a downgrade's grace started, where a device may be told (DESIGN.md §20.7's grace_reason; DESIGN-UI.md ST14; D-QUOTA-18): a
// lapse whose market said a payment failed keeps grace_reason payment_failed beside its kind, so the apps can say
// "Your Pro payment didn't go through" and lead with Update payment. Every other reason, and one the market did not
// give, keeps NULL, so no app claims a failed payment that was not one.
//
// A reason is about the network's billing, so GET /sidecar/limits gives it only where GET /subscription/details would
// give its person the same: to a device of the network's Owner or of a Billing admin (RolePermissionBilling), its
// caller an untagged, lasting client bound to an active sidecar. Every other caller, and one whose role does not read,
// gets the grace's kind and end without it.

// The reason a grace keeps, and the only one.
const NetworkDowngradeGraceReasonPaymentFailed = "payment_failed"

// The reason a market's end reason leaves with a grace: payment_failed for one in PaymentFailedEndReasons, else "".
func DowngradeGraceReasonOfEndReason(settings *DowngradeGraceSettings, endReason string) string {
	if slices.Contains(settings.PaymentFailedEndReasons, endReason) {
		return NetworkDowngradeGraceReasonPaymentFailed
	}
	return ""
}

// Writes a lapse's reason, NULL for "". Nothing is written for another kind, so a chosen downgrade or a plan change
// never names a payment.
func SetNetworkDowngradeGraceReasonInTx(ctx context.Context, tx server.PgTx, networkId server.Id, reason string) {
	var value *string
	if reason == NetworkDowngradeGraceReasonPaymentFailed {
		value = &reason
	}
	server.RaisePgResult(tx.Exec(
		ctx,
		`
			UPDATE network_quota_state
			SET grace_reason = $2
			WHERE network_id = $1 AND grace_kind = $3
		`,
		networkId,
		value,
		NetworkDowngradeGraceKindLapse,
	))
	networkDowngradeGraceSnapshotLocal.forget(networkId)
}

// The reason of the grace that graceKind shows (NetworkQuotaLimits' GraceKind), for the device behind clientId: "" with
// no such reason, for a credential naming no client, and for a client whose person may not see the network's billing.
// Postgres is read only for a network whose failed payment put it in a lapse, so the warm path stays free of it
// (R-QUOTA-5).
func NetworkGraceReasonForClient(ctx context.Context, networkId server.Id, graceKind string, clientId *server.Id) string {
	if graceKind != NetworkDowngradeGraceKindLapse || clientId == nil {
		return ""
	}
	grace := NetworkDowngradeGraceOf(ctx, networkId)
	if grace == nil || grace.EffectiveKind() != NetworkDowngradeGraceKindLapse || grace.Reason != NetworkDowngradeGraceReasonPaymentFailed {
		return ""
	}
	if !clientPersonPermits(ctx, networkId, *clientId, RolePermissionBilling) {
		return ""
	}
	return grace.Reason
}

// Whether the person whose own device clientId is holds permission in the network: the one person of a personal
// network, its Owner, or a Team's member by the role and the own roles' rights that network_member keeps. False for a tagged or ephemeral client, one
// bound to no active sidecar, a member pending or past its sign-in deadline, and where anything does not read.
func clientPersonPermits(ctx context.Context, networkId server.Id, clientId server.Id, permission RolePermission) (permits bool) {
	if !server.SidecarMg1Linked() {
		return false
	}
	server.HandleError(func() {
		server.Db(ctx, func(conn server.PgConn) {
			permits = false
			caller := readRemoveClientSignedCaller(ctx, conn, networkId, clientId, false)
			if caller == nil || caller.ownerUserId == (server.Id{}) {
				return
			}
			team := false
			if server.SidecarMg6Linked() {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT EXISTS (SELECT 1 FROM network_team WHERE network_id = $1)`,
					networkId,
				).Scan(&team))
			}
			if !team {
				var ownerUserId *server.Id
				err := conn.QueryRow(ctx, `SELECT admin_user_id FROM network WHERE network_id = $1`, networkId).Scan(&ownerUserId)
				if errors.Is(err, pgx.ErrNoRows) {
					return
				}
				server.Raise(err)
				permits = ownerUserId != nil && *ownerUserId == caller.ownerUserId && NetworkMemberRoleOwner.BuiltInPermits(permission)
				return
			}
			access := NetworkMemberAccess{}
			err := conn.QueryRow(
				ctx,
				`
					SELECT role, rights FROM network_member
					WHERE network_id = $1 AND user_id = $2 AND member_id = $3 AND NOT pending
						AND (reauth_deadline IS NULL OR reauth_deadline > $4)
				`,
				networkId,
				caller.ownerUserId,
				caller.memberId,
				server.NowUtc(),
			).Scan(&access.Role, &access.Rights)
			if errors.Is(err, pgx.ErrNoRows) {
				return
			}
			server.Raise(err)
			permits = access.Permits(permission)
		})
	}, func(err error) {
		permits = false
	})
	return
}
