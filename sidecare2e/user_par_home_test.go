//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// PAR-11 where Sam's NAS holds the store: a Community network whose stock `ur`
// device keeps everything, a phone that reads from it, and a laptop whose own
// process reaches it over a link the case can cut or slow.
package sidecare2e

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// Opens Sam's NAS, laptop and phone, runs PAR-11 on them and checks that no
// service of the network's own holds any of it.
func runUserPar11Home(t *testing.T, closing *parWaitCase) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		privacy := newUserVariantPrivacy(t)
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Laptop = false
		home := newUserVariantWorld(t, settings)
		ctx, cancel := home.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		phone := home.Phone.app.Core()
		// Sam lets the phone approve, which has it make his vault: another app of his that opened first could make one of
		// its own beside it
		home.AllowPhoneApprovals(ctx, t)
		vaultId := awaitWorldMemberVault(ctx, t, phone.ConfigFollower(), home.Network.MemberId())
		// the laptop is enrolled and joined by its own app, and then runs apart
		settings.OpenApp = func(t testing.TB, laptop *userSdkPhone) *sdk.Sidecar {
			laptop.settings.HostClass = sdk.SidecarHostClassDesktop
			return openUserSdkApp(t, laptop)
		}
		laptop := home.AddPhone(ctx, t)
		var key *sidecar.EvsRepoKey
		awaitPassiveVaultT3(t, ctx, "the vault's key on the phone", func(context.Context) (bool, error) {
			key = phone.GkmHeldKey(vaultId, 1)
			return key != nil, nil
		})
		core := laptop.app.Core()
		// the laptop has only just joined, so the policy that names the vault may still be on its way there
		awaitPassiveVaultT3(t, ctx, "the policy that names the vault on the laptop", func(ctx context.Context) (bool, error) {
			_, err := core.EvsClient().Repo(vaultId).RefIdOf(ctx, sidecar.RecordStreamRefName(core.Identity().SidecarId))
			return !errors.Is(err, sidecar.ErrGkmNoRepo), nil
		})
		userBot4AwaitVaultGeneration(ctx, t, core, core.Identity().SidecarId, vaultId, key)

		closing.keepsItsOwnStore(home.Network, []sidecar.Id{home.Nas.Binding.SidecarId, core.Identity().SidecarId, phone.Identity().SidecarId}, vaultId)

		rig := newUserPar11Rig(ctx, t, home.World, laptop, home.Phone, vaultId)
		// a device looks for a holder it did not find again after half a minute and then a minute (§9.9)
		rig.landing = 90 * time.Second
		// a device reaches another's store over its own connection to the platform and no other way
		platform, err := url.Parse(home.World.T3().Exchange().PlatformUrl())
		if err != nil {
			t.Fatal(err)
		}
		relay := newUserPlatformLink(t, platform.Host)
		platform.Host = relay.address
		rig.link, rig.input.PlatformUrl, rig.input.StoreAtHome = relay, platform.String(), true
		rig.checkPrivate = func(t testing.TB, private []string) {
			for _, text := range private {
				privacy.Capture.AddSecret(text, []byte(text))
			}
			privacy.Check(ctx, t)
			held := append(home.Ingress.Calls("", "evs", ""), home.Ingress.Calls("", "gkm", "")...)
			if tip := home.HostedTip(ctx, t); tip != 0 || len(held) != 0 {
				t.Errorf("api holds a log to %d, and the hosted store took %d requests of a network its NAS keeps", tip, len(held))
			}
		}
		closing.qualification.outage = func(t testing.TB) {
			home.Nas.Stop()
			home.Nas.Start(ctx, t)
			home.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
		}
		runUserPar11(ctx, t, rig, closing)
	})
}
