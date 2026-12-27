//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The store variant of MAILDNS-18: a NAS with a stock ur holds the network.

package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/sidecart3"
)

// Sam's network with its store on his laptop, which runs the desktop app: on Community the device that holds the store
// is the one that receives the network's mail, and this one sends and watches the zone too. His phone, the iOS app,
// joins that store.
func (self *maildnsPrivate) openStore(t testing.TB) context.Context {
	t.Helper()
	var coreSettings *sidecar.SidecarSettings
	settings := DefaultUserVariantSettings(userVariantStore)
	settings.Configure = append(settings.Configure, self.closing.join, self.settings.configureMailWorld)
	settings.OpenApp = func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		device.settings.HostClass = sdk.SidecarHostClassDesktop
		app, err := sdk.NewSidecarLocalWithDnsWatchForTest(t, device.space, device.keyStore, nil, device.settings,
			func(settings *sidecar.SidecarSettings) {
				self.settings.configureLaptop(settings)
				coreSettings = settings
			}, self.watchSettings())
		if err != nil {
			t.Fatalf("open the laptop's app: %v", err)
		}
		hearCaseApp(t, app)
		return app
	}
	home := newUserVariantBase(t, settings)
	ctx, cancel := home.World.StepContext(t.Context(), self.settings.CaseTimeout)
	userVariantCleanup(t, cancel)
	self.openWorld(t, home.World)
	home.SignUp(ctx, t)
	self.network, self.networkId = &WorldNetwork{T3Network: home.Network}, home.Network.NetworkId
	self.root = "Bearer " + home.Credential

	laptop := home.newApp(ctx, t)
	enrollUserSdkPhone(ctx, t, laptop)
	core := laptop.app.Core()
	awaitUserMailStorage(ctx, t, laptop.app, sidecar.StorageModeIsland)
	userVariantResult(ctx, t, "make the laptop the network's store", func(callback sdk.SidecarResultCallback) {
		laptop.app.Storage().SetStoreIndexer(laptop.app.GetSidecarId(), nil, callback)
	})
	awaitUserMailStorage(ctx, t, laptop.app, sidecar.StorageModeNetwork)
	store := &userMailStore{userVariantWorld: home, keeper: laptop, sidecarIds: []sidecar.Id{core.Identity().SidecarId}}
	store.saveMailPolicy(ctx, t, core, self.settings.Mail.AclGrants)
	openUserMailVault(ctx, t, "the laptop", home.Network.MemberId(), core)

	settings.OpenApp = nil
	settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
	phone := home.NewPhone(ctx, t)
	enrollUserSdkPhone(ctx, t, phone)
	store.joinPhone(ctx, t, phone)
	self.closing.keepsItsOwnStore(home.Network, store.sidecarIds)

	self.laptop = sidecart3.NewT3AppDevice(home.Network, maildnsPrivateLaptop, coreSettings, core)
	func() {
		defer func() {
			if t.Failed() {
				t.Logf("while Sam's laptop did not take his mail, its mail waited in:\n%s", userMailStacks())
			}
		}()
		self.openLaptop(ctx, t, core, func(settings *sidecar.MailSettings) (*sidecar.MailClient, error) {
			if _, err := core.MailWith(settings); err != nil {
				return nil, err
			}
			return core.StartMail()
		})
	}()
	// The world closes this phone itself.
	self.phone = &maildnsManagedPerson{name: "sam", space: home.Space, phone: phone}
	self.phone.awaitRecords(ctx, t)
	self.openOutside(ctx, t)
	return ctx
}
