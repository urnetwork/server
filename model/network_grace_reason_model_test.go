//go:build sidecar_pending

package model

// The reason a grace keeps and who may be told it (network_grace_reason_model.go; §20.7's grace_reason; DESIGN-UI.md
// ST14): the pass writes payment_failed beside a lapse's kind for a failed payment alone, a change of plan and a payment
// clear it, and only an Owner's or a Billing admin's own device reads it. Under -tags sidecar_pending through
// .stack/server-test.sh, since network_quota_state is MG2's.

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
)

// The row's reason, "" for NULL.
func testingGraceReason(t testing.TB, ctx context.Context, networkId server.Id) (reason string) {
	t.Helper()
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT COALESCE(grace_reason, '') FROM network_quota_state WHERE network_id = $1`, networkId).Scan(&reason))
	})
	return
}

// A device of the network owned by userId as memberId, bound to an active sidecar; its client's id.
func testingGraceReasonDevice(t testing.TB, ctx context.Context, networkId server.Id, userId server.Id, memberId server.Id, tagged bool) server.Id {
	t.Helper()
	clientId, sidecarId := server.NewId(), server.NewId()
	Testing_CreateDevice(ctx, networkId, server.NewId(), clientId, "", "")
	server.Tx(ctx, func(tx server.PgTx) {
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO network_client_owner (client_id, owner_user_id, member_id, tagged) VALUES ($1, $2, $3, $4)
			ON CONFLICT (client_id) DO UPDATE SET owner_user_id = EXCLUDED.owner_user_id, member_id = EXCLUDED.member_id, tagged = EXCLUDED.tagged
		`, clientId, userId, memberId, tagged))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
			VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', $4)
		`, sidecarId, networkId, make([]byte, 32), server.NowUtc()))
		server.RaisePgResult(tx.Exec(ctx, `
			INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
			VALUES ($1, 1, $2, $3, $4, $5)
		`, sidecarId, clientId, make([]byte, 32), []byte{1}, server.NowUtc()))
	})
	return clientId
}

// Puts the network in a lapse a failed payment began, as the pass writes it.
func testingFailedPaymentGrace(t testing.TB, ctx context.Context, networkId server.Id) {
	t.Helper()
	testingStartGrace(t, ctx, networkId, NetworkDowngradeGraceKindLapse, server.NowUtc().Add(90*testGraceDay))
	server.Tx(ctx, func(tx server.PgTx) {
		SetNetworkDowngradeGraceReasonInTx(ctx, tx, networkId, NetworkDowngradeGraceReasonPaymentFailed)
	})
}

// Only a payment the market says failed is kept, and only with a lapse's kind: a dispute, a declined price, a term that
// ended, a cancellation and a reason nobody gave name no payment.
func TestDowngradeGraceKeepsAFailedPaymentAlone(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for endReason, want := range map[string]string{
			DowngradeGraceEndReasonPaymentFailed:         NetworkDowngradeGraceReasonPaymentFailed,
			DowngradeGraceEndReasonBillingRetryExhausted: NetworkDowngradeGraceReasonPaymentFailed,
			DowngradeGraceEndReasonCustomerCancel:        "",
			"payment_disputed":                           "",
			"price_increase_declined":                    "",
			"one_time_ended":                             "",
			"product_unavailable":                        "",
			"developer_cancel":                           "",
		} {
			networkId, _ := testingFallenNetwork(t, ctx)
			testingGraceStep(ctx, server.NowUtc(), networkId, &testingGraceDeps{reason: endReason, mode: server.SidecarDowngradeGraceObserve})
			if reason := testingGraceReason(t, ctx, networkId); reason != want {
				t.Errorf("%s left the reason %q, want %q", endReason, reason, want)
			}
		}

		// the kind set by the day's end with no answer from the market names no payment, whatever it says later
		networkId, downgradeTime := testingFallenNetwork(t, ctx)
		deps := &testingGraceDeps{reason: DowngradeGraceEndReasonUnknown, mode: server.SidecarDowngradeGraceObserve}
		testingLapseGrace(t, ctx, networkId, downgradeTime, deps)
		deps.reason = DowngradeGraceEndReasonPaymentFailed
		testingGraceStep(ctx, downgradeTime.Add(26*time.Hour), networkId, deps)
		connect.AssertEqual(t, testingGraceReason(t, ctx, networkId), "")

		// a chosen downgrade takes none
		chosen := testingSidecarLimitNetwork(t, ctx)
		testingStartGrace(t, ctx, chosen, NetworkDowngradeGraceKindChosen, server.NowUtc().Add(30*testGraceDay))
		server.Tx(ctx, func(tx server.PgTx) {
			SetNetworkDowngradeGraceReasonInTx(ctx, tx, chosen, NetworkDowngradeGraceReasonPaymentFailed)
		})
		connect.AssertEqual(t, testingGraceReason(t, ctx, chosen), "")
	})
}

// The warning to the billing contacts says that the payment failed only in the grace that keeps it.
func TestDowngradeGraceWarningSaysAPaymentFailedOnlyWhereKept(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		for endReason, want := range map[string]bool{DowngradeGraceEndReasonPaymentFailed: true, "payment_disputed": false} {
			networkId, downgradeTime := testingFallenNetwork(t, ctx)
			deps := &testingGraceDeps{reason: endReason, mode: server.SidecarDowngradeGraceWarn}
			testingGraceStep(ctx, server.NowUtc(), networkId, deps)
			step := testingGraceStep(ctx, downgradeTime.Add(60*testGraceDay+time.Hour), networkId, deps)
			connect.AssertEqual(t, step.warned, 1)
			var templateJson string
			server.Db(ctx, func(conn server.PgConn) {
				server.Raise(conn.QueryRow(
					ctx,
					`SELECT template_json::text FROM account_message_outbox WHERE network_id = $1 AND template_name = $2 LIMIT 1`,
					networkId,
					StorageGraceWarningTemplateName,
				).Scan(&templateJson))
			})
			warning := &StorageGraceWarning{}
			connect.AssertEqual(t, json.Unmarshal([]byte(templateJson), warning), nil)
			if warning.PaymentFailed != want {
				t.Errorf("%s: the warning is %s, want a failed payment %t", endReason, templateJson, want)
			}
		}
	})
}

// The reason ends with its grace, so the next one starts without it.
func TestDowngradeGraceReasonEndsWithTheGrace(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId := testingSidecarLimitNetwork(t, ctx)
		testingFailedPaymentGrace(t, ctx, networkId)
		grace, err := GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace.Reason, NetworkDowngradeGraceReasonPaymentFailed)
		server.Tx(ctx, func(tx server.PgTx) {
			connect.AssertEqual(t, ClearNetworkDowngradeGraceInTx(ctx, tx, networkId), true)
		})
		connect.AssertEqual(t, testingGraceReason(t, ctx, networkId), "")
		testingStartGrace(t, ctx, networkId, "", server.NowUtc().Add(90*testGraceDay))
		grace, err = GetNetworkDowngradeGrace(ctx, networkId)
		connect.AssertEqual(t, err, nil)
		connect.AssertEqual(t, grace.Reason, "")
	})
}

// In a personal network its owner's own devices read the reason; a tagged one, another person's, a client with no
// owner row and a credential naming no client read none, and neither does the owner's device in another kind.
func TestGraceReasonIsForThePersonalOwnersDevices(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId, ownerUserId := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, networkId, "gracereason", ownerUserId)
		testingFailedPaymentGrace(t, ctx, networkId)
		phone := testingGraceReasonDevice(t, ctx, networkId, ownerUserId, ownerUserId, false)
		tagged := testingGraceReasonDevice(t, ctx, networkId, ownerUserId, ownerUserId, true)
		otherUserId := server.NewId()
		other := testingGraceReasonDevice(t, ctx, networkId, otherUserId, otherUserId, false)
		bare := server.NewId()
		Testing_CreateDevice(ctx, networkId, server.NewId(), bare, "", "")

		lapse := NetworkDowngradeGraceKindLapse
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, networkId, lapse, &phone), NetworkDowngradeGraceReasonPaymentFailed)
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, networkId, lapse, &tagged), "")
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, networkId, lapse, &other), "")
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, networkId, lapse, &bare), "")
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, networkId, lapse, nil), "")
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, networkId, "", &phone), "")
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, networkId, NetworkDowngradeGraceKindChange, &phone), "")

		// another network's device reads nothing of this one
		elsewhere := server.NewId()
		Testing_CreateNetwork(ctx, elsewhere, "gracereasonelsewhere", server.NewId())
		connect.AssertEqual(t, NetworkGraceReasonForClient(ctx, elsewhere, lapse, &phone), "")
	})
}

// In a Team the Owner's and a Billing admin's devices read it; a Member's, a Network admin's, a pending Owner's, one
// past its sign-in deadline and a revoked device do not.
func TestGraceReasonIsForATeamsBillingRoles(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := t.Context()
		testingGraceSettings(t)
		networkId := server.NewId()
		Testing_CreateNetwork(ctx, networkId, "gracereasonteam", server.NewId())
		testingFailedPaymentGrace(t, ctx, networkId)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `INSERT INTO network_team (network_id) VALUES ($1)`, networkId))
		})
		member := func(role NetworkMemberRole, pending bool, reauthDeadline *time.Time) server.Id {
			userId, memberId := server.NewId(), server.NewId()
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(
					ctx,
					`INSERT INTO network_member (member_id, network_id, user_id, role, pending, reauth_deadline) VALUES ($1, $2, $3, $4, $5, $6)`,
					memberId, networkId, userId, string(role), pending, reauthDeadline,
				))
			})
			return testingGraceReasonDevice(t, ctx, networkId, userId, memberId, false)
		}
		past := server.NowUtc().Add(-time.Hour)
		reads := func(clientId server.Id) string {
			return NetworkGraceReasonForClient(ctx, networkId, NetworkDowngradeGraceKindLapse, &clientId)
		}
		owner := member(NetworkMemberRoleOwner, false, nil)
		connect.AssertEqual(t, reads(owner), NetworkDowngradeGraceReasonPaymentFailed)
		connect.AssertEqual(t, reads(member(NetworkMemberRoleBillingAdmin, false, nil)), NetworkDowngradeGraceReasonPaymentFailed)
		connect.AssertEqual(t, reads(member(NetworkMemberRoleMember, false, nil)), "")
		connect.AssertEqual(t, reads(member(NetworkMemberRoleNetworkAdmin, false, nil)), "")
		connect.AssertEqual(t, reads(member(NetworkMemberRoleOwner, true, nil)), "")
		connect.AssertEqual(t, reads(member(NetworkMemberRoleOwner, false, &past)), "")

		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				UPDATE sidecar_identity SET status = 'revoked'
				WHERE sidecar_id = (SELECT sidecar_id FROM sidecar_identity_binding WHERE client_id = $1)
			`, owner))
		})
		connect.AssertEqual(t, reads(owner), "")
	})
}
