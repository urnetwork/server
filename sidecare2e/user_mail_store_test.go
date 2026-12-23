//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// The MAIL cases on Community. Sam's network keeps its own store, and the device that holds it is the one device that
// takes the network's mail from outside and sends it. That is a NAS of his running the SDK's desktop app in the test's
// process. A stock `ur` NAS would do the same, but its receiver asks the public resolvers, which the container has
// none of, and it serves a new key only after ten minutes; MAIL-7's store variant drives the stock one.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One MAIL case on Community.
type userMailStoreCase struct {
	name string
	// The variant world: store, or island where the NAS stays an island of its own. Both are Community, the plan's store.
	variant string
	home    *userMailHomeSettings
	// What the case's world has beside the mail blocks. Nil adds nothing.
	configure func(settings *WorldSettings)
	// The services a chaos run may restart, at one of so many points.
	points int
	blocks []string
	// Sam searches his mail. A search index is of storage format 2, which a store on a device of its owner's takes once
	// the owner turns it on (DESIGN 19.11).
	searches bool
}

// Sam's Community network, with the app on the NAS that keeps its mail.
type userMailStore struct {
	*userVariantWorld
	home    *userMailHome
	setting *userMailStoreCase
	keeper  *userSdkPhone
	core    *sidecar.SidecarSettings
	// Every device of the network's, as its stores must know none of them.
	sidecarIds []sidecar.Id
}

// Runs one case over Sam's NAS, once it takes his mail, and holds URnetwork's services to have kept nothing of it.
func runUserMailStore(t *testing.T, setting *userMailStoreCase, run func(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, store *userMailStore)) {
	t.Helper()
	qualification := newUserVariantRun(t, setting.name, userVariantStore)
	closing := newCaseClose(t, setting.name, nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(setting.variant)
		settings.Laptop = false
		settings.Blocks = userMailWorldBlocks()
		settings.PhoneComponents = []string{sdk.SidecarComponentEvs, sdk.SidecarComponentMail}
		settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
			settings.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
			if setting.configure != nil {
				setting.configure(settings)
			}
		}, closing.join)
		store := &userMailStore{userVariantWorld: newUserVariantBase(t, settings), setting: setting}
		ctx, cancel := store.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		store.SignUp(ctx, t)
		store.openHome(ctx, t)
		run(ctx, t, closing, &userMailCut{run: qualification, world: store.World, points: setting.points, blocks: setting.blocks}, store)

		// The NAS held all of it: api keeps no log of the network, and evs and gkm were asked for nothing.
		content := append(store.Ingress.Calls("", "evs", ""), store.Ingress.Calls("", "gkm", "")...)
		if tip := store.HostedTip(ctx, t); tip != 0 || len(content) != 0 {
			t.Fatalf("api holds a log to %d, and evs and gkm took %+v", tip, content)
		}
		qualification.Complete()
	})
}

// Names what connect logs as an error when Sam's NAS starts again.
func expectUserMailKeeperRestart(t testing.TB, closing *caseClose) {
	t.Helper()
	if err := closing.Surprises().Expect("the NAS, started again, may hear a service a moment before it provides its modes; it refuses that contract, says so, and takes it once it does",
		sidecartest.CaseSurpriseError, `Contract verification failed|exit contract verification failed \(Service\)`, 0, 12); err != nil {
		t.Fatal(err)
	}
}

// The NAS's app, at first and each time Sam starts it again.
func (self *userMailStore) openKeeper(t testing.TB, device *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	device.settings.HostClass = sdk.SidecarHostClassDesktop
	app, err := sdk.NewSidecarLocalWithMailSettingsForTest(t, device.space, device.keyStore, nil, device.settings,
		func(settings *sidecar.SidecarSettings) {
			if self.setting.home.Sends {
				proveUserMail(settings)
			}
			settings.Storage.Format2 = self.setting.searches
			self.core = settings
		},
		func() (*sidecar.MailSettings, error) { return self.home.deviceMail(userVariantNas, self.setting.home) })
	if err != nil {
		t.Fatalf("open the NAS's app: %v", err)
	}
	hearCaseApp(t, app)
	return app
}

