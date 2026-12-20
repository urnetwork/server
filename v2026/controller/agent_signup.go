package controller

// A paid agent sign-up (sidecar DESIGN-MCP.md §51.5; AGENTS-HANDOFF.md item 2;
// D-AG-2; Q-AG-3, "free under the limit, paid skips it").
//
// `POST /auth/network-create` with `agent: true` and `agent_payment` buys a sku
// in the same flow: a Team month, a data pack or compute credit, never the Pro
// month (owner 2026-12-18: "agents don't buy UR pro. They buy teams with
// x402"; "agents can also add data packs and compute credits with x402").
//
//	no payment     answered 402 with the sku's x402 terms for this route, as a
//	               JSON body: {error, reason, sku_id, x402 (v1 terms),
//	               payment_required (v2 terms)}
//	a payment      once the sign-up's wallet challenge (or seedphrase path) is
//	               proven, and in place of the per-source limit, the paid
//	               sign-ups' daily budget is checked and the payment is
//	               verified and settled; the network is created, marked
//	               agent_only and paid, and the sku is granted to it
//
// The budget is a setting (model.AgentSignupSettings.PaidDailyMax), counted
// from network_agent across all sources, so no address is kept; a sign-up past
// it is refused before its payment settles, and counted on
// urnetwork_agent_signups_total{result="paid_budget_refused"}, the alarm's
// series. A free agent sign-up is under today's per-source limit, unchanged.
//
// A payment that settled for a sign-up whose network was then not created is
// recorded settled_not_granted with no network, which the reconciler records
// for support (destination_unresolved), and the agent is told the transaction.

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/session"
)

// The resource a paid agent sign-up's terms are bound to.
const agentSignupResource = "/auth/network-create"

// The body of a paid agent sign-up answered 402.
type agentSignupPaymentBody struct {
	Error           string                 `json:"error"`
	Reason          string                 `json:"reason,omitempty"`
	SkuId           string                 `json:"sku_id,omitempty"`
	X402            *X402PaymentRequired   `json:"x402,omitempty"`
	PaymentRequired *X402PaymentRequiredV2 `json:"payment_required,omitempty"`
}

// A paid agent sign-up's refusal: its status and its JSON body
// (router.RaiseHttpError's HttpErrorResultBody).
type agentSignupRefusal struct {
	status int
	body   *agentSignupPaymentBody
}

func (self *agentSignupRefusal) Error() string {
	return fmt.Sprintf("%d %s", self.status, self.body.Error)
}

func (self *agentSignupRefusal) HttpErrorResultBody() any {
	return self.body
}

// The refusal for a payment error, quoting terms again where x402 does.
func agentSignupRefusalOf(err error) error {
	paymentError := &X402PaymentError{}
	if !errors.As(err, &paymentError) {
		return err
	}
	body := &agentSignupPaymentBody{Error: paymentError.Message, Reason: paymentError.Reason}
	if terms := paymentError.QuotedTerms(); terms != nil {
		body.X402 = terms.V1
		body.PaymentRequired = terms.V2
		if terms.sku != nil {
			body.SkuId = terms.sku.SkuId
		}
	}
	status := paymentError.Status
	if status/100 != 4 {
		// a facilitator or grant failure is still the sign-up's refusal: no
		// network was created
		status = http.StatusPaymentRequired
	}
	return &agentSignupRefusal{status: status, body: body}
}

// A paid agent sign-up in flight.
type agentPaidSignup struct {
	purchase *X402PurchaseArgs
	sku      *X402Sku
	// set once the payment settled, by the paid admission
	settled *x402SettledPayment
}

