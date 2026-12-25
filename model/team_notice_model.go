package model

import (
	"context"
	"encoding/json"
	"time"

	"github.com/urnetwork/server"
)

// The mails a Team's plan owes (DESIGN.md 20.9; owner decisions 922, 930, 934), written in the
// transaction of the change that owes them and sent from the account message outbox. The money's go
// to the Team's Owners and Billing admins, as its failed payments do (GetTeamBillingRecipientsInTx).
// controller/team_notice.go renders them.

const (
	// somebody joined while every paid seat was taken
	TeamSeatWaitTemplateName = "team_seat_wait"
	// the person who waited has a seat
	TeamSeatReadyTemplateName = "team_seat_ready"
	// a store's subscription did not renew
	TeamStoreRenewalTemplateName = "team_store_renewal"
	// the plan has ended and the network is on Community
	TeamPlanEndedTemplateName = "team_plan_ended"
)

// Somebody waits for a seat.
type TeamSeatWait struct {
	NetworkName string `json:"network_name"`
	// the address of the one who waits; empty when the IdP verified none
	Address string `json:"address,omitempty"`
}

// The one who waited can start.
type TeamSeatReady struct {
	NetworkName string `json:"network_name"`
}

// A store's subscription of a Team did not renew.
type TeamStoreRenewal struct {
	NetworkName string             `json:"network_name"`
	Market      SubscriptionMarket `json:"market"`
	// when the plan ends unless it is paid
	EndTime time.Time `json:"end_time"`
}

// The Team's plan has ended.
type TeamPlanEnded struct {
	NetworkName string    `json:"network_name"`
	EndTime     time.Time `json:"end_time"`
	// until when what the Team stored on URnetwork's servers stays readable, nil when no day is
	// set for its end
	StorageEndTime *time.Time `json:"storage_end_time,omitempty"`
	// it stays there and is paid from the network's credits
	StorageOnCredits bool `json:"storage_on_credits,omitempty"`
}

// One notice, to each address once: key names the change that owes it.
func addTeamNoticeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, templateName string, key string, addresses []string, notice any) {
	if len(addresses) == 0 {
		return
	}
	noticeJson, err := json.Marshal(notice)
	server.Raise(err)
	argsList := []*AccountMessageArgs{}
	for _, address := range addresses {
		argsList = append(argsList, &AccountMessageArgs{
			Key:          networkId.String() + "/" + key + "/" + address,
			NetworkId:    &networkId,
			UserAuth:     address,
			TemplateName: templateName,
			TemplateJson: string(noticeJson),
		})
	}
	AddAccountMessagesInTx(ctx, tx, argsList)
}

func teamNoticeNetworkNameInTx(ctx context.Context, tx server.PgTx, networkId server.Id) (networkName string) {
	result, err := tx.Query(ctx, `SELECT network_name FROM network WHERE network_id = $1`, networkId)
	server.WithPgResult(result, err, func() {
		if result.Next() {
			server.Raise(result.Scan(&networkName))
		}
	})
	return
}

func addTeamSeatWaitNoticeInTx(ctx context.Context, tx server.PgTx, networkId server.Id, memberId server.Id, address string, now time.Time) {
	addTeamNoticeInTx(
		ctx,
		tx,
		networkId,
		TeamSeatWaitTemplateName,
		memberId.String(),
		GetTeamBillingRecipientsInTx(ctx, tx, []server.Id{networkId})[networkId],
		&TeamSeatWait{NetworkName: teamNoticeNetworkNameInTx(ctx, tx, networkId), Address: address},
	)
}

func addTeamSeatReadyNoticeInTx(ctx context.Context, tx server.PgTx, member *AdmittedTeamMember) {
	if member.Email == nil || member.Pending {
		// an admin's device still has to admit who came by the IdP
		return
	}
	addTeamNoticeInTx(
		ctx,
		tx,
		member.NetworkId,
		TeamSeatReadyTemplateName,
		member.MemberId.String(),
		[]string{*member.Email},
		&TeamSeatReady{NetworkName: teamNoticeNetworkNameInTx(ctx, tx, member.NetworkId)},
	)
}