// Opens the NAS on an island of its own, makes it the network's store on the store variant, and turns Sam's mail on
// there: his policy, his vault, his address, and a receiver that serves.
func (self *userMailStore) openHome(ctx context.Context, t testing.TB) {
	t.Helper()
	home := newUserMailHome(self.World, self.Space, self.setting.home)
	self.home = home
	home.network, home.root = &WorldNetwork{T3Network: self.Network}, self.Credential
	home.components = []string{sdk.SidecarComponentSockets}
	home.admit, home.searches = self.joinPhone, self.setting.searches
	home.kept = func(_ context.Context, t testing.TB, closing *caseClose) {
		t.Helper()
		closing.keepsItsOwnStore(self.Network, self.sidecarIds)
	}
	fixture := defaultWorldSmokeMailSettings()
	if err := worldAgeNetwork(ctx, self.Network.NetworkId, fixture.SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	// verified, and still on Community
	if err := self.World.VerifyNetwork(ctx, home.network, false, nil); err != nil {
		t.Fatal(err)
	}

	self.Settings.OpenApp = self.openKeeper
	self.keeper = self.newApp(ctx, t)
	enrollUserSdkPhone(ctx, t, self.keeper)
	core := self.keeper.app.Core()
	self.sidecarIds = append(self.sidecarIds, core.Identity().SidecarId)
	awaitUserMailStorage(ctx, t, self.keeper.app, sidecar.StorageModeIsland)
	if self.setting.variant == userVariantStore {
		userVariantResult(ctx, t, "make the NAS the network's store", func(callback sdk.SidecarResultCallback) {
			self.keeper.app.Storage().SetStoreIndexer(self.keeper.app.GetSidecarId(), nil, callback)
		})
		awaitUserMailStorage(ctx, t, self.keeper.app, sidecar.StorageModeNetwork)
	}
	self.saveMailPolicy(ctx, t, core, fixture.AclGrants)

	openUserMailVault(ctx, t, "the NAS", self.Network.MemberId(), core)
	self.wrapKeeper(t)
	if _, err := self.World.InstallDeviceGate(ctx, home.laptop, self.setting.home.passes()...); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if t.Failed() {
			t.Logf("while Sam's NAS did not take his mail, its mail waited in:\n%s", userMailStacks())
		}
	}()
	if _, err := self.World.EnableMail(ctx, home.laptop, home.mail, home.settings); err != nil {
		t.Fatal(err)
	}
	home.makeAddress(ctx, t, self.setting.home)
}

// Where the mail and the store calls of this process wait, equal stacks counted once, for a failed case's log.
func userMailStacks() string {
	var profile bytes.Buffer
	if err := pprof.Lookup("goroutine").WriteTo(&profile, 1); err != nil {
		return err.Error()
	}
	stacks := []string{}
	for _, stack := range strings.Split(profile.String(), "\n\n") {
		for _, part := range []string{"sidecar.(*MailClient)", "sidecar.(*EvsRepo)", "sidecar.(*listenersPublisher)", "sidecar.(*Sidecar).storageJoin"} {
			if strings.Contains(stack, part) {
				stacks = append(stacks, stack)
				break
			}
		}
	}
	return strings.Join(stacks, "\n\n")
}

