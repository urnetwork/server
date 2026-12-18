//go:build sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
)

// A phone's app and its platform-owned state. The key store outlives every SDK instance.
type userSdkPhone struct {
	app      *sdk.Sidecar
	device   *sdk.DeviceLocal
	space    *sdk.NetworkSpace
	settings *sdk.SidecarSettings
	keyStore *s12SdkKeyStore
}

// The network owner account already exists in the test world. Mint the phone's parent
// through the SDK API and let the app enroll its own child through the regular SDK path.
func openUserSdkPhone(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, networkId, ownerUserId server.Id, components ...string) *userSdkPhone {
	t.Helper()
	root := session.NewByJwt(networkId, ownerUserId, "dana", false, false).Testing_Sign()
	return openUserSdkPhoneWithRoot(ctx, t, space, root, components...)
}

func openUserSdkPhoneWithRoot(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string, components ...string) *userSdkPhone {
	t.Helper()
	return openUserSdkPhoneWithApp(ctx, t, space, root, openUserSdkApp, components...)
}

// Enrolls a fixture phone using the supplied native app opener.
func openUserSdkPhoneWithApp(ctx context.Context, t testing.TB, space *sdk.NetworkSpace, root string,
	openApp func(testing.TB, *userSdkPhone) *sdk.Sidecar, components ...string) *userSdkPhone {
	t.Helper()
	phoneApi := space.GetApi()
	previous := phoneApi.GetByJwt()
	phoneApi.SetByJwt(root)
	parent, err := phoneApi.AuthNetworkClientSyncWithContext(ctx, &sdk.AuthNetworkClientArgs{
		DeviceDescription: "Dana's phone",
		DeviceSpec:        "synthetic phone",
	})
	phoneApi.SetByJwt(previous)
	if err != nil || parent == nil || parent.Error != nil || parent.ByClientJwt == "" {
		t.Fatalf("the SDK could not register the phone's parent client: %v", err)
	}

	deviceSettings := sdk.DefaultDeviceLocalSettings()
	deviceSettings.AllowProvider = false
	deviceSettings.ProvideExtenderEnabled = false
	deviceSettings.EnableRpc = false
	device, err := sdk.NewDeviceLocal(space, parent.ByClientJwt, "Dana's phone", "synthetic phone", "user-e2e", sdk.NewId(), deviceSettings)
	if err != nil {
		t.Fatalf("open the SDK phone: %v", err)
	}
	settings := sdk.DefaultSidecarSettings()
	settings.HostClass = sdk.SidecarHostClassIos
	settings.StateDir = t.TempDir()
	for _, component := range components {
		settings.Components.Add(component)
	}
	phone := &userSdkPhone{
		device: device, space: space, settings: settings,
		keyStore: &s12SdkKeyStore{values: map[string]string{}},
	}
	opened := false
	defer func() {
		if !opened {
			phone.close(t)
		}
	}()
	phone.app = openApp(t, phone)
	s12SdkResult(ctx, t, "unlock", func(callback sdk.SidecarResultCallback) { phone.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateUnenrolled, "")
	if phone.app.GetSidecarId() != nil {
		t.Fatal("the new phone already exposes a sidecar ID")
	}
	s12SdkResult(ctx, t, "enroll", func(callback sdk.SidecarResultCallback) { phone.app.EnrollWithDevice(device, callback) })
	awaitUserSdkState(ctx, t, phone.app, sidecar.SidecarStateOnline, "")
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
	app, err := sdk.NewSidecarLocal(phone.space, phone.keyStore, nil, phone.settings)
	if err != nil {
		t.Fatalf("open the SDK app: %v", err)
	}
	return app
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

// The signed admission and the reader key must both be visible before the laptop
// forms a new group for content read by the phone.
func userFindAdmitPhone(ctx context.Context, t testing.TB, owner *sidecart3.T3Device, phone *sdk.Sidecar) {
	t.Helper()
	identity := phone.Core().Identity()
	if identity == nil || identity.SidecarId == owner.Sidecar().Identity().SidecarId ||
		identity.ClientId == owner.Sidecar().Identity().ClientId {
		t.Fatal("the phone has no independent identity")
	}
	approval, err := owner.Sidecar().OpenAdmission(&sidecar.SidecarAdmissionRequest{
		SidecarId: identity.SidecarId, MemberId: owner.MemberId, IdentityPublicKey: identity.IdentityPublicKey,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.Sidecar().DecideApproval(ctx, approval, sidecar.SidecarDecisionApprove, sidecar.SidecarActConfirmed, nil); err != nil {
		t.Fatalf("approve the phone on the laptop: %v", err)
	}
	if _, err := phone.Core().ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the phone's verified configuration did not stand: %v", err)
	}
	config := owner.Follower().Client()
	if err := config.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	state := config.State()
	configRepo, err := sidecar.IdFromBytes(state.Genesis().GetConfigRepoId())
	if err != nil {
		t.Fatal(err)
	}
	gkmArgs, err := owner.Sidecar().GkmApiArgs()
	if err != nil {
		t.Fatal(err)
	}
	gkm, err := sidecar.NewGkmApi(gkmArgs)
	if err != nil {
		t.Fatal(err)
	}
	gkm.SetRepoScopes([]sidecar.GkmRepoScope{{RepoId: configRepo, Role: sidecar.GkmScopeRoleRead}})
	awaitPassiveVaultT3(t, ctx, "the phone's signed reader key", func(ctx context.Context) (bool, error) {
		signed, err := gkm.ReaderKey(ctx, identity.SidecarId)
		if err != nil || signed == nil {
			return false, err
		}
		_, err = sidecar.GkmAdmittedReaderKey(state, signed, identity.SidecarId, time.Now().UnixMilli())
		return err == nil, err
	})
}
