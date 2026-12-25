//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-3 on the phone: the provider's text, a stopped answer, a charge past the budget.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	mcpclient "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// MODEL-3 on Dana's phone. The app shows the whole text and sends nothing
// before she accepts it. She stops an answer, asks again and pays once. A
// charge past her budget asks its question in the app, and her answer there
// stops the provider for the network. Her laptop's agent learns that the
// network can pay and never how much it holds.
func TestE2eUserModel3Phone(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-3", "default")
	closing := newUserModelClose(t, "MODEL-3", userModelReconcile, userModelSaved)
	runUserModelPhoneCase(t, func(ctx context.Context, world *directComputeWorld, space *sdk.NetworkSpace) {
		t := world.t
		phone := openUserModelPhone(ctx, t, world, space, "dana-remote-phone")
		defer phone.close(t)
		identity := phone.core.Identity()
		world.paidLot(ctx, identity.NetworkId, directFixtureFunding)
		keeper := settleUserDirectOnDevice(t, ctx, world, sidecar.DefaultInferSettings(), phone.direct.Broker, phone.keeps)
		settleJob := world.installDirectSettleJob(t)
		spent := int64(0)
		balance := func(held int64) {
			t.Helper()
			if balance := phone.balance(t); balance.BalanceNanoUsd != directFixtureFunding-spent || balance.HeldNanoUsd != held {
				t.Fatalf("the phone shows %+v, want %d charged and %d held", balance, spent, held)
			}
		}
		balance(0)

		chat := phone.chat(ctx, t, "dana-remote-chat", directFixtureModel)
		closing.hearChat(t, "phone", chat.view)
		runId := userModelRunId(t, phone.core, chat.agent)
		closing.plant(userModelAsked, userDirectPrompt, userDirectStopPrompt, userDirectRetryPrompt)
		closing.plant(userModelTold, directFixtureAnswer)
		prompt := func(text string) {
			t.Helper()
			if err := chat.view.Prompt(chat.agent, text); err != nil {
				t.Fatal(err)
			}
		}
		answered := func(text string) {
			t.Helper()
			for !strings.Contains(chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, text) {
			}
			if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
				t.Fatalf("the phone's turn: %s", settled.line)
			}
		}

		// Not now, then the text again on the next prompt.
		prompt(userDirectPrompt)
		asked := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		view := phone.disclosure(t)
		if asked.Method != sidecar.HarnessUiDisclosure || asked.DisclosureId != view.Id || asked.DisclosureVersion != view.Version ||
			view.Summary == "" || len(view.Exposed) == 0 || len(view.Private) == 0 {
			t.Fatalf("the app cannot show the text it is asked for: %s, %+v", asked.line, view)
		}
		if err := chat.view.RespondUi(asked.Id, `{"acknowledged":true}`); err == nil {
			t.Fatal("an answer to the dialog acknowledged the text by itself")
		}
		chat.respond(t, asked, `{"cancelled":true}`)
		declined := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		if declined.Method != sidecar.HarnessUiSelect || !strings.Contains(declined.Title, string(sidecar.InferErrorDisclosureRequired)) {
			t.Fatalf("Not now did not leave the turn waiting on the disclosure: %s", declined.line)
		}
		chat.respond(t, declined, `{"cancelled":true}`)
		chat.await(ctx, t, sidecar.HarnessEventAgentSettled)
		if phone.disclosure(t).Acknowledged != 0 {
			t.Fatal("Not now acknowledged the text")
		}
		requireUserDirectCalls(t, world, 0)
		balance(0)

		world.provider.Script(directFixtureTurn())
		prompt(userDirectPrompt)
		if again := chat.await(ctx, t, sidecar.HarnessEventUiRequest); again.Method != sidecar.HarnessUiDisclosure {
			t.Fatalf("the phone did not ask again after Not now: %s", again.line)
		}
		requireUserDirectCalls(t, world, 0)
		// a chaos run loses the broker's answer to one of the requests that the first, the stopped and the next answer make
		charged := stock.Disturb(t, world.World, 0, 1, userLostBrokerAnswer(1+int(stock.Seed%4), "/v1/infer/"))
		if err := phone.app.AckDisclosure(directFixtureDisclosure); err != nil {
			t.Fatalf("accept the text in the app: %v", err)
		}
		answered(directFixtureAnswer)
		if err := keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatal(err)
		}
		spent += userModelPhoneCharge
		balance(0)
		calls, _ := phone.keeps.snapshot()
		world.checkDirectPrivacy(userDirectPrompt, calls[0])

		// She stops the next answer partway and asks again.
		stall := computetest.NewScriptedStall(1)
		defer stall.Release()
		stopped := directFixtureTurn()
		stopped.Stall = stall
		world.provider.Script(stopped, directFixtureTurn())
		prompt(userDirectStopPrompt)
		select {
		case <-stall.Reached():
		case <-ctx.Done():
			t.Fatalf("wait for the partial answer: %v", ctx.Err())
		}
		balance(directFixtureHold)
		chat.view.Abort(chat.agent)
		if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopAborted {
			t.Fatalf("the app's stop: %s", settled.line)
		}
		calls, _ = phone.keeps.snapshot()
		world.awaitProviderEnd(ctx, calls[1].Nonce)
		prompt(userDirectRetryPrompt)
		answered(directFixtureAnswer)
		spent += userModelPhoneCharge
		// The provider charged nothing for the answer she stopped.
		world.clock.Advance(world.settings.Broker.DirectPendingMaxAge)
		settleJob(ctx)
		settleJob(ctx)
		if err := keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatal(err)
		}
		charged()
		balance(0)

		// The provider serves its costlier model past what her budget has left.
		world.ledger.setBudget(identity.NetworkId, &computemodel.ComputeBudgetLine{
			SubjectId: identity.SidecarId, Budget: computemodel.ComputeBudgetDevice, Period: computemodel.ComputeBudgetPeriodDay,
			// the answers before were charged a day ago, and this is a new day's budget
			CapNanoUsd: userOverrunLeft,
		})
		costlier := directFixtureTurn()
		costlier.ServedModel = directFixtureOther
		// userOverrunCharge at the phone world's prices
		costlier.Usage = &computetest.FakeInferenceUsage{InputTokens: 90_000, OutputTokens: 45_000}
		world.provider.Script(costlier)
		prompt("Compare the two remote answers.")
		served := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		if served.Method != sidecar.HarnessUiSelect || !strings.Contains(served.Title, string(sidecar.InferErrorModelRefused)) {
			t.Fatalf("the phone took another model's answer as the one it asked for: %s", served.line)
		}
		chat.respond(t, served, `{"cancelled":true}`)
		chat.await(ctx, t, sidecar.HarnessEventAgentSettled)
		if err := keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatal(err)
		}
		spent += userOverrunCharge
		balance(0)
		world.ledger.setBudget(identity.NetworkId, &computemodel.ComputeBudgetLine{
			SubjectId: identity.SidecarId, Budget: computemodel.ComputeBudgetDevice, Period: computemodel.ComputeBudgetPeriodDay,
			CapNanoUsd: spent + userOverrunRoom,
		})
		overruns := func() *sidecar.ComputeOverrunsView {
			t.Helper()
			raw, err := phone.app.Compute().Providers()
			view := &sidecar.ComputeOverrunsView{}
			if err != nil || json.Unmarshal([]byte(raw), view) != nil {
				t.Fatalf("the phone did not read its provider questions: %v, %s", err, raw)
			}
			return view
		}
		engy := func(view *sidecar.ComputeOverrunsView) *sidecar.ComputeProviderStatus {
			t.Helper()
			for _, status := range view.Providers {
				if status.Provider == "engy" {
					return status
				}
			}
			t.Fatal("the phone's provider list has no engy")
			return nil
		}
		question := overruns()
		if status := engy(question); !question.CanAnswer || !status.Open || status.State != "in_use" || status.Count != 1 ||
			!status.StopPreview.Complete("engy") || len(status.StopPreview.Models) != 2 ||
			len(question.Overruns) != 1 || question.Overruns[0].OverrunNanoUsd != userOverrunPast || question.Overruns[0].AmountNanoUsd != userOverrunCharge {
			t.Fatalf("the phone's question about the overrun: %+v, %+v, %+v", status, status.StopPreview, question)
		}

		// Her laptop's agent reads whether the network can pay, not the amount.
		agent, closeAgent, err := openAgentsMcp(ctx, phone.network.Owner(), "dana-research-agent")
		if err != nil {
			t.Fatal(err)
		}
		defer closeAgent()
		reply, err := agent.CallTool(ctx, &mcpclient.CallToolParams{Name: "compute_balance", Arguments: map[string]any{}})
		if err != nil || reply.IsError {
			t.Fatalf("compute_balance: %+v, %v", reply, err)
		}
		encoded, err := json.Marshal(reply)
		if err != nil {
			t.Fatal(err)
		}
		structured, err := json.Marshal(reply.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		var tool struct {
			Data struct {
				Balance sidecar.ComputeBalanceToolAnswer `json:"balance"`
			} `json:"data"`
		}
		// The fixture's credit is under the amount an account counts as low.
		if err := json.Unmarshal(structured, &tool); err != nil || tool.Data.Balance.State != sidecar.ComputeAccountStateLow || !tool.Data.Balance.CanPay ||
			bytes.Contains(encoded, []byte(strconv.FormatInt(directFixtureFunding-spent, 10))) {
			t.Fatalf("the agent's view of the balance: %s, %v", encoded, err)
		}

		// The API takes one of the network's config bases a minute, so this may wait out the last one's.
		if err := phone.app.Compute().AnswerOverrun("engy", "stop"); err != nil {
			t.Fatalf("Dana's answer in the app: %v", err)
		}
		if status := engy(overruns()); status.State != "stopped" || status.Open {
			t.Fatalf("the phone's provider after Dana stopped it: %+v", status)
		}
		owner := phone.network.Owner()
		if err := owner.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		world.awaitCaller(ctx, owner)
		sent := len(world.provider.Calls())
		prompt("Ask the stopped provider once more.")
		refused := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		if refused.Method != sidecar.HarnessUiSelect || !strings.Contains(refused.line, "your network stopped using engy") {
			t.Fatalf("a call to the stopped provider: %s", refused.line)
		}
		chat.respond(t, refused, `{"cancelled":true}`)
		chat.await(ctx, t, sidecar.HarnessEventAgentSettled)
		if len(world.provider.Calls()) != sent {
			t.Fatal("the stopped provider saw another call")
		}
		balance(0)
		requireUserModelRuns(ctx, t, phone.core, runId)
		closing.expectMismatches(t, 1)
		closing.Screens().Showed("phone", "the provider's text", strings.Join(append(append([]string{view.Summary}, view.Exposed...), view.Private...), "\n"))
		closing.saysFirstText("phone")
		closing.Screens().SaysError("phone", userModelChatView, string(sidecar.InferErrorDisclosureRequired), sidecar.HarnessFailureRetry)
		closing.Screens().Says("phone", userModelChatView, directFixtureAnswer, string(sidecar.InferErrorModelRefused), "your network stopped using engy")
		closing.finish(ctx, t)
		stock.Complete()
	})
}
