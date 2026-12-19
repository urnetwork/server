//go:build sidecar_pending

// QD-1797 on private PostgreSQL, with NewFakeBase supplying every token and
// every balance. The only transfer is the fixture operator's explicit action.
package computet3

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	"github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"

	"github.com/urnetwork/server/computehost"
)

// The two tables must be linked from the pending migrations, even with every rail off.
func TestComputeDirectUsdTablesLinked(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		if count := t3.queryInt(`SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=current_schema()
            AND table_name IN ('compute_direct_usd_account','compute_direct_usd_request')`); count != 2 {
			t.Fatalf("linked %d direct USD tables, want both", count)
		}
	})
}

// The reference provider's account as a synthetic USDC rail sees it. Each token
// unit is a micro-dollar, and the broker and treasury both count nano-dollars.
type computeT3DirectUsdProvider struct {
	computeservice.ComputeProviderBase
	chain   *computetest.FakeBase
	account computetest.FakeEvmAddress
}

// The reference provider charges its own API-key account.
func (self *computeT3DirectUsdProvider) Payment() computeservice.ComputeProviderPayment {
	return computeservice.ComputeProviderPayment{Method: computeservice.ComputeProviderPaymentApiKey}
}

// Convert the fake rail balance into nano-dollars for the hourly read.
func (self *computeT3DirectUsdProvider) Balance(ctx context.Context) (operator.NanoCents, error) {
	return self.chain.UsdcBalance(self.account).Int64() * 1000, ctx.Err()
}

