//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// A chat that began with no network, in an app that is killed before its agent has a card. The app runs in a process of its own, which
// gets a signal no program can answer, so nothing of it closes or flushes.

package sidecare2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

const (
	// Set to the starting process's id in the process that is the phone's app.
	userModelKillChildEnv = "UR_SIDECAR_MODEL1_KILL_CHILD_PID"
	// How long the app's process lives where nobody kills it.
	userModelKillChildLimit = 3 * time.Minute

	userModelKilledChat = "sam-begun-offline"
)

// What the phone keeps between two runs of its app, and what Sam asks in this one.
type userModelKillInput struct {
	ApiUrl      string
	PlatformUrl string
	// where the release's model files are, as the mirror has it
	ModelOrigin string
	StateDir    string
	Workspace   string
	KeyValues   map[string]string
	Root        string
	Prompt      string
	Note        string
}

// What the app's process tells: once it is open, and once the chat has answered.
type userModelKillReply struct {
	// the phone's keychain as the app left it
	KeyValues map[string]string
	AgentId   string
	RunId     string
	// every line the chat drew
	Lines []string
}

// Sam's phone has no network. He begins a chat with the model on it, reads its answer, and the system kills the app. The app starts again,
// still without a network: the chat is open in his list, under its name, since nothing of it ever left the phone and so no other device can
// have it (harness_untold.go). It goes on where it was, and the model on the phone answers. Once the phone is back, the chat's agent has one
// card, and his other device reads the whole chat, each part of it once.
func TestE2eUserModel1NewChatOffline(t *testing.T) {
	if os.Getenv(userModelKillChildEnv) == strconv.Itoa(os.Getppid()) {
		runUserModelKillChild(t)
		return
	}
	stock := newUserVariantRun(t, "MODEL-1", "fake-engine")
	requireUserSdkFixture(t)
	closing := newUserModelClose(t, "MODEL-1", userModelFree, userModelRebuilt)
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
		defer cancel()
		phone := openUserModelVaultPhone(ctx, t, closing, "sam-chat-begun-offline")
		defer phone.close(t)
		mirror, host, workspace := phone.mirror, phone.host, t.TempDir()
		phone.install(ctx, t)
		// Sam opens no list of models and no chat before he loses his network. The install's end alone reads his settings, without which no
		// chat begins offline (DESIGN-COMPUTE.md §7.10), and the app ends only once this phone keeps them.
		userRecoveryWait(ctx, t, "the phone's own copy of Sam's settings", func() (bool, error) {
			return phone.app.Core().KeepsSettingsForTest(ctx), nil
		})

		begun := phone.killAfterFirstTurn(ctx, t, workspace)
		for _, line := range begun.Lines {
			closing.Screens().Showed("phone", userModelChatView, line)
		}
		runId, err := sidecar.ParseId(begun.RunId)
		if err != nil {
			t.Fatal(err)
		}

		phone.keyStore = &s12SdkKeyStore{values: begun.KeyValues}
		phone.signPersonIn(t, phone.root)
		phone.app = openUserSdkApp(t, phone.userSdkPhone)
		s12SdkResult(ctx, t, "unlock with no network", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		userRecoveryWait(ctx, t, "the restarted app's core with no network", func() (bool, error) {
			core := phone.app.Core()
			state := phone.app.GetState()
			return core != nil && core.Identity() != nil && core.ConfigFollower() != nil && state == string(sidecar.SidecarStateOffline), fmt.Errorf("the app says %q", state)
		})
		// the two calls of the first turn were the killed app's
		host.calls.Store(2)
		phone.app.SetLocalInferenceHost(host)
		chats := openUserModelVaultChats(ctx, t, phone.app, workspace, host)
		defer chats.listener.Close()
		closing.hearChat(t, "phone", chats.view)
		// his app is signed in to his account, which it keeps on the phone: to anybody else the page shows nothing
		api, signOut := openUserSdkAccountApi(ctx, t, phone.space, phone.root)
		defer signOut()
		sessions := phone.app.OpenSessionsViewController(api)
		defer sessions.Close()
		sessions.Start()
		awaitRow := func(phase string, isShown func(row *sdk.SidecarSessionRow) bool) {
			t.Helper()
			userRecoveryWait(ctx, t, phase, func() (bool, error) {
				snapshot := sessions.GetSnapshot()
				for i := range snapshot.Rows.Len() {
					if row := snapshot.Rows.Get(i); row.Key == begun.RunId {
						return row.Label == userModelKilledChat && row.InUseHere && isShown(row), fmt.Errorf("its row is %+v", *row)
					}
				}
				return false, fmt.Errorf("it has no row among %d, and the list says %+v", snapshot.Rows.Len(), *snapshot.Read)
			})
		}
		isOpen := func(row *sdk.SidecarSessionRow) bool {
			return row.AgentId == begun.AgentId && row.Action == sdk.SidecarSessionActionOpen
		}
		awaitRow("the chat open in the list of the restarted app", isOpen)
		if host.calls.Load() != 2 {
			t.Fatalf("opening the chat brought the engine to %d calls", host.calls.Load())
		}
		chats.turn(ctx, t, begun.AgentId, host.second, "I can still answer.", false)
		if host.calls.Load() != 3 || mirror.inferenceRequests.Load() != 0 || mirror.offlineStorageRequests.Load() == 0 {
			t.Fatalf("with no network the chat brought the engine to %d calls, with %d remote requests, and %d reads met the outage",
				host.calls.Load(), mirror.inferenceRequests.Load(), mirror.offlineStorageRequests.Load())
		}

		// a chaos run loses evs' answer to the first thing that the phone sends once it is back
		identity := phone.app.Core().Identity()
		landed := stock.Disturb(t, phone.world, 0, 1, userLostPushOf(identity.ClientId, sidecar.Id{}, nil))
		mirror.offline.Store(false)
		phone.awaitCard(ctx, t, userModelKilledChat)
		awaitRow("the chat still open in the list", isOpen)
		if host.calls.Load() != 3 || mirror.inferenceRequests.Load() != 0 {
			t.Fatalf("the network brought the engine to %d calls, with %d remote requests", host.calls.Load(), mirror.inferenceRequests.Load())
		}
		// the app was down once, which the chat's record says
		landUserModelRun(ctx, t, phone.app.Core(), runId, sidecar.RecordCoverageGapDowntime)
		landed()
		verifyUserModelVault(ctx, t, phone.world, phone.network, phone.vaultId, runId, identity.SidecarId, host, nil)
		checkUserModelSpend(t, phone.app)
		closing.Screens().Says("phone", userModelChatView, "I read the workspace note.", "I can still answer.")
		closing.finish(ctx, t)
		stock.Complete()
	})
}

