//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PICK-11: a model's price rises between two releases, and a person's desktop and phone run builds of their own.
package sidecare2e

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// a model the seller adds between the two releases
	userPick11AddedModel = "kestrel-30b-tee"
	userPick11Added      = "chutes-" + userPick11AddedModel + "-high"

	// Qwen's output price in nano-USD a token when the desktop's build shipped, and from the rise on, which is 38% more
	userPick11Output       = 1250
	userPick11OutputRaised = 1725

	userPick11NextPriceDate = "2027-01-12"
)

// The release the desktop runs or, for next, the one its phone gets first. Both project the same usage and differ in their
// prices alone: next has Qwen's raised price and a price for the added model. A finished task of Files and data on Qwen
// reads 24 tokens for each one it writes, so that the rise makes it 2445/1970 as dear.
func userPick11Release(next bool) *sidecar.PickerRelease {
	const read = 24
	release := userPickRelease()
	price := sidecar.PickerClasses{Fresh: 30, Output: userPick11Output}
	added := sidecar.PickerProjection{}
	for index := range release.Projections {
		projection := &release.Projections[index]
		if projection.Task != sidecar.PickerFiles || projection.Combination != userPickQwen {
			continue
		}
		for _, estimate := range []*sidecar.PickerEstimate{&projection.Low, &projection.Central, &projection.High} {
			tokens := &estimate.Counts.Worker.Tokens
			output := (tokens.Fresh*price.Fresh + tokens.Output*price.Output) / (read*price.Fresh + price.Output)
			*tokens = sidecar.PickerClasses{Fresh: read * output, Output: output}
		}
		added = *projection
	}
	if !next {
		return release
	}
	release.Version, release.PriceDate = "pick-fixture-next", userPick11NextPriceDate
	price.Output = userPick11OutputRaised
	release.Rates = sidecar.PickerReferenceRates(price, release.Rates.KwhNanoUsd)
	for index := range release.Models {
		if model := &release.Models[index]; model.Id == userPickQwen {
			model.Price.NanoUsd = price
			// it does what Qwen does at twice Qwen's price of before
			twice := *model
			twice.Id, twice.Family = userPick11Added, "kestrel"
			twice.Price.NanoUsd = sidecar.PickerClasses{Fresh: 60, Output: 2 * userPick11Output}
			release.Models = append(release.Models, twice)
			break
		}
	}
	added.Combination = userPick11Added
	release.Projections = append(release.Projections, added)
	return release
}

