// Concurrent purchases at the public handler, using a local facilitator.

package controller

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	sidecarcontroller "github.com/urnetwork/sidecar/controller"
)

// Keep the first settlement open until a second, independently approved job
// tries to use the same remaining allowance. No funds move in this fixture.
func TestX402AgentSharedSpend(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		var count atomic.Int32
		var entered, release chan struct{}
		mock := x402SettleOnceTestFacilitator(tb, func() string {
			n := count.Add(1)
			if n%2 == 1 {
				close(entered)
				<-release
			}
			return fmt.Sprintf("{\"success\":true,\"transaction\":\"0x%064x\",\"network\":\"base\"}", n)
		})
		x402AgentTestDbConfig(tb, mock)
		for i, bucket := range []string{"day", "month", "network"} {
			network, user := server.NewId(), server.NewId()
			name := "spend" + bucket
			model.Testing_CreateNetwork(ctx, network, name, user)
			owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(network, user, name, false, false))
			testComputeSpendableSale.open(network)
			allowance := 5.0
			policy := &model.AgentKeyPolicyArgs{PaymentCapUsd: &allowance}
			switch bucket {
			case "day":
				policy.SpendCapDayUsd = &allowance
			case "month":
				policy.SpendCapMonthUsd = &allowance
			case "network":
				// Leave room for exactly one more load at the network limit.
				credit := model.UsdToNanoCents(X402ComputeCreditDailyLoadUsd - allowance)
				server.Tx(ctx, func(tx server.PgTx) {
					model.AddX402PurchaseInTx(ctx, tx, &model.X402PurchaseRecord{
						NetworkId: network, TransactionId: "0x" + strings.Repeat("d3", 32),
						AmountNanoUsd: credit, ComputeCreditNanoUsd: &credit,
						SkuId: "compute_credit_5", Chain: "base", PurchaseTime: server.NowUtc(),
					})
				})
			}
			firstKey, err := model.CreateApiKey(&model.CreateApiKeyArgs{Name: "first", Agent: policy}, owner)
			if err != nil || firstKey == nil || firstKey.Error != nil {
				tb.Fatal("first key missing")
			}
			secondKey := firstKey
			if bucket == "network" {
				secondKey, err = model.CreateApiKey(&model.CreateApiKeyArgs{Name: "second", Agent: policy}, owner)
				if err != nil || secondKey == nil || secondKey.Error != nil {
					tb.Fatal("second key missing")
				}
			}
			entered, release = make(chan struct{}), make(chan struct{})
			unlock := sync.OnceFunc(func() { close(release) })
			defer unlock()
			base := int32(2 * i)
			count.Store(base)
			payment := x402AgentTestPayment(tb, "5000000")
			first := make(chan int, 1)
			go func() { first <- x402AgentTestPay(tb, firstKey.ApiKey, "compute_credit_5", payment).Code }()
			select {
			case <-entered:
			case code := <-first:
				tb.Fatalf("%s first job ended before confirmation with %d", bucket, code)
			case <-time.After(20 * time.Second):
				tb.Fatalf("%s first job did not reach the local facilitator", bucket)
			}
			second := x402AgentTestBuy(tb, secondKey.ApiKey, "compute_credit_5", "5000000")
			unlock()
			if code := <-first; code != http.StatusOK || second.Code != http.StatusForbidden || count.Load() != base+1 {
				tb.Errorf("%s first %d, second %d, confirmed %d", bucket, code, second.Code, count.Load()-base)
			}
			retry := x402AgentTestPay(tb, firstKey.ApiKey, "compute_credit_5", payment)
			if retry.Code != http.StatusOK || count.Load() != base+1 {
				tb.Errorf("%s same payment retry %d, confirmed %d", bucket, retry.Code, count.Load()-base)
			}
			read, err := model.GetApiKeyUsage(&model.GetApiKeyUsageArgs{}, owner)
			if err != nil || read == nil || read.Error != nil {
				tb.Fatal("missing usage")
			}
			var total float64
			for _, day := range read.Days {
				total += day.PurchaseUsd
			}
			if total != allowance {
				tb.Errorf("%s grants %v, want %v", bucket, total, allowance)
			}
		}
	})
}

