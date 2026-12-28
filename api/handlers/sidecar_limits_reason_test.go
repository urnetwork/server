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

// The bearer of a new device of the person, a member of the network by memberId, enrolled as its sidecar's.
func testSidecarLimitsDevice(ctx context.Context, networkId server.Id, userId server.Id, memberId server.Id, tagged bool) string {
	deviceId, clientId, sidecarId := server.NewId(), server.NewId(), server.NewId()
	model.Testing_CreateDevice(ctx, networkId, deviceId, clientId, "daemon", "limits")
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
	byJwt := session.NewByJwt(networkId, userId, "limits", false, false).Client(deviceId, clientId)
	// a member's credential names the membership, but where that is the user's own id
	if memberId != userId {
		byJwt.MemberId = &memberId
	}
	return "Bearer " + byJwt.Testing_Sign()
}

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
			// a grace stands only for a network that moved its hosted log home (owner decision 1493)
			model.Testing_SetNetworkLogMovedInTx(ctx, tx, networkId, server.NowUtc().AddDate(-1, 0, 0))
			model.StartNetworkDowngradeGraceInTx(ctx, tx, networkId, end)
			_, err := model.SetNetworkDowngradeGraceKindInTx(ctx, tx, networkId, model.NetworkDowngradeGraceKindLapse)
			server.Raise(err)
		})
		device := func(tagged bool) string {
			return testSidecarLimitsDevice(ctx, networkId, userId, userId, tagged)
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

// A Team's paid seats are answered to its Owner's device alone and only where it asks for them, so what every device reads
// every few seconds counts none.
func TestSidecarLimitsNameTheTeamsSeatsWhereAsked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer model.Testing_SetTeamPrices(model.Testing_TeamPrices{BaseUsd: 10, SeatUsd: 10, IncludedSeats: 3})()
		_, restore := model.Testing_InMemoryNetworkNameSearch(ctx)
		defer restore()
		personalId, userId := server.NewId(), server.NewId()
		label := strings.ReplaceAll(personalId.String()[24:], "-", "")
		model.Testing_CreateNetwork(ctx, personalId, "seats-"+label, userId)
		personal := session.Testing_CreateClientSession(ctx, &session.ByJwt{NetworkId: personalId, UserId: userId, NetworkName: "seats-" + label})
		team, err := model.Testing_CreateNetworkTeamBeside(&model.CreateNetworkTeamArgs{NetworkName: "seats-team-" + label}, personal)
		if err != nil || team.Error != nil {
			t.Fatalf("the team: %v %+v", err, team)
		}
		startTime, endTime := server.NowUtc().Add(-24*time.Hour), server.NowUtc().Add(30*24*time.Hour)
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := model.AddTeamGrantInTx(ctx, tx, *team.NetworkId, startTime, endTime, 0)
			server.Raise(err)
			server.Raise(model.PutTeamSeatInTx(ctx, tx, &model.TeamSeat{
				Market: model.SubscriptionMarketStripe, SubscriptionRef: "sub_synthetic_" + label, NetworkId: *team.NetworkId,
				BaseSeatCount: 3, SeatCount: 3, NextSeatCount: 3, Renews: true,
				StartTime: startTime, PeriodStartTime: startTime, PeriodEndTime: endTime,
			}))
		})
		model.UpdateProNetwork(ctx, *team.NetworkId)
		const asked = "/sidecar/limits?team_seats=true"
		owner := testSidecarLimitsDevice(ctx, *team.NetworkId, userId, *team.MemberId, false)
		status, limits, fields := testSidecarLimitsCallAt(t, ctx, owner, asked)
		connect.AssertEqual(t, status, http.StatusOK)
		connect.AssertEqual(t, limits.Limits != nil, true)
		connect.AssertEqual(t, string(fields["team_seats"]), `{"limit":3,"used":1}`)
		for name, call := range map[string][2]string{
			"unasked":         {owner, "/sidecar/limits"},
			"a tagged device": {testSidecarLimitsDevice(ctx, *team.NetworkId, userId, *team.MemberId, true), asked},
			"no Team":         {testSidecarLimitsDevice(ctx, personalId, userId, userId, false), asked},
		} {
			status, _, fields := testSidecarLimitsCallAt(t, ctx, call[0], call[1])
			connect.AssertEqual(t, status, http.StatusOK)
			if raw, ok := fields["team_seats"]; ok {
				t.Errorf("%s reads the seats %s", name, raw)
			}
		}
	})
}
