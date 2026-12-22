//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// Competing enrolled devices redeem promotions through the live compute API.

package sidecare2e

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/urnetwork/sidecar"
)

type computePromoResult struct {
	redemption *sidecar.ComputeRedemption
	err        error
}

// Starts both API calls together, each device's with its own code, and joins them before inspecting the ledger.
func redeemComputePromoTogether(ctx context.Context, codes [2]string, clients [2]*sidecar.ComputeClient) [2]computePromoResult {
	var ready, done sync.WaitGroup
	ready.Add(len(clients))
	start := make(chan struct{})
	var results [2]computePromoResult
	for index, client := range clients {
		done.Go(func() {
			ready.Done()
			<-start
			results[index].redemption, results[index].err = client.Redeem(ctx, codes[index])
		})
	}
	ready.Wait()
	close(start)
	done.Wait()
	return results
}

// Reads the exact credit and its lot through the same enrolled device.
func (self *computeLedgerWorld) checkPromoCredit(ctx context.Context, client *sidecar.ComputeClient, redemption *sidecar.ComputeRedemption, amount int64) {
	self.t.Helper()
	want, version := int64(0), uint64(0)
	if redemption != nil {
		want, version = amount, 1
		if redemption.LotId == (sidecar.Id{}) || redemption.CreditNanoUsd != amount ||
			!redemption.ExpireTime.Equal(self.clock.Now().Add(self.settings.PromoLapse)) {
			self.t.Fatalf("the promotion returned %+v, want one lot for %d", redemption, amount)
		}
	}
	balance, err := client.Balance(ctx)
	if err != nil || balance.PromoNanoUsd != want || balance.BalanceNanoUsd != want || balance.AvailableNanoUsd != want ||
		balance.HeldNanoUsd != 0 || balance.Version != version {
		self.t.Fatalf("balance after concurrent redemption: %+v, %v, want %d at version %d", balance, err, want, version)
	}
	statement, err := client.Statement(ctx, self.clock.Now().UTC().Format("2006-01"))
	if err != nil || len(statement.Lots) != int(version) || len(statement.Rows) != 0 {
		self.t.Fatalf("statement after concurrent redemption: %+v, %v, want %d lots", statement, err, version)
	}
	if redemption != nil {
		lot := statement.Lots[0]
		if lot.LotId != redemption.LotId || lot.Market != sidecar.ComputeMarketPromotion || lot.AmountNanoUsd != want || lot.RemainingNanoUsd != want {
			self.t.Fatalf("statement promotion lot %+v does not match the redemption", lot)
		}
	}
}

// Same-network requests share a redemption. Across two eligible networks a
// single-use code credits exactly one, whichever request claims it first.
func TestComputePromoConcurrentRedemption(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		world := newComputeLedgerWorld(t)
		defer world.Close()
		world.installLedgerKeys()
		ctx, cancel := world.StepContext(t.Context(), world.HostsSettings().CaseTimeout)
		defer cancel()
		amount := 3 * computeLedgerCredit
		shared := world.addNetwork(ctx, "promo-device-race", 2, nil)
		sharedClients := [2]*sidecar.ComputeClient{world.client(shared.Owner()), world.client(shared.Clients[1])}
		retryCode := world.promo(ctx, amount)
		retries := redeemComputePromoTogether(ctx, [2]string{retryCode.Code, retryCode.Code}, sharedClients)
		for index, result := range retries {
			if result.err != nil || result.redemption == nil {
				t.Fatalf("same-network request %d: %+v, %v", index, result.redemption, result.err)
			}
			world.checkPromoCredit(ctx, sharedClients[index], result.redemption, amount)
		}
		if retries[0].redemption.LotId != retries[1].redemption.LotId {
			t.Fatal("same-network requests returned different lots")
		}

		left := world.addNetwork(ctx, "promo-left", 1, nil)
		right := world.addNetwork(ctx, "promo-right", 1, nil)
		competitors := [2]*sidecar.ComputeClient{world.client(left.Owner()), world.client(right.Owner())}
		oneUse := world.promo(ctx, amount)
		results := redeemComputePromoTogether(ctx, [2]string{oneUse.Code, oneUse.Code}, competitors)
		winners := 0
		for index, result := range results {
			if result.err == nil && result.redemption != nil {
				winners++
			} else {
				requireComputeRefusal(t, result.err, http.StatusConflict, sidecar.ComputeRefusalCodeEnded)
				if result.redemption != nil {
					t.Fatal("refused network received a lot")
				}
			}
			world.checkPromoCredit(ctx, competitors[index], result.redemption, amount)
		}
		if winners != 1 {
			t.Fatalf("a one-use code credited %d networks, want one", winners)
		}
	})
}
