package controller

// An x402 compute credit in the ledger (sidecar DESIGN-MCP.md §51.8; DESIGN-COMPUTE §48.7, §48.8; D-AG-10; Q-AG-8;
// AGENTS-HANDOFF.md item 8).
//
// Server main sells compute_credit_<N>, N $5 steps, by x402 (track A's controller/x402_agent_skus.go on
// feat/agents-accounts-1218), and with no ledger there keeps each settled credit in its x402_purchase record until a
// ledger takes it (X402ComputeCreditDeliver, ListX402ComputeCreditsPending, MarkX402ComputeCreditLedgered). This branch
// links the ledger, so at the forward merge main's seam is set to X402ComputeCreditToLedger, and its drain calls the
// same for each credit still waiting:
//
//	X402ComputeCreditCheck     before payment, beside main's own checks: the network's daily load and balance cap
//	                           (sidecar/controller's ComputeX402Check); never the new-account limits
//	X402ComputeCreditToLedger  after settlement: one lot of market x402 a settlement transaction, however often it is
//	                           delivered (ComputeX402Credit); a network deleted since its payment is credited nothing
//
// The hosted MCP and the MCP enclave's endpoint ask sidecar/controller's ComputeX402OfferFor what a short call is
// offered, then answer 402 with main's terms for compute_credit_<Steps> (X402ComputeCreditOfferFor there).

import (
	"context"
	"errors"

	operator "github.com/urnetwork/operator-core"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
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
