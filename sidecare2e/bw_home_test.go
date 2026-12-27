//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Dana's home for Block Wizard's cases (INTEGRATION.md's BW-1 to BW-16), on a hosted and on a Community network behind
// the same handles: her laptop, which receives her network's mail, her phone, her address, and the domains that write
// to it (bw_mail_test.go).
//
//	hosted  a top-level device signs the genesis at api and admits the laptop and the phone; evs and gkm hold the store
//	store   the laptop signs the genesis of its own island and becomes the network's store, and the phone joins it over
//	        the safety number both show. Only the device that holds a Community store receives its mail (§15.9.2)
//
// Both devices are the sdk's app, the laptop on the desktop's host class. A stock `ur daemon` cannot stand for the
// laptop: its receiver asks the public DNS for each sender's records and waits ten minutes for its own key, and a test
// reaches neither the one nor the other.
//
// The apps reach the world by the names of testdata/store5's host table: a case has a host-table row for store5 in
// container/needs.tsv, and by hand runs with `e2e run --host-table store5`.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
)

// What a home's mail world is made of.
type bwHomeSettings struct {
	// hosted or store
	Variant string
	// The domains whose mail the case sends, each subdomain after its parent (serveBwDomains).
	Domains []string
	// The world's blocks, and further changes to its settings.
	Blocks    []string
	Configure []func(settings *WorldSettings)
	// Leaves the phone out.
	WithoutPhone bool
	// What each device's mail and each sender run with.
	Mail   *WorldMailSettings
	Sender *bwMailSettings
	// Changes to a device's own mail settings, by its name.
	AdjustMail func(name string, settings *sidecar.MailSettings)
	// Changes to a device's other settings, by its name, as the prover hardware a computer sends mail with.
	AdjustCore func(name string, settings *sidecar.SidecarSettings)
	// What a device's app tells its core each time it opens, by the device's name, as an app reports its network and its
	// screen; nil for an app that tells nothing.
	Opened func(name string, app *sdk.Sidecar)
	// The address Dana makes, less its domain.
	LocalPart string
	// How often a wait for a folder's messages lists the folder. The device that is asked is filing them meanwhile, and
	// asked as often as other waits ask, the listings were half of its requests.
	ListInterval time.Duration
	// How long the case has from its world's start to its close.
	Timeout time.Duration
}

// Dana's home with the mail blocks, a phone and the shipped mail settings.
func defaultBwHomeSettings(variant string, domains ...string) *bwHomeSettings {
	return &bwHomeSettings{
		Variant: variant, Domains: domains, Blocks: userMailWorldBlocks(), Mail: DefaultWorldMailSettings(),
		Sender: defaultBwMailSettings(), LocalPart: "dana", ListInterval: time.Second, Timeout: 5 * time.Minute,
	}
}

// The acts Dana's own tap on the device decides, which no test of this family is about: making an address.
func bwOwnActs() []sidecar.SidecarActionKind {
	return []sidecar.SidecarActionKind{sidecar.SidecarActionAliasCreate}
}

// A home that receives mail, on hosted or on a store of its own.
type bwHome struct {
	// The services, Dana's account and her front, and on hosted the device that signed the genesis.
	*userVariantWorld
	settings *bwHomeSettings
	Domains  bwDomains
	// The devices this home adds, in place of the variant world's own.
	Receiver *bwApp
	Handset  *bwApp
	// Dana's address, and what the world's DNS answers a sender of her network's MX.
	Address string
	Dns     *WorldMailDns
}

// One of Dana's devices and the app on it, which a case may stop and open again on the same disk.
type bwApp struct {
	*userSdkPhone
	Name     string
	home     *bwHome
	receives bool
	// what the network admitted the device as, whether or not its app is open
	sidecarId sidecar.Id
	// the disk a Community receiver keeps the network's store on, nil for a device that holds none
	disk *bwStoreDisk
	// every act on the device waits for its person's answer, making an address among them, as in an app of its own
	asks bool
	// the device's approval gate, and what takes it down again
	stock  *sidecar.ApprovalGate
	ungate func()
}

