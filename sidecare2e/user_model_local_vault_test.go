//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// MODEL-1 with the network gone. A run starts only under a vault claim the
// phone has just verified, and every answer waits for its delivery review
// (QD-1759, QD-2094). An unreachable vault answers neither, so the turn ends at
// once and says why. It loads nothing, sends nothing and charges nothing, and
// the same chat answers when the vault is back.
func TestE2eUserModel1ExistingVaultOffline(t *testing.T) {
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t)
		defer world.Close()
		defer space.Close()
		mirror := newUserModelMirror(ctx, t, world)
		gateUserModelStorage(t, world, mirror, sidecartest.NewPrivacyCapture())
		network, err := world.AddNetwork(ctx, "sam-local-existing-vault", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		device := openUserSdkPhone(ctx, t, space, network.NetworkId, network.OwnerUserId, sdk.SidecarComponentEvs)
		defer device.close(t)
		phone := device.app
		userFindAdmitPhone(ctx, t, network.Owner(), phone)
		vaultId, err := createWorldMemberVault(ctx, network)
		if err != nil {
			t.Fatal(err)
		}
		if err := phone.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		modelConfig, err := phone.Core().MemberHarnessConfig()
		if err != nil {
			t.Fatal(err)
		}
		if read, err := modelConfig.Read(ctx); err != nil || read == nil || read.Source != sidecar.MemberHarnessConfigSourceMissing || read.VaultId != vaultId {
			t.Fatalf("the phone did not read its existing vault's default policy: %+v, %v", read, err)
		}

		const prompt = "Can you chat offline?"
		const answer = "I can now that the vault is back."
		host := &userInterruptedEngine{userLocalModelHost: &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024}}
		host.reply = func(call int32, request *sidecar.InferRequest, emit func(*sidecar.InferEvent)) error {
			if call != 1 || !userBot8HasText(request, sidecar.InferRoleUser, prompt) {
				return errors.New("the engine received an unscripted call")
			}
			emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: answer})
			return nil
		}
		phone.SetLocalInferenceHost(host)
		available := mirror.index.ChunkCount()
		pull := userModelPull(t, ctx, phone.Models(), mirror.attempt(available), available, false)
		if pull.State != sidecar.InferPullDone {
			t.Fatal("the SDK did not install the verified local model")
		}
		userModelRecommendation(t, phone, sidecar.InferPullFileWhole, mirror.index.ByteCount())
		chat := openUserModelPhoneChat(ctx, t, phone, "sam-existing-vault", userLocalModel)
		defer func() {
			if err := chat.view.Close(chat.agent); err != nil {
				t.Errorf("close the local Harness agent: %v", err)
			}
		}()

		mirror.offline.Store(true)
		defer mirror.offline.Store(false)
		offlineCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		before := mirror.offlineStorageRequests.Load()
		if read, err := phone.Core().ModelsKey(offlineCtx); read != nil ||
			!sidecar.IsEvsRefusal(err, protocol.EvsRefusalCode_EVS_REFUSAL_UNAVAILABLE) || mirror.offlineStorageRequests.Load() <= before {
			t.Fatalf("the phone's offline policy read did not reach the gated vault: %+v, %v", read, err)
		} else {
			t.Logf("the installed model's policy could not reach the vault: %v", err)
		}
		router, err := phone.Core().InferRouter()
		if err != nil {
			t.Fatal(err)
		}
		var refusal *sidecar.InferError
		err = router.Check(offlineCtx, &sidecar.InferRequest{Model: userLocalModel})
		if !errors.As(err, &refusal) || refusal.Code != sidecar.InferErrorModelRefused ||
			refusal.Reason != string(sidecar.ComputeModelRuleAllow) || refusal.Model != userLocalModel {
			t.Fatalf("the route did not refuse this model's unreadable allow policy: %v", err)
		}
		if err := chat.view.Prompt(chat.agent, prompt); err != nil {
			t.Fatal(err)
		}
		settled := chat.await(offlineCtx, t, sidecar.HarnessEventAgentSettled)
		if settled.StopReason != sidecar.HarnessStopCheckFailed || !strings.Contains(settled.ErrorMessage, "the delivery reviewer is unavailable") {
			t.Fatalf("the offline turn did not say why it stopped: %s", settled.line)
		}
		if host.loads.Load() != 0 || host.calls.Load() != 0 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the refused turn made %d model loads, %d engine calls and %d remote requests", host.loads.Load(), host.calls.Load(), mirror.inferenceRequests.Load())
		}

		mirror.offline.Store(false)
		if err := chat.view.Prompt(chat.agent, prompt); err != nil {
			t.Fatal(err)
		}
		for !strings.Contains(chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, answer) {
		}
		if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded {
			t.Fatalf("the chat after the vault came back: %s", settled.line)
		}
		if host.loads.Load() != 1 || host.calls.Load() != 1 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the phone back online made %d model loads, %d engine calls and %d remote requests", host.loads.Load(), host.calls.Load(), mirror.inferenceRequests.Load())
		}
		checkUserModelSpend(t, phone)
	})
}