// A real tick, an explicit synthetic operator payment recorded once, pause and
// credit, a broker race for the last dollar and a stopped account's settlement.
func TestComputeDirectUsdHourlyJobAndBroker(t *testing.T) {
	runComputeT3(t, func(t3 *computeT3) {
		ctx := t3.ctx
		clock := sidecartest.NewFakeClock(sidecartest.DefaultClockStart())
		chain, err := computetest.NewFakeBase(&computetest.FakeBaseArgs{Clock: clock})
		if err != nil {
			t.Fatal(err)
		}
		defer chain.Close()
		provider := &computeT3DirectUsdProvider{ComputeProviderBase: computeservice.ComputeProviderBase{ProviderId: computeservice.ComputeProviderIdReference},
			chain: chain, account: computetest.FakeEvmAddress{1}}
		settings := computeservice.DefaultComputeDirectUsdSettings()
		settings.Provider, settings.AccountId = provider.Id(), "private-fixture"
		const dollar = int64(1_000_000_000)
		job, err := computeservice.NewComputeDirectUsdTopUpJob(&computeservice.ComputeDirectUsdTopUpJobArgs{
			Env: t3.env, Clock: clock, Settings: settings, Provider: provider, Payment: provider.Payment(),
			Forecast: func(context.Context, time.Time) (*computeservice.ComputeTreasuryForecast, error) {
				return &computeservice.ComputeTreasuryForecast{Provider: provider.Id(), DailyNanoUsd: dollar}, nil
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		remove := work.InstallComputeJobDeps(&work.ComputeJobDeps{DirectTopUpRun: job.Run})
		defer remove()
		tick := func() {
			t.Helper()
			if _, err := work.RegisteredJob(work.ComputeJobDirectTopUp).Run(ctx, nil); err != nil {
				t.Fatal(err)
			}
		}
		stopped := false
		host := sidecartest.NewFakeHost(t.Context(), clock, nil, nil, nil)
		config := computehost.DefaultHostSettings()
		config.Compute.Providers.Environment = "local"
		payment := provider.Payment()
		config.Compute.Providers.Payments[provider.Id()] = &payment
		broker, err := computehost.NewHost(t.Context(), host.ServiceHost(), config, &computehost.HostDeps{
			SecretFile: func(string) ([]byte, error) { return nil, errors.New("no fixture credentials") },
			Env:        t3.env, DirectUsd: &computeservice.ComputeDirectUsdInstallation{Settings: settings,
				PaymentStopped: func(context.Context) (bool, error) { return stopped, nil }},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer broker.Close()
		account, err := broker.Engine().DirectUsdAccount()
		if err != nil {
			t.Fatal(err)
		}
		refuse := func(reason string) {
			t.Helper()
			if result := account.Admit(ctx, sidecar.NewId(), dollar); result == nil || result.Reason != reason {
				t.Fatalf("want %s, got %+v", reason, result)
			}
		}
		refuse(computeservice.ComputeDirectUsdCapacityAccountStale)
		operatorAddress := computetest.FakeEvmAddress{2}
		chain.Fund(operatorAddress, big.NewInt(3_000_000))
		tick()
		refuse(computeservice.ComputeDirectUsdCapacityAccount)
		if chain.UsdcBalance(operatorAddress).Int64() != 3_000_000 || t3.queryInt(`SELECT COUNT(*) FROM compute_payout`) != 0 {
			t.Fatal("the hourly job moved or recorded funds")
		}
		receipt, err := chain.Transfer(operatorAddress, provider.account, big.NewInt(3_000_000))
		if err != nil {
			t.Fatal(err)
		}
		row := &model.ComputePayment{PaymentId: sidecar.NewId(), Provider: int16(computeservice.ComputeProviderCodeReference),
			Method: model.ComputePaymentMethodUsdc, AmountNanoUsd: 3 * dollar, Reference: hex.EncodeToString(receipt.TxHash[:]),
			RecordedBy: "fixture-operator", Reason: "hourly balance page", PaidTime: clock.Now(), RecordTime: clock.Now()}
		for attempt := range 2 {
			added, err := model.ComputePaymentInsert(t3.env, ctx, row, settings.RecordTextMaxByteCount)
			if err != nil || added != (attempt == 0) {
				t.Fatalf("record %d: %v %v", attempt, added, err)
			}
		}
		clock.Advance(settings.UncreditedPastLead + time.Hour)
		tick()
		refuse(computeservice.ComputeDirectUsdCapacityPaused)
		if credited, err := model.ComputePaymentCredit(t3.env, ctx, row.PaymentId, 3*dollar, clock.Now()); err != nil || !credited {
			t.Fatalf("credit: %v %v", credited, err)
		}
		clock.Advance(time.Hour)
		tick()
		if t3.queryInt(`SELECT COUNT(*) FROM compute_payout WHERE credited_nano_usd=amount_nano_usd`) != 1 {
			t.Fatal("payment not recorded exactly once")
		}
		type result struct {
			key     sidecar.Id
			refusal *computeservice.ComputeRefusal
		}
		results := make(chan result, 2)
		for range 2 {
			go func() {
				key := sidecar.NewId()
				results <- result{key, account.Admit(ctx, key, 2*dollar)}
			}()
		}
		winner, loser := <-results, <-results
		if winner.refusal != nil {
			winner, loser = loser, winner
		}
		if winner.refusal != nil || loser.refusal == nil || loser.refusal.Reason != computeservice.ComputeDirectUsdCapacityAccount {
			t.Fatalf("racing holds: %+v %+v", winner.refusal, loser.refusal)
		}
		if refusal := account.Admit(ctx, winner.key, dollar); refusal == nil || refusal.Reason != computeservice.ComputeDirectUsdInvalidRequestReused {
			t.Fatalf("duplicate hold: %+v", refusal)
		}
		stopped = true
		if refusal := account.Admit(ctx, sidecar.NewId(), dollar); refusal == nil || refusal.Code != computeservice.ComputeRefusalPaused || refusal.Reason != "" || refusal.RetryAfter <= 0 {
			t.Fatalf("paused call: %+v", refusal)
		}
		for range 2 {
			if err := account.Settle(ctx, winner.key, dollar); err != nil {
				t.Fatal(err)
			}
		}
		if account.Settle(ctx, winner.key, 2*dollar) == nil || account.Release(ctx, winner.key) == nil {
			t.Fatal("changed settled cost")
		}
		if t3.queryInt(`SELECT unreflected_nano_usd FROM compute_direct_usd_account`) != dollar {
			t.Fatal("expected one unreflected dollar")
		}
		clock.Advance(settings.ServedReflectedAfter)
		tick()
		if t3.queryInt(`SELECT unreflected_nano_usd FROM compute_direct_usd_account`) != dollar {
			t.Fatal("premature reflection at cutoff")
		}
		clock.Advance(time.Hour)
		tick()
		stopped = false
		if t3.queryInt(`SELECT unreflected_nano_usd FROM compute_direct_usd_account`) != 0 {
			t.Fatal("exposure did not clear")
		}
		key := sidecar.NewId()
		if refusal := account.Admit(ctx, key, dollar); refusal != nil {
			t.Fatalf("admission after pause: %+v", refusal)
		}
		if err := account.Release(ctx, key); err != nil {
			t.Fatal(err)
		}
		if err := account.Release(ctx, key); err == nil {
			t.Fatal("second release accepted")
		}
		if deleted, err := model.ComputeDirectUsdPrune(t3.env, ctx, clock.Now().Add(time.Minute), 10); err != nil || deleted != 2 {
			t.Fatalf("terminal receipts pruned: %d %v", deleted, err)
		}
	})
}