// Has the phone's app lose its network, begin a chat and answer it, all in a process that is killed then. The network stays away.
func (self *userModelVaultPhone) killAfterFirstTurn(ctx context.Context, t testing.TB, workspace string) *userModelKillReply {
	t.Helper()
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("end the phone's app: %v", err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, executable, "-test.run=^TestE2eUserModel1NewChatOffline$", "-test.timeout="+userModelKillChildLimit.String())
	command.Env = append(os.Environ(), userModelKillChildEnv+"="+strconv.Itoa(os.Getpid()))
	output, err := os.Create(t.TempDir() + "/app.log")
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	command.Stdout, command.Stderr = output, output
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	replies, replyWriter, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer replies.Close()
	command.ExtraFiles = []*os.File{replyWriter}
	err = command.Start()
	replyWriter.Close()
	if err != nil {
		t.Fatalf("start the phone's app: %v", err)
	}
	ended := false
	defer func() {
		if !ended {
			command.Process.Kill()
			command.Wait()
		}
	}()
	orders, answers := json.NewEncoder(stdin), json.NewDecoder(replies)
	told := func(what string) *userModelKillReply {
		t.Helper()
		reply := &userModelKillReply{}
		if err := answers.Decode(reply); err != nil || len(reply.KeyValues) == 0 {
			logged, _ := os.ReadFile(output.Name())
			t.Fatalf("the phone's app ended before %s: %v\n%s", what, err, logged)
		}
		return reply
	}
	if err := orders.Encode(&userModelKillInput{
		ApiUrl: self.space.GetConfiguredApiUrl(), PlatformUrl: self.space.GetConfiguredPlatformUrl(), ModelOrigin: self.mirror.phoneApi,
		StateDir: self.settings.StateDir, Workspace: workspace, KeyValues: userBot4PlatformKeys(self.keyStore), Root: self.root,
		Prompt: self.host.prompt, Note: self.host.note,
	}); err != nil {
		t.Fatal(err)
	}
	told("it was open")
	self.mirror.offline.Store(true)
	if err := orders.Encode(true); err != nil {
		t.Fatal(err)
	}
	reply := told("its chat answered with no network")
	if err := command.Process.Kill(); err != nil {
		t.Fatalf("kill the phone's app: %v", err)
	}
	ended = true
	if err := command.Wait(); err == nil {
		t.Fatal("the killed app ended well")
	}
	return reply
}

