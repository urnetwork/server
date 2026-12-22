//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// The world a TOOL case runs in: the hosted services with the compute ledger,
// the public internet beyond volunteers' exits, and one person with a desk and
// a phone.

package sidecare2e

import (
	"context"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

type userToolWorldSettings struct {
	// The person's network name.
	Name string
	// The person's enrolled computers. The desk is the first.
	ComputerCount int
	Timeout       time.Duration
	// Nil takes one exit.
	Public *userPublicNetSettings
	// Adjusts the hosted services before they start.
	ConfigureWorld func(*WorldSettings)
	// Adjusts each computer before it enrolls, after the ledger's own.
	ConfigureComputer func(name string, settings *sidecar.SidecarSettings)
	// Starts the compute block. Nil starts the ledger's own.
	StartCompute func(ctx context.Context, t testing.TB, world *computeLedgerWorld, public *userPublicNet)
	// The components the phone's app runs.
	PhoneComponents []string
	// What the desk's daemon answers beyond every desk's methods.
	DeskMethods func(device *sidecart3.T3Device) []*sidecar.DaemonMethod
}

func defaultUserToolWorldSettings() *userToolWorldSettings {
	return &userToolWorldSettings{
		Name:            "dana-tool",
		ComputerCount:   1,
		Timeout:         5 * time.Minute,
		PhoneComponents: []string{sdk.SidecarComponentEvs},
	}
}

type userToolWorld struct {
	*computeLedgerWorld
	space       *sdk.NetworkSpace
	public      *userPublicNet
	network     *WorldNetwork
	vaultId     sidecar.Id
	desk        *userToolDesk
	phone       *userSdkPhone
	phoneRecord *sidecar.SidecarRecord
}

// Runs a case in its world, which closes behind it.
func runUserToolWorld(t *testing.T, settings *userToolWorldSettings, run func(ctx context.Context, t testing.TB, world *userToolWorld)) {
	t.Helper()
	requireUserSdkFixture(t)
	executable := userToolDeskExecutable(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		manifest, err := computetest.NewScriptedModel(nil)
		if err != nil {
			t.Fatal(err)
		}
		sidecar.UseInferReleaseManifestForTest(t, manifest.Manifest())
		self := &userToolWorld{public: newUserPublicNet(t, settings.Public)}
		configure := []func(*WorldSettings){self.public.configureWorld, func(world *WorldSettings) { configureComputeLedgerWorld(world, "") }}
		if settings.ConfigureWorld != nil {
			configure = append(configure, settings.ConfigureWorld)
		}
		base, space := newUserSdkWorld(t, configure...)
		defer base.Close()
		defer space.Close()
		self.space = space
		self.computeLedgerWorld = attachComputeLedgerWorld(t, base)
		ctx, cancel := base.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		self.public.start(ctx, base)
		defer self.public.close()
		if settings.StartCompute != nil {
			settings.StartCompute(ctx, t, self.computeLedgerWorld, self.public)
		} else if err := base.Start(worldBlockComputeLedger); err != nil {
			t.Fatal(err)
		}

		self.network = self.addNetwork(ctx, settings.Name, settings.ComputerCount, func(name string, device *sidecar.SidecarSettings) {
			self.configureDevice(name, device)
			device.Attest.FetchBaseUrls = nil
			if settings.ConfigureComputer != nil {
				settings.ConfigureComputer(name, device)
			}
		})
		computer := self.network.Owner()
		self.phone = openUserSdkPhone(ctx, t, space, self.network.NetworkId, self.network.OwnerUserId, settings.PhoneComponents...)
		defer self.phone.close(t)
		userFindAdmitPhone(ctx, t, computer, self.phone.app)
		if self.vaultId, err = createWorldMemberVault(ctx, self.network); err != nil {
			t.Fatalf("create the member's vault: %v", err)
		}
		awaitWorldRepoKeys(t, ctx, base, self.network, self.vaultId)
		phoneCore := self.phone.app.Core()
		if _, err := phoneCore.ConfigFollower().Client().WaitFor(ctx, computer.Follower().Client().Pin().GetVersion()); err != nil {
			t.Fatalf("follow the vault on the phone: %v", err)
		}
		self.phoneRecord = prepareUserBotFileRecord(ctx, t, phoneCore)
		methods := []*sidecar.DaemonMethod{}
		if settings.DeskMethods != nil {
			methods = settings.DeskMethods(computer)
		}
		self.desk = openUserToolDesk(ctx, t, base, computer, executable, methods...)
		run(ctx, t, self)
		self.desk.model.check(t)
	})
}

// Decides on the phone what the desk's agent asked.
func (self *userToolWorld) decide(ctx context.Context, agent sidecar.HarnessAgent, parked *sidecar.HarnessParkedCall, verdict string,
	check func(*sdk.SidecarApprovalItem, *userToolAsked)) *userToolTurn {
	return self.desk.decideOnPhone(ctx, agent, self.phone.app, self.phoneRecord, parked, verdict, check)
}

// Fails where a private value stands anywhere the hosted services keep or
// pass it: their requests, logs, metrics, objects, Redis and rows.
func (self *userToolWorld) requirePrivate(t testing.TB, values map[string]string) {
	t.Helper()
	capture := self.T3().Net().Capture()
	for name, value := range values {
		capture.Forbid(name, []byte(value))
	}
	stores, err := sidecart3.CaptureStores(self.T3().Net(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range capture.Scan() {
		t.Errorf("the hosted side held %s in %s as %s", finding.Needle, finding.Class, finding.Form)
	}
	objects, redisKeys, rows := stores.Counts()
	if objects == 0 || redisKeys == 0 || rows == 0 || len(stores.Errors()) != 0 {
		t.Fatalf("the privacy scan read %d objects, %d Redis keys and %d rows: %v", objects, redisKeys, rows, stores.Errors())
	}
}
