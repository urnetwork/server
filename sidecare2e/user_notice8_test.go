//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// NOTICE-8 (QD-1707, QD-1720, QD-2136): the Android app's gate and forwarding are two controls. api's answer decides
// whether the shell opens the app's sidecar at all. The SDK's own switch, which no answer and no call of the app's
// reaches, decides whether the VPN component forwards. The case drives the calls under the shell: its tabs, titles and
// debug switch are the Android app's own tests.

package sidecare2e

import (
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
)

const (
	notice8Phone    = "Dana's phone"
	notice8NotePath = "harbour.txt"
	notice8Note     = "the harbour key hangs behind the blue lantern"
	// what the device role reports while it forwards nothing (§17.8)
	notice8Legacy = "legacy"
)

// The areas an app shows, in the order api's shell reads them (AN-25).
var notice8Areas = []string{
	sidecar.SidecarAreaBurner, sidecar.SidecarAreaBot, sidecar.SidecarAreaSupport, sidecar.SidecarAreaCompute,
	sidecar.SidecarAreaTeam, sidecar.SidecarAreaBridge, sidecar.SidecarAreaConnectedApps, sidecar.SidecarAreaStorage,
}

// The app's gate, as an operator moves it under the running api: sidecar.yml's preview list and availability switch.
type notice8Gate struct {
	world   *World
	restore []func()
}

// Opens or shuts the switch for everyone, and names the networks that preview.
func (self *notice8Gate) set(open bool, previewIds ...server.Id) {
	settings := self.world.settings
	lines := slices.Clone(settings.SidecarYamlLines)
	if open {
		lines = append(lines, "  "+server.SidecarSwitchAvailability+": {enabled: true}")
	}
	quoted := []string{}
	for _, networkId := range previewIds {
		quoted = append(quoted, strconv.Quote(networkId.String()))
	}
	yaml := worldSidecarYaml(self.world.urnetworkEdge, settings.Push, settings.AclContractGate, lines)(quoted)
	self.restore = append(self.restore, server.Testing_RereadSidecarConfig(yaml))
}

// Puts the world's own file back, newest first.
func (self *notice8Gate) close() {
	for _, restore := range slices.Backward(self.restore) {
		restore()
	}
	self.restore = nil
}

// The VPN component's key store, which counts what forwarding does with it.
type notice8Keys struct {
	stateLock sync.Mutex
	values    map[string]string
	calls     int
}

// Counts the call, and keeps the value in memory.
func (self *notice8Keys) PutSecret(name string, valueBase64 string) int32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls++
	self.values[name] = valueBase64
	return sdk.SidecarForwardKeyStoreOk
}

// Counts the call, and answers the value or that there is none.
func (self *notice8Keys) GetSecret(name string) *sdk.SidecarForwardSecret {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls++
	if value, ok := self.values[name]; ok {
		return &sdk.SidecarForwardSecret{Status: sdk.SidecarForwardSecretPresent, ValueBase64: value}
	}
	return &sdk.SidecarForwardSecret{Status: sdk.SidecarForwardSecretAbsent}
}

// Counts the call. A name that is absent is no error.
func (self *notice8Keys) DeleteSecret(name string) int32 {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.calls++
	delete(self.values, name)
	return sdk.SidecarForwardKeyStoreOk
}

// The names it holds, sorted, and the calls it took.
func (self *notice8Keys) held() ([]string, int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Sorted(maps.Keys(self.values)), self.calls
}

// Dana's Android phone as its app is started again and again: one sign-in, one VPN component's store and directory.
type notice8Android struct {
	*userSdkPhone
	clientJwt  string
	instanceId *sdk.Id
	networkId  *sdk.Id
	keys       *notice8Keys
	forwardDir string
}