// Makes a member's vault on the first device of a network, which core is, and waits until it can write there.
func openUserMailVault(ctx context.Context, t testing.TB, name string, memberId sidecar.Id, core *sidecar.Sidecar) {
	t.Helper()
	var vault *sidecar.EvsRepo
	var err error
	if waitErr := s5Wait(ctx, func() error {
		vault, err = core.EvsClient().CreateRepo(ctx, &sidecar.EvsCreateRepoArgs{Kind: protocol.RepoKind_REPO_KIND_VAULT, OwnerMemberId: &memberId, Confirmed: true})
		if errors.Is(err, sidecar.ErrStorageStoreUnreachable) {
			// a device whose own store just became the network's opens it again as such, and takes nothing meanwhile
			return err
		}
		return nil
	}); waitErr != nil {
		t.Fatalf("make the vault on %s: %v", name, waitErr)
	}
	if err != nil {
		t.Fatalf("make the vault on %s: %v", name, err)
	}
	device := &userFlDevice{Name: name, MemberId: memberId, core: core}
	awaitUserFlKeys(t, ctx, []*userFlDevice{device}, vault.RepoId())
	bindUserFlRecord(t, ctx, device)
}

// Takes the NAS's app as the home's device, whose mail the journey asks.
func (self *userMailStore) wrapKeeper(t testing.TB) {
	t.Helper()
	core := self.keeper.app.Core()
	mail, err := core.Mail()
	if err != nil {
		t.Fatalf("the NAS's mail: %v", err)
	}
	self.home.laptop, self.home.mail = sidecart3.NewT3AppDevice(self.Network, userVariantNas, self.core, core), mail
}

// How often Sam saves his policy again while the NAS opens its store as the network's.
const userMailReopenInterval = 20 * time.Millisecond

// Saves Sam's policy on the NAS: what a Community network's first one allows, and that his devices take and send mail.
func (self *userMailStore) saveMailPolicy(ctx context.Context, t testing.TB, core *sidecar.Sidecar, mailGrants []string) {
	t.Helper()
	const grants = `{ "grants": [`
	implicit := userVariantCommunityPolicy(t, string(sidecar.AclImplicitPolicySource()))
	if strings.Count(implicit, grants) != 1 {
		t.Fatal("the starting policy has another shape")
	}
	policy := []byte(strings.Replace(implicit, grants, grants+strings.Join(mailGrants, ", ")+",", 1))
	save := func(ctx context.Context) (*bridge.AuthPin, error) {
		plan, err := core.PlanAclPolicy(ctx, policy)
		if err != nil {
			return nil, fmt.Errorf("preview: %w", err)
		}
		return core.SaveAclPolicy(ctx, policy, plan.Digest, sidecar.SidecarActConfirmed)
	}
	pin, err := saveWorldBase(ctx, self.World.Settings().RateLimitWaitTimeout, func(ctx context.Context) (*bridge.AuthPin, error) {
		pin, err := save(ctx)
		// the NAS, just made the network's store, closes its island's service and opens the network's over the same
		// files: what it asked meanwhile is cut off, and Sam saves again
		for errors.Is(err, sidecar.ErrStorageServiceClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrClosedPipe) {
			select {
			case <-ctx.Done():
				return nil, errors.Join(err, ctx.Err())
			case <-time.After(userMailReopenInterval):
			}
			pin, err = save(ctx)
		}
		return pin, err
	})
	if err != nil {
		t.Fatalf("save Sam's policy: %v", err)
	}
	if _, err := core.ConfigFollower().Client().WaitFor(ctx, pin.GetVersion()); err != nil {
		t.Fatalf("the NAS follows Sam's policy: %v", err)
	}
}

// Waits until app keeps its content where mode says and has verified its configuration there.
func awaitUserMailStorage(ctx context.Context, t testing.TB, app *sdk.Sidecar, mode sidecar.StorageMode) {
	t.Helper()
	core := app.Core()
	awaitPassiveVaultT3(t, ctx, "the app's storage to be "+string(mode), func(context.Context) (bool, error) {
		// an app that has just opened follows its configuration a moment after it is online
		return core.StorageMode() == mode && core.ConfigFollower() != nil, nil
	})
	if _, err := core.ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("the app's verified configuration did not stand: %v", err)
	}
}

