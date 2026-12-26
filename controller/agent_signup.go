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
//	               proven, the paid sign-ups' daily budget is checked and the
//	               payment is verified, in place of the per-source limit for a
//	               sku of at least X402SkipSignupLimitMinUsd ($3), and before
//	               it for a cheaper one; the network is created, marked
//	               agent_only and paid; then the payment settles and the sku is
//	               granted to the network (settleAgentPaidSignup)
//
// The budget is a setting (model.AgentSignupSettings.PaidDailyMax), counted
// from network_agent across all sources, so no address is kept; a sign-up past
// it is refused before its payment settles, and counted on
// urnetwork_agent_signups_total{result="paid_budget_refused"}, the alarm's
// series. A free agent sign-up is under today's per-source limit, unchanged,
// and so is a paid one for a sku under the minimum (owner 2026-12-20: "Minimum
// $3 to skip limit"): data_256gib at $0.75 would otherwise buy a network past
// the limit for less than a dollar. Refused by the limit, it takes no money:
// its payment was only verified.
//
// The payment settles only once the network committed (paid means
// delivered). A sign-up that makes no network, whether refused (the wallet
// has an account, the name is taken), failed or panicked, takes no money.
// Once the money moved, there is a network to grant to: a grant that fails,
// or a panic after the settle, is recorded settled_not_granted with the
// network, and the payment reconciler grants it. Before, the payment settled
// in the admission, before the network was created, and a create that
// panicked left the payment taken with no record of it.

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/urnetwork/glog"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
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
	// set once the payment verified, by the paid admission: nothing has moved
	// yet. It settles once the network committed (settleAgentPaidSignup).
	verified *x402VerifiedPayment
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
		if agentPayment.SkuId == X402SkuProMonth {
			// owner 2026-12-18: "agents don't buy UR pro. They buy teams with x402"
			return nil, errors.New("400 " + x402NotSoldMessage())
		}
		return nil, fmt.Errorf("400 Unknown x402 sku: %s.", agentPayment.SkuId)
	}
	if sku.Kind == X402SkuKindTeamSeat {
		return nil, errors.New("400 A further seat needs a Team month: buy team_1month at sign-up.")
	}
	if sku.Kind == X402SkuKindComputeCredit {
		// for a network that is not made yet nobody can say what could spend it (x402AgentPreAuthSku)
		closed := x402ComputeSalesClosed()
		return nil, &agentSignupRefusal{
			status: closed.Status,
			body:   &agentSignupPaymentBody{Error: closed.Message, Reason: closed.Reason, SkuId: sku.SkuId},
		}
	}
	if agentPayment.Payment == "" {
		terms, err := X402TermsFor(agentSignupResource, sku.SkuId, x402WithHostedProxyNote(fmt.Sprintf("payment required for %s", sku.SkuId), sku))
		if err != nil {
			return nil, err
		}
		return nil, &agentSignupRefusal{
			status: http.StatusPaymentRequired,
			body: &agentSignupPaymentBody{
				Error:           x402WithHostedProxyNote(fmt.Sprintf("Pay for %s and send the payment as agent_payment.payment.", sku.SkuId), sku),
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
		// verified only: the payment settles once the network committed
		// (settleAgentPaidSignup), so a sign-up that makes no network, refused
		// or failed, takes no money
		verified, err := x402VerifyPayment(ctx, nil, payment, paid.purchase, sku, agentSignupResource)
		if err != nil {
			model.CountAgentSignup(model.AgentSignupResultPaidPaymentRefused)
			return agentSignupRefusalOf(err)
		}
		paid.verified = verified
		return nil
	}, x402SkuSkipsSignupLimit(sku))
	return paid, nil
}

// Settles a paid agent sign-up's verified payment once its network committed,
// and grants the sku to the network. Nothing settles for a sign-up that made
// no network: it was refused, failed or panicked before the network committed,
// and no money moved.
//
//	settled, granted         the network, with its purchase
//	settled, grant failed    the network, its purchase not granted: recorded
//	                         for the reconciler with the network, which grants
//	                         it (x402GrantSettled); a panic after the settle is
//	                         recorded the same way
//	broadcast, not confirmed the network, its purchase pending: recorded for
//	                         the network (x402RecordSettlementPending), and
//	                         granted once its chain confirms it
//	not settled              refused as the payment's failure, as before the
//	                         network existed: nothing was bought, and the
//	                         network stands unpaid and is not answered
//	another network's        the settle transaction was granted to another
//	                         network already: refused 409, as a replay
func settleAgentPaidSignup(paid *agentPaidSignup, result *model.NetworkCreateResult, clientSession *session.ClientSession) error {
	if paid == nil || paid.verified == nil || result == nil || result.Network == nil {
		return nil
	}
	networkId := result.Network.NetworkId
	sku := paid.sku
	// the money can move from the settle on, whatever the agent does
	ctx := context.WithoutCancel(clientSession.Ctx)

	settled, err := x402SettleVerifiedPayment(ctx, &networkId, paid.verified)
	if err != nil {
		if pending := x402PendingSettlement(err); pending != nil {
			model.CountAgentSignup(model.AgentSignupResultPaid)
			result.AgentPurchase = &model.NetworkCreateAgentPurchase{
				SkuId:       sku.SkuId,
				Transaction: pending.Transaction,
				Network:     pending.Network,
				Pending:     true,
			}
			return nil
		}
		model.CountAgentSignup(model.AgentSignupResultPaidPaymentRefused)
		glog.Infof("[agent]paid sign-up %s: the payment did not settle, so nothing was bought; the network is not answered: %s\n", networkId, err)
		return agentSignupRefusalOf(err)
	}
	settleResponse := settled.settleResponse
	purchase := &model.NetworkCreateAgentPurchase{
		SkuId:       sku.SkuId,
		Transaction: settleResponse.Transaction,
		Network:     settleResponse.Network,
	}

	var grantErr error
	server.HandleError(func() {
		_, grantErr = x402GrantSettledPayment(ctx, networkId, paid.purchase, settled)
	}, func(err error) {
		// paid, with the network there: the reconciler grants it
		x402RecordSettledNotGranted(ctx, networkId, sku, settleResponse, err)
		grantErr = err
	})
	if x402SettleTransactionUsedError(grantErr) {
		model.CountAgentSignup(model.AgentSignupResultPaidPaymentRefused)
		glog.Infof("[agent]paid sign-up %s: settle transaction %s is another network's; the network is not answered\n", networkId, settleResponse.Transaction)
		return agentSignupRefusalOf(grantErr)
	}
	model.CountAgentSignup(model.AgentSignupResultPaid)
	if grantErr != nil {
		// recorded for the reconciler with the network; the network stands
		glog.Errorf("[agent]paid sign-up %s: the grant of %s failed after settlement: %s\n", networkId, sku.SkuId, grantErr)
	} else {
		purchase.Granted = true
	}
	result.AgentPurchase = purchase
	return nil
}
