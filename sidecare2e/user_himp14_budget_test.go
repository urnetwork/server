//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// HIMP-14's run whose budget doesn't cover refining, on models Dana pays for: the run asks her once to raise it
// (kind 21), on her phone. Her no leaves a plain run, and her yes lifts that run alone, which then refines and shows
// its cost beside the plain run's. The world is user_pay4_run_test.go's, one of its models both works and refines.
package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	// Refining reserves sixteen of the model's calls, $2.23: more than this budget, and less than twice it.
	himp14RunBudget = 1_500_000_000
	himp14RunRaised = 2 * himp14RunBudget
	// The answers of the two runs Dana keeps, and what the copies of the second one wrote.
	himp14PlainAnswer   = "Porch canary: the timer keeps its hour."
	himp14RefinedAnswer = "#412 Porch canary: the timer keeps its hour, and the gate is oiled."
	himp14CopyAnswer    = "Copied draft canary."
	// Reference, two sessions with a copy each, the composition, and the run Dana keeps.
	himp14RefinedCalls = 7
)

// One paid answer.
func himp14PaidTurn(text string) *computetest.FakeInferenceTurn {
	turn := directFixtureTurn()
	turn.Deltas = []string{text}
	return turn
}

// One paid session of the improver, whose diff names the pinned set its own request does.
func himp14PaidSession(t testing.TB, fields map[string]any) *computetest.FakeInferenceTurn {
	t.Helper()
	answer := himp14Diff(t, fields)
	turn := himp14PaidTurn(answer)
	turn.OnAccept = func(_ string, body []byte) {
		if pin := himp14PinPattern.FindSubmatch(body); pin != nil {
			turn.Deltas = []string{strings.ReplaceAll(answer, himp14Pin, string(pin[1]))}
		}
	}
	return turn
}

// Waits for the one budget raise on Dana's phone.
func awaitHimp14Raise(ctx context.Context, t testing.TB, devices *userPay4Devices) sidecar.Id {
	t.Helper()
	var raise *sidecar.SidecarRequestItem
	awaitPassiveVaultT3(t, ctx, "the run's raise on Dana's phone", func(step context.Context) (bool, error) {
		if err := flushCaseRecord(step, devices.approval.records[0]); err != nil {
			return false, step.Err()
		}
		items, err := devices.approval.approvals.Pending(step)
		if err != nil || len(items) == 0 {
			return false, step.Err()
		}
		if len(items) != 1 {
			return false, fmt.Errorf("%d requests wait for Dana, want the one raise", len(items))
		}
		raise = items[0]
		return true, nil
	})
	return raise.ApprovalId
}

// Dana's decision in her phone's app on the raise of release's run.
func decideHimp14Raise(ctx context.Context, t testing.TB, devices *userPay4Devices, approvalId, agentId sidecar.Id, decision string) {
	t.Helper()
	stored, _ := devices.approval.review(ctx, approvalId)
	budget := stored.Action.Action.GetBudget()
	if budget == nil || budget.GetAmount() != himp14RunRaised || budget.GetCurrent() != himp14RunBudget {
		t.Errorf("the approval asks %+v, want the run's budget from $1.50 to $3.00", budget)
	}
	approvals := sdk.NewSidecarApprovalsForTest(t, devices.phone.device.Sidecar())
	shown := awaitUserRecordApprovalItem(ctx, t, approvals, approvalId)
	if text := fmt.Sprintf("Raise agent %x's budget to $3.00 a run, from $1.50", agentId.Bytes()); shown.Kind != sdk.SidecarApprovalKindRequest ||
		shown.Refused != "" || shown.Uses != 1 || !shown.Decisions.Contains(decision) || !strings.Contains(shown.Text, text) {
		t.Fatalf("Dana's phone does not show %q for her answer: %+v", text, shown)
	}
	s12SdkResult(ctx, t, "answer the run's raise on the phone", func(callback sdk.SidecarResultCallback) {
		userDecideShown(approvals, shown, decision, callback)
	})
	devices.approval.deliver(ctx)
}