// Opens the world, Dana's account and her devices, turns her mail on and waits until her laptop serves it.
func openBwHome(ctx context.Context, t testing.TB, world *userVariantWorld, settings *bwHomeSettings) *bwHome {
	t.Helper()
	self := &bwHome{userVariantWorld: world, settings: settings}
	self.Domains = serveBwDomains(t, world.World, settings.Sender, settings.Domains...)
	self.SignUp(ctx, t)
	if err := worldAgeNetwork(ctx, self.Network.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	if settings.Variant == userVariantHosted {
		self.Owner = bootstrapUserStart1(ctx, t, self.Network)
	}
	self.Receiver = self.openApp(ctx, t, "laptop", sdk.SidecarHostClassDesktop, true)
	switch settings.Variant {
	case userVariantHosted:
		userFindAdmitPhone(ctx, t, self.Owner, self.Receiver.app)
	case userVariantStore:
		self.Receiver.becomeStore(ctx, t)
		// a block set is a versionless file, which is of storage format 2, and a store on a device of Dana's takes none
		// until she turns it on in the storage settings
		turnOnUserIslandFormat2(ctx, t, self.Receiver.app, false, false)
		awaitUserFormat2(ctx, t, "the laptop", self.Receiver.app.Core())
	}
	self.standApp(ctx, t, self.Receiver.userSdkPhone)

	// on Community the device that holds the log saves the policy, which the variant world knows as its phone
	self.Phone = self.Receiver.userSdkPhone
	self.AllowMail(ctx, t)
	self.Receiver.takeActs(ctx, t)
	self.Receiver.enableMail(ctx, t)
	self.Address = self.Receiver.MakeAddress(ctx, t, settings.LocalPart)
	self.Receiver.awaitServing(ctx, t)
	key, err := self.Receiver.app.Core().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	_, domain, _ := strings.Cut(self.Address, "@")
	if self.Dns, err = self.World.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil); err != nil {
		t.Fatal(err)
	}
	if settings.WithoutPhone {
		return self
	}

	self.Handset = self.openApp(ctx, t, "phone", sdk.SidecarHostClassIos, false)
	switch settings.Variant {
	case userVariantHosted:
		userFindAdmitPhone(ctx, t, self.Owner, self.Handset.app)
	case userVariantStore:
		self.Receiver.admit(ctx, t, self.Handset)
	}
	self.standApp(ctx, t, self.Handset.userSdkPhone)
	if settings.Variant == userVariantStore {
		// what the laptop's store takes, the phone hears from the laptop
		awaitUserFormat2(ctx, t, "the phone", self.Handset.app.Core())
	}
	self.Phone = self.Handset.userSdkPhone
	version := self.Receiver.app.Core().ConfigFollower().Client().Pin().GetVersion()
	if _, err := self.Handset.app.Core().ConfigFollower().Client().WaitFor(ctx, version); err != nil {
		t.Fatalf("the phone follows Dana's policy: %v", err)
	}
	self.AllowPhoneApprovals(ctx, t)
	self.Handset.takeActs(ctx, t)
	self.Handset.Mail(ctx, t)
	return self
}

// The variant world openBwHome opens, before Dana has an account.
func newBwWorld(t testing.TB, settings *bwHomeSettings) *userVariantWorld {
	t.Helper()
	variant := DefaultUserVariantSettings(settings.Variant)
	variant.Phone, variant.Laptop = false, false
	variant.Blocks = settings.Blocks
	topDomains := slices.DeleteFunc(slices.Clone(settings.Domains), func(name string) bool {
		_, parent, _ := strings.Cut(name, ".")
		return slices.Contains(settings.Domains, parent)
	})
	variant.Configure = append(slices.Clone(settings.Configure), bwZones(topDomains...))
	return newUserVariantBase(t, variant)
}

// One of Dana's devices with its app open, enrolled in her network and not yet admitted to it.
func (self *bwHome) openApp(ctx context.Context, t testing.TB, name string, hostClass string, receives bool) *bwApp {
	t.Helper()
	device := &bwApp{Name: name, home: self, receives: receives, ungate: func() {}}
	if self.Receiver == nil && self.settings.Variant == userVariantStore {
		self.hearAppsLog(t)
	}
	if receives && self.settings.Variant == userVariantStore {
		device.disk = newBwStoreDisk(t)
	}
	device.userSdkPhone = newUserSdkPhone(ctx, t, self.Space, self.Credential, func(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
		phone.settings.HostClass = hostClass
		phone.presence = newUserHumanAuthenticator(t)
		return device.openCore(t, phone)
	}, sdk.SidecarComponentEvs, sdk.SidecarComponentSockets, sdk.SidecarComponentMail)
	if closing := caseCloseRunning.Load(); closing != nil {
		// once the app has closed below
		userVariantCleanup(t, func() {
			closing.readHeldStores("the "+name, device.settings.StateDir)
			if device.disk != nil {
				closing.readHeldStores("the "+name+"'s disk", device.disk.folder)
			}
		})
	}
	userVariantCleanup(t, func() {
		device.ungate()
		device.close(t)
	})
	enrollUserSdkPhone(ctx, t, device.userSdkPhone)
	device.sidecarId = device.app.Core().Identity().SidecarId
	return device
}

// The app over the device's disk, its mail on the world's own DNS.
func (self *bwApp) openCore(t testing.TB, phone *userSdkPhone) *sdk.Sidecar {
	t.Helper()
	app, err := sdk.NewSidecarLocalWithMailSettingsForTest(t, phone.space, phone.keyStore, phone.presence, phone.settings, self.adjustCore,
		func() (*sidecar.MailSettings, error) {
			settings, err := self.home.World.deviceMailSettings(self.Name, self.receives, self.home.settings.Mail)
			if err != nil {
				return nil, err
			}
			settings.Send.ResolverFactory = self.home.senderResolver
			if self.home.settings.AdjustMail != nil {
				self.home.settings.AdjustMail(self.Name, settings)
			}
			return settings, nil
		})
	if err != nil {
		t.Fatalf("open the %s's app: %v", self.Name, err)
	}
	hearCaseApp(t, app)
	if self.home.settings.Opened != nil {
		self.home.settings.Opened(self.Name, app)
	}
	return app
}

// Keeps the network's store on a disk the case can hold up, and makes the case's own changes.
func (self *bwApp) adjustCore(settings *sidecar.SidecarSettings) {
	if self.disk != nil {
		settings.Connect.StorageFs = self.disk
	}
	if self.home.settings.AdjustCore != nil {
		self.home.settings.AdjustCore(self.Name, settings)
	}
}