// A refused payment frees the allowance. A lost reply keeps it until the
// reconciler gets a receipt. Canceling the request once settlement starts
// cannot cancel the grant.
func TestX402AgentSpendRecovery(t *testing.T) {
	installSyntheticPro(t)
	server.DefaultTestEnv().Run(t, func(tb testing.TB) {
		ctx := tb.Context()
		testComputeSpendableOnce.Do(func() {
			sidecarcontroller.RegisterComputeSpendableService("controller_test_spendable", testComputeSpendableSale)
		})
		var attempts atomic.Int32
		mock := x402SettleOnceTestFacilitator(tb, func() string {
			switch attempts.Add(1) {
			case 1:
				return `{"success":false,"errorReason":"payment_refused"}`
			case 2:
				return "{"
			default:
				return x402SettleOnceSuccess()
			}
		})
		x402AgentTestDbConfig(tb, mock)
		network, user := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, network, "spendrecovery", user)
		testComputeSpendableSale.open(network)
		owner := session.Testing_CreateClientSession(ctx, session.NewByJwt(network, user, "spendrecovery", false, false))
		limit := 10.0
		key, err := model.CreateApiKey(&model.CreateApiKeyArgs{Name: "recovery", Agent: &model.AgentKeyPolicyArgs{SpendCapDayUsd: &limit, PaymentCapUsd: &limit}}, owner)
		if err != nil || key == nil || key.Error != nil {
			tb.Fatal("missing key")
		}
		const skuId = "compute_credit_5"
		purchase := &X402PurchaseArgs{ApiKeyId: &key.Id, SkuId: skuId}
		if w := x402AgentTestBuy(tb, key.ApiKey, skuId, "5000000"); w.Code != http.StatusPaymentRequired {
			tb.Fatalf("definitive failure returned %d", w.Code)
		}
		payment := x402AgentTestPayment(tb, "5000000")
		pay := func() int { return x402AgentTestPay(tb, key.ApiKey, skuId, payment).Code }
		if code := pay(); code != http.StatusBadGateway {
			tb.Fatalf("lost reply returned %d", code)
		}
		if code := pay(); code != http.StatusConflict || attempts.Load() != 2 {
			tb.Fatal("retried an uncertain settlement")
		}
		sku, err := x402PurchaseSku(ctx, network, purchase)
		if err != nil {
			tb.Fatal(err)
		}
		request, _, err := x402AgentSpend(network, &key.Id, sku, payment, x402PurchaseResource)
		if err != nil {
			tb.Fatal(err)
		}
		if !model.RecoverAgentPaymentsInConn(nil, ctx, server.NowUtc(), 10) {
			tb.Fatal("lost reply missing from review")
		}
		if model.CheckAgentKeySpend(ctx, network, key.Id, model.UsdToNanoCents(6)) != model.AgentKeyRefusalSpendCap {
			tb.Fatal("lost payment was released")
		}

		// An independently confirmed receipt arrives. Stop before the grant,
		// leaving the normal worker to recover the event and apply it once.
		txId := x402PendingTestTransaction(98)
		server.Raise(model.RecordAgentPayment(ctx, request, model.AgentSpendPaid, txId, "base"))
		defer disableAllReconcileStores(tb)()
		x402ReconcileHasCredentials = func() bool { return true }
		settings := DefaultPaymentReconcileSettings()
		settings.X402SettlementPendingDelay = 0
		for range 2 {
			run, err := RunPaymentReconciliationWithOptions(reconcileTestSession(tb, ctx), &PaymentReconcileRunOptions{Stores: []string{model.SubscriptionMarketX402}, Settings: settings})
			if err != nil || run.Errors != 0 {
				tb.Fatalf("reconciliation failed %v", err)
			}
		}
		if code := pay(); code != http.StatusOK || attempts.Load() != 2 || x402AgentTestPurchaseCount(tb, ctx, txId) != 1 {
			tb.Fatalf("recovered payment returned %d after %d attempts", code, attempts.Load())
		}
		caller, cancel := context.WithCancel(ctx)
		defer cancel()
		paid := x402AgentTestPayment(tb, "5000000")
		result, err := x402Purchase(caller, network, paid, purchase, x402PurchaseResource, cancel)
		if err != nil || !result.Complete || caller.Err() == nil || attempts.Load() != 3 {
			tb.Fatalf("canceled reply lost the purchase %v", err)
		}
		if w := x402AgentTestPay(tb, key.ApiKey, skuId, paid); w.Code != http.StatusOK || attempts.Load() != 3 {
			tb.Fatal("repeat settled again")
		}
		usage, err := model.GetApiKeyUsage(&model.GetApiKeyUsageArgs{}, owner)
		if err != nil || usage == nil || len(usage.Days) != 1 || usage.Days[0].PurchaseUsd != limit {
			tb.Fatal("expected two purchases on the key")
		}
	})
}