// HIMP-14's one question about the budget: her no leaves the run plain, and her yes lets that run refine.
func TestE2eUserHimp14Budget(t *testing.T) {
	requireUserSdkFixture(t)
	closing := newPayBudgetClose(t, "HIMP-14")
	directory := userReviewRuntimeDirectory(t)
	runUserPayDevices(t, "HIMP-14", 2, 200*computeLedgerCredit, nil, func(ctx context.Context, run *userPayRun, devices *userPay4Devices) {
		t := devices.t
		core := devices.laptop.device.Sidecar()
		harness, err := core.Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		desk := newUserReviewTerminal(t, ctx, directory, "dana-budget", core)
		// the laptop saves a program over its own record's verified head
		if err := devices.approval.records[0].PrepareDirectWrites(ctx); err != nil {
			t.Fatal(err)
		}
		programs, err := core.ProgramStore()
		if err != nil {
			t.Fatal(err)
		}
		program := himp14Program(userPay4AgentModel)
		program.Agents[0].Spec.Tools = []string{"read", "write"}
		program.Agents[0].Spec.Budget = &sidecar.HarnessBudget{Id: sidecar.NewId(), RunNanoUsd: himp14RunBudget}
		if _, err := programs.Put(ctx, &sidecar.ProgramPutArgs{Program: program, Source: sidecar.RecordSourceApprover, Confirmed: true}); err != nil {
			t.Fatalf("save release: %v", err)
		}
		flush := func() {
			t.Helper()
			if err := flushCaseRecord(ctx, devices.approval.records[0]); err != nil {
				t.Fatal(err)
			}
		}
		flush()
		// the laptop settles each call as the app does, so a run's own meter holds what the broker charged
		settlement := devices.laptop.settleOnDevice(t, ctx, devices.directComputeWorld)
		id := program.Id.String()
		terms := desk.confirm(t, ctx, "Turn on refined runs for "+id+"?", "y", "program", "refine", id, "on", "--model="+userPay4AgentModel)
		if !strings.Contains(terms, "Refined runs are on for "+id) {
			t.Errorf("ur program refine printed %q", terms)
		}
		flush()
		page := func() *sidecar.ProgramPage {
			t.Helper()
			raw, err := desk.app.Programs().Show(id)
			return userReviewJson[sidecar.ProgramPage](t, raw, err)
		}
		if shown := page(); shown.Refinement == nil || !shown.Refinement.Enabled || shown.Refinement.Model != userPay4AgentModel {
			t.Fatalf("release's page after Dana turned refined runs on: %+v", shown.Refinement)
		}

		// One run of release whose raise Dana answers with decision; it ends with answer after calls paid calls.
		start := func(decision string, answer string, calls int) sidecar.Id {
			t.Helper()
			before := len(devices.provider.Calls())
			started := &sidecar.ProgramRunResult{}
			printed := desk.run(t, ctx, "program", "run", id, "--input=changes=#412 Oil the garden gate", "--json")
			if err := json.Unmarshal([]byte(printed), started); err != nil {
				t.Fatalf("ur program run answered %s: %v", printed, err)
			}
			agent, ok := harness.Agent(started.Agent)
			if !ok {
				t.Fatalf("release's run %s has no agent on the laptop", started.Run)
			}
			approvalId := awaitHimp14Raise(ctx, t, devices)
			if served := len(devices.provider.Calls()); served != before {
				t.Errorf("the run paid for %d calls before Dana answered its raise", served-before)
			}
			asks, answered := &atomic.Int32{}, &atomic.Value{}
			unsubscribe := agent.Subscribe(func(event *sidecar.HarnessEvent) {
				switch event.Type {
				case sidecar.HarnessEventApprovalPending:
					asks.Add(1)
				case sidecar.HarnessEventMessageEnd:
					if message := event.Message(); message != nil && message.Role() == sidecar.HarnessPiRoleAssistant {
						answered.Store(message.Text())
					}
				}
			})
			defer unsubscribe()
			// a run's budget is its own agent's, not the registered card's
			decideHimp14Raise(ctx, t, devices, approvalId, agent.Id(), decision)
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
			if err := settlement.AwaitKept(ctx, 0); err != nil {
				t.Fatalf("the laptop did not settle release's run after %s: %v", decision, err)
			}
			if said := answered.Load(); said != answer {
				t.Errorf("release's run after %s ended with %q, want %q", decision, said, answer)
			}
			if served := len(devices.provider.Calls()) - before; served != calls || devices.provider.Remaining() != 0 {
				t.Errorf("release's run after %s paid for %d calls and left %d scripted, want %d and none", decision, served, devices.provider.Remaining(), calls)
			}
			// it asked once, whatever Dana said
			flush()
			if waiting, err := devices.approval.approvals.Pending(ctx); err != nil || len(waiting) != 0 || asks.Load() != 0 {
				t.Errorf("release's run asked %d times more, and %d requests wait: %v", asks.Load(), len(waiting), err)
			}
			if tainted := agent.Run().Tainted(); tainted != (decision == sdk.SidecarDecisionApprove) {
				t.Errorf("release's run after %s is tainted: %t", decision, tainted)
			}
			return started.Run
		}
		listed := func(runId sidecar.Id) *sidecar.ProgramPageRun {
			t.Helper()
			for _, row := range page().Runs {
				if row.RunId == runId {
					return row
				}
			}
			t.Fatalf("release's page doesn't list its run %s", runId)
			return nil
		}

		// Dana's no: the run writes its notes as before, from the program's own words alone.
		devices.provider.Script(himp14PaidTurn(himp14PlainAnswer))
		plain := start(sdk.SidecarDecisionDeny, himp14PlainAnswer, 1)
		if spend := listed(plain).RefinementSpend; spend != nil {
			t.Errorf("the run Dana refused to raise shows a refined run's spend: %+v", spend)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 0)
		run.at(0, func() { devices.restartBroker(ctx) })

		// Dana's yes: the raise is this run's alone, and it refines.
		devices.provider.Script(
			himp14PaidTurn(himp14CopyAnswer),
			himp14PaidSession(t, map[string]any{"pinned": himp14Pin, "instructions": himp14Lesson}),
			himp14PaidTurn(himp14CopyAnswer),
			himp14PaidSession(t, map[string]any{"pinned": himp14Pin, "instructions": "Keep each note to one line."}),
			himp14PaidTurn(himp14CopyAnswer),
			himp14PaidSession(t, map[string]any{"pinned": himp14Pin, "instructions": himp14Lesson}),
			himp14PaidTurn(himp14RefinedAnswer),
		)
		refined := start(sdk.SidecarDecisionApprove, himp14RefinedAnswer, himp14RefinedCalls)
		run.at(1, func() { devices.restartBroker(ctx) })
		spend := listed(refined).RefinementSpend
		if spend == nil || spend.RunNanoUsd != himp14RefinedCalls*userPay4AgentCharge || spend.PreviousPlainRunId == nil || *spend.PreviousPlainRunId != plain ||
			spend.PreviousPlainNanoUsd == nil || *spend.PreviousPlainNanoUsd != userPay4AgentCharge {
			t.Errorf("release's page compares the refined run as %s, want %d calls beside the plain run's one", userBot4Json(t, spend), himp14RefinedCalls)
		}
		// the sessions had no tools, and only the run Dana keeps reads what they proposed
		calls := devices.provider.Calls()
		for index, call := range calls {
			said := string(call.Body)
			improver := strings.Contains(said, "Improve this run's ")
			if want := index == 2 || index == 4 || index == 6; improver != want {
				t.Errorf("paid call %d is an improver's: %t", index+1, improver)
			}
			if kept := strings.Contains(said, himp14Overlay) && strings.Contains(said, himp14Lesson); index == len(calls)-1 && !kept {
				t.Errorf("the run Dana keeps never read the improver's lesson")
			}
			if index == 0 && strings.Contains(said, himp14Overlay) {
				t.Error("the plain run read an improver's words")
			}
		}
		if saved := page(); saved.Refinement == nil || saved.Refinement.Model != userPay4AgentModel {
			t.Errorf("a run changed release's setting: %+v", saved.Refinement)
		}

		// The broker charged what the runs' own meters said, and keeps the one raise Dana approved (DESIGN-COMPUTE §7.5).
		if kept, _ := devices.laptop.keeps.snapshot(); len(kept) != len(calls) {
			t.Errorf("the laptop settled %d of its %d paid calls", len(kept), len(calls))
		}
		balance, err := devices.client(devices.laptop.device).Balance(ctx)
		if want := 200*computeLedgerCredit - int64(len(calls))*userPay4AgentCharge; err != nil || balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != want {
			t.Errorf("the balance after both runs: %+v, %v, want %d", balance, err, want)
		}
		requireComputeBudgetRaiseCount(ctx, t, devices.env, devices.networkId, 1)
		checkUserPayPrivacy(t, devices.World, devices.serviceLog, himp14PlainAnswer, himp14RefinedAnswer, himp14CopyAnswer, himp14Lesson)
		// the worker books what the settled calls cost
		devices.computeLedgerWorld.book(ctx, devices.networkId, len(calls))
		closing.plantPayWords("Oil the garden gate", himp14PlainAnswer, himp14RefinedAnswer, himp14CopyAnswer, himp14Lesson)
		closing.finishPayWallet(ctx, t, devices.laptop.network, 200*computeLedgerCredit,
			map[computemodel.ComputeChargeKind]int64{computemodel.ComputeChargeKindInference: int64(len(calls)) * userPay4AgentCharge}, "repo_create(agents)", "repo_create(agent)")
	})
}