// A device's lookups as a sender of mail, on the world's own DNS.
func (self *bwHome) senderResolver() (*sidecar.MailSenderResolver, error) {
	anchors, err := self.World.dnssec.Anchors()
	if err != nil {
		return nil, err
	}
	return &sidecar.MailSenderResolver{Doh: self.World.dnssec, Anchors: anchors, DialAuthority: self.World.dnssec.DialAuthority}, nil
}

// Makes the device the store of Dana's Community network, once its own island stands.
func (self *bwApp) becomeStore(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.app.Core()
	self.home.await(ctx, t, "the "+self.Name+"'s own island", func() error {
		if follower := core.ConfigFollower(); core.StorageMode() != sidecar.StorageModeIsland || follower == nil || follower.VerifiedState() == nil {
			return fmt.Errorf("its storage is %s", core.StorageMode())
		}
		return nil
	})
	self.home.await(ctx, t, "the "+self.Name+"'s designation as the store", func() error {
		// refused until the device has heard the network's tier
		return core.DesignateStoreIndexer(ctx, &sidecar.DaemonStorageDesignateParams{}, sidecar.SidecarActConfirmed)
	})
	self.home.await(ctx, t, "the network's store on the "+self.Name, func() error {
		if mode := core.StorageMode(); mode != sidecar.StorageModeNetwork {
			return fmt.Errorf("its storage is %s", mode)
		}
		// the config follows the store in a moment, and until then no act of Dana's has a state to stand on
		_, err := core.AclLog()
		return err
	})
}

// Dana's face on the device, over the act it shows her: the log asks for it once the device has registered her passkey,
// as AllowMail does on the one that saves her policy.
func (self *bwApp) presenceCheck(t testing.TB) sidecar.SidecarPresenceCheck {
	t.Helper()
	person, ok := self.presence.(*userHumanAuthenticator)
	if !ok {
		t.Fatalf("the %s has no passkey", self.Name)
	}
	return person.presenceCheck()
}

// Joins another device of Dana's to the store this one holds, once both show one safety number.
func (self *bwApp) admit(ctx context.Context, t testing.TB, joining *bwApp) {
	t.Helper()
	core := self.app.Core()
	joinUserVariantApp(ctx, t, joining.userSdkPhone, core.Identity().SidecarId, func(sidecarId string) (string, func()) {
		target, err := sidecar.ParseId(sidecarId)
		if err != nil {
			t.Fatal(err)
		}
		preview, err := core.PreviewDeviceAdmission(ctx, target)
		if err != nil {
			t.Fatalf("the %s previews the %s: %v", self.Name, joining.Name, err)
		}
		return preview.SafetyNumber, func() {
			if err := core.ConfirmDeviceAdmission(ctx, target, *preview, self.presenceCheck(t)); err != nil {
				t.Fatalf("the %s admits the %s: %v", self.Name, joining.Name, err)
			}
		}
	})
}

// Puts the approval gate on the device, as ur daemon does on a computer, with Dana's tap standing for her decision on
// bwOwnActs alone, and for none where the device asks. Every other act that needs her waits for her answer in an app.
func (self *bwApp) takeActs(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.app.Core()
	follower := core.ConfigFollower()
	client := follower.Client()
	stock, remove, err := core.InstallApprovalGateIfAbsent(&sidecar.ApprovalGateSources{
		Grants: follower.AclEngine(),
		States: func() (sidecar.ApprovalStates, error) { return follower.ApprovalStates(client) },
	})
	if err != nil || stock == nil {
		t.Fatalf("install the %s's approval gate: %v", self.Name, err)
	}
	if _, err := stock.Reconcile(ctx); err != nil {
		remove()
		t.Fatalf("reconcile the %s's approval gate: %v", self.Name, err)
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	var running sync.WaitGroup
	running.Go(func() { stock.Inbox().Run(runCtx) })
	self.stock = stock
	removeOwn := func() {}
	if !self.asks {
		removeOwn = core.InstallGate(&worldDeviceGate{next: stock, approved: bwOwnActs()})
	}
	self.ungate = sync.OnceFunc(func() {
		removeOwn()
		cancel()
		running.Wait()
		remove()
	})
}

// The device's mail as its core runs it, once the app has attached and bound it.
func (self *bwApp) Mail(ctx context.Context, t testing.TB) *sidecar.MailClient {
	t.Helper()
	// the core makes its mail at the first call, on the defaults, so the app's own component comes first
	self.home.await(ctx, t, "the "+self.Name+"'s mail", func() error {
		if self.app.GetMail() == nil {
			return errors.New("the app has no mail")
		}
		return nil
	})
	mail, err := self.app.Core().Mail()
	if err != nil {
		t.Fatalf("the %s's mail: %v", self.Name, err)
	}
	return mail
}

// Turns Dana's mail on from this device.
func (self *bwApp) enableMail(ctx context.Context, t testing.TB) {
	t.Helper()
	mail := self.Mail(ctx, t)
	self.home.await(ctx, t, "Dana's mail to turn on", func() error {
		_, err := mail.Enable(ctx)
		if err != nil && !errors.Is(err, sidecar.ErrMailUnbound) {
			t.Fatalf("turn Dana's mail on: %v", err)
		}
		return err
	})
}

// Makes one address of Dana's.
func (self *bwApp) MakeAddress(ctx context.Context, t testing.TB, localPart string) string {
	t.Helper()
	alias, err := self.Mail(ctx, t).CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: localPart})
	if err != nil || alias == nil || !alias.Known || alias.Address == "" {
		t.Fatalf("make Dana's address %s: %v (%+v)", localPart, err, alias)
	}
	return alias.Address
}

