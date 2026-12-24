//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// MODEL-1's second phone holds no local model. Its app says why and offers
// credit and a remote model instead. The remote model answers only once Sam
// has read what the provider sees and the network has credit.
func TestE2eUserModel1SecondPhone(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-1", "fake-engine")
	closing := newUserModelClose(t, "MODEL-1", userModelReconcile, userModelSaved)
	runUserModelPhoneCase(t, func(ctx context.Context, world *directComputeWorld, space *sdk.NetworkSpace) {
		t := world.t
		mirror := newUserModelMirror(ctx, t, world.World)
		phone := openUserModelPhone(ctx, t, world, space, "sam-second-phone")
		defer phone.close(t)
		settleUserDirectOnDevice(t, ctx, world, sidecar.DefaultInferSettings(), phone.direct.Broker, phone.keeps)
		host := &userLocalModelHost{index: mirror.index, memory: 4 * 1024 * 1024 * 1024}
		phone.app.SetLocalInferenceHost(host)

		raw, err := phone.app.Models().Recommended()
		var recommended struct {
			Name   string          `json:"name"`
			Model  json.RawMessage `json:"model"`
			Reason string          `json:"reason"`
		}
		if err != nil || json.Unmarshal([]byte(raw), &recommended) != nil || recommended.Name != "" || recommended.Reason == "" {
			t.Fatalf("a phone too small for the model was offered it: %s, %v", raw, err)
		}
		var remote *sidecar.InferModelsEntry
		for _, entry := range phone.catalog(t).Entries {
			switch {
			case entry.Kind == sidecar.InferCatalogKindLocal && entry.Unavailable == "":
				t.Fatalf("the small phone lists %s as usable", entry.Name)
			case entry.Name == directFixtureModel:
				remote = entry
			}
		}
		if remote == nil || remote.Unavailable != "" || !remote.Signed || remote.DisclosureId != directFixtureDisclosure || remote.DisclosureLine == "" || remote.Remote == nil {
			t.Fatalf("the small phone was not offered the remote model with its price and disclosure: %+v", remote)
		}
		if balance := phone.balance(t); balance.BalanceNanoUsd != 0 {
			t.Fatalf("the new network started with credit: %+v", balance)
		}

		chat := phone.chat(ctx, t, "sam-remote", directFixtureModel)
		closing.hearChat(t, "small phone", chat.view)
		runId := userModelRunId(t, phone.core, chat.agent)
		closing.plant(userModelAsked, userDirectPrompt)
		closing.plant(userModelTold, directFixtureAnswer)
		if err := chat.view.Prompt(chat.agent, userDirectPrompt); err != nil {
			t.Fatal(err)
		}
		disclosure := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		if disclosure.Method != sidecar.HarnessUiDisclosure || disclosure.DisclosureId != directFixtureDisclosure {
			t.Fatalf("the first remote call did not wait for the disclosure: %s", disclosure.line)
		}
		requireUserDirectCalls(t, world, 0)
		if view := phone.disclosure(t); view.Version != disclosure.DisclosureVersion || len(view.Exposed) == 0 || len(view.Private) == 0 || view.Acknowledged != 0 {
			t.Fatalf("the app's text for the provider: %+v", view)
		}
		if err := phone.app.AckDisclosure(directFixtureDisclosure); err != nil {
			t.Fatalf("Sam's acknowledgment in the app: %v", err)
		}

		// With no credit the call is refused before the provider sees it, and
		// the app offers credit on the same turn.
		offer := chat.await(ctx, t, sidecar.HarnessEventUiRequest)
		if offer.Method != sidecar.HarnessUiSelect || !strings.Contains(offer.Title, string(sidecar.InferErrorInsufficientQuota)) ||
			!slices.Contains(offer.Options, sidecar.HarnessFailureAddCredit) || !slices.Contains(offer.Options, sidecar.HarnessFailureRetry) {
			t.Fatalf("the phone did not offer credit: %s", offer.line)
		}
		requireUserPolicyUnsent(t, world, 0)
		world.paidLot(ctx, phone.core.Identity().NetworkId, directFixtureFunding)
		world.provider.Script(directFixtureTurn())
		// a chaos run loses the broker's answer to the paid call's authorization or its settlement
		charged := stock.Disturb(t, world.World, 0, 1, userLostBrokerAnswer(1+int(stock.Seed%2), "/v1/infer/"))
		chat.respond(t, offer, `{"value":"`+sidecar.HarnessFailureRetry+`"}`)
		for {
			message := chat.await(ctx, t, sidecar.HarnessEventMessageEnd)
			if strings.Contains(message.line, directFixtureAnswer) {
				break
			}
		}
		if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
			t.Fatalf("the remote answer's turn: %s", settled.line)
		}
		requireUserPolicyUnsent(t, world, 1)
		if calls := world.provider.Calls(); calls[0].State != computetest.FakeInferenceCallFinished {
			t.Fatalf("the provider's call: %+v", calls[0])
		}
		awaitPassiveVaultT3(t, ctx, "the one remote answer's charge", func(context.Context) (bool, error) {
			balance := phone.balance(t)
			return balance.BalanceNanoUsd == directFixtureFunding-userModelPhoneCharge && balance.HeldNanoUsd == 0, nil
		})
		charged()
		if host.loads.Load() != 0 || host.calls.Load() != 0 {
			t.Fatal("the small phone loaded a model that does not fit it")
		}
		requireUserModelRuns(ctx, t, phone.core, runId)
		closing.Screens().Showed("small phone", "the recommended model", recommended.Reason)
		closing.Screens().Says("small phone", "the recommended model", recommended.Reason)
		closing.Screens().SaysError("small phone", userModelChatView, string(sidecar.InferErrorInsufficientQuota), sidecar.HarnessFailureAddCredit)
		closing.Screens().Says("small phone", userModelChatView, directFixtureAnswer)
		closing.finish(ctx, t)
		stock.Complete()
	})
}