// Signs the phone in, with no device and no sidecar yet.
func newNotice8Android(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, networkId server.Id, root string) *notice8Android {
	t.Helper()
	api := space.GetApi()
	api.SetByJwt(root)
	parent, err := api.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{DeviceDescription: notice8Phone, DeviceSpec: "synthetic phone"})
	if err != nil || parent == nil || parent.Error != nil || parent.ByClientJwt == "" {
		t.Fatalf("sign the phone in: %v", err)
	}
	boundId, err := sdk.ParseId(networkId.String())
	if err != nil {
		t.Fatal(err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassAndroid
	settings.StateDir = t.TempDir()
	settings.Components.Add(sdk.SidecarComponentEvs)
	dir := t.TempDir()
	storageDir := filepath.Join(dir, "space")
	if err := os.Mkdir(storageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	sdk.SetSpaceStorageForTest(t, space, storageDir)
	return &notice8Android{
		userSdkPhone: &userSdkPhone{space: space, settings: settings, keyStore: &s12SdkKeyStore{values: map[string]string{}}},
		clientJwt:    parent.ByClientJwt,
		instanceId:   sdk.NewId(),
		networkId:    boundId,
		keys:         &notice8Keys{values: map[string]string{}},
		forwardDir:   filepath.Join(dir, "forward"),
	}
}

// Starts the VPN component as DeviceManager does, whichever way the app's gate stands: always with its own key store and
// directory (QD-1707). forwarding is the SDK's switch.
func (self *notice8Android) startDevice(ctx context.Context, t testing.TB, forwarding bool) {
	t.Helper()
	self.stopDevice(ctx, t)
	settings := sdk.DefaultDeviceLocalSettings()
	settings.AllowProvider = false
	settings.ProvideExtenderEnabled = false
	settings.EnableRpc = false
	settings.ForwardStateDir = self.forwardDir
	sdk.SetForwardingSwitchForTest(t, settings, forwarding)
	device, err := sdk.NewDeviceLocalWithForwardKeyStore(self.space, self.clientJwt, notice8Phone, "synthetic phone", "user-e2e", self.instanceId, settings, self.keys)
	if err != nil {
		t.Fatalf("start the phone's VPN component: %v", err)
	}
	self.device = device
}

// Closes the device, if one runs.
func (self *notice8Android) stopDevice(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.device == nil {
		return
	}
	if err := self.device.CloseAndWait(ctx); err != nil {
		t.Fatalf("stop the phone's VPN component: %v", err)
	}
	self.device = nil
}

// The app's sidecar closes, as it does once the gate closes on it.
func (self *notice8Android) closeApp(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the app's sidecar: %v", err)
	}
	self.app = nil
}

// Closes the app and its device.
func (self *notice8Android) close(ctx context.Context, t testing.TB) {
	t.Helper()
	if self.app != nil {
		self.closeApp(ctx, t)
	}
	self.stopDevice(ctx, t)
}

// What api answers the shell, which opens the app's sidecar on an available answer alone.
func (self *notice8Android) availability(ctx context.Context, t testing.TB) *sdk.SidecarAvailabilityResult {
	t.Helper()
	callback, results := connect.NewBlockingApiCallback[*sdk.SidecarAvailabilityResult](ctx)
	self.space.GetApi().GetSidecarAvailability(callback)
	select {
	case answer := <-results:
		if answer.Error != nil || answer.Result == nil || answer.Result.Components == nil {
			t.Fatalf("ask api whether the app's sidecar may open: %v", answer.Error)
		}
		return answer.Result
	case <-ctx.Done():
		t.Fatalf("ask api whether the app's sidecar may open: %v", ctx.Err())
		return nil
	}
}

// Holds that the gate is shut for reason, with no component offered.
func (self *notice8Android) requireClosed(ctx context.Context, t testing.TB, reason string) {
	t.Helper()
	if answer := self.availability(ctx, t); answer.Available || answer.Reason != reason || answer.Components.Len() != 0 {
		t.Errorf("a closed gate answered available %t, reason %q and %d components, not %q", answer.Available, answer.Reason, answer.Components.Len(), reason)
	}
}

// The files forwarding keeps on the phone: its own directory's and the posture's under the space's storage.
func (self *notice8Android) forwardFiles(t testing.TB) []string {
	t.Helper()
	files := []string{}
	if err := filepath.WalkDir(filepath.Dir(self.forwardDir), func(path string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			files = append(files, entry.Name())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

// Holds the phone to no forwarding at all: no role, no key made and no file written.
func (self *notice8Android) requireNoForwarding(t testing.TB, when string) {
	t.Helper()
	status := self.device.GetBridgeStatus()
	if status.State != notice8Legacy || status.Networks != nil && status.Networks.Len() != 0 {
		t.Errorf("%s the phone forwards: %+v", when, status)
	}
	if names, _ := self.keys.held(); len(names) != 0 {
		t.Errorf("%s the phone made %d forwarding keys", when, len(names))
	}
	if files := self.forwardFiles(t); len(files) != 0 {
		t.Errorf("%s the phone wrote forwarding's files %v", when, files)
	}
}

// The one network the phone forwards for, nil for none.
func (self *notice8Android) forwarding() *sdk.BridgeNetworkStatus {
	if networks := self.device.GetBridgeStatus().Networks; networks != nil && networks.Len() == 1 {
		return networks.Get(0)
	}
	return nil
}

// Waits until the phone forwards for its network with the key set the network's log delegates to, which its own copy of
// the log showed it.
func (self *notice8Android) awaitForwarding(ctx context.Context, t testing.TB, when string) *sdk.BridgeNetworkStatus {
	t.Helper()
	var row *sdk.BridgeNetworkStatus
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	poll := time.NewTicker(150 * time.Millisecond)
	defer poll.Stop()
	for {
		row = self.forwarding()
		if row != nil && !row.Lapsed && row.KeySet == "active" {
			return row
		}
		select {
		case <-poll.C:
			continue
		case <-wait.Done():
		}
		if self.app != nil {
			// the setup runs on its own, so ask once more for its reason
			callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
			self.app.ConfirmForwardingSetup(self.networkId, callback)
			answer := <-results
			t.Fatalf("%s the phone's forwarding never stood (%+v): its setup answers %+v, %v", when, row, answer.Result, answer.Error)
		}
		t.Fatalf("%s the phone's forwarding never stood: %+v", when, self.device.GetBridgeStatus())
	}
}

// NOTICE-8.
func TestE2eUserNotice8(t *testing.T) {
	qualification := qualifyUserReview(t, "NOTICE-8", 3)
	closing := newCaseClose(t, "NOTICE-8", nil)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  bridge: {enabled: true}")
			closing.join(settings)
		})
		// api keeps one long poll for its process, which the phone's component starts and no world ends
		defer controller.Testing_CloseSidecarSyncLongPoll()
		defer world.Close()
		defer space.Close()
		ctx, cancel := world.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		network := userStoreNetwork(ctx, t, world, 1)
		laptop, screens := network.Owner(), closing.Screens()
		gate := &notice8Gate{world: world}
		defer gate.close()
		root := session.NewByJwt(network.NetworkId, network.OwnerUserId, "dana", false, false).Testing_Sign()
		phone := newNotice8Android(ctx, t, space, network.NetworkId, root)
		defer func() {
			ending, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			phone.close(ending, t)
		}()

		// 1. Before any setup, with the gate closed: api opens nothing, so the shell opens no sidecar. The VPN component
		// starts with its store and directory all the same, and makes no key and no file, whichever way the SDK's switch is.
		gate.set(false, network.NetworkId)
		phone.requireClosed(ctx, t, sdk.SidecarAvailabilityReasonGateClosed)
		for _, forwarding := range []bool{true, false} {
			phone.startDevice(ctx, t, forwarding)
			phone.requireNoForwarding(t, "before setup, with the SDK's switch at "+strconv.FormatBool(forwarding)+",")
		}
		if _, calls := phone.keys.held(); calls == 0 {
			t.Log("The VPN component asked its key store nothing before a setup.")
		}

		// 2. The answer changes: in the preview, to a network outside it, then to this one. The app opens and shows each area
		// open, or why it is not. None of what it can call turns forwarding on.
		gate.set(true)
		preview := model.Testing_SetSidecarStage2Live(false)
		phone.requireClosed(ctx, t, sdk.SidecarAvailabilityReasonNotPreview)
		preview()
		gate.set(true, network.NetworkId)
		answer := phone.availability(ctx, t)
		if !answer.Available || answer.Reason != "" || !answer.Components.Contains(server.SidecarGateEvs) {
			t.Fatalf("an open gate answered available %t, reason %q and %d components", answer.Available, answer.Reason, answer.Components.Len())
		}
		phone.app = openUserSdkApp(t, phone.userSdkPhone)
		s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, "")
		enrollUserSdkPhone(ctx, t, phone.userSdkPhone)
		// a chaos run loses api's answer to the laptop's admission of the phone: the laptop says that it is pending and posts
		// the same statements again, and the log holds them once
		if qualification.falls() {
			admitted := qualification.put(t, world, userLostConfigDelta())
			userAdmitCoreTold(ctx, t, laptop, phone.app.Core(), sidecar.ErrSidecarActPending)
			admitted()
		} else {
			userFindAdmitPhone(ctx, t, laptop, phone.app)
		}
		phoneId := phone.app.Core().Identity().SidecarId
		text, err := phone.app.Areas()
		view := &sidecar.SidecarAreasView{}
		if err != nil || json.Unmarshal([]byte(text), view) != nil {
			t.Fatalf("the app's areas did not read: %v", err)
		}
		shown := []string{}
		for _, area := range view.Areas {
			shown = append(shown, area.Area)
			open := area.State == sidecar.SidecarAreaOpen
			if open != (area.Reason == "") {
				t.Errorf("the app shows %s as %s for the reason %q", area.Area, area.State, area.Reason)
			}
			// this app runs no mail, so nothing it has can open the burners' area
			if area.Area == sidecar.SidecarAreaBurner && open {
				t.Errorf("the app shows %s open with nothing behind it", area.Area)
			}
			// each app has the pages of its storage, whatever it runs
			if area.Area == sidecar.SidecarAreaStorage && !open {
				t.Errorf("the app shows %s as %s for the reason %q", area.Area, area.State, area.Reason)
			}
			if area.Area == sidecar.SidecarAreaTeam && !open {
				t.Errorf("the app shows Team as %s: %s", area.State, area.Reason)
			}
		}
		if !slices.Equal(shown, notice8Areas) {
			t.Errorf("the app shows the areas %v", shown)
		}
		screens.Showed(notice8Phone, "its areas", text)
		screens.Says(notice8Phone, "its areas", notice8Areas...)
		// the open app is a whole one: Dana saves a note in it and reads it back
		repoId := userStoreCreateRepo(ctx, t, network, phone.app.GetEvs(), "notes")
		userStoreCatchUp(ctx, t, phone.userSdkPhone)
		// or evs's answer to the note's push, which is one version of it
		saved := qualification.disturb(t, world, userLostPush(1, sidecar.Id(repoId.Bytes())))
		s12SdkResult(ctx, t, "save a note", func(callback sdk.SidecarResultCallback) {
			phone.app.GetEvs().Write(repoId, notice8NotePath, []byte(notice8Note), "", callback)
		})
		note := userFindRead(ctx, t, phone.app.GetEvs(), repoId, notice8NotePath, 0)
		if string(note.Data) != notice8Note {
			t.Errorf("the open app shows another note than Dana saved: %d bytes", len(note.Data))
		}
		userRecoveryWait(ctx, t, "the note's push", func() (bool, error) { return phone.app.Core().EvsClient().QueueCount() == 0, nil })
		saved()
		screens.Showed(notice8Phone, "her note", string(note.Data))
		screens.Says(notice8Phone, "her note", notice8Note)
		phone.app.SetForwardingDevice(phone.device)
		callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		phone.app.ConfirmForwardingSetup(phone.networkId, callback)
		select {
		case set := <-results:
			if set.Error == nil && set.Result != nil && set.Result.Ok {
				t.Error("with the SDK's switch off the app set forwarding up")
			}
		case <-ctx.Done():
			t.Fatalf("the app's setup did not answer: %v", ctx.Err())
		}
		phone.requireNoForwarding(t, "with the app open and the SDK's switch off,")
		t.Log("The app opened on api's answer and set no forwarding up: the SDK's switch was off.")

		// 3. With the SDK's switch on the configured phone forwards. Closing the app's gate closes the app and leaves the
		// phone's forwarding as it was, over a restart of its VPN component too. Only the SDK's switch turns it off.
		phone.startDevice(ctx, t, true)
		phone.app.SetForwardingDevice(phone.device)
		row := phone.awaitForwarding(ctx, t, "with the SDK's switch on")
		if row.NetworkId == nil || row.NetworkId.String() != network.NetworkId.String() {
			t.Fatalf("the phone forwards for another network: %+v", row)
		}
		state := phone.device.GetBridgeStatus().State
		if state == notice8Legacy {
			t.Error("the phone's forwarding role follows no log")
		}
		keyNames, _ := phone.keys.held()
		if len(keyNames) == 0 || len(phone.forwardFiles(t)) == 0 {
			t.Errorf("the configured phone keeps %d forwarding keys and %d files", len(keyNames), len(phone.forwardFiles(t)))
		}
		gate.set(false, network.NetworkId)
		phone.requireClosed(ctx, t, sdk.SidecarAvailabilityReasonGateClosed)
		phone.closeApp(ctx, t)
		phone.awaitForwarding(ctx, t, "with the app's gate closed")
		if after, _ := phone.keys.held(); !slices.Equal(after, keyNames) {
			t.Errorf("closing the app's gate moved forwarding's keys: %d, then %d", len(keyNames), len(after))
		}
		if after := phone.device.GetBridgeStatus().State; after == notice8Legacy {
			t.Error("closing the app's gate ended the phone's forwarding")
		}
		// or the first answer its component waits for as it starts again, and it forwards all the same
		componentId, err := sidecar.ParseId(phone.device.GetClientId().String())
		if err != nil {
			t.Fatal(err)
		}
		restarted := qualification.disturb(t, world, sidecart3.T3ApiFault{Match: userAskedBy(componentId), Count: 1})
		phone.startDevice(ctx, t, true)
		phone.awaitForwarding(ctx, t, "restarted with the app's gate closed")
		restarted()

		phone.stopDevice(ctx, t)
		files := phone.forwardFiles(t)
		_, before := phone.keys.held()
		phone.startDevice(ctx, t, false)
		if status := phone.device.GetBridgeStatus(); status.State != notice8Legacy || phone.forwarding() != nil {
			t.Errorf("with the SDK's switch off the configured phone forwards: %+v", status)
		}
		after, calls := phone.keys.held()
		if calls != before || !slices.Equal(after, keyNames) || !slices.Equal(phone.forwardFiles(t), files) {
			t.Error("with the SDK's switch off the phone's forwarding keys or files moved")
		}
		t.Log("The gate closed the app and left forwarding running. The SDK's switch alone turned it off.")

		capture := world.T3().Net().Capture()
		closing.Plant(capture, "note", notice8Note)
		coreRepoId, err := sidecar.ParseId(repoId.String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := worldKeysAwaitGeneration(ctx, laptop, coreRepoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatal(err)
		}
		laptopEvs, err := laptop.EvsClient()
		if err != nil {
			t.Fatal(err)
		}
		closing.expect(&caseNetwork{
			network: network.T3Network, client: laptop.Follower().Client(),
			deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "laptop", phoneId: notice8Phone},
			files: []*caseRepoFile{{repo: laptopEvs.Repo(coreRepoId), path: notice8NotePath, versions: []*caseFileWrite{
				{deviceName: notice8Phone, byteCount: len(notice8Note)},
			}}},
			statements: []string{"sidecar_admit by laptop", "repo_create by " + notice8Phone, "repo_grant by laptop", "delegation by " + notice8Phone},
		})
		closing.finish(ctx, t)
		qualification.finish(t)
	})
}
