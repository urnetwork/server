//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// TEE-9: a schedule that waits for a cheaper hour or a batch tier. No seller sells sidecar either yet and no device reads
// a price it could wait by, so the case holds a schedule to On time and its deadline, and names what waits.
package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userTeeProgramTrigger = "daily 07:00 due 09:00"
	userTeeProgramCard    = "the program's card"
)

// See INTEGRATION.md, TEE-9.
func TestE2eUserTee9(t *testing.T) {
	const dueHour, window = 7, 2 * time.Hour
	args := &userTeeWorldArgs{
		Instances: userTeeMachines(3), FirstTokenP95: 2 * time.Second, SharedClock: true, Close: func(closing *caseClose) {
			leaveUserTeeChecks(closing, userTeeRecorded)
			closing.Screens().Says(userTeeLaptop, userTeeProgramCard, userTeeProgramTrigger)
		},
		// a laptop that is awake renews its claim on a run every 30 seconds, and the clock passes a night in one step
		Harness: func(settings *sidecar.HarnessSettings) {
			settings.SessionClaimDuration, settings.SessionClaimMaxDuration = 36*time.Hour, 36*time.Hour
		},
	}
	runUserTeeCase(t, 9, args, func(ctx context.Context, world *userTeeWorld) {
		t := world.t
		// ptest: a batch tier at half price that answers within the hour, and 06:00 to 08:00 at twice the later rate,
		// on a list of its own the policy pins and in the broker's catalog
		prices := world.seller.service.ServePrices("")
		later := sidecar.InferOfferTier{
			Name: "interactive", InputNanoUsdPerMillion: userTeeInputPrice * 1000, OutputNanoUsdPerMillion: 4 * userTeeInputPrice * 1000,
			CachedInputNanoUsdPerMillion: userTeeInputPrice * 100,
		}
		dear, batch := later, later
		dear.InputNanoUsdPerMillion, dear.OutputNanoUsdPerMillion, dear.CachedInputNanoUsdPerMillion = 2*later.InputNanoUsdPerMillion, 2*later.OutputNanoUsdPerMillion, 2*later.CachedInputNanoUsdPerMillion
		batch.Name, batch.WindowSeconds = "batch", int64(time.Hour/time.Second)
		batch.InputNanoUsdPerMillion, batch.OutputNanoUsdPerMillion, batch.CachedInputNanoUsdPerMillion = later.InputNanoUsdPerMillion/2, later.OutputNanoUsdPerMillion/2, later.CachedInputNanoUsdPerMillion/2
		prices.SetTiers(userTeeModelId, &computetest.FakeSellerTier{Tier: dear, FromHour: 6, UntilHour: 8},
			&computetest.FakeSellerTier{Tier: later, FromHour: 8, UntilHour: 6}, &computetest.FakeSellerTier{Tier: batch})
		world.publishPolicy(func(policy *sidecar.ComputePolicy) {
			score := int32(userTeeBenchScore)
			line := policy.Provider(userTeeSlug)
			line.Models[0].Weights, line.Models[0].BenchTasks, line.Models[0].BenchScore = userTeeWeights, userTeeBenchTasks, &score
			prices.PinList(line)
		})
		world.ingress.setRelist(func(answer *protocol.InferCatalogAnswer) {
			for _, model := range answer.Models {
				if model.GetProvider() == userTeeSlug {
					model.Weights = userTeeWeights
					model.Tiers = []*protocol.InferCatalogTier{
						{Name: later.Name, InputNanoUsdPerMillion: model.GetInputNanoUsdPerMillion(), OutputNanoUsdPerMillion: model.GetOutputNanoUsdPerMillion(),
							CachedInputNanoUsdPerMillion: model.GetCachedInputNanoUsdPerMillion()},
						{Name: batch.Name, WindowSeconds: batch.WindowSeconds, InputNanoUsdPerMillion: model.GetInputNanoUsdPerMillion() / 2,
							OutputNanoUsdPerMillion: model.GetOutputNanoUsdPerMillion() / 2, CachedInputNanoUsdPerMillion: model.GetCachedInputNanoUsdPerMillion() / 2},
					}
				}
			}
		})

		dana := world.addPerson(ctx, "user-tee-9-dana")
		if err := dana.running.InstallAttestCollateralEgressForTest(userTeeVendorRoute{net: world.seller.net}, world.seller.net.RootCAs()); err != nil {
			t.Fatal(err)
		}
		for _, device := range dana.network.Clients {
			record, err := device.Sidecar().Record()
			if err == nil {
				err = record.PrepareDirectWrites(ctx)
			}
			if err != nil {
				t.Fatalf("prepare %s's record: %v", device.Name, err)
			}
		}
		dana.cli.registerUserCache9(t, slices.Concat(sidecar.ProgramDaemonMethods(dana.cli.daemon), sidecar.ProgramScheduleDaemonMethods(dana.cli.daemon), sidecar.DaemonComputeMethods(nil))...)
		program := saveUserCache9Program(ctx, t, dana.running, dana.writer, dana.app, dana.cli, "morning-digest", userTeeModel)

		// Step 1: the sheet offers no Cheapest by, though the broker lists a batch tier at half price, and a draft that
		// asks for one is refused with nothing filed.
		review := func(cheapest bool) (string, error) {
			draft, err := json.Marshal(&sidecar.ProgramPageScheduleRequest{
				CheapestBy: cheapest, Trigger: userTeeProgramTrigger, Zone: "UTC", Runner: dana.running.Identity().SidecarId.String(), RunnerName: "Dana's laptop",
				Tools: []string{"read", "ls"}, RunBudgetNanoUsd: 1_000_000_000, MonthBudgetNanoUsd: 10_000_000_000,
			})
			if err != nil {
				t.Fatal(err)
			}
			return dana.app.Programs().ReviewSchedule(program.id.String(), string(draft))
		}
		if sheet, err := review(true); err == nil || sheet != "" {
			t.Fatalf("a schedule cheapest by its deadline was reviewed: %s", sheet)
		}
		sheet, err := review(false)
		if err != nil {
			t.Fatal(err)
		}
		// the saving a sheet offers is its timing_offer, the choice made its cheapest_by
		fields := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(sheet), &fields); err != nil || fields["review_id"] == nil {
			t.Fatalf("the sheet reads %s, %v", sheet, err)
		}
		if strings.Contains(sheet, `"timing_offer"`) || strings.Contains(sheet, `"cheapest_by"`) {
			t.Fatalf("the sheet offers a saving no price of the seller's own shows: %s", sheet)
		}
		if shown, err := dana.app.Programs().Show(program.id.String()); err != nil || strings.Contains(shown, userTeeProgramTrigger) {
			t.Fatalf("two reviews left the program scheduled: %s, %v", shown, err)
		}
		program.schedule(ctx, t, dana, userTeeProgramTrigger)
		world.reached("the schedule")
		world.cutAt(ctx, 0, 2, dana)

		// Step 2: at 07:00 the run starts, at once and at the dearer rate, and ends before 09:00.
		now := world.seller.clock.Now()
		due := time.Date(now.Year(), now.Month(), now.Day(), dueHour, 0, 0, 0, time.UTC)
		if !now.Before(due) {
			due = due.AddDate(0, 0, 1)
		}
		world.script("Nine crates.")
		if calls, requests := world.sentCounts(); calls != 0 || requests != 0 {
			t.Fatalf("before its hour the run had sent %d requests and opened %d calls", requests, calls)
		}
		world.seller.clock.Advance(due.Sub(world.seller.clock.Now()) + time.Second)
		program.awaitScheduled(ctx, t, dana.running)
		// by the seller's own clock: not before its hour, not held for the cheaper one from 08:00, and done by the deadline
		served := world.seller.service.Calls()
		if len(served) != 1 {
			t.Fatalf("the scheduled run made %d calls, wanted 1", len(served))
		}
		if served[0].Started.Before(due) || !served[0].Started.Before(due.Add(time.Hour)) || served[0].Ended.After(due.Add(window)) {
			t.Fatalf("the run of %s due by %s was served from %s to %s", due, due.Add(window), served[0].Started, served[0].Ended)
		}
		world.reached("the scheduled run")
		world.cutAt(ctx, 1, 2, dana)
		world.requireScriptSpent(0)

		// The run's call names its tier, and nothing tells her she saved by waiting.
		calls := dana.modelCalls(ctx)
		if len(calls) != 1 || calls[0].body.GetTier() != "interactive" || calls[0].body.GetProvider() != userTeeSlug || calls[0].body.GetSellerChoice() != "picked" {
			t.Fatalf("the record holds %d calls: %v; %s", len(calls), calls, dana.recordState())
		}
		shown, err := dana.app.Programs().Show(program.id.String())
		if err != nil || !strings.Contains(shown, userTeeProgramTrigger) || strings.Contains(shown, "saved_by_waiting") {
			t.Fatalf("the program's card reads %s, %v", shown, err)
		}
		if closing := caseCloseRunning.Load(); closing != nil {
			closing.Screens().Showed(userTeeLaptop, userTeeProgramCard, shown)
			plantUserTee("program's description", "Grades the fixture harbour answers")
		}
		spend, err := dana.app.Compute().Spend(`{"by":"member"}`)
		if err != nil || strings.Contains(spend, "saved_by_waiting") {
			t.Fatalf("her spend reads %s, %v", spend, err)
		}
		world.requireLedger(ctx, directFixtureFunding, dana)
		world.requirePrivate(map[string]string{"the program's instructions": userCache9Case, "TEE-9 answer": "Nine crates."})
	})
}

// TEE-9's cheaper hour, its batch tier and what they saved.
func TestE2eUserTee9CheapestBy(t *testing.T) {
	t.Skip("not run: nothing can offer Cheapest by. ProgramStanding.timing has no producer (sidecar/program_schedule_timing.go: a real seller " +
		"and a matching reader contract are both release gates), the scheduler starts no run at a later hour for a price, no TEE route sends or " +
		"cancels a batch call, and so no run records a batch tier or a saving. The later start, the batch call resent on the interactive tier, the " +
		"behind-pace step, the two saving lines and the model not open to any verified seller wait on it. DESIGN-COMPUTE §19 holds the seller's " +
		"side (CO-145, QD-1697), and QD-2179 and QD-2181 hold the positive choice until a verified seller has such a price")
}
