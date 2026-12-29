//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-1 with neither the vault nor the models' host in reach.

package sidecare2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// MODEL-1 with the vault and the models' host out of reach. A turn never waits for the store (R-HARN-13,
// D-PAR-10), so Sam's open chat reads his note with its tool and answers
// offline, from the model on his phone and his settings as last read. Its calls
// wait on the phone and reach his vault, sealed and whole, once it is back. A
// new chat no longer waits for its claim (owner decision 1142), but its agent's
// card has to be written first (DESIGN-COMPUTE 7.10, 20.5), so none starts
// offline yet, and the app says so.
func TestE2eUserModel1ExistingVaultOffline(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-1", "fake-engine")
	requireUserSdkFixture(t)
	closing := newUserModelClose(t, "MODEL-1", userModelFree, userModelRebuilt)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join)
		defer world.Close()
		defer space.Close()
		privacy := closing.currentCapture()
		mirror := newUserModelMirror(ctx, t, world)
		gateUserModelStorage(t, world, mirror, privacy)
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

		host := &userLocalModelHost{
			index: mirror.index, memory: 8 * 1024 * 1024 * 1024,
			prompt: "Read my workspace note offline " + privacy.CanaryText("offline prompt"),
			note:   "Private workspace notes " + privacy.CanaryText("offline tool result"),
			second: "Can you still answer this? " + privacy.CanaryText("prompt after the outage"),
		}
		phone.SetLocalInferenceHost(host)
		available := mirror.index.ChunkCount()
		// a chaos run refuses the phone one chunk, or loses the vault's answer to the offline turn's first push
		pulled := stock.Disturb(t, world, 0, 2, mirror.refusedChunk(1+int(stock.Seed%3)))
		pull := userModelPull(t, ctx, phone.Models(), mirror.attempt(available), available, false)
		pulled()
		if pull.State != sidecar.InferPullDone {
			t.Fatal("the SDK did not install the verified local model")
		}
		userModelRecommendation(t, phone, sidecar.InferPullFileWhole, mirror.index.ByteCount())

		workspace := t.TempDir()
		view, err := phone.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, workspace))
		if err != nil {
			t.Fatal(err)
		}
		spec := func(name string) string {
			return fmt.Sprintf(`{"name":%q,"model":%q,"tools":["read"]}`, name, userLocalModel)
		}
		agentId, err := view.NewAgent(spec("sam-existing-vault"))
		if err != nil {
			t.Fatal(err)
		}
		opened, err := userOneWorkspace(userWorkspaceParent(t, phone.Core()))
		if err != nil {
			t.Fatalf("the app did not create one private workspace: %v", err)
		}
		if err := os.WriteFile(filepath.Join(opened, "note.txt"), []byte(host.note), 0600); err != nil {
			t.Fatal(err)
		}
		harness, err := phone.Core().Harness()
		if err != nil {
			t.Fatal(err)
		}
		id, err := sidecar.ParseId(agentId)
		if err != nil {
			t.Fatal(err)
		}
		agent, ok := harness.Agent(id)
		if !ok {
			t.Fatal("the SDK did not open its core run")
		}
		runId := agent.Run().Id()
		events := make(chan string, 128)
		listener := view.AddListener(userModelHarnessListener(func(event string) {
			select {
			case events <- event:
			case <-ctx.Done():
			}
		}))
		defer listener.Close()
		closing.hearChat(t, "phone", view)
		turn := func(prompt string, text string, tool bool) {
			t.Helper()
			if err := view.Prompt(agentId, prompt); err != nil {
				t.Fatal(err)
			}
			turnCtx, stop := context.WithTimeout(ctx, 30*time.Second)
			defer stop()
			awaitUserModelTurn(turnCtx, t, events, text, host, tool)
			// The app reports the answer before the run's own journal is written.
			if err := agent.WaitForIdle(ctx); err != nil {
				t.Fatal(err)
			}
		}

		mirror.offline.Store(true)
		defer mirror.offline.Store(false)
		turn(host.prompt, "I read the workspace note.", true)
		if host.loads.Load() != 1 || host.calls.Load() != 2 || mirror.offlineStorageRequests.Load() == 0 {
			t.Fatalf("the offline turn made %d model loads and %d engine calls, and %d reads met the outage",
				host.loads.Load(), host.calls.Load(), mirror.offlineStorageRequests.Load())
		}
		t.Log("the open chat read its note and answered with the phone offline")

		mirror.offline.Store(false)
		landed := stock.Disturb(t, world, 1, 2, userLostPush(1, vaultId))
		turn(host.second, "I can still answer.", false)
		if host.loads.Load() != 1 || host.calls.Load() != 3 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the chat made %d model loads, %d engine calls and %d remote requests", host.loads.Load(), host.calls.Load(), mirror.inferenceRequests.Load())
		}
		checkUserModelSpend(t, phone)
		runs, err := phone.Core().Runs()
		if err != nil {
			t.Fatal(err)
		}
		if saved, err := runs.Get(runId); err != nil || saved == nil || len(saved.Gaps) != 0 {
			t.Fatalf("the chat's record on the phone: %+v, %v", saved, err)
		}
		record, err := phone.Core().Record()
		if err != nil {
			t.Fatal(err)
		}
		if err := record.Flush(ctx); err != nil {
			t.Fatalf("land the offline turn in the member's vault: %v", err)
		}
		landed()
		verifyUserModelVault(ctx, t, world, network, vaultId, runId, phone.Core().Identity().SidecarId, host, nil)

		if err := view.Close(agentId); err != nil {
			t.Fatalf("close the local Harness agent: %v", err)
		}
		mirror.offline.Store(true)
		_, err = view.NewAgent(spec("sam-new-offline"))
		if err == nil || !strings.Contains(err.Error(), "evs ") || strings.Contains(err.Error(), sidecar.ErrSessionClaimUnavailable.Error()) {
			t.Fatalf("a new chat offline, whose agent's card can't be written yet: %v", err)
		}
		closing.Screens().Showed("phone", "a new chat offline", err.Error())
		if host.calls.Load() != 3 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the refused chat made an engine call or a remote request: %d, %d", host.calls.Load(), mirror.inferenceRequests.Load())
		}
		mirror.offline.Store(false)
		closing.Screens().Says("phone", userModelChatView, "I read the workspace note.", "I can still answer.")
		closing.finish(ctx, t)
		stock.Complete()
	})
}
