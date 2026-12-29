//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
)

// A phone's app and its platform-owned state. The key store outlives every SDK instance.
type userSdkPhone struct {
	app      *sdk.Sidecar
	device   *sdk.DeviceLocal
	space    *sdk.NetworkSpace
	settings *sdk.SidecarSettings
	keyStore *s12SdkKeyStore
	// the platform's passkey, which signs after a look at the person's face or finger, nil for a phone with none
	presence sdk.SidecarPresenceSigner
	// the account's sign-in, which its person's pages need beside the device's client, "" where the case holds none
	root string
}

// The network owner account already exists in the test world. Mint the phone's parent
// through the SDK API and let the app enroll its own child through the regular SDK path.
func openUserSdkPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, networkId, ownerUserId server.Id, components ...string) *userSdkPhone {
	t.Helper()
	return openUserSdkPhoneWithRoot(ctx, t, space, userSdkOwnerRoot(networkId, ownerUserId), components...)
}

// The credential the owner of a network signs a phone in with.
func userSdkOwnerRoot(networkId, ownerUserId server.Id) string {
	return session.NewByJwt(networkId, ownerUserId, "dana", false, false).Testing_Sign()
}

func openUserSdkPhoneWithRoot(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string, components ...string) *userSdkPhone {
	t.Helper()
	return openUserSdkPhoneWithApp(ctx, t, space, root, openUserSdkApp, components...)
}

// Enrolls a fixture phone using the supplied native app opener.
func openUserSdkPhoneWithApp(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string,
	openApp func(testing.TB, *userSdkPhone) *sdk.Sidecar, components ...string) *userSdkPhone {
	t.Helper()
	phone := newUserSdkPhone(ctx, t, space, root, openApp, components...)
	enrolled := false
	defer func() {
		if !enrolled {
			phone.close(t)
		}
	}()
	enrollUserSdkPhone(ctx, t, phone)
	enrolled = true
	return phone
}

// Enrolls a phone newUserSdkPhone opened, as its person's one tap does, and sets its network up where nobody has.
func enrollUserSdkPhone(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	s12SdkResult(ctx, t, "enroll", func(callback sdk.SidecarResultCallback) { phone.app.EnrollWithDevice(phone.device, callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	setUpUserSdkNetwork(ctx, t, phone)
}

// How long an app may take to say where its network's log is and whether one stands. A case that keeps its app from the
// log goes on after it, and says itself what it waits for.
const userSdkStartLook = 30 * time.Second

// Sets the network up on the app's set-up page, as its person does where nobody has: no app starts a network's log, its
// own store's either, without that press (DESIGN 7.9, owner decision 1148). Of a hosted network's recovery code the person
// says "Later". A network that has its log, or keeps it on another device, stays as it is, and so does one whose app
// follows none, without EVS.
func setUpUserSdkNetwork(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	core := phone.app.Core()
	if core == nil || !phone.settings.Components.Contains(sdk.SidecarComponentEvs) {
		return
	}
	look, cancel := context.WithTimeout(ctx, userSdkStartLook)
	defer cancel()
	if err := s5Wait(look, func() error {
		mode, _ := core.NetworkStartStore()
		_, err := core.Anchor()
		if mode == sidecar.StorageModeNetwork || err == nil || core.NetworkStart() == sidecar.SidecarNetworkStartAbsent {
			return nil
		}
		return fmt.Errorf("its storage is %q, and its log is not read: %w", mode, err)
	}); err != nil {
		t.Logf("nobody is asked to set the app's network up: %v", err)
		return
	}
	if core.NetworkStart() != sidecar.SidecarNetworkStartAbsent {
		return
	}

	page := phone.app.OpenSetUpViewController(userSdkAccountApi(ctx, t, phone.space, phone.root))
	defer page.Close()
	page.Start()
	pressed, later := false, false
	if err := s5Wait(ctx, func() error {
		shown := page.GetSnapshot()
		if shown.ErrorId != "" {
			t.Fatalf("the set-up page shows %s: %s", shown.StateId, shown.ErrorId)
		}
		switch shown.StateId {
		case sdk.SidecarSetUpIntro:
			if !pressed {
				page.SetUp()
				pressed = true
			}
		case sdk.SidecarSetUpWords:
			if !later {
				page.Later()
				later = true
			}
		case sdk.SidecarSetUpDone, sdk.SidecarSetUpOtherFirst, sdk.SidecarSetUpOwnerFirst:
			return nil
		}
		return fmt.Errorf("the set-up page shows %s", shown.StateId)
	}); err != nil {
		t.Fatalf("set the app's network up: %v", err)
	}
	if core.NetworkStart() == sidecar.SidecarNetworkStartReturn {
		// it started a hosted network on a client of the account's own, and the app takes its own client up again
		s12SdkResult(ctx, t, "enroll after the start", func(callback sdk.SidecarResultCallback) { phone.app.EnrollWithDevice(phone.device, callback) })
		awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
	}
}

// Signs a phone in to root's account: its parent client, and the device the app runs on it.
func signInUserSdkDevice(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string) *sdk.DeviceLocal {
	t.Helper()
	return signInUserSdkDeviceWith(ctx, t, space, root, sdk.DefaultDeviceLocalSettings())
}

// signInUserSdkDevice with a phone's own device settings.
func signInUserSdkDeviceWith(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string, deviceSettings *sdk.DeviceLocalSettings) *sdk.DeviceLocal {
	t.Helper()
	parent, err := signUserSdkClientIn(ctx, space, root, "Dana's phone", "synthetic phone")
	if err != nil || parent == nil || parent.Error != nil || parent.ByClientJwt == "" {
		t.Fatalf("the SDK could not register the phone's parent client: %v", err)
	}

	deviceSettings.AllowProvider = false
	deviceSettings.ProvideExtenderEnabled = false
	deviceSettings.EnableRpc = false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Dana's phone", "synthetic phone", "user-e2e", sdk.NewId(), deviceSettings)
	if err != nil {
		t.Fatalf("open the SDK phone: %v", err)
	}
	return device
}

// A phone signed in to root's network with its app open and unlocked, before its person enrolls it.
func newUserSdkPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string,
	openApp func(testing.TB, *userSdkPhone) *sdk.Sidecar, components ...string) *userSdkPhone {
	t.Helper()
	return newUserSdkPhoneOn(ctx, t, space, root, signInUserSdkDevice(ctx, t, space, root), openApp, components...)
}

// newUserSdkPhone on a device signed in to root's account already.
func newUserSdkPhoneOn(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string, device *sdk.DeviceLocal,
	openApp func(testing.TB, *userSdkPhone) *sdk.Sidecar, components ...string) *userSdkPhone {
	t.Helper()
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.StateDir = t.TempDir()
	for _, component := range components {
		settings.Components.Add(component)
	}
	phone := &userSdkPhone{
		device: device, space: space, settings: settings, root: root,
		keyStore: &s12SdkKeyStore{values: map[string]string{}},
	}
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	phone.app = openApp(t, phone)
	// whatever openApp opened it with
	hearCaseApp(t, phone.app)
	s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, "")
	if phone.app.GetSidecarId() != nil {
		t.Fatal("the new phone already exposes a sidecar ID")
	}
	opened = true
	return phone
}

func (self *userSdkPhone) close(t testing.TB) {
	t.Helper()
	closeCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if self.app != nil {
		if err := self.app.CloseAndWait(closeCtx); err != nil {
			t.Errorf("close the SDK app: %v", err)
		}
	}
	if err := self.device.CloseAndWait(closeCtx); err != nil {
		t.Errorf("close the SDK device: %v", err)
	}
}

func openUserSdkApp(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocal(phone.space, phone.keyStore, phone.presence, phone.settings)
	if err != nil {
		t.Fatalf("open the SDK app: %v", err)
	}
	hearCaseApp(t, app)
	return app
}

// Opens an app that is a phone, a tablet or a desktop to its connected services, though it runs on this system.
func openUserSdkAppOn(platform sidecar.DeviceSealPlatform) func(testing.TB, *userSdkPhone) *sdk.Sidecar {
	return func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		app := openUserSdkApp(t, phone)
		if err := app.Core().InstallDevicePlatformForTest(platform); err != nil {
			t.Fatal(err)
		}
		return app
	}
}

