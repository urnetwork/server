//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-1 on a phone with a local model, once every budget for remote calls is spent.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	computeledger "github.com/urnetwork/sidecar/controller"
	computemodel "github.com/urnetwork/sidecar/model"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

const (
	userModelSpentAnswer = "The phone answers this one by itself."
	// userOverrunLeft in USD, as the app names a run's budget.
	userModelSpentRunUsd = "0.0016"
	userModelMemberLine  = "member"
)

// The day's and the month's budget of everyone a call is for, each with room for one call.
func userModelSpentLines(subjects *computeledger.ComputeBudgetSubjects) []*computemodel.ComputeBudgetLine {
	lines := []*computemodel.ComputeBudgetLine{}
	for _, period := range []computemodel.ComputeBudgetPeriod{computemodel.ComputeBudgetPeriodDay, computemodel.ComputeBudgetPeriodMonth} {
		add := func(subjectId *sidecar.Id, budget string) {
			if subjectId != nil {
				lines = append(lines, &computemodel.ComputeBudgetLine{SubjectId: *subjectId, Budget: budget, Period: period, CapNanoUsd: userOverrunLeft})
			}
		}
		add(subjects.AgentId, computemodel.ComputeBudgetAgent)
		add(&subjects.SidecarId, computemodel.ComputeBudgetCeiling)
		add(subjects.MemberId, userModelMemberLine)
	}
	return lines
}