// A store said that the Team's renewal failed, or its paid period ended with no renewal: tells the
// Owners and Billing admins once a period.
func AddTeamStoreRenewalNoticeInTx(ctx context.Context, tx server.PgTx, seat *TeamSeat, endTime time.Time) {
	addTeamNoticeInTx(
		ctx,
		tx,
		seat.NetworkId,
		TeamStoreRenewalTemplateName,
		string(seat.Market)+"/"+seat.SubscriptionRef+"/"+seat.PeriodEndTime.UTC().Format(time.RFC3339),
		GetTeamBillingRecipientsInTx(ctx, tx, []server.Id{seat.NetworkId})[seat.NetworkId],
		&TeamStoreRenewal{
			NetworkName: teamNoticeNetworkNameInTx(ctx, tx, seat.NetworkId),
			Market:      seat.Market,
			EndTime:     endTime.UTC(),
		},
	)
}

// Tells the Owners and Billing admins of each Team whose last seats ended in (after, now], and
// which no subscription bills now, that its plan has ended: once an end, on the day it ends.
// Returns the networks told.
func NoticeEndedTeamPlans(ctx context.Context, after time.Time, now time.Time) (networkIds []server.Id) {
	if !server.SidecarMg6Linked() {
		return nil
	}
	type endedPlan struct {
		networkId server.Id
		endTime   time.Time
	}
	ended := []*endedPlan{}
	server.Db(ctx, func(conn server.PgConn) {
		result, err := conn.Query(
			ctx,
			`
				SELECT network_id, MAX(end_time)
				FROM team_seat
				GROUP BY network_id
				HAVING COUNT(*) = COUNT(end_time) AND $1 < MAX(end_time) AND MAX(end_time) <= $2
				ORDER BY network_id
			`,
			after.UTC(),
			now.UTC(),
		)
		server.WithPgResult(result, err, func() {
			for result.Next() {
				plan := &endedPlan{}
				server.Raise(result.Scan(&plan.networkId, &plan.endTime))
				ended = append(ended, plan)
			}
		})
	})
	for _, plan := range ended {
		server.Tx(ctx, func(tx server.PgTx) {
			if !LockTeamBillingInTx(ctx, tx, plan.networkId) {
				return
			}
			stillEnded := false
			server.Raise(tx.QueryRow(
				ctx,
				`SELECT COALESCE(COUNT(*) = COUNT(end_time) AND MAX(end_time) = $2, false) FROM team_seat WHERE network_id = $1`,
				plan.networkId,
				plan.endTime.UTC(),
			).Scan(&stillEnded))
			if !stillEnded {
				// bought or renewed since the read
				return
			}
			if _, tier := loadNetworkTierAtWithConn(ctx, tx, plan.networkId, now); tier.tier == NetworkTierTeam {
				// a grant of its own runs on
				return
			}
			stores := false
			var graceEndTime *time.Time
			result, err := tx.Query(ctx, `SELECT grace_end_time FROM network_quota_state WHERE network_id = $1 AND 0 < stored_byte_count`, plan.networkId)
			server.WithPgResult(result, err, func() {
				if result.Next() {
					stores = true
					server.Raise(result.Scan(&graceEndTime))
				}
			})
			onCredits := stores && networkStorageOnCreditsInTx(ctx, tx, plan.networkId)
			if onCredits {
				// a day set before can stand here until the hourly pass clears it
				graceEndTime = nil
			}
			addTeamNoticeInTx(
				ctx,
				tx,
				plan.networkId,
				TeamPlanEndedTemplateName,
				plan.endTime.UTC().Format(time.RFC3339),
				GetTeamBillingRecipientsInTx(ctx, tx, []server.Id{plan.networkId})[plan.networkId],
				&TeamPlanEnded{
					NetworkName:      teamNoticeNetworkNameInTx(ctx, tx, plan.networkId),
					EndTime:          plan.endTime.UTC(),
					StorageEndTime:   graceEndTime,
					StorageOnCredits: onCredits,
				},
			)
			networkIds = append(networkIds, plan.networkId)
		}, server.TxReadCommitted)
	}
	return
}
