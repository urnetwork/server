//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAR-1's budget raise: it parks like any call that needs Cleo, and the broker's budget changes only once she approved.
package sidecare2e

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Cleo's agent asks for a larger budget and goes on. Her approval on the phone raises it at the broker, once.
func TestE2eUserPar1Budget(t *testing.T) {
	const model = "asking"
	closing := newUserParDeskClose(t, "PAR-1", "default", &userParDeskReads{
		Once:   "the model's script holds each turn to one request, a turn left over fails the desk (withUserParDesk), and the case counts the raises at the broker",
		Money:  "the model runs on Cleo's laptop, so nothing is charged, and the case reads the budget and its one raise at the broker",
		Record: userParRunOpened,
		Screen: "each step reads the raise on Cleo's phone and what came of it in the app",
	})
	args := &userParDeskArgs{Close: closing, Who: "cleo", Roomy: true, Team: true, Compute: true, Models: []*sidecar.InferManifestModel{userParDeskModel(model, sidecar.HarnessStrengthStrong)}}
	withUserParDesk(t, "PAR-1", args, func(ctx context.Context, t testing.TB, desk *userParDesk) {
		const path = "docs/setup.md"
		repoId := desk.team.repo(ctx, t, desk, map[string]string{path: desk.canary("Setup: install the tools") + "\n"})
		broker, networkId := desk.compute, sidecar.Id(desk.network.NetworkId)
		broker.awaitApiProjection(ctx, desk.laptop.device)
		if rebuilt, err := computeledger.ComputeRebuild(broker.env, ctx, broker.settings, networkId, broker.inferenceBudgets); err != nil || !rebuilt {
			t.Fatalf("make acme's budgets at the broker: rebuilt=%t, %v", rebuilt, err)
		}
		agent := desk.laptop.open(ctx, t, "cleo-site", userParDeskModelName(model))

		const prompt, answer = "Check every page of the site.", "I have the budget, so I went on."
		desk.private(prompt, answer)
		const amount = 5 * computeLedgerCredit
		reason := desk.canary("The site has more pages than I planned for")
		raise, err := json.Marshal(map[string]any{"period": "day", "amount_usd": json.Number("5.00"), "reason": reason})
		if err != nil {
			t.Fatal(err)
		}
		script := desk.script(t,
			agent.prompted(prompt, &computetest.ScriptedToolCall{Id: "raise", Name: sidecar.HarnessToolComputeBudgetRaise, Arguments: string(raise)},
				userParEvsRead("setup", repoId, path)),
			agent.after("setup", &computetest.ScriptedTurn{Text: []string{"I checked the first page. The rest waits on the budget."}}),
			agent.told("it was approved and ran", &computetest.ScriptedTurn{Text: []string{answer}}))
		from := agent.prompt(t, prompt)
		parked := agent.checkApproval(t, from, "raise", sidecar.HarnessToolComputeBudgetRaise, "K-55")
		agent.settled(t, from)
		userParResults(t, script.request(t, 1), "raise", "setup")
		agent.awaitActivity(ctx, t, "the run to wait on Cleo for the budget", func(run *sidecar.HarnessRunActivity) bool {
			return run.Activity != nil && run.Activity.Busy == sidecar.AgentStateWaiting && run.Activity.NeedsYou == 1 &&
				len(run.Parked) == 1 && run.Parked[0].Id == parked.Id
		})
		item, request := desk.team.shows(ctx, t, desk, parked)
		if budget := request.Action.Action.GetBudget(); budget.GetAmount() != uint64(amount) || budget.GetCurrent() != 0 || !strings.Contains(item.Text, reason) {
			t.Fatalf("the phone shows the raise as %q", item.Text)
		}
		requireComputeBudgetRaiseCount(ctx, t, broker.env, networkId, 0)

		from = len(agent.feed.shown())
		// the broker's clock stands still, and it takes no decision from its future
		broker.clock.AdvanceTo(time.Now().UTC().Add(desk.settings.ShownTimeout).Truncate(time.Millisecond))
		desk.team.decide(ctx, t, desk, parked, sdk.SidecarDecisionApprove)
		resumed, _ := agent.awaitParked(t, from, sidecar.HarnessEventCallResumed, "raise")
		if resumed.Id != parked.Id || resumed.Outcome != sidecar.HarnessParkedRan {
			t.Fatalf("the approved raise came out as %+v", resumed)
		}
		events := agent.settled(t, from)
		heard := userParHeard(script.request(t, 2), "[sidecar] Your call raise ")
		if len(heard) != 1 || !strings.Contains(heard[0], "your budget for the day is now "+sidecar.ComputeMoneyText(amount)) || !strings.Contains(userParShown(events), answer) {
			t.Fatalf("the agent heard of its raise as %v", heard)
		}

		ledger, err := desk.laptop.core.ApprovalLedger()
		if err != nil {
			t.Fatal(err)
		}
		state, err := ledger.State(parked.ApprovalId)
		if err != nil || len(state.Outcomes) != 1 {
			t.Fatalf("the laptop holds no one outcome of the raise: %v", err)
		}
		// the day's budget is the registered agent's, which outlives the one the laptop has open
		agents, err := desk.laptop.core.AgentsClient()
		if err != nil {
			t.Fatal(err)
		}
		card, err := agents.Card(ctx, sidecar.AgentName(agent.Name()))
		if err != nil {
			t.Fatalf("read %s's card: %v", agent.Name(), err)
		}
		agentId := card.Card.AgentId
		key := sidecar.ApprovalEffectKey(parked.ApprovalId, request.Action.ActionId(parked.ApprovalId))
		row := requireComputeBudgetRaiseResult(ctx, t, broker.env, state.Outcomes[0].EffectRef, computemodel.ComputeBudgetRaise{
			ApprovalId: parked.ApprovalId, EffectKey: computemodel.ComputeBudgetRaiseEffectKeyId(key), NetworkId: networkId, SubjectId: agentId,
			Period: computemodel.ComputeBudgetPeriodDay, AmountNanoUsd: amount, CreateTime: broker.clock.Now(),
		})
		requireComputeBudgetRaiseCount(ctx, t, broker.env, networkId, 1)
		requireComputePrivacyBudgetCap(ctx, t, broker.env, computemodel.ComputeBudgetKey(networkId, agentId), row)
		desk.outage(ctx, t, repoId, path)
		runId := agent.Run().Id()
		desk.recorded(ctx, t, runId, desk.laptop.record(ctx, t, runId, agent.model)).checkCalls(t, "raise", "setup")
	})
}