// Waits until the device takes mail for Dana's network.
func (self *bwApp) awaitServing(ctx context.Context, t testing.TB) {
	t.Helper()
	mail := self.Mail(ctx, t)
	self.home.await(ctx, t, "the "+self.Name+" to serve Dana's mail", func() error {
		status, err := mail.Status(ctx)
		if err != nil {
			return err
		}
		if !status.Receiver.Running || !status.Receiver.Listening || !status.Receiver.Serving {
			return errors.New("the receiver: " + status.Receiver.Problem)
		}
		return nil
	})
}

// Closes the app, as a person quitting it does. The device's disk and keychain stay.
func (self *bwApp) Stop(ctx context.Context, t testing.TB) {
	t.Helper()
	self.ungate()
	if err := self.app.CloseAndWait(ctx); err != nil {
		t.Fatalf("close the %s's app: %v", self.Name, err)
	}
}

// Holds the device's mail component where it is about to read the wizard's records, until the answer is called: while a
// case files months of Dones, the device then reads them once and not after every one, as after a long time away.
func (self *bwApp) holdMailPass(ctx context.Context, t testing.TB) (release func()) {
	t.Helper()
	barriers, site := self.home.World.T3().Net().Barriers(), "mail.block.pass.before@"+self.sidecarId.String()
	if err := barriers.Arm(site, "", 0); err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() {
		if err := barriers.Release(site); err != nil {
			t.Errorf("let the %s look again: %v", self.Name, err)
		}
	})
	self.Mail(ctx, t).LookForTest()
	if err := barriers.AwaitHeld(ctx, site, ""); err != nil {
		release()
		t.Fatalf("the %s does not look at the wizard's records: %v", self.Name, err)
	}
	return release
}

// Opens the app again on the same disk, and waits until it follows Dana's network, and takes her mail where it did.
func (self *bwApp) Start(ctx context.Context, t testing.TB) {
	t.Helper()
	self.openAgain(ctx, t)
	if self.receives {
		self.awaitServing(ctx, t)
	}
}

// Opens the app again on the same disk, and waits until it follows Dana's network, whichever device takes her mail now.
func (self *bwApp) openAgain(ctx context.Context, t testing.TB) {
	t.Helper()
	self.app = self.openCore(t, self.userSdkPhone)
	s12SdkResult(ctx, t, "unlock the "+self.Name, func(callback sdk.SidecarResultCallback) { self.app.Unlock("", callback) })
	awaitUserSdkState(ctx, t, self.app, sidecar.SidecarStateOnline, "")
	self.home.await(ctx, t, "the "+self.Name+"'s configuration", func() error {
		if self.app.Core().ConfigFollower() == nil {
			return errors.New("the device follows no configuration")
		}
		return nil
	})
	if self.home.settings.Variant == userVariantStore {
		// the device knows the network's store again once it has read its log up to the entry that names the holder
		self.home.await(ctx, t, "the network's store on the "+self.Name+" that started again", func() error {
			if mode := self.app.Core().StorageMode(); mode != sidecar.StorageModeNetwork {
				return fmt.Errorf("its storage is %s", mode)
			}
			return nil
		})
	}
	self.home.standApp(ctx, t, self.userSdkPhone)
	self.takeActs(ctx, t)
	self.Mail(ctx, t)
}

// Waits until the device's Inbox and Spam hold inbox and spam messages. Dana's devices file her mail one message after
// another (§15.7's ingest), some thirty requests of evs each, so what a hundred take is up to the machine: a mail step's
// bound is on the next message, and the case's own bound on them all.
func (self *bwApp) AwaitMessages(ctx context.Context, t testing.TB, inbox int, spam int) {
	t.Helper()
	mail := self.Mail(ctx, t)
	for _, folder := range []struct {
		folder sidecar.MailFolder
		want   int
	}{{folder: sidecar.MailFolderInbox, want: inbox}, {folder: sidecar.MailFolderSpam, want: spam}} {
		if err := s5WaitGrowing(ctx, self.home.settings.ListInterval, self.home.settings.Mail.Timeout, func(ctx context.Context) (int, error) {
			entries, err := listBwMessages(ctx, mail, folder.folder)
			if err == nil && len(entries) != folder.want {
				err = fmt.Errorf("it holds %d messages, not %d", len(entries), folder.want)
			}
			return len(entries), err
		}); err != nil {
			t.Fatalf("waiting for the %s's mail folder %d: %v", self.Name, folder.folder, err)
		}
	}
}

// Waits for check to answer nil, within the bound a mail step has: longer than another step's, since a receiver's key
// has to stand in DNS first.
func (self *bwHome) await(ctx context.Context, t testing.TB, what string, check func() error) {
	t.Helper()
	awaitBw(ctx, t, self.settings.Mail.Timeout, what, check)
}