// Prepares a paid agent sign-up: nil, nil for any other sign-up; an error for
// one answered before the model runs (no x402, an unknown sku, or no payment
// yet, answered 402 with the terms).
func prepareAgentPaidSignup(networkCreate *model.NetworkCreateArgs, clientSession *session.ClientSession) (*agentPaidSignup, error) {
	if !networkCreate.Agent || networkCreate.AgentPayment == nil {
		return nil, nil
	}
	if !X402Enabled() {
		return nil, errors.New("400 A paid agent sign-up needs x402, which is off.")
	}
	agentPayment := networkCreate.AgentPayment
	sku := X402SkuById(agentPayment.SkuId)
	if sku == nil {
		return nil, fmt.Errorf("400 Unknown x402 sku: %s.", agentPayment.SkuId)
	}
	// owner 2026-12-18: "agents don't buy UR pro. They buy teams with x402"
	if sku.Pro || sku.Kind == X402SkuKindPro {
		return nil, errors.New("400 Agents buy a Team month, data packs or compute credit over x402, not UR Pro.")
	}
	if sku.Kind == X402SkuKindTeamSeat {
		return nil, errors.New("400 A further seat needs a Team month: buy team_1month at sign-up.")
	}
	if agentPayment.Payment == "" {
		terms, err := X402TermsFor(agentSignupResource, sku.SkuId, fmt.Sprintf("payment required for %s", sku.SkuId))
		if err != nil {
			return nil, err
		}
		return nil, &agentSignupRefusal{
			status: http.StatusPaymentRequired,
			body: &agentSignupPaymentBody{
				Error:           fmt.Sprintf("Pay for %s and send the payment as agent_payment.payment.", sku.SkuId),
				Reason:          "payment_required",
				SkuId:           sku.SkuId,
				X402:            terms.V1,
				PaymentRequired: terms.V2,
			},
		}
	}

	paid := &agentPaidSignup{
		purchase: &X402PurchaseArgs{SkuId: sku.SkuId, Network: agentPayment.Network},
		sku:      sku,
	}
	payment := agentPayment.Payment
	networkCreate.SetAgentPaidAdmission(func(ctx context.Context) error {
		settings := model.GetAgentSignupSettings()
		if 0 < settings.PaidDailyMax && settings.PaidDailyMax <= model.CountPaidAgentSignupsDay(ctx, server.NowUtc()) {
			model.CountAgentSignup(model.AgentSignupResultPaidBudgetRefused)
			glog.Errorf("[agent]paid agent sign-ups reached today's budget of %d; refusing until the next UTC day\n", settings.PaidDailyMax)
			return &agentSignupRefusal{
				status: http.StatusTooManyRequests,
				body:   &agentSignupPaymentBody{Error: "Paid agent sign-ups are at today's budget. Nothing was charged; try again after 00:00 UTC.", Reason: "paid_signup_budget"},
			}
		}
		settled, err := x402SettlePayment(ctx, nil, payment, paid.purchase, sku, agentSignupResource)
		if err != nil {
			model.CountAgentSignup(model.AgentSignupResultPaidPaymentRefused)
			return agentSignupRefusalOf(err)
		}
		paid.settled = settled
		return nil
	})
	return paid, nil
}

// Grants a paid agent sign-up's sku to its new network, once the network
// committed; or, when the payment settled and no network was made, records the
// payment for support and says so.
func finishAgentPaidSignup(paid *agentPaidSignup, result *model.NetworkCreateResult, clientSession *session.ClientSession) error {
	if paid == nil || paid.settled == nil {
		return nil
	}
	ctx := clientSession.Ctx
	settleResponse := paid.settled.settleResponse
	if result == nil || result.Network == nil {
		glog.Errorf(
			"[agent]SETTLED BUT NO NETWORK sku=%s tx=%s network=%s: the sign-up failed after its payment settled\n",
			paid.sku.SkuId, settleResponse.Transaction, settleResponse.Network,
		)
		details := x402SettledNotGrantedDetails(paid.sku, settleResponse, errors.New("the agent sign-up's network was not created"))
		if err := addPaymentReconciliationEvent(nil, ctx, &model.PaymentReconciliationEvent{
			RunId:    server.NewId(),
			Store:    model.SubscriptionMarketX402,
			Action:   model.PaymentReconcileActionSettledNotGranted,
			Evidence: settleResponse.Transaction,
			Details:  details,
		}); err != nil {
			glog.Errorf("[agent]settled sign-up payment %s could not be recorded: %s\n", settleResponse.Transaction, err)
		}
		return fmt.Errorf(
			"409 The payment settled (transaction %s on %s) but the network was not created. Do not pay again: write to support@ur.io with the transaction.",
			settleResponse.Transaction, settleResponse.Network,
		)
	}

	networkId := result.Network.NetworkId
	purchase := &model.NetworkCreateAgentPurchase{
		SkuId:       paid.sku.SkuId,
		Transaction: settleResponse.Transaction,
		Network:     settleResponse.Network,
	}
	if _, err := x402GrantSettledPayment(ctx, networkId, paid.purchase, paid.settled); err != nil {
		// recorded for the reconciler by the grant (x402GrantSettled); the
		// network stands
		glog.Errorf("[agent]paid sign-up %s: the grant of %s failed after settlement: %s\n", networkId, paid.sku.SkuId, err)
	} else {
		purchase.Granted = true
	}
	result.AgentPurchase = purchase
	return nil
}
