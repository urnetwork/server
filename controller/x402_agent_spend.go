// Enforce the agent and network limits at admission. An accepted authorization
// remains held until a posted purchase or a definitive failure replaces it.

package controller

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	sidecarcontroller "github.com/urnetwork/sidecar/controller"
	sidecarmodel "github.com/urnetwork/sidecar/model"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/core"
	"github.com/urnetwork/server/model"
)

// A payment's signed payload is its natural operation key. Normalize the json
// before hashing so a transport resend with different whitespace still matches.
// Neither the payment nor a wallet address is kept in the spending table.
func x402AgentSpend(networkId server.Id, key *server.Id, sku *X402Sku, payment string, resource string) (*model.AgentSpend, *x402Payment, error) {
	if key == nil && sku.Kind != X402SkuKindComputeCredit {
		return nil, nil, nil
	}
	decoded, err := x402DecodePayment(payment)
	if err != nil {
		return nil, nil, &X402PaymentError{Status: http.StatusBadRequest, Message: x402MalformedText(err)}
	}
	var raw json.RawMessage
	if decoded.v1 != nil {
		raw = decoded.v1.Payload
	} else {
		raw = decoded.v2.Payload
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var fields map[string]any
	if err := decoder.Decode(&fields); err != nil {
		return nil, nil, err
	}
	normalized, err := json.Marshal(fields)
	if err != nil {
		return nil, nil, err
	}
	id := sha256.Sum256(normalized)
	// Bind an authorization to the work and the accepted protocol. Never
	// persist a request url, which could include caller-supplied data.
	binding, err := json.Marshal([]any{resource, decoded.version, decoded.network, decoded.scheme, sku.Quantity})
	if err != nil {
		return nil, nil, err
	}
	fingerprint := sha256.Sum256(binding)
	request := &model.AgentSpend{
		Id: id[:], Fingerprint: fingerprint[:], NetworkId: networkId, ApiKeyId: key, Kind: model.AgentSpendPayment,
		SkuId: sku.SkuId, AmountNanoUsd: model.UsdToNanoCents(sku.PriceUsd),
	}
	if sku.Kind == X402SkuKindComputeCredit {
		request.CreditNanoUsd = model.UsdToNanoCents(sku.CreditUsd)
	}
	return request, decoded, nil
}

// An exact authorization carries the sender. Reuse it only when the
// facilitator confirmed it. The table never needs a copy of the address.
func x402AuthorizationFrom(decoded *x402Payment) string {
	var payload json.RawMessage
	if decoded.v1 != nil {
		payload = decoded.v1.Payload
	} else {
		payload = decoded.v2.Payload
	}
	var signed struct {
		Authorization struct {
			From string `json:"from"`
		} `json:"authorization"`
	}
	if err := json.Unmarshal(payload, &signed); err != nil {
		return ""
	}
	return signed.Authorization.From
}

// An in-flight retry must not reach the facilitator. A completed retry must
// get its receipt even when the payment consumed the last of the allowance.
func x402AgentSpendReply(ctx context.Context, request *model.AgentSpend, sku *X402Sku, decoded *x402Payment, previous *model.AgentSpend, refusal string) (*X402PurchaseResult, error) {
	if refusal == model.AgentSpendConflict {
		return nil, &X402PaymentError{Status: http.StatusConflict, Reason: x402SettleTransactionUsedReason, Message: x402SettleTransactionUsedMessage}
	}
	if refusal != "" {
		message := "The network is at its limit of compute credit. Nothing was charged."
		if request.ApiKeyId != nil && (refusal == model.AgentKeyRefusalSpendCap || refusal == model.AgentKeyRefusalPaymentCap || refusal == model.AgentKeyRefusalRevoked) {
			message = model.AgentKeyRefusalMessage(ctx, *request.ApiKeyId, refusal)
		}
		return nil, &X402PaymentError{Status: http.StatusForbidden, Reason: refusal, Message: message}
	}
	if previous == nil {
		return nil, nil
	}
	switch previous.State {
	case model.AgentSpendPosted:
		var payer string
		if previous.PayerInPayment {
			payer = x402AuthorizationFrom(decoded)
		}
		return &X402PurchaseResult{
			Complete: true, SkuId: sku.SkuId, Pro: sku.Pro, ByteCount: sku.ByteCount, Kind: sku.Kind,
			Transaction: previous.TransactionId, Payer: payer, Network: previous.Chain, X402Version: decoded.version,
		}, nil
	case model.AgentSpendRefused:
		return nil, &X402PaymentError{Status: http.StatusPaymentRequired, Reason: "settlement_failed", Message: "The payment was refused."}
	default:
		return nil, &X402PaymentError{Status: http.StatusConflict, Reason: x402SettlementPending, Message: "This payment is awaiting confirmation. Do not submit another payment."}
	}
}

// The ledger's balance and load limits include credit the server has sold
// but has not yet delivered. Read under the ledger fence in this transaction.
// A delivery completed before its marker was written counts only as a lot.
func x402HeldCreditCheck(ctx context.Context, tx server.PgTx, request *model.AgentSpend, now time.Time) string {
	deps := x402ComputeCreditDepsOf(nil)
	env, db := deps.Env(), core.DbTxOf(tx)
	var owed int64
	server.Raise(tx.QueryRow(ctx, `
        SELECT COALESCE(SUM(credit),0)
        FROM (
            SELECT credit_nano_usd AS credit FROM agent_spend
            WHERE network_id=$1 AND state NOT IN ('posted','refused')
            UNION ALL
            SELECT compute_credit_nano_usd FROM x402_purchase p
            WHERE network_id=$1 AND compute_credit_nano_usd IS NOT NULL AND ledger_credit_time IS NULL
                AND NOT EXISTS (SELECT 1 FROM compute_lot WHERE market=$2 AND market_ref=p.transaction_id)
        ) due
    `, request.NetworkId, int16(sidecarmodel.ComputeMarketX402)).Scan(&owed))
	account, err := sidecarmodel.ComputeAccountInTx(env, ctx, db, request.NetworkId)
	server.Raise(err)
	var balance int64
	if account != nil {
		balance = account.SettledNanoUsd
	}
	if deps.Ledger.BalanceCapNanoUsd-balance-owed < request.CreditNanoUsd {
		return sidecarcontroller.ComputeLimitBalanceCap.Code()
	}
	loads, err := sidecarmodel.ComputeNetworkLoadsInTx(env, ctx, db, request.NetworkId, now, deps.Ledger.NewAccountWindow)
	server.Raise(err)
	if deps.Ledger.DailyLoadNanoUsd-loads.LoadedNanoUsd-owed < request.CreditNanoUsd {
		return sidecarcontroller.ComputeLimitDailyLoad.Code()
	}
	return ""
}

// Reread all caps after verification and before a single external settlement.
func x402HoldAgentSpend(ctx context.Context, request *model.AgentSpend, sku *X402Sku, decoded *x402Payment, prepared *x402PreparedPayment) (*X402PurchaseResult, error) {
	request.SettlementTerms = x402SettledNotGrantedDetails(sku, &X402SettleResponse{Network: prepared.network}, errors.New("receipt awaiting reconciliation"))
	request.SettlementTerms["agent_spend"] = true
	request.SettlementTerms["x402_version"] = prepared.version
	request.SettlementTerms["amount"] = prepared.amount
	var previous *model.AgentSpend
	var refusal string
	ledger := request.CreditNanoUsd > 0 && x402ComputeCreditLedgerReady()
	server.Tx(ctx, func(tx server.PgTx) {
		// Interval claims take the compute fence before checking key spend.
		// Use the same order here so each can complete under contention.
		if ledger {
			if err := model.LockPaymentNetworkInTx(tx, ctx, request.NetworkId); err != nil {
				previous, refusal = nil, model.AgentKeyRefusalRevoked
				return
			}
			server.Raise(sidecarmodel.ComputeFenceInTx(x402ComputeCreditDepsOf(nil).Env(), ctx, core.DbTxOf(tx), request.NetworkId))
		}
		now := server.NowUtc()
		previous, refusal = model.ReserveAgentSpendInTx(ctx, tx, request, now, model.UsdToNanoCents(X402ComputeCreditDailyLoadUsd), func() string {
			if ledger {
				return x402HeldCreditCheck(ctx, tx, request, now)
			}
			return ""
		})
	}, server.TxReadCommitted)
	return x402AgentSpendReply(ctx, request, sku, decoded, previous, refusal)
}
