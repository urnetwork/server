//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MODEL-9 on Community: Dana is alone on her network, whose store is her NAS, and her laptop, her server and her phone
// each run the SDK's app. This world enrolls no enclave on it, so that choice is the hosted variant's.
package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/computehost"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/computeservice"
)

// Dana's NAS, which is her network's store.
type userPlanNasStore struct {
	home *userVariantWorld
	// The person's devices beside it and the vault they share, which each reads again once the NAS is back. None where a
	// case waits for its devices itself.
	devices []*userPlanDevice
	vault   sidecar.Id
}

// See userPlanStore.
func (self *userPlanNasStore) stop(t testing.TB) {
	t.Helper()
	self.home.Nas.Stop()
}

// See userPlanStore.
func (self *userPlanNasStore) start(t testing.TB, ctx context.Context) {
	t.Helper()
	self.home.Nas.Start(ctx, t)
	self.home.Nas.AwaitStorage(ctx, t, sidecar.StorageModeNetwork)
	// each device found it away and redials on its own time, and a write at its terminal is refused until then
	for _, device := range self.devices {
		userRecoveryWait(ctx, t, device.Name+" to reach the NAS again", func() (bool, error) {
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			_, err := device.Sidecar().EvsClient().Repo(self.vault).ReadHead(ctx, &sidecar.EvsReadArgs{Path: sidecar.MemberHarnessConfigPath,
				Fresh: true, NoWait: true, MaxByteCount: 1024 * 1024}, io.Discard)
			return err == nil, err
		})
	}
}

// See userPlanStore.
func (self *userPlanNasStore) readsOn() bool {
	return false
}

// See userPlanStore. A NAS that is switched off ends no stream: a read on one that was open is answered once the NAS was
// silent for PeerSilenceTimeout (§6.7), and one that found it away asks again after HolderRetryInterval (§11.11).
func (self *userPlanNasStore) answerLimit() time.Duration {
	return userParStoreBackLimit()
}

// See userPlanStore.
func (self *userPlanNasStore) requireAway(t testing.TB, err error) {
	t.Helper()
	if !errors.Is(err, sidecar.ErrEvsHolderOffline) {
		t.Fatalf("a read with the NAS off: %v", err)
	}
}

