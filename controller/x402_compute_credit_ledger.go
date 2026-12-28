package controller

// An x402 compute credit in the ledger (sidecar DESIGN-MCP.md §51.8; DESIGN-COMPUTE §48.7, §48.8; D-AG-10; Q-AG-8;
// AGENTS-HANDOFF.md item 8).
//
// x402_agent_skus.go sells compute_credit_<N>, N $5 steps, by x402, and keeps each settled credit in its x402_purchase
// record until the ledger takes it:
//
//	X402ComputeCreditCheck     before payment, beside the sku's own checks: the network's daily load and balance cap
//	                           (sidecar/controller's ComputeX402Check); never the new-account limits
//	X402ComputeCreditToLedger  after settlement: one lot of market x402 a settlement transaction, however often it is
//	                           delivered (ComputeX402Credit); a network deleted since its payment is credited nothing
//	X402ComputeCreditDrain     the reconciler's: every credit still waiting, a grant's in a process without the ledger
//	                           (x402ComputeCreditLedgerReady) and one whose delivery failed
//
// The hosted MCP and the MCP enclave's endpoint ask sidecar/controller's ComputeX402OfferFor what a short call is
// offered, then answer 402 with the terms for compute_credit_<Steps> (X402ComputeCreditOfferFor).

import (
	"context"
	"errors"

	"github.com/urnetwork/glog"
	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// What the x402 credit path reads the ledger with. A field left nil takes the process's own: operator's global Env,
// the default settings and MG-C1 linked.
type X402ComputeCreditDeps struct {
	Env    func() operator.Env
	Ledger *sidecarmodel.ComputeLedgerSettings
	// Whether this binary links MG-C1: false credits nothing, answering errX402ComputeCreditInactive, so the credit
	// waits in its purchase record.
	Active func() bool
}

var errX402ComputeCreditInactive = errors.New("x402 compute credit: this binary links no compute ledger (MG-C1)")

func x402ComputeCreditDepsOf(deps *X402ComputeCreditDeps) X402ComputeCreditDeps {
	filled := X402ComputeCreditDeps{}
	if deps != nil {
		filled = *deps
	}
	if filled.Env == nil {
		filled.Env = operator.GlobalEnv
	}
	if filled.Ledger == nil {
		filled.Ledger = sidecarmodel.DefaultComputeLedgerSettings()
	}
	if filled.Active == nil {
		filled.Active = server.SidecarMgC1Linked
	}
	return filled
}

// Whether networkId may buy amountNanoUsd of credit by x402 now, before payment: the refusal's code, balance_cap or
// daily_limit, where the ledger's limits refuse it.
func X402ComputeCreditCheck(ctx context.Context, deps *X402ComputeCreditDeps, networkId server.Id, amountNanoUsd int64) (allowed bool, code string, returnErr error) {
	filled := x402ComputeCreditDepsOf(deps)
	if !filled.Active() {
		return false, "", errX402ComputeCreditInactive
	}
	answer, err := sidecarcontroller.ComputeX402Check(filled.Env(), ctx, filled.Ledger, networkId, amountNanoUsd)
	if err != nil {
		return false, "", err
	}
	return answer.Allowed, answer.Code(), nil
}

// Credits a settled x402 purchase of credit to networkId's balance: credited false for a settlement credited before.
// A network deleted since its payment is credited nothing, gone true, and the caller records the settlement for
// support, as a settled payment that could not be granted is.
func X402ComputeCreditToLedger(ctx context.Context, deps *X402ComputeCreditDeps, networkId server.Id, settlementId string, amountNanoUsd int64) (credited bool, gone bool, returnErr error) {
	filled := x402ComputeCreditDepsOf(deps)
	if !filled.Active() {
		return false, false, errX402ComputeCreditInactive
	}
	answer, err := sidecarcontroller.ComputeX402Credit(filled.Env(), ctx, filled.Ledger, &sidecarcontroller.ComputeX402CreditRequest{
		NetworkId:     networkId,
		SettlementId:  settlementId,
		AmountNanoUsd: amountNanoUsd,
	})
	if errors.Is(err, sidecarcontroller.ErrComputeAccountClosed) {
		return false, true, nil
	}
	if err != nil {
		return false, false, err
	}
	return answer.Credited, false, nil
}

// Whether this process has the ledger: its binary links MG-C1, and its main set operator's global Env, as api's, all's
// and taskworker's do.
func x402ComputeCreditLedgerReady() bool {
	if !server.SidecarMgC1Linked() {
		return false
	}
	_, err := operator.GlobalEnv().Db()
	return err == nil
}

// Writes credit as its lot. A network deleted since its payment is credited nothing: the settlement is recorded for
// support, as a compute credits payment that names no network is, and waits no longer.
func x402ComputeCreditDeliverToLedger(ctx context.Context, credit *model.X402ComputeCredit) error {
	_, gone, err := X402ComputeCreditToLedger(ctx, nil, credit.NetworkId, credit.TransactionId, credit.AmountNanoUsd)
	if err != nil || !gone {
		return err
	}
	return addPaymentReconciliationEvent(nil, ctx, &model.PaymentReconciliationEvent{
		RunId:     server.NewId(),
		Store:     model.SubscriptionMarketX402,
		NetworkId: &credit.NetworkId,
		Action:    model.PaymentReconcileActionCreditUnfulfillable,
		Evidence:  credit.TransactionId,
		Details:   map[string]any{"sku_id": X402SkuComputeCreditConfigKey, "reason": "account_closed", "leg": "credit"},
	})
}

// Writes every compute credit still waiting as its lot, the oldest first and at most the sweep's batch, and answers how
// many. Nothing where the process has no ledger. A failure is logged, and the next drain tries again.
func X402ComputeCreditDrain(ctx context.Context) (credited int) {
	if !x402ComputeCreditLedgerReady() {
		return 0
	}
	server.HandleError(func() {
		for _, credit := range model.ListX402ComputeCreditsPending(ctx, x402ComputeSettings.SweepBatchCount) {
			if err := x402ComputeCreditDeliverToLedger(ctx, credit); err != nil {
				glog.Errorf("[x402]compute credit %s waits for the ledger: %s\n", credit.TransactionId, err)
				continue
			}
			model.MarkX402ComputeCreditLedgered(ctx, credit.TransactionId, server.NowUtc())
			credited += 1
		}
	}, func(err error) {
		glog.Errorf("[x402]the compute credit drain stopped: %s\n", err)
	})
	return credited
}
