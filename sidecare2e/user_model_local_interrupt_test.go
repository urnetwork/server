//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MODEL-1's interruptions: a full phone, an app put away halfway through an answer, and an engine that crashes.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The bundled engine under a script that streams each answer itself, so a case
// can stop between two pieces of one.
type userInterruptedEngine struct {
	*userLocalModelHost
	reply func(call int32, request *sidecar.InferRequest, emit func(*sidecar.InferEvent)) error
}

// Streams the script's answer piece by piece, as the phone's bundled engine does.
func (self *userInterruptedEngine) Generate(handle int64, requestJson string, listener sdk.SidecarLocalInferenceListener) error {
	request := &sidecar.InferRequest{}
	if err := json.Unmarshal([]byte(requestJson), request); err != nil || handle != 1 || len(request.Messages) == 0 {
		return fmt.Errorf("the app sent the engine an invalid request on model %d: %v", handle, err)
	}
	emit := func(event *sidecar.InferEvent) {
		if data, err := json.Marshal(event); err == nil {
			listener.OnEvent(string(data))
		}
	}
	if err := self.reply(self.calls.Add(1), request, emit); err != nil {
		return err
	}
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventUsage, Usage: &sidecar.InferUsage{InputTokens: 24, OutputTokens: 8}})
	emit(&sidecar.InferEvent{Kind: sidecar.InferEventEnd})
	return nil
}