type userSdkEventListener func(*sdk.SidecarEvent)

func (self userSdkEventListener) SidecarEventReceived(event *sdk.SidecarEvent) {
	self(event)
}

// Subscribe before the first read so a state change during setup also wakes the assertion.
func awaitUserSdkState(ctx context.Context, t testing.TB, app *sdk.Sidecar, state sidecar.SidecarState, reason sidecar.SidecarStateReason) {
	t.Helper()
	changed := make(chan struct{}, 1)
	sub := app.AddEventListener(userSdkEventListener(func(event *sdk.SidecarEvent) {
		if event.Kind == string(sidecar.SidecarEventState) {
			select {
			case changed <- struct{}{}:
			default:
			}
		}
	}))
	defer sub.Close()
	for {
		gotState, gotReason := app.GetState(), app.GetStateReason()
		if gotState == string(state) && gotReason == string(reason) {
			return
		}
		select {
		case <-changed:
		case <-ctx.Done():
			t.Fatalf("the SDK app stayed in %q (%q), waiting for %q (%q): %v", gotState, gotReason, state, reason, ctx.Err())
		}
	}
}

// The lines of ur admin delegations beside the live forwarding of apps, each of which delegates to its own device's VPN
// component from its first launch (DESIGN 18.6): none where nobody delegated anything. A second one of the same app's,
// and one that ended, is a line beside.
func userDelegationsBeside(words string, apps ...sidecar.Id) []string {
	beside, seen := []string{}, map[sidecar.Id]bool{}
	for _, line := range strings.Split(strings.TrimSpace(strings.ReplaceAll(words, "\r", "")), "\n") {
		if line == "no Delegation" {
			continue
		}
		index := slices.IndexFunc(apps, func(app sidecar.Id) bool {
			return !seen[app] && strings.HasSuffix(line, "  key live  forwards for sidecar "+app.String()+"  live")
		})
		if index < 0 {
			beside = append(beside, line)
			continue
		}
		seen[apps[index]] = true
	}
	return beside
}