// Waits until check holds, and fails with what was waited for.
func awaitBw(ctx context.Context, t testing.TB, timeout time.Duration, what string, check func() error) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := s5Wait(wait, check); err != nil {
		t.Fatalf("waiting for %s: %v", what, err)
	}
}

// Every message one folder of a mailbox holds, newest first.
func listBwMessages(ctx context.Context, mail *sidecar.MailClient, folder sidecar.MailFolder) ([]*sidecar.MailViewEntry, error) {
	entries := []*sidecar.MailViewEntry{}
	args := &sidecar.MailListArgs{Folder: folder}
	for {
		page, err := mail.List(ctx, args)
		if err != nil {
			return nil, err
		}
		for _, entry := range page.Entries {
			if !entry.Waiting && entry.Entry != nil {
				entries = append(entries, entry)
			}
		}
		if page.Next == nil {
			return entries, nil
		}
		args.After = page.Next
	}
}

// What one of the app's wizard calls answers, once it does.
func bwAnswer[T any](ctx context.Context, t testing.TB, what string, call func(callback connect.ApiCallback[T])) T {
	t.Helper()
	callback, answers := connect.NewBlockingApiCallback[T](ctx)
	call(callback)
	select {
	case answer := <-answers:
		if answer.Error != nil {
			t.Fatalf("%s: %v", what, answer.Error)
		}
		return answer.Result
	case <-ctx.Done():
		t.Fatalf("%s: %v", what, ctx.Err())
		var none T
		return none
	}
}

// The wizard as the app opens it, or the words it fails with.
func (self *bwApp) TryBatch(ctx context.Context, t testing.TB) *sdk.SidecarBlockBatch {
	t.Helper()
	return bwAnswer(ctx, t, "open the wizard on the "+self.Name, func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
		self.app.GetMail().GetBlockBatch(callback)
	})
}

// The wizard as the app opens it: the batch left open, or a new one, or one with no cards where nothing is to review.
func (self *bwApp) Batch(ctx context.Context, t testing.TB) *sdk.SidecarBlockBatch {
	t.Helper()
	batch := self.TryBatch(ctx, t)
	if batch == nil || !batch.Ok || batch.Cards == nil {
		t.Fatalf("the %s's wizard did not open: %+v", self.Name, batch)
	}
	return batch
}

// The open batch once the device shows it with choices, by its cards' keys, whichever of Dana's devices they were made
// on. A card with no choice is one of choices' with an empty one, or not among them.
func (self *bwApp) AwaitChoices(ctx context.Context, t testing.TB, choices map[string]string) *sdk.SidecarBlockBatch {
	t.Helper()
	var batch *sdk.SidecarBlockBatch
	self.home.await(ctx, t, "Dana's choices on the "+self.Name, func() error {
		batch = self.Batch(ctx, t)
		for _, card := range bwCards(batch) {
			if card.Decision != choices[card.Key] {
				return fmt.Errorf("it shows %q for %s, not %q", card.Decision, card.Key, choices[card.Key])
			}
		}
		return nil
	})
	return batch
}

// The senders the app's Mail tools says there are to review.
func (self *bwApp) ToReview(ctx context.Context, t testing.TB) string {
	t.Helper()
	return userVariantResult(ctx, t, "count the senders to review on the "+self.Name, self.app.GetMail().GetBlockPreviewCount)
}

// Dana's choice on one card: keep, block, unsubscribe_block or later.
func (self *bwApp) Decide(ctx context.Context, t testing.TB, key string, decision string) {
	t.Helper()
	userVariantResult(ctx, t, decision+" "+key+" on the "+self.Name, func(callback sdk.SidecarResultCallback) {
		self.app.GetMail().DecideBlock(key, decision, callback)
	})
}

// Dana's choice on one card, whatever the app answers it with.
func (self *bwApp) TryDecide(ctx context.Context, t testing.TB, key string, decision string) *sdk.SidecarResult {
	t.Helper()
	return bwAnswer(ctx, t, decision+" "+key+" on the "+self.Name, func(callback connect.ApiCallback[*sdk.SidecarResult]) {
		self.app.GetMail().DecideBlock(key, decision, callback)
	})
}

// Dana's Done on the summary she has before her, which the app names by its review, whatever the app answers it with.
func (self *bwApp) TryDone(ctx context.Context, t testing.TB, review string) *sdk.SidecarBlockBatch {
	t.Helper()
	return bwAnswer(ctx, t, "Done on the "+self.Name, func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
		self.app.GetMail().FinishReviewedBlockBatch(review, callback)
	})
}

// Dana's Done on the summary the device shows, which must take effect.
func (self *bwApp) Done(ctx context.Context, t testing.TB) *sdk.SidecarBlockBatch {
	t.Helper()
	batch := self.TryDone(ctx, t, self.Batch(ctx, t).Review)
	if batch == nil || !batch.Ok || !batch.Done {
		t.Fatalf("Done on the %s did not take effect: %+v", self.Name, batch)
	}
	return batch
}

// The wizard's history as the app shows it.
func (self *bwApp) History(ctx context.Context, t testing.TB) *sdk.SidecarBlockHistory {
	t.Helper()
	history := bwAnswer(ctx, t, "the history on the "+self.Name, func(callback connect.ApiCallback[*sdk.SidecarBlockHistory]) {
		self.app.GetMail().GetBlockHistory(callback)
	})
	if history == nil || !history.Ok || history.Entries == nil {
		t.Fatalf("the %s's history did not open: %+v", self.Name, history)
	}
	return history
}

