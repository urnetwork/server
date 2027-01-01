// A settlement can outlive the day or month in which the key admitted it.

package model

import (
	"bytes"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// Exercise a lost reply, duplicate confirmation, the next month and a
// definitive refusal. The original day keeps its charge after reconciliation.
func TestAgentSpendCrossesMonth(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		network, user := server.NewId(), server.NewId()
		Testing_CreateNetwork(ctx, network, "spendperiod", user)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(network, user, "spendperiod", false, false))
		limit := 5.0
		key, err := CreateApiKey(&CreateApiKeyArgs{Name: "period", Agent: &AgentKeyPolicyArgs{SpendCapMonthUsd: &limit}}, owner)
		if err != nil || key == nil || key.Error != nil {
			tb.Fatal("missing key")
		}
		amount := UsdToNanoCents(limit)
		at := time.Date(2028, 2, 29, 23, 59, 59, 0, time.UTC)
		first := &AgentSpend{Id: bytes.Repeat([]byte{1}, 32), NetworkId: network, ApiKeyId: &key.Id, Kind: AgentSpendPayment, SkuId: "compute_credit_5", AmountNanoUsd: amount, CreditNanoUsd: amount}
		reserve := func(request *AgentSpend, now time.Time) string {
			var refusal string
			var previous *AgentSpend
			server.Tx(ctx, func(tx server.PgTx) {
				previous, refusal = ReserveAgentSpendInTx(ctx, tx, request, now, amount, nil)
			}, server.TxReadCommitted)
			if previous != nil {
				tb.Fatal("duplicate spend")
			}
			return refusal
		}
		connect.AssertEqual(tb, reserve(first, at), "")
		server.Raise(RecordAgentPayment(ctx, first, AgentSpendUnknown, "", ""))
		next := *first
		next.Id = bytes.Repeat([]byte{2}, 32)
		connect.AssertEqual(tb, reserve(&next, at), AgentKeyRefusalSpendCap)
		later := at.Add(time.Second)
		connect.AssertEqual(tb, reserve(&next, later), "")
		server.Raise(RecordAgentPayment(ctx, &next, AgentSpendPending, "period-two", "base"))
		RefusePendingAgentPaymentInConn(nil, ctx, "period-two")
		connect.AssertEqual(tb, getAgentKeySpent(ctx, network, key.Id, later).dayNanoUsd, int64(0))
		server.Raise(RecordAgentPayment(ctx, first, AgentSpendPaid, "period-one", "base"))
		for range 2 {
			server.Tx(ctx, func(tx server.PgTx) {
				AddX402PurchaseInTx(ctx, tx, &X402PurchaseRecord{TransactionId: "period-one", NetworkId: network,
					SkuId: first.SkuId, AmountNanoUsd: amount, ComputeCreditNanoUsd: &amount, Chain: "base", PurchaseTime: later})
			})
		}
		connect.AssertEqual(tb, getAgentKeySpent(ctx, network, key.Id, at).dayNanoUsd, amount)
		connect.AssertEqual(tb, getAgentKeySpent(ctx, network, key.Id, later).monthNanoUsd, int64(0))
		connect.AssertEqual(tb, GetX402ComputeCreditDayNanoUsd(ctx, network, at), amount)
		connect.AssertEqual(tb, GetX402ComputeCreditDayNanoUsd(ctx, network, later), int64(0))
		next.Id = bytes.Repeat([]byte{3}, 32)
		connect.AssertEqual(tb, reserve(&next, at), AgentKeyRefusalSpendCap)
	})
}
