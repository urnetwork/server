//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Records the current hosted-vault limitation separately from fresh enrollment.
// An unreachable vault leaves the member's model policy unreadable. The installed
// local model is then refused before the engine starts, even with no override.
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

		host := &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024}
		phone.SetLocalInferenceHost(host)
		available := mirror.index.ChunkCount()
		pull := userModelPull(t, ctx, phone.Models(), mirror.attempt(available), available, false)
		if pull.State != sidecar.InferPullDone {
			t.Fatal("the SDK did not install the verified local model")
		}
		userModelRecommendation(t, phone, sidecar.InferPullFileWhole, mirror.index.ByteCount())
		harness, err := phone.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, t.TempDir()))
		if err != nil {
			t.Fatal(err)
		}
		id, err := harness.NewAgent(fmt.Sprintf(`{"name":"sam-existing-vault","model":%q}`, userLocalModel))
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := harness.Close(id); err != nil {
				t.Errorf("close the local Harness agent: %v", err)
			}
		}()
		events := make(chan string, 32)
		listener := harness.AddListener(userModelHarnessListener(func(line string) {
			select {
			case events <- line:
			case <-ctx.Done():
			}
		}))
		defer listener.Close()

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
		if err := harness.Prompt(id, "Can you chat offline?"); err != nil {
			t.Fatal(err)
		}
		for {
			select {
			case line := <-events:
				var event struct {
					Type  sidecar.HarnessEventType `json:"type"`
					Title string                   `json:"title"`
				}
				if err := json.Unmarshal([]byte(line), &event); err != nil {
					t.Fatal(err)
				}
				switch event.Type {
				case sidecar.HarnessEventUiRequest:
					if !strings.Contains(event.Title, "model_refused") || host.loads.Load() != 0 || host.calls.Load() != 0 || mirror.inferenceRequests.Load() != 0 {
						t.Fatalf("expected refusal before dispatch, with zero engine calls and remote requests: %s", line)
					}
					t.Logf("the offline vault stopped the installed local model before it loaded: %s", line)
					return
				case sidecar.HarnessEventAutoRetryStart, sidecar.HarnessEventAgentSettled:
					t.Fatalf("the installed model did not surface the current offline refusal: %s", line)
				}
			case <-offlineCtx.Done():
				t.Fatalf("wait for the native app's offline refusal: %v", offlineCtx.Err())
			}
		}
	})
}