// MODEL-1 past every budget. Sam's phone holds the local model, and the
// network has credit. One remote answer costs more than the run's, the agent's,
// the phone's and Sam's own budget have left. The next remote call is refused by
// the run's budget, and in a new chat by the day's. Each time Sam goes on with
// the local model in the same turn, with no request to the broker and no charge.
func TestE2eUserModel1PastBudgets(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-1", "fake-engine")
	closing := newUserModelClose(t, "MODEL-1", userModelReconcile, userModelSaved)
	runUserModelPhoneCase(t, func(ctx context.Context, world *directComputeWorld, space *sdk.NetworkSpace) {
		t := world.t
		mirror := newUserModelMirror(ctx, t, world.World)
		phone := openUserModelPhone(ctx, t, world, space, "sam-spent-phone")
		defer phone.close(t)
		networkId := phone.core.Identity().NetworkId
		world.paidLot(ctx, networkId, directFixtureFunding)
		world.ledger.setLines(userModelSpentLines)
		keeper := settleUserDirectOnDevice(t, ctx, world, sidecar.DefaultInferSettings(), phone.direct.Broker, phone.keeps)

		const runPrompt, dayPrompt = "Go on after the run's budget.", "Go on after the day's budget."
		engine := &userInterruptedEngine{userLocalModelHost: &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024}}
		engine.reply = func(call int32, request *sidecar.InferRequest, emit func(*sidecar.InferEvent)) error {
			if prompts := []string{runPrompt, dayPrompt}; len(prompts) < int(call) || !userBot8HasText(request, sidecar.InferRoleUser, prompts[call-1]) {
				return errors.New("the local model was asked for another turn than Sam's refused one")
			}
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: userModelSpentAnswer})
			return nil
		}
		phone.app.SetLocalInferenceHost(engine)
		userModelRecommendation(t, phone.app, sidecar.InferPullFileAbsent, mirror.index.ByteCount())
		link := mirror.attempt(mirror.index.ChunkCount())
		if pulled := userModelPull(t, ctx, phone.app.Models(), link, mirror.index.ChunkCount(), false); pulled.State != sidecar.InferPullDone {
			t.Fatalf("pull the local model: %+v", pulled)
		}
		userModelRecommendation(t, phone.app, sidecar.InferPullFileWhole, mirror.index.ByteCount())

		closing.plant(userModelAsked, userDirectPrompt, runPrompt, dayPrompt)
		closing.plant(userModelTold, userModelSpentAnswer)
		runIds := []sidecar.Id{}
		open := func(budget string) *userModelPhoneChat {
			t.Helper()
			view, err := phone.app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, t.TempDir()))
			if err != nil {
				t.Fatal(err)
			}
			closing.hearChat(t, "phone", view)
			chat := listenUserModelPhoneChatSpec(ctx, t, phone.core, view, fmt.Sprintf(`{"name":"sam-spent","model":%q,"tools":["read"]%s}`, directFixtureModel, budget))
			runIds = append(runIds, userModelRunId(t, phone.core, chat.agent))
			return chat
		}
		prompt := func(chat *userModelPhoneChat, text string) {
			t.Helper()
			if err := chat.view.Prompt(chat.agent, text); err != nil {
				t.Fatal(err)
			}
		}

		// The one remote answer. The provider serves its costlier model, and the charge passes every budget.
		chat := open(`,"budget":{"run":` + userModelSpentRunUsd + `}`)
		costlier := directFixtureTurn()
		costlier.ServedModel = directFixtureOther
		// userOverrunCharge at the phone world's prices
		costlier.Usage = &computetest.FakeInferenceUsage{InputTokens: 90_000, OutputTokens: 45_000}
		world.provider.Script(costlier)
		prompt(chat, userDirectPrompt)
		if asked := chat.await(ctx, t, sidecar.HarnessEventUiRequest); asked.Method != sidecar.HarnessUiDisclosure {
			t.Fatalf("the first remote call did not wait for the disclosure: %s", asked.line)
		}
		if view := phone.disclosure(t); view.Acknowledged != 0 || len(view.Exposed) == 0 {
			t.Fatalf("the app's text for the provider: %+v", view)
		}
		// a chaos run loses the broker's answer to this charge's settlement, which no budget may count twice
		settled := stock.Disturb(t, world.World, 0, 1, userLostBrokerAnswer(1, "/v1/infer/settle"))
		if err := phone.app.AckDisclosure(directFixtureDisclosure); err != nil {
			t.Fatal(err)
		}
		served := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		if served.Method != sidecar.HarnessUiSelect || !strings.Contains(served.Title, string(sidecar.InferErrorModelRefused)) {
			t.Fatalf("the costlier model's answer: %s", served.line)
		}
		chat.respond(t, served, `{"cancelled":true}`)
		chat.await(ctx, t, sidecar.HarnessEventAgentSettled)
		if err := keeper.AwaitKept(ctx, 0); err != nil {
			t.Fatal(err)
		}
		settled()
		calls, _ := phone.keeps.snapshot()
		if len(calls) != 1 {
			t.Fatalf("the phone made %d remote calls, want 1", len(calls))
		}
		hold, ok := world.ledger.hold(calls[0].OpKey)
		if !ok || hold.AgentId == nil || hold.MemberId == nil {
			t.Fatalf("the remote call names no agent or member: %+v", hold)
		}
		for _, line := range []struct {
			subjectId sidecar.Id
			budget    string
		}{{*hold.AgentId, computemodel.ComputeBudgetAgent}, {hold.SidecarId, computemodel.ComputeBudgetCeiling}, {*hold.MemberId, userModelMemberLine}} {
			if charged, reserved := world.budgetCount(ctx, networkId, line.subjectId, line.budget); charged != userOverrunCharge || reserved != 0 {
				t.Fatalf("the %s budget of %d counts %d charged and %d reserved, want %d past it", line.budget, int64(userOverrunLeft), charged, reserved, int64(userOverrunCharge))
			}
		}

		// goOn sends text to the remote model, sees the budget that refuses it, and takes the local model instead.
		goOn := func(chat *userModelPhoneChat, text string, refusal string, authorizeCount int64) {
			t.Helper()
			prompt(chat, text)
			refused := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
			if refused.Method != sidecar.HarnessUiSelect || !strings.Contains(refused.Title, string(sidecar.InferErrorInsufficientQuota)) ||
				!strings.Contains(refused.line, refusal) || !slices.Contains(refused.Options, sidecar.HarnessFailureLocal) {
				t.Fatalf("a remote call past %q: %s", refusal, refused.line)
			}
			chat.respond(t, refused, `{"value":"`+sidecar.HarnessFailureLocal+`"}`)
			for !strings.Contains(chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, userModelSpentAnswer) {
			}
			if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
				t.Fatalf("the local answer's turn: %s", settled.line)
			}
			if world.authorizeCount.Load() != authorizeCount || world.signer.sign.Load() != 1 || len(world.provider.Calls()) != 1 {
				t.Fatalf("past %q the phone made %d authorizations, want %d, with %d signatures and %d provider calls", refusal,
					world.authorizeCount.Load(), authorizeCount, world.signer.sign.Load(), len(world.provider.Calls()))
			}
			if balance := phone.balance(t); balance.BalanceNanoUsd != directFixtureFunding-userOverrunCharge || balance.HeldNanoUsd != 0 {
				t.Fatalf("the local answer past %q moved the balance: %+v", refusal, balance)
			}
		}
		// The phone holds the run's budget itself, so that call never reaches the broker. The day's is the broker's.
		goOn(chat, runPrompt, "the run's budget has", 1)
		if err := chat.view.Close(chat.agent); err != nil {
			t.Fatal(err)
		}
		goOn(open(""), dayPrompt, "budget for the day ran out", 2)

		if engine.calls.Load() != 2 || engine.loads.Load() == 0 {
			t.Fatalf("the engine answered %d calls after %d loads, want 2", engine.calls.Load(), engine.loads.Load())
		}
		world.book(ctx, networkId, 1)
		charges, err := world.client(phone.network.Owner()).Charges(ctx, "")
		if err != nil || len(charges.Charges) != 1 || charges.Charges[0].Charge.ChargeId != calls[0].OpKey || charges.Charges[0].Charge.AmountNanoUsd != userOverrunCharge {
			t.Fatalf("Sam's charges: %+v, %v, want the one remote answer", charges, err)
		}
		if spend, err := phone.app.Compute().Spend(`{"by":"model"}`); err != nil || strings.Contains(spend, userLocalModel) {
			t.Fatalf("the app's spend view lists the local model: %s, %v", spend, err)
		}
		requireUserModelRuns(ctx, t, phone.core, runIds...)
		closing.expectMismatches(t, 1)
		closing.Screens().Says("phone", userModelChatView, string(sidecar.InferErrorModelRefused), userModelSpentAnswer)
		closing.Screens().SaysError("phone", userModelChatView, "the run's budget has", sidecar.HarnessFailureLocal)
		closing.Screens().SaysError("phone", userModelChatView, "budget for the day ran out", sidecar.HarnessFailureLocal)
		closing.finish(ctx, t)
		stock.Complete()
	})
}
