package controller

// What a team's network buys apart from its own plan. The Team's plan takes
// the place of Pro, so no route that starts a payment sells Pro to a team: the
// web checkout, the payment sheet, the payment intent, Gamma, Solana, the
// crypto rail and x402 all ask proRefusalForTeam, before anything is made,
// spent or shown to pay on. Data packs and compute credits are sold to a team
// as to anybody.
//
// A payment that was made already is credited whatever the network is by then:
// a store's receipt, a paid page, a balance code. A refusal there would keep
// the money and give nothing.

import (
	"context"
	"fmt"
	"net/http"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/router"
	"github.com/urnetwork/server/session"
)

// What a team reads that asks for Pro, where an app has no words of its own.
const purchaseTeamPlanMessage = "This network is a Team, and the Team's plan takes the place of Pro. You were not charged."

// Why a purchase isn't started: a `PurchaseErrorCode*` and its message.
type purchaseRefusal struct {
	Code    string
	Message string
}

// Whether the network is a team, model.NetworkIsTeam. Replaceable only by
// hermetic tests, which answer without a database. Production never mutates it.
var purchaseNetworkIsTeam func(ctx context.Context, networkId server.Id) bool = model.NetworkIsTeam

// Why the network may not buy Pro, nil where it may.
func proRefusalForTeam(ctx context.Context, networkId server.Id) *purchaseRefusal {
	if !purchaseNetworkIsTeam(ctx, networkId) {
		return nil
	}
	return &purchaseRefusal{Code: PurchaseErrorCodeTeamPlan, Message: purchaseTeamPlanMessage}
}

// Refuses a team's member without the right to its billing, 403 as the role
// gate does, for a route whose request decides what it asks of them. A
// credential of a personal network names no member and passes.
func requireMemberBilling(clientSession *session.ClientSession) error {
	byJwt := clientSession.ByJwt
	if byJwt.MemberId == nil {
		return nil
	}
	if access, ok := model.MemberRole(clientSession.Ctx, byJwt.NetworkId, *byJwt.MemberId); ok && access.Permits(model.RolePermissionBilling) {
		return nil
	}
	return fmt.Errorf("%d %s", http.StatusForbidden, router.RolePermissionRefusedMessage)
}
