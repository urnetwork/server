//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-1 with neither the vault nor the models' host in reach.

package sidecare2e

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
)

// MODEL-1 with the vault and the models' host out of reach. A turn never waits for the store (R-HARN-13,
// D-PAR-10), so Sam's open chat reads his note with its tool and answers
// offline, from the model on his phone and his settings as last read. Its calls
// wait on the phone and reach his vault, sealed and whole, once it is back. A
// new chat begins and answers without a network too (owner decision 1142): its
// agent's card and its calls are written once the phone is back.
func TestE2eUserModel1ExistingVaultOffline(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-1", "fake-engine")
	requireUserSdkFixture(t)
	closing := newUserModelClose(t, "MODEL-1", userModelFree, userModelRebuilt)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		phone := openUserModelVaultPhone(ctx, t, closing, "sam-local-existing-vault")
		defer phone.close(t)
		mirror, host := phone.mirror, phone.host
		host.third = "Who are you, new chat? " + phone.privacy.CanaryText("prompt of a chat begun offline")
		// a chaos run refuses the phone one chunk, or loses the vault's answer to the offline turn's first push
		pulled := stock.Disturb(t, phone.world, 0, 2, mirror.refusedChunk(1+int(stock.Seed%3)))
		phone.install(ctx, t)
		pulled()
		userModelRecommendation(t, phone.app, sidecar.InferPullFileWhole, mirror.index.ByteCount())

		chats := openUserModelVaultChats(ctx, t, phone.app, t.TempDir(), host)
		defer chats.listener.Close()
		closing.hearChat(t, "phone", chats.view)
		agentId := chats.begin(t, "sam-existing-vault")
		chats.leaveNote(t)
		runId := chats.agent(t, agentId).Run().Id()

		phone.setOffline(true)
		chats.turn(ctx, t, agentId, host.prompt, "I read the workspace note.", true)
		if host.loads.Load() != 1 || host.calls.Load() != 2 || mirror.offlineStorageRequests.Load() == 0 {
			t.Fatalf("the offline turn made %d model loads and %d engine calls, and %d reads met the outage",
				host.loads.Load(), host.calls.Load(), mirror.offlineStorageRequests.Load())
		}
		t.Log("the open chat read its note and answered with the phone offline")

		phone.setOffline(false)
		landed := stock.Disturb(t, phone.world, 1, 2, userLostPush(1, phone.vaultId))
		chats.turn(ctx, t, agentId, host.second, "I can still answer.", false)
		if host.loads.Load() != 1 || host.calls.Load() != 3 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the chat made %d model loads, %d engine calls and %d remote requests", host.loads.Load(), host.calls.Load(), mirror.inferenceRequests.Load())
		}
		checkUserModelSpend(t, phone.app)
		phoneId := phone.app.Core().Identity().SidecarId
		landUserModelRun(ctx, t, phone.app.Core(), runId)
		landed()
		verifyUserModelVault(ctx, t, phone.world, phone.network, phone.vaultId, runId, phoneId, host, nil)

		if err := chats.view.Close(agentId); err != nil {
			t.Fatalf("close the local Harness agent: %v", err)
		}
		phone.setOffline(true)
		newId := chats.begin(t, "sam-new-offline")
		newRunId := chats.agent(t, newId).Run().Id()
		chats.turn(ctx, t, newId, host.third, "I began without a network.", false)
		if host.calls.Load() != 4 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the new chat brought the engine to %d calls, with %d remote requests", host.calls.Load(), mirror.inferenceRequests.Load())
		}
		t.Log("a new chat began and answered with the phone offline")
		phone.setOffline(false)
		phone.awaitCard(ctx, t, "sam-new-offline")
		landUserModelRun(ctx, t, phone.app.Core(), newRunId)
		desk, err := phone.network.Owner().Sidecar().Record()
		if err != nil {
			t.Fatal(err)
		}
		saved, err := desk.SessionReader().Open(ctx, phone.vaultId, newRunId)
		if err != nil || saved == nil || len(saved.Calls) != 1 || saved.Calls[0].WriterSidecarId != phoneId {
			t.Fatalf("the new chat's one call in the vault: %+v, %v", saved, err)
		}
		closing.Screens().Says("phone", userModelChatView, "I read the workspace note.", "I can still answer.", "I began without a network.")
		closing.finish(ctx, t)
		stock.Complete()
	})
}

// Sends what the phone holds of a run to the member's vault, whole and with gaps alone.
func landUserModelRun(ctx context.Context, t testing.TB, core *sidecar.Sidecar, runId sidecar.Id, gaps ...string) {
	t.Helper()
	runs, err := core.Runs()
	if err != nil {
		t.Fatal(err)
	}
	if saved, err := runs.Get(runId); err != nil || saved == nil || !slices.Equal(saved.Gaps, gaps) {
		t.Fatalf("the chat's record on the phone: %+v, %v", saved, err)
	}
	record, err := core.Record()
	if err != nil {
		t.Fatal(err)
	}
	if err := flushCaseRecord(ctx, record); err != nil {
		t.Fatalf("land the offline turn in the member's vault: %v", err)
	}
}
