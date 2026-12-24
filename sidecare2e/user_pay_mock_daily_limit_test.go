//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Exercise the period cap through repeated same-day settlement.
package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// The fourth metered block exceeds the mandate. The same account can
// still buy credit directly without enabling automatic card charges.
func TestE2eUserPay3MockDailyTopupLimit(t *testing.T) {
	run := readUserPayRun(t, "PAY-3", 1)
	closing := newPayStripeClose(t, "PAY-3")
	childOutput, ranChild := runComputeLedgerStripeTestWithWorld(t, nil, newComputeLedgerWorld, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay3-mock-daily-topup-limit")
		note := closing.tierNote(ctx, t, buyer)
		device := buyer.Owner()
		identity := device.Sidecar().Identity()
		client := world.client(device)
		computeledger.RegisterComputeSpendableService("pay3-mock-daily-topup-limit", computeLedgerStripeBuyer{networkId: identity.NetworkId})
		controller.InstallComputeAutoRenew()

		// The fixture clock stays fixed throughout all four worker sweeps.
		bookedAt := world.clock.Now()
		const credits = 10
		const pack = credits * computeLedgerCredit
		const threshold = 5 * computeLedgerCredit
		const lowBalance = 3 * computeLedgerCredit
		const maxBlocks = 3
		requirePay3LegacyRefused(ctx, world, client, credits, threshold)
		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{Credits: credits})
		run.at(0, func() { world.restartBlock(worldBlockComputeLedger) })
		enablePay3Meter(ctx, world, buyer, client)
		const attemptsRoute = "POST /v1/payment_intents"
		const sessionsRoute = "POST /v1/checkout/sessions"
		sessions := world.stripe.RequestCount(sessionsRoute)
		attempts := world.stripe.RequestCount(attemptsRoute)

		for cycle := 1; cycle <= maxBlocks+1; cycle++ {
			// Submit already-metered egress through ordinary ledger settlement.
			// Each report covers a different synthetic enclave.
			enclaveId := sidecar.NewId()
			reportEnd := bookedAt.UTC().Truncate(time.Hour)
			opKey, start, err := computeledger.ComputeOpKeyForEgressHour(world.settings, enclaveId, 1, reportEnd.Add(-time.Nanosecond))
			if err != nil {
				t.Fatal(err)
			}
			spend := int64(pay3Block)
			if cycle == 1 {
				spend = pack - lowBalance
			}
			written, err := computeledger.ComputeWriteSettled(world.env, ctx, world.settings, &computeledger.ComputeSettledWrite{
				NetworkId: identity.NetworkId, OpKey: opKey, Kind: computemodel.ComputeChargeKindEnclaveHostEgress,
				SubjectRef: enclaveId, SidecarId: identity.SidecarId, MemberId: &device.MemberId, EnclaveId: &enclaveId,
				Provider: int16(computeservice.ComputeProviderCodeReference), StartTime: start,
				Outcome: &computeledger.ComputeOutcome{
					AmountNanoUsd: spend, CostNanoUsd: spend / 2, Units: computemodel.ComputeUnits{EgressBytes: userPayEgressBytes},
					EndTime: reportEnd, SettleTime: bookedAt,
				},
			})
			if err != nil || written == nil || !written.Written {
				t.Fatalf("cycle %d: settle ordinary egress: %+v, %v", cycle, written, err)
			}
			world.book(ctx, identity.NetworkId, 1)
			low, err := client.Balance(ctx)
			if err != nil || low == nil || low.BalanceNanoUsd != lowBalance || low.AvailableNanoUsd != lowBalance || low.HeldNanoUsd != 0 {
				t.Fatalf("cycle %d: settled wallet below the threshold: %+v, %v", cycle, low, err)
			}

			wantCount, outcome := cycle, "charged"
			if cycle > maxBlocks {
				wantCount, outcome = maxBlocks, "limited"
				eligibility, err := computeledger.ComputePurchaseCheck(world.env, ctx, world.settings, computeledger.ComputeRegisteredLedgerSecrets(),
					&computeledger.ComputePurchaseRequest{NetworkId: identity.NetworkId, AmountNanoUsd: pack})
				if err != nil || eligibility == nil || !eligibility.Allowed {
					t.Fatalf("the fourth pack remains eligible for ordinary purchase: %+v, %v", eligibility, err)
				}
			}
			runPayMockTopupWorker(ctx, world, outcome)
			requirePay3Meter(ctx, world, client, "on", wantCount)
			if world.stripe.RequestCount(attemptsRoute) != attempts || world.stripe.RequestCount(sessionsRoute) != sessions {
				t.Fatal("a capped meter used a saved card")
			}
			want := int64(lowBalance)
			if cycle <= maxBlocks {
				want += pay3Block
			}
			after, err := client.Balance(ctx)
			if err != nil || after == nil || after.BalanceNanoUsd != want || after.AvailableNanoUsd != want ||
				after.HeldNanoUsd != 0 || !world.clock.Now().Equal(bookedAt) {
				t.Fatalf("cycle %d: want %d on the original date, got %+v, %v", cycle, want, after, err)
			}
		}
		world.checkCharge(initialIntent, pack, 0)
		// the first cycle spends the pack down to the low balance, and each later one the block before it
		wallet := paySoloWallet(buyer, note, pack+maxBlocks*pay3Block, 0, map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindEnclaveHostEgress: pack - lowBalance + maxBlocks*pay3Block})
		closing.expectWallets(ctx, t, wallet)
		closing.finish(ctx, t)
	})
	run.qualify(t, childOutput, ranChild)
}
