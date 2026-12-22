//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

import (
	"context"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"

	"github.com/urnetwork/server/sidecart3"
)

// Sam's network with its store on his NAS, a stock `ur daemon`: his laptop runs the desktop app, whose core receives,
// sends and watches the zone, and his phone the iOS app.
func (self *maildnsPrivate) openStore(t testing.TB) context.Context {
	t.Helper()
	hostClass := sdk.SidecarHostClassDesktop
	settings := DefaultUserVariantSettings(userVariantStore)
	settings.Configure = append(settings.Configure, self.closing.join, self.settings.configureMailWorld)
	settings.OpenApp = func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
		t.Helper()
		if hostClass == sdk.SidecarHostClassIos {
			return openUserSdkApp(t, device)
		}
		device.settings.HostClass = hostClass
		app, err := sdk.NewSidecarLocalWithDnsWatchForTest(t, device.space, device.keyStore, nil, device.settings,
			self.settings.configureLaptop, self.watchSettings())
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
	self.network, self.networkId, self.root = &WorldNetwork{T3Network: home.Network}, home.Network.NetworkId, "Bearer "+home.Credential
	home.OpenNas(ctx, t)
	core := home.AddPhone(ctx, t).app.Core()
	hostClass = sdk.SidecarHostClassIos
	settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
	home.OpenPhone(ctx, t)
	home.AllowMail(ctx, t)
	self.closing.keepsItsOwnStore(home.Network, []sidecar.Id{home.Nas.Binding.SidecarId, core.Identity().SidecarId, home.Phone.app.Core().Identity().SidecarId})

	self.laptop = &sidecart3.T3Device{T3Sidecar: &sidecart3.T3Sidecar{Name: maildnsPrivateLaptop}}
	self.openLaptop(ctx, t, core, func(settings *sidecar.MailSettings) (*sidecar.MailClient, error) {
		if _, err := core.MailWith(settings); err != nil {
			return nil, err
		}
		return core.StartMail()
	})
	// The world closes this phone itself.
	self.phone = &maildnsManagedPerson{name: "sam", space: home.Space, phone: home.Phone}
	self.openOutside(ctx, t)
	return ctx
}
