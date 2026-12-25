//go:build sidecar_pending

package controller

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The job alone brings what no event does: the seat a removed member left, to who waited; and a run
// again changes nothing.
func TestRefreshTeamSeatsGivesAFreedSeat(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		newTeamStripeTestEnv(t)
		networkId, clientSession := newTeamStripeTestNetwork(t, ctx)
		now := server.NowUtc()
		server.Tx(ctx, func(tx server.PgTx) {
			_, err := model.AddTeamGrantInTx(ctx, tx, networkId, now.Add(-time.Hour), now.Add(30*24*time.Hour), 0)
			server.Raise(err)
			server.Raise(model.PutTeamSeatInTx(ctx, tx, &model.TeamSeat{
				Market: model.SubscriptionMarketStripe, SubscriptionRef: "sub_synthetic_job", NetworkId: networkId,
				BaseSeatCount: 3, SeatCount: 3, NextSeatCount: 3, Renews: true,
				StartTime: now.Add(-time.Hour), PeriodStartTime: now.Add(-time.Hour), PeriodEndTime: now.Add(30 * 24 * time.Hour),
			}))
		})
		model.UpdateProNetwork(ctx, networkId)
		for index := range 3 {
			testAddTeamMember(t, ctx, networkId, model.NetworkMemberRoleMember, index)
		}
		// one more came last and waits
		waitingMemberId, _ := testAddTeamMember(t, ctx, networkId, model.NetworkMemberRoleMember, 3)
		testSetTeamMemberWaiting(ctx, networkId, waitingMemberId, now)
		run := func() *RefreshTeamSeatsResult {
			t.Helper()
			result, err := RefreshTeamSeats(&RefreshTeamSeatsArgs{}, clientSession)
			connect.AssertEqual(t, err, nil)
			return result
		}
		seats := model.GetTeamSeats(ctx, networkId, now)
		connect.AssertEqual(t, seats.Paid, int64(3))
		connect.AssertEqual(t, seats.Used, int64(3))
		connect.AssertEqual(t, seats.Waiting, int64(1))
		connect.AssertEqual(t, run().AdmittedCount, 0)
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `
				DELETE FROM network_member
				WHERE member_id = (SELECT member_id FROM network_member WHERE network_id = $1 AND role = 'member' AND member_id <> $2 LIMIT 1)
			`, networkId, waitingMemberId))
		})
		connect.AssertEqual(t, run().AdmittedCount, 1)
		connect.AssertEqual(t, model.GetNetworkMember(ctx, waitingMemberId).Pending, false)
		connect.AssertEqual(t, run().AdmittedCount, 0)
	})
}