// The phone's app in its own process, on the state its last run left. It begins a chat once the network is gone, and waits to be killed.
func runUserModelKillChild(t *testing.T) {
	requireUserSdkFixture(t)
	orders, answers := json.NewDecoder(os.Stdin), json.NewEncoder(os.NewFile(3, "replies"))
	input := &userModelKillInput{}
	if err := orders.Decode(input); err != nil {
		t.Fatalf("read the phone's state: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), userModelKillChildLimit)
	defer cancel()
	sdk.SetExtenderNetworkClientEnabled(false)
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(ctx, input.ApiUrl, input.PlatformUrl, dial)
	defer space.Close()
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.StateDir = input.StateDir
	settings.Components.Add(sdk.SidecarComponentEvs)
	mirror := &userModelMirror{index: userLocalModelIndex(t, userLocalModelData()), phoneApi: input.ModelOrigin}
	sidecar.UseInferReleaseManifestForTest(t, mirror.manifest())
	phone := &userSdkPhone{space: space, settings: settings, keyStore: &s12SdkKeyStore{values: input.KeyValues}}
	phone.device = signInUserSdkDevice(ctx, t, space, input.Root)
	openOpen6App(ctx, t, phone)
	if err := phone.app.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	host := &userLocalModelHost{index: mirror.index, memory: 8 * 1024 * 1024 * 1024, prompt: input.Prompt, note: input.Note}
	phone.app.SetLocalInferenceHost(host)
	chats := openUserModelVaultChats(ctx, t, phone.app, input.Workspace, host)
	lines := make(chan string, 1024)
	chats.view.AddListener(userModelHarnessListener(func(line string) {
		select {
		case lines <- line:
		default:
		}
	}))
	reply := func(what *userModelKillReply) {
		t.Helper()
		what.KeyValues = userBot4PlatformKeys(phone.keyStore)
		if err := answers.Encode(what); err != nil {
			t.Fatal(err)
		}
	}
	reply(&userModelKillReply{})
	var isOffline bool
	if err := orders.Decode(&isOffline); err != nil || !isOffline {
		t.Fatalf("the network stays: %v", err)
	}
	agentId := chats.begin(t, userModelKilledChat)
	chats.leaveNote(t)
	chats.turn(ctx, t, agentId, input.Prompt, "I read the workspace note.", true)
	answered := &userModelKillReply{AgentId: agentId, RunId: chats.agent(t, agentId).Run().Id().String()}
	for 0 < len(lines) {
		answered.Lines = append(answered.Lines, <-lines)
	}
	reply(answered)
	// the kill comes instead of an order
	var more bool
	orders.Decode(&more)
	t.Fatal("nobody killed the phone's app")
}