// See the file's comment.
func runUserModel9Store(t *testing.T, executable string, local sidecar.InferLocalEngine, qualification *userPlanQualification, closing *userModelClose) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		var plans *userPlanWorld
		hostClass := sdk.SidecarHostClassDesktop
		names, opened := []string{"dana-laptop", userModel9Home, "dana-phone"}, 0
		settings := DefaultUserVariantSettings(userVariantStore)
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) { configureComputeLedgerWorld(settings, "") })
		settings.OpenApp = func(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
			t.Helper()
			device.settings.HostClass = hostClass
			app, err := sdk.NewSidecarLocalWithCoreSettingsForTest(t, device.space, device.keyStore, nil, device.settings,
				func(settings *sidecar.SidecarSettings) {
					plans.configure("", settings)
					plans.watchApp(names[opened], device.settings.StateDir, settings)
					opened++
				})
			if err != nil {
				t.Fatalf("open the SDK app: %v", err)
			}
			return app
		}
		home := newUserVariantBase(t, settings)
		// Four devices enroll and join by their terminals before the case begins.
		ctx, cancel := home.World.StepContext(t.Context(), settings.OpenTimeout+5*time.Minute)
		defer cancel()
		compute := attachComputeLedgerWorld(t, home.World)
		if err := compute.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}
		// The broker reads who calls as its block does. The direct world's own gate looks for every network's
		// configuration at api, which holds none of a Community network (D-CACL-9).
		callers, closeCallers, err := computehost.NewHostAuthState(home.World.T3().Context(), home.World.T3().Host(),
			computeservice.DefaultComputeEngineSettings(), nil, &computehost.HostDeps{ServiceTokens: home.World.T3().ServiceTokens()})
		if err != nil {
			t.Fatal(err)
		}
		home.World.T3().OnClose(closeCallers)
		plans = newUserPlanWorld(t, ctx, newExtendedDirectComputeWorld(t, ctx, compute, &directFixtureClock{}, &directComputeExtension{
			deps: func(deps *computeservice.ComputeEngineDeps) { deps.AuthState = callers },
		}))
		nas := &userPlanNasStore{home: home}
		plans.store = nas
		plans.closing = closing
		plans.widenModel9(t, ctx)
		home.SignUp(ctx, t)
		home.OpenNas(ctx, t)
		networkId := home.NetworkId()
		plans.ledger.allowNetwork(networkId)
		cores := []*sidecar.Sidecar{home.AddPhone(ctx, t).app.Core(), home.AddPhone(ctx, t).app.Core()}
		hostClass = sdk.SidecarHostClassIos
		home.OpenPhone(ctx, t)
		cores = append(cores, home.Phone.app.Core())

		// Dana's vault, and her devices as they read it.
		memberId := home.Network.MemberId()
		vault := makeUserPlanVault(ctx, t, cores[2], memberId)
		devices := []*userPlanDevice{}
		for i, core := range cores {
			awaitUserPlanVault(ctx, t, names[i], core, vault)
			home.NameDevice(ctx, t, core.Identity().SidecarId, names[i])
		}
		// The broker takes a call of the network's devices once it knows that the network keeps its own store, and whose
		// it is.
		userRecoveryWait(ctx, t, "the broker to know Dana's network", func() (bool, error) {
			_, answer := callers.Features(networkId)
			return answer == computeservice.ComputeAuthAllowed, fmt.Errorf("the broker answers %d", answer)
		})
		// A saved head stands on every device before a call depends on it.
		stand := func(version uint64) {
			t.Helper()
			for i, core := range cores {
				config, err := core.ConfigFollower().WaitStanding(ctx)
				if err == nil {
					_, err = config.WaitFor(ctx, version)
				}
				if err != nil {
					t.Fatalf("%s did not verify version %d: %v", names[i], version, err)
				}
			}
		}
		for i, core := range cores {
			var engine sidecar.InferLocalEngine
			if i == 0 {
				engine = local
			}
			devices = append(devices, plans.installCore(t, ctx, names[i], core, engine))
		}
		laptop, server, phone := devices[0], devices[1], devices[2]
		nas.devices, nas.vault = devices, vault
		// nothing of Dana's network may stand in the cloud's stores: her NAS holds it all
		sidecarIds := []sidecar.Id{home.Nas.Binding.SidecarId}
		for _, core := range cores {
			sidecarIds = append(sidecarIds, core.Identity().SidecarId)
		}
		closing.keepsItsOwnStore(home.Network, sidecarIds, vault)
		runUserModel9(t, ctx, executable, qualification, &userModel9Place{
			plans: plans, networkId: networkId, vault: vault, laptop: laptop, phone: phone, server: server,
			// The NAS runs the stock ur daemon, whose store Dana turns format 2 on in at its terminal. Her devices, open all
			// along, follow what the NAS answers them.
			keepLogins: func() {
				t.Helper()
				home.Nas.TurnOnFormat2(ctx, t)
				for i, core := range cores {
					awaitUserFormat2(ctx, t, names[i], core)
				}
			},
			limit: func(egress sidecar.AclComputeModelEgress) {
				t.Helper()
				source := []byte(plans.exitPolicy(t, egress, server, laptop, phone))
				plan, err := phone.Sidecar().PlanAclPolicy(ctx, source)
				if err != nil {
					t.Fatalf("preview Dana's policy: %v", err)
				}
				pin, err := phone.Sidecar().SaveAclPolicy(ctx, source, plan.Digest, sidecar.SidecarActConfirmed)
				if err != nil {
					t.Fatalf("Dana's saved policy: %v", err)
				}
				stand(pin.GetVersion())
			},
		})
	})
}

// The vault of memberId, whose app core is, on the store core uses: the app makes it by itself as it opens (SITE-6,
// DESIGN 11.12), so a case takes that one and files none beside it, which would lose to it or cost it its place.
func makeUserPlanVault(ctx context.Context, t testing.TB, core *sidecar.Sidecar, memberId sidecar.Id) sidecar.Id {
	t.Helper()
	vault := sidecar.Id{}
	userRecoveryWait(ctx, t, "the app to make its member's vault", func() (bool, error) {
		follower := core.ConfigFollower()
		if follower == nil || follower.Client() == nil {
			return false, errors.New("it follows no configuration yet")
		}
		stands := false
		vault, stands = sidecar.NewRecordAuthView(follower.Client().State()).Vault(memberId)
		return stands, errors.New("the configuration holds no vault of the member")
	})
	return vault
}

// Waits until a device reads its member's config from that vault.
func awaitUserPlanVault(ctx context.Context, t testing.TB, name string, core *sidecar.Sidecar, vault sidecar.Id) {
	t.Helper()
	userRecoveryWait(ctx, t, name+"'s read of Dana's vault", func() (bool, error) {
		config, err := core.MemberHarnessConfig()
		if err != nil {
			return false, err
		}
		read, err := config.Read(ctx)
		return err == nil && read.VaultId == vault, err
	})
}
