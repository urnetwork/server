//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-3's second visit. The provider charges past what Dana's budget let a
// call reserve, then its usage lookups stop. The device's settlement keeper,
// the broker's settle route and compute_direct_settle bring every charge; the
// test never settles a call itself.
package sidecare2e

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	operator "github.com/urnetwork/operator-core"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
	"github.com/urnetwork/sidecar/work"
)

const (
	// What Dana's daily device budget has left as each overrunning call starts:
	// past the declared model's worst case, short of the costliest model's.
	userOverrunLeft = directFixtureHold + 100_000
	// (900 input + 450 output) tokens of the costlier model at $2 per million.
	userOverrunCharge = 2_700_000
	userOverrunPast   = userOverrunCharge - userOverrunLeft
	// A budget that no longer binds.
	userOverrunRoom = directFixtureFunding
)

// Settles on the device as the app does: the shipped keeper over the enrolled
// device's own compute client, retrying often because the clock is the world's.
func (self *directComputeCaller) settleOnDevice(t testing.TB, ctx context.Context, world *directComputeWorld) *sidecar.InferDirectSettlementKeeper {
	t.Helper()
	settings := self.inferSettings
	if settings == nil {
		settings = self.device.Settings.Infer
	}
	return settleUserDirectOnDevice(t, ctx, world, settings, self.Broker, self.keeps)
}

// Starts the device's keeper of the settlements it still owes, which here tries again within milliseconds.
func settleUserDirectOnDevice(t testing.TB, ctx context.Context, world *directComputeWorld, infer *sidecar.InferSettings,
	broker *sidecar.ComputeServiceClient, keeps *directFixtureEvents) *sidecar.InferDirectSettlementKeeper {
	t.Helper()
	settings := *infer
	settings.DirectSettleRetryInterval = 20 * time.Millisecond
	keeper, err := sidecar.NewInferDirectSettlementKeeper(ctx, &sidecar.InferDirectSettlementKeeperArgs{
		Settings: &settings, Clock: world.clock,
		Broker: &userOverrunBroker{client: broker, maxByteCount: settings.DirectSettleAnswerMaxByteCount},
	})
	if err != nil {
		t.Fatal(err)
	}
	keeps.stateLock.Lock()
	defer keeps.stateLock.Unlock()
	keeps.settlement = keeper
	return keeper
}

// The settle route over the client the caller authorizes with.
type userOverrunBroker struct {
	client       *sidecar.ComputeServiceClient
	maxByteCount int
}

// Settles at the broker over HTTP.
func (self *userOverrunBroker) Settle(ctx context.Context, request *protocol.InferSettleRequest) (*protocol.InferSettleAnswer, error) {
	answer := &protocol.InferSettleAnswer{}
	if err := self.client.Post(ctx, "/v1/infer/settle", request, answer, self.maxByteCount); err != nil {
		return nil, err
	}
	return answer, nil
}

// The process that runs the job reads the time the broker and provider do.
type userOverrunEnv struct {
	operator.Env
	clock operator.Clock
}

// The case's clock.
func (self *userOverrunEnv) Clock() (operator.Clock, error) {
	return self.clock, nil
}

// Installs the run taskworker builds for compute_direct_settle over the world's
// stores and answers one run of the registered job.
func (self *directComputeWorld) installDirectSettleJob(t testing.TB) func(context.Context) {
	t.Helper()
	run := self.settleRun(&userOverrunEnv{Env: self.env, clock: self.clock}, self.signer, self.serviceLog.Logger("taskworker"))
	t.Cleanup(work.InstallComputeDirectSettle(run.Run))
	registered := work.RegisteredJob(work.ComputeJobDirectSettle)
	if registered == nil {
		t.Fatal("compute_direct_settle is not registered")
	}
	return func(ctx context.Context) {
		t.Helper()
		if _, err := registered.Run(ctx, nil); err != nil {
			t.Fatalf("run compute_direct_settle: %v", err)
		}
	}
}

// The provider's row and the newest charge past a budget, as the device's compute screen reads them.
func userOverrunView(t testing.TB, ctx context.Context, client *sidecar.ComputeClient, provider string) (*sidecar.ComputeOverrunsView, *sidecar.ComputeProviderStatus) {
	t.Helper()
	view, err := client.Overruns(ctx, "")
	if err != nil {
		t.Fatalf("read Dana's provider questions: %v", err)
	}
	for _, status := range view.Providers {
		if status.Provider == provider {
			return view, status
		}
	}
	t.Fatalf("the provider questions name no %s", provider)
	return nil, nil
}