// Joins a new phone to the NAS's store: both show one number, and Sam says yes on each.
func (self *userMailStore) joinPhone(ctx context.Context, t testing.TB, phone *userSdkPhone) {
	t.Helper()
	keeper := self.keeper.app.Core()
	joinUserVariantApp(ctx, t, phone, keeper.Identity().SidecarId, func(sidecarId string) (string, func()) {
		id, err := sidecar.ParseId(sidecarId)
		if err != nil {
			t.Fatal(err)
		}
		preview, err := keeper.PreviewDeviceAdmission(ctx, id)
		if err != nil {
			t.Fatalf("the NAS shows no number for the phone: %v", err)
		}
		return preview.SafetyNumber, func() {
			if err := keeper.ConfirmDeviceAdmission(ctx, id, *preview, nil); err != nil {
				t.Fatalf("admit the phone on the NAS: %v", err)
			}
		}
	})
	self.standApp(ctx, t, phone)
	self.sidecarIds = append(self.sidecarIds, phone.app.Core().Identity().SidecarId)
}

// Turns the NAS off.
func (self *userMailStore) stopKeeper(ctx context.Context, t testing.TB) {
	t.Helper()
	if err := self.keeper.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("turn the NAS off: %v", err)
	}
}

// Turns the NAS on again, and waits until it takes mail.
func (self *userMailStore) startKeeper(ctx context.Context, t testing.TB) {
	t.Helper()
	self.keeper.app = self.openKeeper(t, self.keeper)
	s12SdkResult(ctx, t, "unlock the NAS", func(callback sdk.SidecarResultCallback) { self.keeper.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, self.keeper.app, sidecar.SidecarStateOnline, "")
	awaitUserMailStorage(ctx, t, self.keeper.app, self.mode())
	self.wrapKeeper(t)
	if _, err := self.World.InstallDeviceGate(ctx, self.home.laptop, self.setting.home.passes()...); err != nil {
		t.Fatal(err)
	}
	awaitUserMailReceiver(ctx, t, self.keeper.app)
}

// MAIL-1 on Community. Every kind of sender's message lands on the NAS and is read on the phone. With the NAS off no
// other device takes the network's mail, so the MX keeps nothing and the sender holds the message until it is on
// again. What Sam then does with it on the phone shows on the NAS.
func runUserMail1Store(t *testing.T) {
	requireUserSdkFixture(t)
	var names *userMail1Names
	runUserMailStore(t, &userMailStoreCase{
		name: "MAIL-1", variant: userVariantStore, points: 6, blocks: []string{WorldBlockMxedge, WorldBlockSockets},
		// within the case, whose close then finds the directory gone
		configure: func(settings *WorldSettings) { settings.MailListingDirectory = writeUserMail1Listings(t) },
		home: &userMailHomeSettings{Receives: true, Mail: func(world *World, mail *WorldMailSettings) {
			names = &userMail1Names{base: world.dnssec, names: map[string]int{}}
			mail.ReceiverDoh = names
		}},
	}, func(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, store *userMailStore) {
		home := store.home
		phone, closePhone := home.openPhone(ctx, t, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
		defer closePhone()
		phoneMail, err := phone.app.Core().Mail()
		if err != nil {
			t.Fatal(err)
		}
		mailbox, ok := worldMemberMailboxId(home.laptop)
		if !ok {
			t.Fatal("the NAS has no mailbox in its verified state")
		}
		route := home.route(ctx, t, home.laptop.Sidecar(), home.domain)
		runUserMail1Senders(ctx, t, closing, cut, home.world, &userMail1Readers{
			laptop: home.laptop, phone: sidecart3.NewT3AppDevice(store.Network, userVariantPhone, nil, phone.app.Core()), phoneMail: phoneMail,
			address: home.address, mailbox: mailbox, route: route, settings: home.settings, names: names,
		})
		waitUserMail1Out(ctx, t, closing, store, phone, route)
		home.finish(ctx, t, closing)
	})
}

// A message whose sender finds the NAS off, and what Sam does with it once it has landed.
func waitUserMail1Out(ctx context.Context, t testing.TB, closing *caseClose, store *userMailStore, phone *userSdkPhone, route *WorldMailDns) {
	t.Helper()
	home := store.home
	sender := home.world.dnssec.sender
	const subject = "Your table is ready"
	from, messageId := sender.Address("host"), "table@"+sender.Domain()
	message, err := sender.Message(ctx, worldSenderAligned, from, home.address, subject, messageId, "Table nine is ready now.")
	if err != nil {
		t.Fatal(err)
	}
	delivery := &WorldMailDelivery{Dns: route, From: from, To: []string{home.address}, Message: message}
	sending := *home.settings
	sending.SenderAddress, sending.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
	sending.DeliveryTimeout = time.Minute

	expectUserMailKeeperRestart(t, closing)
	store.stopKeeper(ctx, t)
	if err := home.world.DeliverMail(ctx, delivery, &sending); !offlineMailStartTlsRefused(err) {
		t.Fatalf("with the NAS off the sender's session ended with %v, not at STARTTLS", err)
	}
	requireOfflineMailTemporaryReply(t, ctx, home.world, delivery, &sending)
	store.startKeeper(ctx, t)
	inbox := phone.app.GetMail().Inbox()
	if entries, err := home.mail.List(ctx, &sidecar.MailListArgs{Folder: sidecar.MailFolderAll, Limit: home.settings.ListEntryCount}); err != nil {
		t.Fatal(err)
	} else {
		for _, entry := range entries.Entries {
			if entry.Entry.GetSubject() == subject {
				t.Fatal("the message landed while the NAS was off")
			}
		}
	}
	deliverOfflineMailBeforeDataRetries(t, ctx, home.world, delivery, &sending)
	closing.Effects().Did(userMail1ListEffect, messageId)

	row := awaitUserMailRow(ctx, t, inbox, `{"folder":"inbox"}`, subject)
	if row.Seen || row.Address != home.address {
		t.Errorf("the phone shows the late message as %+v", row)
	}
	for _, move := range userMailMoves() {
		moveUserMailRow(ctx, t, inbox, home.mail, row, move, home.settings)
	}
	// the last move put the late message in the trash, where it still lies once
	closing.Effects().Read(userMail1ListEffect, userMailHeld(home.mail))
}

// MAIL-2 on Community: Sam's sign-up with his category, his vault and his codes in the NAS's store.
func runUserMail2Store(t *testing.T) {
	requireUserSdkFixture(t)
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("requires stock git")
	}
	// called within the case, whose close then finds the program gone
	build := func() string { return buildUserGatewayUr(t) }
	runUserMailStore(t, &userMailStoreCase{
		name: "MAIL-2", variant: userVariantStore, points: 4, blocks: []string{WorldBlockMxedge, WorldBlockSockets}, home: &userMailHomeSettings{Receives: true},
		searches: true,
	}, func(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, store *userMailStore) {
		runUserMail2Category(ctx, t, closing, cut, store.home, build(), git)
	})
}

// MAIL-3 on Community: the NAS proves and sends Sam's replies, and its store keeps the burners' records.
func runUserMail3Store(t *testing.T) {
	requireUserSdkFixture(t)
	runUserMailStore(t, &userMailStoreCase{
		name: "MAIL-3", variant: userVariantStore, points: 4, blocks: []string{WorldBlockMxedge, WorldBlockSmtpedge}, home: userMail3Home(),
		configure: configureUserMail3World,
	}, func(ctx context.Context, t testing.TB, closing *caseClose, cut *userMailCut, store *userMailStore) {
		runUserMail3Rotation(ctx, t, closing, cut, store.home)
	})
}
