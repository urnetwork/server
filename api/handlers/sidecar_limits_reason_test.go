//go:build sidecar_pending

package handlers

// GET /sidecar/limits's grace_reason over the router (§20.7; DESIGN-UI.md ST14): the owner's device reads that a failed
// payment began the lapse beside its kind and end, a tagged device of the same network reads the kind and end alone,
// and so does the owner's device for a lapse whose reason nobody gave. Under -tags sidecar_pending, since the grace is
// MG2's.

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
)

// Why a network is about to lose its plan is its Owner's to know: the limits name a failed payment to the Owner's own
// device, and to no tagged one.
func TestSidecarLimitsNameAFailedPaymentToTheOwner(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		// the snapshot is read afresh, so each call sees the row as it stands
		settings := model.DefaultNetworkDowngradeGraceSettings()
		settings.SnapshotTtl = 0
		defer model.Testing_SetNetworkDowngradeGraceSettings(settings)()

		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "reason-"+strings.ReplaceAll(networkId.String()[24:], "-", ""), userId)
		end := server.NowUtc().Add(90 * 24 * time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			// its log was with us and moved home, or no grace is told of
			model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, server.NowUtc())
			model.StartNetworkDowngradeGraceInTx(ctx, tx, networkId, end)
			_, err := model.SetNetworkDowngradeGraceKindInTx(ctx, tx, networkId, model.NetworkDowngradeGraceKindLapse)
			server.Raise(err)
		})
		// a device of the owner's, enrolled as its sidecar's: its bearer
		device := func(tagged bool) string {
			deviceId, clientId, sidecarId := server.NewId(), server.NewId(), server.NewId()
			model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "daemon", "limits")
			server.Tx(ctx, func(tx server.PgTx) {
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO network_client_owner (client_id, owner_user_id, member_id, tagged) VALUES ($1, $2, $2, $3)
					ON CONFLICT (client_id) DO UPDATE SET owner_user_id = EXCLUDED.owner_user_id, member_id = EXCLUDED.member_id, tagged = EXCLUDED.tagged
				`, clientId, userId, tagged))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO sidecar_identity (sidecar_id, network_id, identity_public_key, identity_alg, status, create_time)
					VALUES ($1, $2, $3, 'mldsa65-ed25519', 'active', $4)
				`, sidecarId, networkId, make([]byte, 32), server.NowUtc()))
				server.RaisePgResult(tx.Exec(ctx, `
					INSERT INTO sidecar_identity_binding (sidecar_id, generation, client_id, client_public_key, signatures, create_time)
					VALUES ($1, 1, $2, $3, $4, $5)
				`, sidecarId, clientId, make([]byte, 32), []byte{1}, server.NowUtc()))
			})
			return "Bearer " + session.NewByJwt(networkId, userId, "limits", false, false).Client(deviceId, clientId).Testing_Sign()
		}
		phone, tagged := device(false), device(true)

		status, limits, fields := testSidecarLimitsCall(t, ctx, phone)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, limits.GraceKind, model.NetworkDowngradeGraceKindLapse)
		if raw, ok := fields["grace_reason"]; ok {
			t.Errorf("a lapse with no reason answered %s", raw)
		}

		server.Tx(ctx, func(tx server.PgTx) {
			model.SetNetworkDowngradeGraceReasonInTx(ctx, tx, networkId, model.NetworkDowngradeGraceReasonPaymentFailed)
		})
		_, limits, fields = testSidecarLimitsCall(t, ctx, phone)
		connect.AssertEqual(t, limits.GraceKind, model.NetworkDowngradeGraceKindLapse)
		connect.AssertEqual(t, limits.GraceEndTime != nil, true)
		connect.AssertEqual(t, string(fields["grace_reason"]), `"payment_failed"`)

		_, limits, fields = testSidecarLimitsCall(t, ctx, tagged)
		connect.AssertEqual(t, limits.GraceKind, model.NetworkDowngradeGraceKindLapse)
		if raw, ok := fields["grace_reason"]; ok {
			t.Errorf("a tagged device read the reason %s", raw)
		}
	})
}