// The history's entries by their card's key.
func bwEntries(t testing.TB, history *sdk.SidecarBlockHistory) map[string]*sdk.SidecarBlockEntry {
	t.Helper()
	entries := map[string]*sdk.SidecarBlockEntry{}
	for index := range history.Entries.Len() {
		entry := history.Entries.Get(index)
		if entries[entry.Card.Key] != nil {
			t.Errorf("the history names %s twice", entry.Card.Key)
		}
		entries[entry.Card.Key] = entry
	}
	return entries
}

// The batch's cards in the order the app shows them.
func bwCards(batch *sdk.SidecarBlockBatch) []*sdk.SidecarBlockCard {
	cards := []*sdk.SidecarBlockCard{}
	for index := range batch.Cards.Len() {
		cards = append(cards, batch.Cards.Get(index))
	}
	return cards
}

// Reviews the one sender of the newest message under subject from its message menu, and confirms the choice.
func (self *bwApp) BlockSenderOf(ctx context.Context, t testing.TB, subject string, decision string) string {
	t.Helper()
	mail := self.Mail(ctx, t)
	var messageId *sdk.Id
	self.home.await(ctx, t, subject+" on the "+self.Name, func() error {
		for _, folder := range []sidecar.MailFolder{sidecar.MailFolderInbox, sidecar.MailFolderSpam} {
			entries, err := listBwMessages(ctx, mail, folder)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.Entry.GetSubject() == subject {
					id, err := sidecar.IdFromBytes(entry.Entry.GetId())
					if err != nil {
						return err
					}
					messageId, err = sdk.ParseId(id.String())
					return err
				}
			}
		}
		return errors.New("neither Inbox nor Spam holds it")
	})
	batch := bwAnswer(ctx, t, "block a sender on the "+self.Name, func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
		self.app.GetMail().BlockSender(messageId, callback)
	})
	if batch == nil || !batch.Ok || batch.Cards == nil || batch.Cards.Len() != 1 {
		t.Fatalf("the sender of %q has no one card: %+v", subject, batch)
	}
	key := batch.Cards.Get(0).Key
	self.Decide(ctx, t, key, decision)
	self.Done(ctx, t)
	return key
}

// Waits until Dana's MX refuses from at RCPT, as it does once her receiver holds her new block set. Nothing is sent.
func (self *bwHome) AwaitRefused(ctx context.Context, t testing.TB, from string) {
	t.Helper()
	mta, err := openBwMta(ctx, self.World, self.Dns, self.settings.Sender.SourceAddresses[0], self.settings.Sender)
	if err != nil {
		t.Fatal(err)
	}
	defer mta.Close()
	self.await(ctx, t, "Dana's receiver to refuse "+from, func() error {
		replies, err := mta.Begin(from, self.Address)
		if err != nil {
			return err
		}
		if err := mta.Abandon(); err != nil {
			return err
		}
		if replies[0].String() != bwReplyBlocked {
			return errors.New("RCPT was answered " + replies[0].String())
		}
		return nil
	})
}

// The messages the app's Burner lists in a folder, inbox or spam, newest first.
func (self *bwApp) Messages(ctx context.Context, t testing.TB, folder string) []*sidecar.MailInboxMessage {
	t.Helper()
	self.Mail(ctx, t)
	messages := []*sidecar.MailInboxMessage{}
	for cursor := ""; ; {
		asked, err := json.Marshal(map[string]any{"folder": folder, "limit": 50, "cursor": cursor})
		if err != nil {
			t.Fatal(err)
		}
		answer, err := self.app.GetMail().Inbox().List(string(asked))
		page := struct {
			Ok         bool                        `json:"ok"`
			Message    string                      `json:"message"`
			Messages   []*sidecar.MailInboxMessage `json:"messages"`
			NextCursor string                      `json:"next_cursor"`
		}{}
		if err != nil || json.Unmarshal([]byte(answer), &page) != nil || !page.Ok {
			t.Fatalf("the %s's %s did not list: %v %s", self.Name, folder, err, answer)
		}
		messages = append(messages, page.Messages...)
		if page.NextCursor == "" {
			return messages
		}
		cursor = page.NextCursor
	}
}

