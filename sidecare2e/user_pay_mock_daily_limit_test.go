//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
)

// TestE2eUserPay3MockDailyTopupLimit exercises the stock automatic top-up worker
// on one UTC date through the private Stripe fixture and real compute ledger.
func TestE2eUserPay3MockDailyTopupLimit(t *testing.T) {
	runComputeLedgerStripeTest(t, nil, func(ctx context.Context, world *computeLedgerStripeFixture) {
		t := world.t
		buyer := world.buyer(ctx, "pay3-mock-daily-topup-limit")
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
		const dailyCap = 3
		if world.settings.ThresholdDayMaxCount != dailyCap {
			t.Fatalf("stock daily cap = %d, want %d", world.settings.ThresholdDayMaxCount, dailyCap)
		}
		initialIntent, _ := world.purchase(ctx, client, &sidecar.ComputeCheckoutArgs{
			PackCredits: credits, AutoRenew: sidecar.ComputeAutoRenewThreshold, BelowNanoUsd: threshold, TopUpPackCredits: credits,
		})
		const attemptsRoute = "POST /v1/payment_intents"
		const successKind = "payment_intent.succeeded"
		attempts := world.stripe.RequestCount(attemptsRoute)
		seenEvents := map[string]bool{}
		for _, event := range world.stripe.Events().All() {
			seenEvents[event.Id] = true
		}
		seenIntents := map[string]bool{initialIntent: true}

		for cycle := 1; cycle <= dailyCap+1; cycle++ {
			// Submit already-metered egress through ordinary ledger settlement.
			// Each report covers a different synthetic enclave.
			enclaveId := sidecar.NewId()
			reportEnd := bookedAt.UTC().Truncate(time.Hour)
			opKey, start, err := computeledger.ComputeOpKeyForEgressHour(world.settings, enclaveId, 1, reportEnd.Add(-time.Nanosecond))
			if err != nil {
				t.Fatal(err)
			}
			spend := int64(pack)
			if cycle == 1 {
				spend -= lowBalance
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
			if cycle > dailyCap {
				wantCount, outcome = dailyCap, "limited"
				eligibility, err := computeledger.ComputePurchaseCheck(world.env, ctx, world.settings, computeledger.ComputeRegisteredLedgerSecrets(),
					&computeledger.ComputePurchaseRequest{NetworkId: identity.NetworkId, AmountNanoUsd: pack})
				if err != nil || eligibility == nil || !eligibility.Allowed {
					t.Fatalf("the fourth pack remains eligible for ordinary purchase: %+v, %v", eligibility, err)
				}
			}
			runPayMockTopupWorker(ctx, world, outcome)
			if count := world.stripe.RequestCount(attemptsRoute); count != attempts+wantCount {
				t.Fatalf("cycle %d: %d automatic processor requests, want %d", cycle, count-attempts, wantCount)
			}
			newIntent := ""
			for _, event := range world.stripe.Events().All() {
				if seenEvents[event.Id] {
					continue
				}
				seenEvents[event.Id] = true
				if event.Type != successKind {
					continue
				}
				var success struct {
					Data struct {
						Object struct {
							ID             string
							AmountReceived int64 `json:"amount_received"`
						}
					}
				}
				if err := json.Unmarshal(event.Body, &success); err != nil {
					t.Fatalf("cycle %d: decode mock Stripe intent: %v", cycle, err)
				}
				intent := success.Data.Object
				const wantCents = credits * 100
				if newIntent != "" || intent.ID == "" || seenIntents[intent.ID] || intent.AmountReceived != wantCents {
					t.Fatalf("cycle %d: expected a distinct %d-cent success, got %+v", cycle, wantCents, intent)
				}
				newIntent = intent.ID
				seenIntents[intent.ID] = true
			}
			wantBalance := int64(lowBalance)
			if cycle <= dailyCap {
				if newIntent == "" {
					t.Fatalf("cycle %d: no new successful top-up intent", cycle)
				}
				world.checkCharge(newIntent, pack, 0)
				wantBalance += pack
			} else if newIntent != "" {
				t.Fatalf("the daily cap still produced a successful intent %q", newIntent)
			}

			after, err := client.Balance(ctx)
			if err != nil || after == nil || after.BalanceNanoUsd != wantBalance || after.AvailableNanoUsd != wantBalance || after.HeldNanoUsd != 0 {
				t.Fatalf("cycle %d: wallet after worker outcome %q: %+v, %v", cycle, outcome, after, err)
			}
			if cycle > dailyCap && after.Version != low.Version {
				t.Fatalf("the capped worker changed wallet version from %d to %d", low.Version, after.Version)
			}
			setting, err := client.AutoRenew(ctx)
			if err != nil || setting == nil || setting.Threshold == nil || !setting.Threshold.On ||
				setting.Threshold.BelowNanoUsd != threshold || setting.Threshold.PackCredits != credits ||
				setting.Threshold.TopUpsToday != int64(wantCount) || setting.Threshold.MonthNanoUsd != int64(wantCount)*pack ||
				setting.Threshold.MonthLimitNanoUsd < (dailyCap+1)*pack {
				t.Fatalf("cycle %d: saved-card settings and usage: %+v, %v", cycle, setting, err)
			}
		}
		t.Log("the stock worker credited three distinct mock intents and stopped before a fourth processor request")
	})
}