// Moves the phone's model folder to the container's own memory volume, small
// enough for a case to fill, and answers what fills it to left bytes.
func userModelSmallVolume(t testing.TB, stateDirectory string) func(left int64) (release func()) {
	t.Helper()
	const volume = "/dev/shm"
	const tmpfsMagic = 0x01021994
	var stat syscall.Statfs_t
	if err := syscall.Statfs(volume, &stat); err != nil || int64(stat.Type) != tmpfsMagic || int64(stat.Blocks)*stat.Bsize > 2*1024*1024*1024 {
		t.Fatalf("the case needs the container's own small %s: %+v, %v", volume, stat, err)
	}
	directory, err := os.MkdirTemp(volume, "ur-phone-models-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	models := filepath.Join(directory, "models")
	if err := os.Mkdir(models, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(models, filepath.Join(stateDirectory, "models")); err != nil {
		t.Fatal(err)
	}
	return func(left int64) func() {
		t.Helper()
		if err := syscall.Statfs(models, &stat); err != nil {
			t.Error(err)
			return func() {}
		}
		path := filepath.Join(directory, "other-app")
		file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			t.Error(err)
			return func() {}
		}
		defer file.Close()
		if err := syscall.Fallocate(int(file.Fd()), 0, 0, int64(stat.Bavail)*stat.Bsize-left); err != nil {
			t.Errorf("fill the phone's storage: %v", err)
		}
		return func() { os.Remove(path) }
	}
}

// MODEL-1's interruptions. Another app fills the phone while the model comes,
// and the pull goes on from its verified chunk once there is room. The phone
// puts the app away halfway through an answer, and the same turn goes on when
// it is back. The engine crashes, and the turn says so and still answers.
func TestE2eUserModel1Interruptions(t *testing.T) {
	stock := newUserVariantRun(t, "MODEL-1", "fake-engine")
	requireUserSdkFixture(t)
	closing := newUserModelClose(t, "MODEL-1", userModelFree, userModelSaved)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		world, space := newUserSdkWorld(t, closing.join, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  compute: {enabled: true, percent: 100}")
		})
		defer world.Close()
		defer space.Close()
		defer prepareUserBot8MirrorAuth(t, world)()
		mirror := newUserModelMirror(ctx, t, world)
		gateUserModelStorage(t, world, mirror, closing.currentCapture())
		network, err := world.AddNetwork(ctx, "sam-local-interrupted", 1, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := worldVerifyNetwork(ctx, network.NetworkId, true, 1024*1024*1024, 100_000_000, time.Hour); err != nil {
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
		(&computeLedgerWorld{World: world}).awaitApiProjection(ctx, network.Owner())
		fill := userModelSmallVolume(t, device.settings.StateDir)

		halfway, wake := make(chan struct{}), make(chan struct{})
		defer sync.OnceFunc(func() {
			select {
			case <-wake:
			default:
				close(wake)
			}
		})()
		const notePrompt = "Read my note and tell me what it says."
		const note = "The rehearsal moved to the small hall."
		const crashPrompt = "Say it once more in one line."
		const crashed = "the engine's process ended"
		engine := &userInterruptedEngine{userLocalModelHost: &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024}}
		engine.reply = func(call int32, request *sidecar.InferRequest, emit func(*sidecar.InferEvent)) error {
			last := request.Messages[len(request.Messages)-1]
			switch call {
			case 1:
				emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "I will open "})
				close(halfway)
				select {
				case <-wake:
				case <-ctx.Done():
					return ctx.Err()
				}
				emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "your note."})
				tool := &sidecar.InferToolCall{Id: "open-note", Name: "read", Arguments: `{"path":"note.txt"}`}
				for _, kind := range []sidecar.InferEventKind{sidecar.InferEventToolCallStart, sidecar.InferEventToolCallArgs, sidecar.InferEventToolCallEnd} {
					emit(&sidecar.InferEvent{Kind: kind, ToolCall: tool})
				}
				return nil
			case 2:
				if last.ToolCallId != "open-note" || !strings.Contains(last.Text(), note) || !userBot8HasText(request, sidecar.InferRoleAssistant, "I will open your note.") {
					return errors.New("the turn came back without its first half or the note")
				}
				emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "It says: " + note})
				return nil
			case 3:
				emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "The small "})
				return errors.New(crashed)
			case 4:
				if !userBot8HasText(request, sidecar.InferRoleUser, crashPrompt) || !userBot8HasText(request, sidecar.InferRoleUser, notePrompt) {
					return errors.New("the call after the crash lost the conversation")
				}
				emit(&sidecar.InferEvent{Kind: sidecar.InferEventText, Text: "The small hall."})
				return nil
			}
			return errors.New("the engine received an unscripted call")
		}
		phone.SetLocalInferenceHost(engine)

		// The first chunk is kept, then another app takes the room.
		var release func()
		link := mirror.attempt(1)
		link.full = sync.OnceFunc(func() { release = fill(0) })
		ended := userModelPullUntilEnd(t, ctx, phone.Models(), link, 1)
		if ended.State != sidecar.InferPullFailed || ended.Error == nil || ended.Error.Code != string(sidecar.InferDownloadErrorNoSpace) {
			t.Fatalf("the pull on a full phone: %+v", ended)
		}
		userModelRecommendation(t, phone, sidecar.InferPullFilePart, mirror.index.ByteCount())
		refuseUserModelPart(ctx, t, phone, engine.userLocalModelHost)
		// Asked again with the storage still full it says the same at once.
		link = mirror.attempt(mirror.index.ChunkCount())
		ended = userModelPullUntilEnd(t, ctx, phone.Models(), link, mirror.index.ChunkCount())
		closing.Screens().Showed("phone", "the model's page on a full phone", fmt.Sprintf("%s %+v", ended.State, ended.Error))
		if calls, _, _ := link.observed(); ended.State != sidecar.InferPullFailed || ended.Error == nil ||
			ended.Error.Code != string(sidecar.InferDownloadErrorNoSpace) || slices.Max(calls) != 0 {
			t.Fatalf("the pull on a phone that stayed full: %+v after %v chunk requests", ended, calls)
		}
		release()
		link = mirror.attempt(mirror.index.ChunkCount())
		// A chaos run adds one more interruption: a chunk refused as the pull goes on, or the vault's answer to a push of
		// the interrupted chat lost.
		pulled := stock.Disturb(t, world, 0, 2, mirror.refusedChunk(1+int(stock.Seed%3)))
		ended = userModelPullUntilEnd(t, ctx, phone.Models(), link, mirror.index.ChunkCount())
		pulled()
		if calls, _, altered := link.observed(); ended.State != sidecar.InferPullDone || !slices.Equal(calls, []int{0, 1, 2, 1}) || altered != 1 {
			t.Fatalf("the pull with room again: %+v after chunk requests %v", ended, calls)
		}
		userModelRecommendation(t, phone, sidecar.InferPullFileWhole, mirror.index.ByteCount())

		workspace := t.TempDir()
		chat := openUserModelPhoneChatIn(ctx, t, phone, workspace, "sam-interrupted", userLocalModel)
		workspace = agentFoldersParent(t, phone.Core())
		closing.hearChat(t, "phone", chat.view)
		runId := userModelRunId(t, phone.Core(), chat.agent)
		closing.plant(userModelAsked, notePrompt, crashPrompt)
		closing.plant("a note", note)
		entries, err := agentFolders(workspace)
		if err != nil || len(entries) != 1 || !entries[0].IsDir() {
			t.Fatalf("the chat did not open one workspace: %v", err)
		}
		if err := os.WriteFile(filepath.Join(workspace, entries[0].Name(), "note.txt"), []byte(note), 0600); err != nil {
			t.Fatal(err)
		}
		landed := stock.Disturb(t, world, 1, 2, userLostPush(1, vaultId))
		if err := chat.view.Prompt(chat.agent, notePrompt); err != nil {
			t.Fatal(err)
		}
		select {
		case <-halfway:
		case <-ctx.Done():
			t.Fatalf("wait for the first half of the answer: %v", ctx.Err())
		}
		chat.view.SetForeground(false)
		close(wake)
		if away := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); away.StopReason != sidecar.HarnessStopBackgrounded {
			t.Fatalf("the turn did not wait for the app: %s", away.line)
		}
		if engine.calls.Load() != 1 {
			t.Fatalf("the engine ran %d calls with the app away", engine.calls.Load())
		}
		chat.view.SetForeground(true)
		for !strings.Contains(chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, "It says: "+note) {
		}
		if back := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); back.StopReason != sidecar.HarnessStopEnded || engine.calls.Load() != 2 {
			t.Fatalf("the turn after the app came back: %s, with %d engine calls", back.line, engine.calls.Load())
		}

		if err := chat.view.Prompt(chat.agent, crashPrompt); err != nil {
			t.Fatal(err)
		}
		if said := chat.await(ctx, t, sidecar.HarnessEventAutoRetryStart); !strings.Contains(said.ErrorMessage, crashed) &&
			!strings.Contains(said.line, string(sidecar.InferErrorEngineFailed)) {
			t.Fatalf("the turn did not say that the engine crashed: %s", said.line)
		}
		for !strings.Contains(chat.await(ctx, t, sidecar.HarnessEventMessageEnd).line, "The small hall.") {
		}
		if settled := chat.await(ctx, t, sidecar.HarnessEventAgentSettled); settled.StopReason != sidecar.HarnessStopEnded || engine.calls.Load() != 4 {
			t.Fatalf("the turn after the crash: %s, with %d engine calls", settled.line, engine.calls.Load())
		}
		if mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the local chat sent %d remote inference requests", mirror.inferenceRequests.Load())
		}
		checkUserModelSpend(t, phone)
		requireUserModelRuns(ctx, t, phone.Core(), runId)
		landed()
		closing.Screens().Says("phone", "the model's page on a full phone", string(sidecar.InferDownloadErrorNoSpace))
		closing.Screens().Says("phone", userModelChatView, "It says: "+note, string(sidecar.InferErrorEngineFailed), "The small hall.")
		closing.finish(ctx, t)
		stock.Complete()
	})
}

// Pulls the model until the pull ends, cutting the link or filling the phone
// once checkpoint chunks are kept.
func userModelPullUntilEnd(t testing.TB, ctx context.Context, models *sdk.SidecarModels, link *userModelPullLink, checkpoint int) *sidecar.InferPullStatus {
	t.Helper()
	defer link.cutAfterCheckpoint()
	updates := make(chan string, 64)
	if err := models.Pull(userLocalModel, userModelPullListener(func(line string) {
		select {
		case updates <- line:
		case <-ctx.Done():
		}
	})); err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case raw := <-updates:
			status := &sidecar.InferPullStatus{}
			if err := json.Unmarshal([]byte(raw), status); err != nil {
				t.Fatal(err)
			}
			if status.Progress != nil && checkpoint <= status.Progress.DoneChunkCount {
				link.cutAfterCheckpoint()
			}
			if status.Ended() {
				return status
			}
		case <-ctx.Done():
			t.Fatalf("wait for the pull: %v", ctx.Err())
		}
	}
}