// Marks messages on the device as Dana does: opened, or her verdict spam or not_spam.
func (self *bwApp) Mark(ctx context.Context, t testing.TB, mark map[string]any, messages ...*sidecar.MailInboxMessage) {
	t.Helper()
	ids := []string{}
	for _, message := range messages {
		ids = append(ids, message.Id)
	}
	asked := map[string]any{"ids": ids}
	for name, value := range mark {
		asked[name] = value
	}
	encoded, err := json.Marshal(asked)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := self.app.GetMail().Inbox().Flag(string(encoded))
	marked := struct {
		Ok bool `json:"ok"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), &marked) != nil || !marked.Ok {
		t.Fatalf("the %s did not mark %d messages: %v %s", self.Name, len(ids), err, answer)
	}
}

// One sender's record in the mailbox's bw/ family (§15.9.2), by its own fields.
type bwRecord struct {
	Path string `json:"-"`
	Card struct {
		Key      string `json:"key"`
		Decision string `json:"decision"`
	} `json:"card"`
	Device   sidecar.Id `json:"device"`
	Finished int64      `json:"finished"`
	State    string     `json:"state"`
}

// One repo the network's log makes.
type bwRepoCreate struct {
	RepoId sidecar.Id
	Kind   protocol.RepoKind
	Signer sidecar.Id
}

// The repos the network's log makes, in its order.
func (self *bwApp) repoCreates(t testing.TB) []*bwRepoCreate {
	t.Helper()
	client := self.app.Core().ConfigFollower().Client()
	return bwRepoCreates(t, client.BridgeEntries(1, client.Pin().GetVersion()))
}

// The repos that the entries of a network's log make, in their order.
func bwRepoCreates(t testing.TB, entries []*sidecar.BridgeConfigEntry) []*bwRepoCreate {
	t.Helper()
	creates := []*bwRepoCreate{}
	for _, read := range entries {
		entry, signed, create := &bridge.AuthEntry{}, &bridge.Signed{}, &protocol.RepoCreate{}
		if err := proto.Unmarshal(read.EntryBytes, entry); err != nil {
			t.Fatalf("entry %d of the network's log: %v", read.N, err)
		}
		if entry.GetKind() != bridge.AuthEntryKindStatement {
			continue
		}
		if err := proto.Unmarshal(entry.GetBody(), signed); err != nil {
			t.Fatalf("entry %d's statement: %v", read.N, err)
		}
		if bridge.SignedType(signed.GetType()) != bridge.SignedType_SIGNED_REPO_CREATE {
			continue
		}
		if err := proto.Unmarshal(signed.GetBody(), create); err != nil {
			t.Fatalf("entry %d's repo: %v", read.N, err)
		}
		signer, err := sidecar.IdFromBytes(signed.GetSignerId())
		if err != nil {
			t.Fatal(err)
		}
		repoId, err := sidecar.IdFromBytes(create.GetRepoId())
		if err != nil {
			t.Fatal(err)
		}
		creates = append(creates, &bwRepoCreate{RepoId: repoId, Kind: create.GetKind(), Signer: signer})
	}
	return creates
}

// Waits until this device holds the keys of the vault and the mailbox. A device just admitted answers MAIL_UNAVAILABLE
// until they reach it, moments later.
func (self *bwApp) awaitMailKeys(ctx context.Context, t testing.TB) {
	t.Helper()
	core := self.app.Core()
	self.home.await(ctx, t, "the keys of the "+self.Name+"'s mail", func() error {
		for _, create := range self.repoCreates(t) {
			switch create.Kind {
			case protocol.RepoKind_REPO_KIND_VAULT, protocol.RepoKind_REPO_KIND_MAILBOX:
				if !core.GkmRepoKeyHeld(create.RepoId) {
					return fmt.Errorf("it holds no key of the %s", create.Kind)
				}
			}
		}
		return nil
	})
}

// Who signed the network's one block set into its log.
func (self *bwApp) SecretSigner(t testing.TB) sidecar.Id {
	t.Helper()
	signers := []sidecar.Id{}
	for _, create := range self.repoCreates(t) {
		if create.Kind == protocol.RepoKind_REPO_KIND_SECRET {
			signers = append(signers, create.Signer)
		}
	}
	if len(signers) != 1 {
		t.Fatalf("the network's log makes %d block sets, not one", len(signers))
	}
	return signers[0]
}

// Dana's mailbox, by the device's verified state.
func (self *bwApp) MailboxId(t testing.TB) sidecar.Id {
	t.Helper()
	for _, repoId := range self.Repos(t, protocol.RepoKind_REPO_KIND_MAILBOX) {
		return repoId
	}
	t.Fatalf("the %s knows no mailbox of Dana's", self.Name)
	return sidecar.Id{}
}

// Dana's own repos of one kind, by the device's verified state. Her block set is a secret one, and nothing else in a
// Block Wizard case makes a secret.
func (self *bwApp) Repos(t testing.TB, kind protocol.RepoKind) []sidecar.Id {
	t.Helper()
	acl, err := self.app.Core().ConfigFollower().VerifiedState().Acl()
	if err != nil {
		t.Fatalf("read the %s's verified state: %v", self.Name, err)
	}
	repoIds := []sidecar.Id{}
	for _, repoId := range acl.RepoIds() {
		repo := acl.Repo(repoId)
		if repo == nil || repo.GetKind() != kind {
			continue
		}
		if ownerId, err := sidecar.IdFromBytes(repo.GetOwnerMemberId()); err == nil && ownerId == self.home.Network.MemberId() {
			repoIds = append(repoIds, repoId)
		}
	}
	return repoIds
}

// The mailbox's bw/ records as the device reads them now, by their cards' keys.
func (self *bwApp) Records(ctx context.Context, t testing.TB) map[string]*bwRecord {
	t.Helper()
	repo := self.app.Core().EvsClient().Repo(self.MailboxId(t))
	list := func(path string) []string {
		listing, err := repo.List(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true})
		if errors.Is(err, sidecar.ErrEvsPathAbsent) {
			return nil
		}
		if err != nil {
			t.Fatalf("list the mailbox's %s: %v", path, err)
		}
		names := []string{}
		for _, entry := range listing.Entries {
			names = append(names, path+"/"+string(entry.Name))
		}
		return names
	}
	records := map[string]*bwRecord{}
	for _, shard := range list("bw") {
		for _, path := range list(shard) {
			var content bytes.Buffer
			if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: path, Fresh: true}, &content); err != nil {
				t.Fatalf("read a bw/ record: %v", err)
			}
			record := &bwRecord{Path: path}
			if err := json.Unmarshal(content.Bytes(), record); err != nil || record.Card.Key == "" {
				t.Fatalf("a bw/ record does not read: %v", err)
			}
			records[record.Card.Key] = record
		}
	}
	return records
}

// One of the family's cases on one variant: its run, its close and Dana's home.
type bwCase struct {
	*bwHome
	run     *userVariantRun
	closing *caseClose
	// what the network's log and mailbox hold at the close beyond what openBwHome put there
	statements []string
	files      []*caseRepoFile
	draws      map[string]int64
	// whether her devices went out through volunteers' exits (caseNetwork.carried)
	carried bool
}

// Runs steps in a home of its own on the variant the environment names, then closes the case. Everything it opened is
// gone at its end, and the run is reported as qualified where nothing failed.
func runBwCase(t *testing.T, caseId string, adjust func(settings *bwHomeSettings), steps func(ctx context.Context, t testing.TB, bw *bwCase), domains ...string) {
	t.Helper()
	newBwCase(t, caseId).inHome(t, adjust, steps, domains...)
}

// The run the environment names of a case, and its close, before any world of it.
func newBwCase(t *testing.T, caseId string) *bwCase {
	t.Helper()
	requireUserSdkFixture(t)
	bw := &bwCase{run: newUserVariantRun(t, caseId, userVariantHosted, userVariantStore), draws: map[string]int64{}}
	bw.closing = newCaseClose(t, caseId, nil)
	return bw
}

// Runs steps in Dana's own network, as runBwCase has it.
func (self *bwCase) inHome(t *testing.T, adjust func(settings *bwHomeSettings), steps func(ctx context.Context, t testing.TB, bw *bwCase), domains ...string) {
	t.Helper()
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultBwHomeSettings(self.run.Variant, domains...)
		if adjust != nil {
			adjust(settings)
		}
		settings.Configure = append(settings.Configure, self.closing.join)
		world := newBwWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), settings.Timeout)
		defer cancel()
		self.bwHome = openBwHome(ctx, t, world, settings)
		steps(ctx, t, self)
		self.close(ctx, t)
		if !t.Failed() {
			self.run.Complete()
		}
	})
}

// A run with chaos loses the MX's edge between two of the case's sessions; the sender's next connection finds it back.
func (self *bwCase) Chaos(t testing.TB) {
	t.Helper()
	restartBwEdge(t, self.run, self.World)
}

// A chaos run's fault: the MX's edge starts again, and mail under way has to survive it.
func restartBwEdge(t testing.TB, run *userVariantRun, world *World) {
	t.Helper()
	if !run.Chaos {
		return
	}
	if err := world.Restart(WorldBlockMxedge); err != nil {
		t.Fatalf("restart the MX's edge: %v", err)
	}
	run.AddFaults(1)
}

// Takes the store of Dana's network away until the answer is called: evs where it is hosted, the disk of the laptop
// that holds it on Community.
func (self *bwCase) withoutStorage(t testing.TB) func() {
	t.Helper()
	if disk := self.Receiver.disk; disk != nil {
		return disk.hold()
	}
	if err := self.World.Stop(WorldBlockEvs); err != nil {
		t.Fatalf("stop evs: %v", err)
	}
	return sync.OnceFunc(func() {
		if err := self.World.Start(WorldBlockEvs); err != nil {
			t.Errorf("start evs again: %v", err)
		}
	})
}

// Holds the close to what the case did: the devices admitted, the records written, the log's statements and what the
// network drew.
func (self *bwCase) close(ctx context.Context, t testing.TB) {
	t.Helper()
	deviceNames := map[sidecar.Id]string{self.Receiver.sidecarId: "laptop"}
	statements := []string{}
	if self.Owner != nil {
		deviceNames[self.Owner.Sidecar().Identity().SidecarId] = "first device"
		statements = append(statements, "sidecar_admit by first device")
	} else {
		statements = append(statements, "indexer_set by laptop")
	}
	statements = append(statements, "key_register by laptop", "repo_create(mailcfg) by laptop", "repo_create(mailbox) by laptop")
	if self.Handset != nil {
		deviceNames[self.Handset.sidecarId] = "phone"
		admits := "laptop"
		if self.Owner != nil {
			admits = "first device"
		}
		statements = append(statements, "sidecar_admit by "+admits, "key_register by phone")
	}
	if self.settings.Variant == userVariantHosted && 0 < self.draws[sidecar.QuotaMeterMx] && self.draws[sidecar.QuotaMeterEvs] == 0 {
		// a hosted mailbox keeps what the MX took on evs
		self.draws[sidecar.QuotaMeterEvs] = 1
	}
	self.closing.expect(&caseNetwork{
		network: self.Network, client: self.Receiver.app.Core().ConfigFollower().Client(), deviceNames: deviceNames,
		files: self.files, draws: self.draws, community: self.settings.Variant == userVariantStore, carried: self.carried,
		statements: append(statements, self.statements...),
	})
	self.closing.finish(ctx, t)
}