// Each charge past Dana's budget is made in full and shown on its call. The
// first asks whether to keep the provider, the second unanswered pauses it
// alone. A failing usage lookup holds a call without charging it, and a call
// nobody answers for is released in its time.
func TestE2eUserModel3Overruns(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-3", "default")
	closing := newUserModelClose(t, "MODEL-3", userModelReconcile, "a question in the terminal opens no chat, and the case reads each charge on its call (Charges, userOverrunView)")
	executable := buildUserGatewayUr(t)
	runDirectComputeCase(t, func(ctx context.Context, world *directComputeWorld) {
		t := world.t
		caller := world.addCallers(ctx, "dana-direct-overruns", 1)[0]
		if err := caller.InstallOnDevice(); err != nil {
			t.Fatal(err)
		}
		running := caller.device.Sidecar()
		record, err := running.Record()
		if err == nil {
			err = record.BindMemberReplica(caller.device.Follower().Client(), running.EvsClient())
		}
		if err != nil {
			t.Fatal(err)
		}
		keeper := caller.settleOnDevice(t, ctx, world)
		settleJob := world.installDirectSettleJob(t)
		publishUserDirectDisclosure(t, ctx, world, caller, 2)
		cli := newUserGatewayCli(t, ctx, executable, running, caller.Router)
		view := userDirectDisclosureView(t, ctx, running, 2, 0)
		ack := cli.command(ctx, cli.executable, "disclosures", "ack", directFixtureDisclosure)
		output, err := answerUserCliPrompt(t, ack, strings.TrimSpace(view.TerminalText()), `type "I understand"`,
			sidecar.HarnessDisclosureAcknowledgment, func() { requireUserDirectCalls(t, world, 0) })
		if err != nil || !bytes.Contains(output, []byte("acknowledged "+directFixtureDisclosure+" version 2")) {
			t.Fatalf("acknowledge the provider disclosure: %q, %v", output, err)
		}

		identity := running.Identity()
		client := world.client(caller.device)
		asked := make(chan string, 16)
		defer running.AddEventCallback(func(event sidecar.SidecarEvent) {
			if event.Kind == sidecar.SidecarEventComputeOverrun {
				select {
				case asked <- event.Outcome:
				default:
				}
			}
		})()
		// Dana's device budget for the day, with left still to spend.
		spent := int64(0)
		budget := func(left int64) {
			world.ledger.setBudget(identity.NetworkId, &computemodel.ComputeBudgetLine{
				SubjectId: identity.SidecarId, Budget: computemodel.ComputeBudgetDevice, Period: computemodel.ComputeBudgetPeriodDay,
				CapNanoUsd: spent + left,
			})
		}
		balance := func(held int64) {
			t.Helper()
			balance, err := client.Balance(ctx)
			if err != nil || balance.BalanceNanoUsd != directFixtureFunding-spent || balance.HeldNanoUsd != held {
				t.Fatalf("Dana's balance is %+v, %v, want %d charged and %d held", balance, err, spent, held)
			}
		}
		closing.plant(userModelAsked, userDirectPrompt)
		infer := func() ([]byte, error) {
			output, err := runUserCliWithoutTty(cli.command(ctx, cli.executable, "infer", "--model="+directFixtureModel, userDirectPrompt))
			closing.ran("laptop", "infer --model="+directFixtureModel+" "+userDirectPrompt, output)
			return output, err
		}

		// Another model within the reservation is charged and recorded, and asks nothing.
		mismatched := directFixtureTurn()
		mismatched.ServedModel = directFixtureOther
		world.provider.Script(mismatched)
		if output, err := infer(); err == nil || !bytes.Contains(output, []byte("receipt")) {
			t.Fatalf("another model's answer in the terminal: %q, %v", output, err)
		}
		if err := keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatal(err)
		}
		spent += 2 * directFixtureCharge
		balance(0)
		if _, engy := userOverrunView(t, ctx, client, "engy"); engy.State != "in_use" || engy.Open || engy.Count != 0 {
			t.Fatalf("a mismatch within the reservation changed the provider: %+v", engy)
		}
		if count := world.ledger.mismatchCount(identity.NetworkId); count != 1 {
			t.Fatalf("the mismatch was recorded %d times", count)
		}

		// a chaos run disturbs the authorization or the settlement of the first call past the budget
		charged := stock.Disturb(t, world.World, 0, 1, stock.directCallFault())
		for attempt := 1; attempt <= 2; attempt += 1 {
			budget(userOverrunLeft)
			turn := directFixtureTurn()
			turn.ServedModel = directFixtureOther
			turn.Usage = &computetest.FakeInferenceUsage{InputTokens: 900, OutputTokens: 450}
			world.provider.Script(turn)
			if output, err := infer(); err == nil || !bytes.Contains(output, []byte("model_refused:")) || !bytes.Contains(output, []byte("receipt")) {
				t.Fatalf("the costlier model's answer %d in the terminal: %q, %v", attempt, output, err)
			}
			call := world.keptDirectCall(caller, attempt+1)
			if hold, ok := world.ledger.hold(call.OpKey); !ok || hold.HoldNanoUsd != directFixtureHold || hold.CostliestNanoUsd != directFixtureReserve {
				t.Fatalf("the declared model's worst case was not held: %+v", hold)
			}
			if err := keeper.AwaitKept(ctx, 0); err != nil {
				t.Fatalf("the device did not settle costlier answer %d: %v", attempt, err)
			}
			spent += userOverrunCharge
			balance(0)
			// The scheduled job meets the settled call again and charges nothing.
			settleJob(ctx)
			balance(0)

			view, engy := userOverrunView(t, ctx, client, "engy")
			state := "in_use"
			if attempt == 2 {
				state = "paused"
			}
			if !view.CanAnswer || engy.State != state || !engy.Open || engy.Count != int64(attempt) || engy.OverrunNanoUsd != int64(attempt)*userOverrunPast {
				t.Fatalf("after overrun %d Dana's question is %+v, answerable=%t", attempt, engy, view.CanAnswer)
			}
			if len(view.Overruns) != attempt {
				t.Fatalf("%d calls show a charge past the budget, want %d", len(view.Overruns), attempt)
			}
			index := slices.IndexFunc(view.Overruns, func(item *sidecar.ComputeOverrunItem) bool { return item.ChargeId == call.OpKey })
			if index < 0 {
				t.Fatalf("overrun %d is not shown on its call", attempt)
			}
			item := view.Overruns[index]
			if item.AmountNanoUsd != userOverrunCharge || item.OverrunNanoUsd != userOverrunPast || item.ProviderSlug != "engy" ||
				item.BindingBudget != "device_day" || item.CatalogId != "engy-"+directFixtureOther ||
				!strings.HasPrefix(item.DeclaredId, "engy-"+directFixtureModelPart) {
				t.Fatalf("overrun %d on its call: %+v", attempt, item)
			}
			select {
			case provider := <-asked:
				if provider != "engy" {
					t.Fatalf("overrun %d asked about %s", attempt, provider)
				}
			case <-ctx.Done():
				t.Fatalf("overrun %d raised no question on Dana's device: %v", attempt, ctx.Err())
			}
			if _, saygm := userOverrunView(t, ctx, client, "saygm"); saygm.State != "in_use" || saygm.Open || saygm.Count != 0 {
				t.Fatalf("overrun %d changed the other direct provider: %+v", attempt, saygm)
			}
			output, err := cli.command(ctx, cli.executable, "compute", "providers").CombinedOutput()
			closing.ran("laptop", "compute providers", output)
			for _, line := range []string{
				"Keep using Engy? Choose keep or stop.", "past the reservation", "past device budget (daily)",
				"served engy-" + directFixtureOther + ", declared engy-" + directFixtureModelPart,
			} {
				if err != nil || !bytes.Contains(output, []byte(line)) {
					t.Fatalf("ur compute providers after overrun %d lacks %q: %q, %v", attempt, line, output, err)
				}
			}
			world.checkDirectPrivacy(userDirectPrompt, call)
		}
		charged()

		// Unanswered twice: this provider's direct calls stop, and only its own.
		budget(userOverrunRoom)
		if output, err := infer(); err == nil || !bytes.Contains(output, []byte("engy is paused for your network")) {
			t.Fatalf("a call to the paused provider: %q, %v", output, err)
		}
		if len(world.provider.Calls()) != 3 || world.signer.sign.Load() != 3 {
			t.Fatal("a call to the paused provider was signed or sent")
		}
		balance(0)
		if allowed, err := world.ledger.DirectAllowed(ctx, identity.NetworkId, computeservice.ComputeProviderCodeSaygm); err != nil || !allowed {
			t.Fatalf("the pause reached the other direct provider: %t, %v", allowed, err)
		}

		cli.confirm(t, ctx, "Keep using Engy for this network and allow direct calls?", "compute", "providers", "keep", "engy")
		if _, engy := userOverrunView(t, ctx, client, "engy"); engy.State != "kept" || engy.Open || engy.AnsweredBy == nil || *engy.AnsweredBy != identity.SidecarId {
			t.Fatalf("Dana's answer was not recorded: %+v", engy)
		}
		world.provider.Script(directFixtureTurn())
		if output, err := infer(); err != nil || strings.TrimSpace(string(output)) != directFixtureAnswer {
			t.Fatalf("the kept provider's next answer: %q, %v", output, err)
		}
		if err := keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatal(err)
		}
		spent += directFixtureCharge
		balance(0)

		// Two calls are answered with no receipt as the provider's lookups stop.
		// One it can account for an hour later, the other never.
		world.provider.SetLookupsFailing(true)
		stalls := []*computetest.ScriptedStall{computetest.NewScriptedStall(1), computetest.NewScriptedStall(1)}
		ended := make(chan []byte, len(stalls))
		for index, lookup := range []computetest.FakeInferenceLookup{computetest.FakeInferenceLookupNatural, computetest.FakeInferenceLookupFailing} {
			defer stalls[index].Release()
			turn := directFixtureTurn()
			turn.ReceiptNone, turn.Lookup, turn.Stall = true, lookup, stalls[index]
			world.provider.Script(turn)
			go func() {
				output, _ := infer()
				ended <- output
			}()
			select {
			case <-stalls[index].Reached():
			case <-ctx.Done():
				t.Fatalf("wait for the provider's unaccounted answer %d: %v", index+1, ctx.Err())
			}
		}
		balance(2 * directFixtureHold)
		for index, stall := range stalls {
			stall.Release()
			select {
			case output := <-ended:
				if !bytes.Contains(output, []byte("receipt")) {
					t.Fatalf("answer %d without a receipt did not say so: %q", index+1, output)
				}
			case <-ctx.Done():
				t.Fatalf("wait for the terminal: %v", ctx.Err())
			}
		}
		calls := world.provider.Calls()
		if len(calls) != 6 || len(keeper.Kept()) != 2 {
			t.Fatalf("%d provider calls and %d kept for settlement, want 6 and 2", len(calls), len(keeper.Kept()))
		}
		settleJob(ctx)
		balance(2 * directFixtureHold)
		if output, err := infer(); err == nil || !bytes.Contains(output, []byte("capacity")) || len(world.provider.Calls()) != 6 {
			t.Fatalf("a new call while the provider accounts for none: %q, %v", output, err)
		}
		// Still nothing after most of the hour, then the lookups return.
		world.clock.Advance(59 * time.Minute)
		settleJob(ctx)
		balance(2 * directFixtureHold)
		world.provider.SetLookupsFailing(false)
		world.clock.Advance(time.Minute)
		settleJob(ctx)
		if err := keeper.AwaitKept(ctx, 1); err != nil {
			t.Fatalf("the device kept a call the broker settled: %v", err)
		}
		spent += directFixtureCharge
		balance(directFixtureHold)
		world.clock.Advance(world.settings.Broker.DirectPendingMaxAge)
		settleJob(ctx)
		settleJob(ctx)
		balance(0)

		world.book(ctx, identity.NetworkId, 5)
		charges, err := client.Charges(ctx, "")
		if err != nil || len(charges.Charges) != 5 {
			t.Fatalf("Dana's charges: %+v, %v, want the five her provider accounted for", charges, err)
		}
		total := int64(0)
		for _, row := range charges.Charges {
			total += row.Charge.AmountNanoUsd
		}
		if total != spent {
			t.Fatalf("Dana's charges add to %d, want %d", total, spent)
		}
		balance(0)
		closing.expectMismatches(t, 3)
		closing.Screens().Says("laptop", userModelTerminalView, "model_refused:", "receipt", "past the reservation")
		closing.Screens().SaysError("laptop", userModelTerminalView, "engy is paused for your network", "Choose keep or stop.")
		closing.finish(ctx, t)
		stock.Complete()
	})
}