// A tag is worked out at the prices the device's own release froze. The provider's new price changes what a call costs from
// the next call on and no tag. A tag moves when the device updates, and a published bench's counts are then weighed again.
func TestE2eUserPick11(t *testing.T) {
	const (
		raised = "per token · $0.03 in / $1.725 out per M"
		answer = "The March file has the most rows."
	)
	qualification := readUserPlanQualification(t, "PICK-11", 2, "hosted")
	closing := newCaseClose(t, "PICK-11", nil)
	closing.leaveOut("the case reads the amount of each of its two calls in the network's ledger, as the person's device lists its charges", sidecartest.CaseCheckMoney)
	closing.leaveOut(userPickRecorded, sidecartest.CaseCheckRecord)
	runUserPickTee(t, closing, []string{userPickTeeQwen, userPick11AddedModel}, func(ctx context.Context, t testing.TB, world *userPickTeeWorld) {
		// the seller serves the added model from the start, and the broker's catalog has it from step 1 on
		added := &protocol.InferCatalogModel{}
		publishUserPolicyCatalog(t, ctx, world.directComputeWorld, func(answer *protocol.InferCatalogAnswer) {
			answer.Models = slices.DeleteFunc(answer.Models, func(model *protocol.InferCatalogModel) bool {
				if model.GetModel() != userPick11AddedModel {
					return false
				}
				added = proto.Clone(model).(*protocol.InferCatalogModel)
				return true
			})
		})
		callers := world.tee.addTeeCallers(ctx, "dana-prices", 2)
		desktop := world.sit(t, ctx, closing, "dana's desktop", callers[0], userPickDesktop)
		phone := world.sit(t, ctx, closing, "dana's phone", callers[1], userPickPhone)
		seats := []*userPickSeat{desktop, phone}
		qwenRow := func(seat *userPickSeat, task sidecar.PickerTask) *sidecar.InferPickerRow {
			t.Helper()
			row := seat.picker(t, task, false).Entry(userPickQwen)
			if row == nil {
				t.Fatalf("%s lists no %s on %s", seat.name, userPickQwen, task.Label())
			}
			return row
		}
		checkTag := func(when string, seat *userPickSeat, task sidecar.PickerTask, display, priceDate, measured string) {
			t.Helper()
			if tag := qwenRow(seat, task).Tag; tag.Display != display || tag.PriceDate != priceDate || tag.Measured != measured || tag.Projected != (measured == "") || tag.Stale {
				t.Errorf("%s %s has Qwen3.8 27B on %s as %+v, want %q at the prices of %s", when, seat.name, task.Label(), tag, display, priceDate)
			}
		}
		for _, seat := range seats {
			seat.device.policy.Store.UseReleaseProjectionsForTest(t, userPick11Release(false))
			seat.awaitRows(t, ctx, userPickQwen, userPickEngy)
			checkTag("At first", seat, sidecar.PickerFiles, "20×"+userPickProjected, userPickPriceDate, "")
		}
		if err := desktop.pick(sidecar.PickerFiles, qwenRow(desktop, sidecar.PickerFiles)); err != nil {
			t.Fatalf("pick Qwen for Files and data: %v", err)
		}
		qualification.at(t, ctx, world.userPlanWorld, 0, desktop.device)

		networkId := desktop.device.Sidecar().Identity().NetworkId
		charged := []int64{}
		// Dana's task on her pick, which reads 1,000 tokens and writes 800, and what the network's ledger has of it
		call := func(name string, want int64) {
			t.Helper()
			world.answerTee(t, answer)
			desktop.exchange(t, ctx, desktop.agent(t, ctx, name, sidecar.PickerFiles, ""), userPickQuestion, "Which month's file has the most rows?", answer)
			world.bookNetworks(ctx, networkId)
			charges, err := world.client(desktop.device.T3Device).Charges(ctx, "")
			if err != nil {
				t.Fatalf("read the network's charges: %v", err)
			}
			charged = append(charged, want)
			got := []int64{}
			for _, row := range charges.Charges {
				got = append(got, row.Charge.AmountNanoUsd)
			}
			if slices.Sort(got); !slices.Equal(got, charged) {
				t.Errorf("after %s the network was charged %v nano-USD, want %v", name, got, charged)
			}
		}
		call("desk-before", 1000*30+800*userPick11Output)

		// Step 1, and Also: the broker's catalog has the new price and the added model. Both devices show the price, and every
		// tag is what it was. The added model has none on any type.
		first := map[*userPickSeat]map[string]string{desktop: desktop.tags(t), phone: phone.tags(t)}
		publishUserPolicyCatalog(t, ctx, world.directComputeWorld, func(answer *protocol.InferCatalogAnswer) {
			for _, model := range answer.Models {
				if model.GetModel() == userPickTeeQwen {
					model.OutputNanoUsdPerMillion = 1_000_000 * userPick11OutputRaised
				}
			}
			answer.Models = append(answer.Models, added)
		}, desktop.device.T3Device, phone.device.T3Device)
		world.clock.Advance(sidecar.DefaultInferSettings().RemoteCatalogMaxAge + time.Second)
		for _, seat := range seats {
			seat.awaitRows(t, ctx, userPickQwen, userPick11Added)
			if row := qwenRow(seat, sidecar.PickerFiles); row.Price != raised {
				t.Errorf("%s prices Qwen %q, want %q", seat.name, row.Price, raised)
			}
			want := maps.Clone(first[seat])
			for _, task := range sidecar.PickerTasks() {
				want[string(task)+" "+userPick11Added] = userPickNoTag
			}
			first[seat] = want
			if changed := userPickChanged(want, seat.tags(t)); len(changed) != 0 {
				t.Errorf("the provider's new price changed what %s shows:\n%s", seat.name, strings.Join(changed, "\n"))
			}
		}
		call("desk-after", 1000*30+800*userPick11OutputRaised)
		cli := desktop.terminal(t, ctx)
		show := func(cli *userGatewayCli, seat *userPickSeat, task sidecar.PickerTask, wants ...string) {
			t.Helper()
			shown := cli.planRun(t, ctx, "models", "show", userPickQwen, "--task="+string(task))
			for _, want := range wants {
				if !strings.Contains(shown, want) {
					t.Errorf("ur models show on %s does not say %q:\n%s", seat.name, want, shown)
				}
			}
			closing.Screens().Showed(seat.name, "ur models show", shown)
			closing.Screens().Says(seat.name, "ur models show", wants...)
		}
		show(cli, desktop, sidecar.PickerFiles, "20×"+userPickProjected, raised, "prices "+userPickPriceDate)

		// Step 2: the phone takes the next release. Only what runs on Qwen moves there, and the added model has its tag.
		next := userPick11Release(true)
		phone.device.policy.Store.UseReleaseProjectionsForTest(t, next)
		checkTag("After the phone's update", phone, sidecar.PickerFiles, "16×"+userPickProjected, userPick11NextPriceDate, "")
		if row := phone.picker(t, sidecar.PickerFiles, false).Entry(userPick11Added); row == nil || row.Tag.Display != "10×"+userPickProjected || row.Tag.PriceDate != userPick11NextPriceDate {
			t.Errorf("the updated phone has the added model as %+v", row)
		}
		updated := phone.tags(t)
		moves := func(key string) bool {
			return strings.Contains(key, userPickQwen) || key == string(sidecar.PickerFiles)+" "+userPick11Added
		}
		stays := func(key string) bool { return !moves(key) }
		if changed := userPickChanged(userPickOnly(first[phone], stays), userPickOnly(updated, stays)); len(changed) != 0 {
			t.Errorf("the update changed tags of models whose price stands:\n%s", strings.Join(changed, "\n"))
		}
		if changed := userPickChanged(first[desktop], desktop.tags(t)); len(changed) != 0 {
			t.Errorf("the phone's update changed the desktop's tags:\n%s", strings.Join(changed, "\n"))
		}

		// Holds: the reference price divides out, so a release that differs in it alone shows the same tags.
		dearer := *next
		dearer.Rates.ReferenceNanoUsd *= 3
		phone.device.policy.Store.UseReleaseProjectionsForTest(t, &dearer)
		if changed := userPickChanged(updated, phone.tags(t)); len(changed) != 0 {
			t.Errorf("another reference price changed tags:\n%s", strings.Join(changed, "\n"))
		}
		phone.device.policy.Store.UseReleaseProjectionsForTest(t, next)

		// Step 3: the signed policy brings a bench of Operations. Each device weighs the same counts at its own release's
		// prices. A run on Opus 5.5 spends 0.15 USD, and one on Qwen 3.1 thousandths, or 4.05 at the raised price; Qwen passes
		// three runs in four, and both keep half of what they wrote. So Qwen does 0.75 × 0.15 / 0.0031 = 36.2 times the work a
		// dollar on the desktop, and 0.75 × 0.15 / 0.00405 = 27.7 times on the phone.
		results, runs := userPickTeeBench(t, ctx)
		asked := *runs
		world.publishBench(t, ctx, results, seats...)
		checkTag("With the bench", phone, sidecar.PickerOps, "27×", userPick11NextPriceDate, userPickTeeMeasuredDate)
		checkTag("With the bench", desktop, sidecar.PickerOps, "36×", userPickPriceDate, userPickTeeMeasuredDate)
		show(phone.terminal(t, ctx), phone, sidecar.PickerOps, "27×", "Measured ", "8 tasks, 3 rounds each", "prices "+userPick11NextPriceDate)
		show(cli, desktop, sidecar.PickerOps, "36×", "Measured ", "prices "+userPickPriceDate)
		if *runs != asked || asked != 48 {
			t.Errorf("the bench ran %d times, %d of them for the pickers", *runs, *runs-asked)
		}

		// Step 4: the desktop kept its tags at the prices of Dec 8, and has the phone's once it updates.
		measured := string(sidecar.PickerOps) + " " + userPickQwen
		unmeasured := func(key string) bool { return key != measured }
		if changed := userPickChanged(userPickOnly(first[desktop], unmeasured), userPickOnly(desktop.tags(t), unmeasured)); len(changed) != 0 {
			t.Errorf("the desktop's tags moved before its update:\n%s", strings.Join(changed, "\n"))
		}
		checkTag("Before its update", desktop, sidecar.PickerFiles, "20×"+userPickProjected, userPickPriceDate, "")
		desktop.device.policy.Store.UseReleaseProjectionsForTest(t, next)
		checkTag("After its update", desktop, sidecar.PickerFiles, "16×"+userPickProjected, userPick11NextPriceDate, "")
		remote := func(key string) bool { return !strings.Contains(key, " local-") }
		if changed := userPickChanged(userPickOnly(phone.tags(t), remote), userPickOnly(desktop.tags(t), remote)); len(changed) != 0 {
			t.Errorf("two devices of one release show other tags:\n%s", strings.Join(changed, "\n"))
		}
		for _, seat := range seats {
			if seat.show(t, "the picker for Files and data", seat.picker(t, sidecar.PickerFiles, false)); seat.picks(t)[string(sidecar.PickerFiles)] != userPickQwen {
				userRecoveryWait(ctx, t, "Dana's pick on "+seat.name, func() (bool, error) { return seat.picks(t)[string(sidecar.PickerFiles)] == userPickQwen, nil })
			}
			closing.Screens().Says(seat.name, "the picker for Files and data", "16×"+userPickProjected, raised)
		}
		qualification.at(t, ctx, world.userPlanWorld, 1, phone.device)

		called := userPickQwen + " " + sidecar.RecordModelCallRouteTee
		world.checkCalls(t, ctx, closing, phone.device, callers[0].vaultId, called, called)
		closing.finish(ctx, t)
		qualification.complete()
	})
}
