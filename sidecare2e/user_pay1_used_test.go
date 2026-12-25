//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// PAY-1's statement: two calls of a paid model and a web search, read on two devices.

package sidecare2e

import (
	"context"
	"errors"
	"testing"

	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	"github.com/urnetwork/sidecar/handler"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// Dana's agent asks a paid model, which searches the web and then answers. Her laptop and her phone read the two model
// calls and the search as three charges, each service at the sum of its own, and the statement and the balance agree.
func TestE2eUserPay1Used(t *testing.T) {
	const credits = 20
	closing := newPayBudgetClose(t, "PAY-1")
	runUserPayLedger(t, "PAY-1", 1, nil, func(ctx context.Context, run *userPayRun, ledger *computeLedgerWorld) {
		t := ledger.t
		world := newDirectComputeWorld(t, ctx, ledger)
		world.publishUserPay4Catalog(ctx)
		world.provider.SetBalance(world.signer.key.Hotkey(), 100_000_000)
		payer := newUserPay7Payer(ctx, world)
		callers := world.addCallersWithFunding(ctx, "dana-used", 2, credits*computeLedgerCredit)
		laptop, phone := callers[0], callers[1]
		networkId := laptop.device.Sidecar().Identity().NetworkId
		client := world.client(laptop.device)

		// Dana reads what the provider and the search engine see, and accepts the network's search clause.
		clause := computemodel.ComputeTermsClauseText{Clause: computemodel.ComputeTermsClauseWebSearch, Version: 1, Text: "Synthetic web search clause."}
		t.Cleanup(handler.InstallComputeTermsPublicationForTest(ledger.settings, clause))
		if _, err := computeledger.ComputeRebuild(world.env, ctx, ledger.settings, networkId, world.inferenceBudgets); err != nil {
			t.Fatal(err)
		}
		if _, err := client.AcceptTerms(ctx, clause.Version); err != nil {
			t.Fatalf("accept the web search clause: %v", err)
		}
		world.confirmDirect(ctx, laptop)
		if err := laptop.Acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: userToolSearchDisclosure, Version: 1, Origin: sidecar.SidecarActConfirmed}); err != nil {
			t.Fatalf("agree to the search engine's disclosure: %v", err)
		}
		if err := laptop.InstallOnDevice(); err != nil {
			t.Fatalf("install the laptop's direct route: %v", err)
		}
		if err := laptop.device.Sidecar().InstallWebSearchDeploymentForTest(&sidecar.WebSearchDeploymentTestArgs{
			PolicyStore: laptop.policyDevice.Store, PolicyGate: laptop.policyDevice.Gate, Pricing: &userPay1Pricing{client: laptop.Broker},
			Broker: userPay7SearchBroker{client: laptop.Broker}, Egress: userPay7Egress{parallel: payer.parallel},
			RootCAs: payer.parallel.RootCAs(), Clock: world.clock,
		}); err != nil {
			t.Fatal(err)
		}

		// Each device's app opens its record and its approvals.
		userPayBudgetApprovals(ctx, ledger, laptop.device, phone.device)
		harness, err := laptop.device.Sidecar().Harness()
		if err != nil {
			t.Fatal(err)
		}
		harness.SetHost(userBotFileWorkspace(t.TempDir()))
		agent, err := harness.NewAgent(ctx, &sidecar.HarnessAgentSpec{Name: "dana-lanterns", Model: userPay4AgentModel, Tools: []string{sidecar.WebSearchToolName}})
		if err != nil {
			t.Fatalf("start Dana's agent: %v", err)
		}
		defer agent.Close()
		detach := harness.UiBroker().AttachPerson(agent.Run().Id())
		defer detach()
		events, unsubscribe := userPay4Events(ctx, agent)
		defer unsubscribe()

		const prompt, answer = "When are the harbor lanterns lit?", "At dusk, by the keeper."
		asks, answers := directFixtureTurn(), directFixtureTurn()
		asks.Deltas, answers.Deltas = []string{"I will look it up."}, []string{answer}
		asks.ToolCalls = []*computetest.ScriptedToolCall{userToolScriptedCall(t, "lanterns", sidecar.WebSearchToolName,
			map[string]any{"objective": userTool1Objective, "queries": []string{userTool1Query}})}
		asks.Stall = computetest.NewScriptedStall(1)
		defer asks.Stall.Release()
		answers.Match = userTool1Excerpt
		world.provider.Script(asks, answers)
		payer.parallel.Script(userTool1Results())
		settlement := laptop.settleOnDevice(t, ctx, world)
		if err := agent.Prompt(ctx, prompt, nil); err != nil {
			t.Fatal(err)
		}
		select {
		case <-asks.Stall.Reached():
		case <-ctx.Done():
			t.Fatalf("the agent's first call never reached the provider: %v", ctx.Err())
		}
		run.at(0, func() {
			world.restartBroker(ctx)
			world.awaitCaller(ctx, laptop.device)
		})
		asks.Stall.Release()
		if said, stop, message := awaitUserPay4End(t, ctx, events); stop != sidecar.HarnessStopEnded || said != answer {
			t.Fatalf("the agent ended with %s and %q: %s", stop, said, message)
		}
		if err := settlement.AwaitKept(ctx, 0); err != nil {
			t.Fatalf("the laptop did not settle its model calls: %v", err)
		}
		payer.requirePaid(ctx, 1)
		payer.settle(ctx, 1)
		userRecoveryWait(ctx, t, "the last settlement", func() (bool, error) {
			balance, err := client.Balance(ctx)
			return err == nil && balance.HeldNanoUsd == 0, err
		})
		world.book(ctx, networkId, 3)

		// Both devices see each call that was served, at what it cost.
		page, err := client.Charges(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		member := laptop.device.MemberId
		want, counts, months := map[sidecar.Id]userPayCharge{}, map[sidecar.ComputeChargeKind]int{}, map[string]bool{}
		for _, view := range page.Charges {
			charge := userPayCharge{sidecar.ComputeChargeKindInference, member, userPay4AgentCharge, sidecar.ComputeUnits{InputTokens: 70, OutputTokens: 20}}
			if view.Charge.Kind == sidecar.ComputeChargeKindWebSearch {
				charge = userPayCharge{sidecar.ComputeChargeKindWebSearch, member, userPay7SearchPrice, sidecar.ComputeUnits{Searches: 1}}
			}
			want[view.Charge.ChargeId] = charge
			counts[charge.kind]++
			months[view.Charge.StartTime.UTC().Format("2006-01")] = true
		}
		if served := len(world.provider.Calls()); served != 2 || counts[sidecar.ComputeChargeKindInference] != served || counts[sidecar.ComputeChargeKindWebSearch] != 1 {
			t.Fatalf("Dana reads %v charges for %d model calls and one search", counts, served)
		}
		const total = 2*userPay4AgentCharge + userPay7SearchPrice
		for _, caller := range callers {
			readUserPaySpend(ctx, t, world.client(caller.device), want)
			balance, err := world.client(caller.device).Balance(ctx)
			if err != nil || balance.HeldNanoUsd != 0 || balance.BalanceNanoUsd != credits*computeLedgerCredit-total {
				t.Fatalf("the balance after the agent's run: %+v, %v", balance, err)
			}
		}
		var stated, count int64
		for month := range months {
			statement, err := world.client(phone.device).Statement(ctx, month)
			if err != nil {
				t.Fatal(err)
			}
			for _, view := range statement.Rows {
				stated += view.Row.AmountNanoUsd
				count += view.Row.Count
			}
		}
		if stated != total || count != 3 {
			t.Fatalf("the statement holds %d charges of %s, want 3 of %s", count, sidecar.ComputeMoneyText(stated), sidecar.ComputeMoneyText(total))
		}
		checkUserPayPrivacy(t, world.World, world.serviceLog, prompt, answer, userTool1Objective, userTool1Query, userTool1Excerpt)
		closing.plantPayWords(prompt, answer, userTool1Objective, userTool1Query)
		closing.finishPayWallet(ctx, t, laptop.network, credits*computeLedgerCredit, map[computemodel.ComputeChargeKind]int64{
			computemodel.ComputeChargeKindInference: 2 * userPay4AgentCharge, computemodel.ComputeChargeKindWebSearch: userPay7SearchPrice,
		}, "repo_create(agents)", "repo_create(agent)")
	})
}

// The search price as the laptop reads it in the broker's catalog. The device reads the line from its verified policy.
type userPay1Pricing struct {
	client *sidecar.ComputeServiceClient
}

// The device reads the line from its verified policy, so this is never asked.
func (self *userPay1Pricing) Line(context.Context) (*sidecar.WebSearchPolicyLine, error) {
	return nil, errors.New("the device reads the line from its verified policy")
}

// The price in the broker's catalog.
func (self *userPay1Pricing) Price(ctx context.Context, _ string, _ string) (*sidecar.WebSearchPrice, error) {
	catalog := &protocol.InferCatalogAnswer{}
	if err := self.client.Get(ctx, "/v1/catalog", catalog, 1024*1024); err != nil {
		return nil, err
	}
	return &sidecar.WebSearchPrice{CatalogVersion: catalog.Version, NanoUsdPerSearch: userPay7SearchPrice}, nil
}

// Each price reads the catalog anew.
func (self *userPay1Pricing) RefreshCatalog(context.Context) error { return nil }
