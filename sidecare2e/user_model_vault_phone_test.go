//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// Sam's phone of MODEL-1 for the cases that lose the network: enrolled, with his vault and a model to install, and the chats its app
// draws. One switch takes its whole network away: api, the vault's services and the platform (setOffline).

package sidecare2e

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The phone and the world it is in.
type userModelVaultPhone struct {
	*userSdkPhone
	world   *World
	network *WorldNetwork
	mirror  *userModelMirror
	// what every connection of the phone to the platform goes over, its app's in a process of its own too
	link    *userPlatformLink
	privacy *sidecartest.PrivacyCapture
	vaultId sidecar.Id
	host    *userLocalModelHost
	// its person's sign-in
	root string
	// the space of the world's phones, which the app leaves for one of its own once its person signs in there (signPersonIn)
	shared *sdk.NetworkSpace
}

// Opens the phone of name's network, which has a vault and no local model yet.
func openUserModelVaultPhone(ctx context.Context, t testing.TB, closing *userModelClose, name string) *userModelVaultPhone {
	t.Helper()
	world, shared := newUserSdkWorld(t, closing.join)
	self := &userModelVaultPhone{world: world, privacy: closing.currentCapture(), shared: shared}
	opened := false
	defer func() {
		if !opened {
			self.close(t)
		}
	}()
	platform, err := url.Parse(world.T3().Exchange().PlatformUrl())
	if err != nil {
		t.Fatal(err)
	}
	self.link = newUserPlatformLink(t, platform.Host)
	platform.Host = self.link.address
	strategy := connect.DefaultClientStrategySettings()
	strategy.EnableResilient = false
	space := sdk.NewNetworkSpaceWithUrls(t.Context(), shared.GetApiUrl(), platform.String(), strategy)
	t.Cleanup(space.Close)
	// the world's own space goes to the platform past the link
	shared.Close()
	self.shared = space
	self.mirror = newUserModelMirror(ctx, t, world)
	gateUserModelStorage(t, world, self.mirror, self.privacy)
	network, err := world.AddNetwork(ctx, name, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	self.network, self.root = network, userSdkOwnerRoot(network.NetworkId, network.OwnerUserId)
	self.userSdkPhone = openUserSdkPhoneWithRoot(ctx, t, space, self.root, sdk.SidecarComponentEvs)
	userFindAdmitPhone(ctx, t, network.Owner(), self.app)
	if self.vaultId, err = createWorldMemberVault(ctx, network); err != nil {
		t.Fatal(err)
	}
	if err := self.app.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	self.host = &userLocalModelHost{
		index: self.mirror.index, memory: 8 * 1024 * 1024 * 1024,
		prompt: "Read my workspace note offline " + self.privacy.CanaryText("offline prompt"),
		note:   "Private workspace notes " + self.privacy.CanaryText("offline tool result"),
		second: "Can you still answer this? " + self.privacy.CanaryText("prompt after the outage"),
		third:  "Who are you, new chat? " + self.privacy.CanaryText("prompt of a chat begun offline"),
	}
	self.app.SetLocalInferenceHost(self.host)
	opened = true
	return self
}

// Installs the model over the phone's own link.
func (self *userModelVaultPhone) install(ctx context.Context, t testing.TB) {
	t.Helper()
	available := self.mirror.index.ChunkCount()
	if pull := userModelPull(t, ctx, self.app.Models(), self.mirror.attempt(available), available, false); pull.State != sidecar.InferPullDone {
		t.Fatal("the SDK did not install the verified local model")
	}
}

// Takes the phone's network away, or gives it back. The app reads "offline" by its connection to the platform alone, so a phone that
// only lost api and the vault's services would still say "online".
func (self *userModelVaultPhone) setOffline(offline bool) {
	self.mirror.offline.Store(offline)
	self.link.set(offline, 0)
}

// Ends the app, its space and the world.
func (self *userModelVaultPhone) close(t testing.TB) {
	t.Helper()
	if self.mirror != nil && self.link != nil {
		self.setOffline(false)
	}
	if self.userSdkPhone != nil {
		self.userSdkPhone.close(t)
	}
	self.shared.Close()
	self.world.Close()
}

// Waits until the person's other device reads the card of the chat's agent, which is the phone's and the only one of that name.
func (self *userModelVaultPhone) awaitCard(ctx context.Context, t testing.TB, name string) {
	t.Helper()
	agents := userBotAgentsClient(t, self.network.Owner())
	phoneId := self.app.Core().Identity().SidecarId
	userRecoveryWaitWithin(ctx, t, time.Minute, "the card of a chat that began with no network", func() (bool, error) {
		view, err := agents.Card(ctx, sidecar.AgentName(name))
		if err != nil {
			return false, err
		}
		if view.Card.SidecarId != phoneId {
			return false, fmt.Errorf("%s is an agent of %s", name, view.Card.SidecarId)
		}
		return true, nil
	})
	list, err := agents.List(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	named := slices.DeleteFunc(slices.Clone(list.Agents), func(entry *sidecar.AgentListEntry) bool { return !strings.HasPrefix(entry.Name, name) })
	if len(named) != 1 {
		t.Fatalf("the chat's agent has %d cards", len(named))
	}
}

// The chats of a phone with a local model, as its app draws them.
type userModelVaultChats struct {
	core *sidecar.Sidecar
	view *sdk.SidecarHarness
	host *userLocalModelHost
	// every line the app drew, for one turn at a time
	events   chan string
	listener sdk.Sub
}

// Opens the app's harness with its workspaces in workspace, which takes up the chats the app had open.
func openUserModelVaultChats(ctx context.Context, t testing.TB, app *sdk.Sidecar, workspace string, host *userLocalModelHost) *userModelVaultChats {
	t.Helper()
	view, err := app.NewHarness(fmt.Sprintf(`{"workspace_directory":%q,"mobile":true}`, workspace))
	if err != nil {
		t.Fatal(err)
	}
	self := &userModelVaultChats{core: app.Core(), view: view, host: host, events: make(chan string, 128)}
	self.listener = view.AddListener(userModelHarnessListener(func(event string) {
		select {
		case self.events <- event:
		case <-ctx.Done():
		}
	}))
	return self
}

// Begins a chat with the local model, whose agent has name.
func (self *userModelVaultChats) begin(t testing.TB, name string) (agentId string) {
	t.Helper()
	agentId, err := self.view.NewAgent(fmt.Sprintf(`{"name":%q,"model":%q,"tools":["read"]}`, name, userLocalModel))
	if err != nil {
		t.Fatalf("begin the chat %s: %v", name, err)
	}
	return agentId
}

// The core's agent of a chat.
func (self *userModelVaultChats) agent(t testing.TB, agentId string) sidecar.HarnessAgent {
	t.Helper()
	harness, err := self.core.Harness()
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
	return agent
}

// Puts the person's note in the one workspace the app made.
func (self *userModelVaultChats) leaveNote(t testing.TB) {
	t.Helper()
	opened, err := userOneWorkspace(userWorkspaceParent(t, self.core))
	if err != nil {
		t.Fatalf("the app did not create one private workspace: %v", err)
	}
	if err := os.WriteFile(filepath.Join(opened, "note.txt"), []byte(self.host.note), 0600); err != nil {
		t.Fatal(err)
	}
}

// Asks a chat and waits for its answer, which reads the note first where tool says so.
func (self *userModelVaultChats) turn(ctx context.Context, t testing.TB, agentId string, prompt string, text string, tool bool) {
	t.Helper()
	if err := self.view.Prompt(agentId, prompt); err != nil {
		t.Fatal(err)
	}
	turnCtx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	awaitUserModelTurn(turnCtx, t, self.events, text, self.host, tool)
	// The app reports the answer before the run's own journal is written.
	if err := self.agent(t, agentId).WaitForIdle(ctx); err != nil {
		t.Fatal(err)
	}
}
