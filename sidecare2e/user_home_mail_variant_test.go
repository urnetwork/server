//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// HOME-9 on Community (INTEGRATION.md): one of Sam's devices receives his network's mail and his other devices read it
// and send through it, with nothing of it on a server. His mail comes from a shop's own server on the internet, which
// tries again for days, and from Rosa, whose network is another one.
//
//	island  the laptop's island holds the mail, and the phone, an island of its own, is paired with the laptop
//	store   the laptop holds the network's store, and with it the mail, and the phone is joined to it
//
// Each device is the sdk's app on a link of its own, so the laptop can sleep. The race of two receivers, the wake of a
// closed app, a receiving phone and a store indexer that is away are in user_home_mail_devices_test.go.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/miekg/dns"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam's devices, by the names his account has for them.
const (
	userHome9Laptop  = "sam-laptop"
	userHome9Phone   = "sam-phone"
	userHome9Desktop = "sam-desktop"
	userHome9Tablet  = "sam-tablet"
)

// What a HOME-9 journey runs with.
type userHome9Settings struct {
	Variant string
	// Sam's devices that can prove mail to the outside, which a phone never can.
	Proves []string
	// Further lines of the servers' sidecar.yml.
	YamlLines []string
	// Changes to a device's mail.
	AdjustMail func(name string, mail *sidecar.MailSettings)
	// The internet and another network write to Sam.
	Senders bool
	Timeout time.Duration
	// How soon a device whose person waits for his inbox has the store back once the laptop that holds it woke: the 30 s
	// its tries come to at most, and a dial.
	BackTimeout time.Duration
}

// Both of Sam's computers prove, and nobody outside writes.
func defaultUserHome9Settings(variant string) *userHome9Settings {
	return &userHome9Settings{
		Variant:     variant,
		Proves:      []string{userHome9Laptop, userHome9Desktop},
		Timeout:     9 * time.Minute,
		BackTimeout: 40 * time.Second,
	}
}

// Sam's home with its case around it.
type userHome9 struct {
	*bwHome
	ctx     context.Context
	run     *userVariantRun
	closing *caseClose
	privacy *userVariantPrivacy
	sam     *casePerson
	links   map[string]*sidecartest.CaseLink
	hosts   *WorldDnsHosts
	// userHome9Settings.BackTimeout
	backTimeout time.Duration
	// the shop's server, on a clock of its own
	mta   *sidecartest.RetryingMta
	clock *sidecartest.FakeClock
	rosa  *userHome9Friend
	// what Sam's mailbox has to hold at the end, each once
	subjects []string
	letters  []*userHome9Letter
	// the messages of his the shop's MX has to take, each once
	answered    []string
	letterCount int
}

// The dial of a device on its own link, as openCasePhone gives it to an app's core.
func userHome9Dial(link *sidecartest.CaseLink) *connect.ClientStrategySettings {
	dial := connect.DefaultClientStrategySettings()
	dial.EnableResilient = false
	dial.DialContextSettings = &connect.DialContextSettings{
		DialContext:       link.DialContext,
		PacketConnFactory: func(ctx context.Context) (net.PacketConn, error) { return link.ListenPacket(ctx, "udp", "") },
	}
	return dial
}

// Gives a device a stand-in for the hardware that proves its mail, and a sender that tries again within seconds.
func userHome9Prove(core *sidecar.SidecarSettings) {
	measure := defaultWorldSmokeMailSettings().Prover
	script := sidecartest.SmtpSendWorldProver(measure.DataProofByteCount)
	script.Measure = &sidecar.SmtpProverMeasure{
		DataProofBytes: measure.DataProofByteCount, DataBytesPerSecond: measure.DataBytesPerSecond,
		MeasureTime: time.Now(), UnitTime: measure.UnitTime, HeadByteCount: measure.HeadByteCount,
		HeaderRecordByteCount: measure.HeaderRecordByteCount, EnvelopeGroupCount: measure.EnvelopeGroupCount,
	}
	core.Connect.SmtpProver = sidecartest.NewFakeSmtpProver(script)
	sender := core.Connect.SmtpSender
	sender.OutboxPollInterval, sender.DkimAnswerRetryInterval = time.Second, time.Second
	sender.RetryFirstTimeout, sender.RetryMaxTimeout = time.Second, 5*time.Second
	// a day's units are counted for tries half an hour apart, so tries seconds apart take as many more
	sender.RetryUnitsPerMessagePerDay = 60
}

// Opens the world and Sam's account in it. None of his devices is open yet.
func newUserHome9(t testing.TB, run *userVariantRun, closing *caseClose, settings *userHome9Settings) *userHome9 {
	t.Helper()
	self := &userHome9{
		run: run, closing: closing, privacy: newUserVariantPrivacy(t), sam: newCasePerson(closing, "sam", nil),
		links: map[string]*sidecartest.CaseLink{}, backTimeout: settings.BackTimeout,
	}
	home := defaultBwHomeSettings(settings.Variant)
	home.LocalPart, home.WithoutPhone, home.Timeout = "sam", true, settings.Timeout
	home.Blocks = append(slices.Clone(home.Blocks), WorldBlockSmtpedge)
	home.Configure = append(home.Configure, func(world *WorldSettings) {
		world.Dnssec.Sender = defaultWorldInternetSenderSettings()
		world.T3.SidecarLimits.LimitKeyValues["config_bases_per_min"] = 6000
		world.SidecarYamlLines = append(world.SidecarYamlLines, settings.YamlLines...)
		// the edge charges a connection once its verifier has let MAIL through, the record after EHLO's
		world.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
			return sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5})
		}
	}, closing.join)
	home.AdjustCore = func(name string, core *sidecar.SidecarSettings) {
		if link := self.links[name]; link != nil {
			core.Connect.ClientStrategySettings = userHome9Dial(link)
		}
		if slices.Contains(settings.Proves, name) {
			userHome9Prove(core)
		}
	}
	// each app is on the screen of a device on Wi-Fi and power, and says so
	home.Opened = func(_ string, app *sdk.Sidecar) {
		app.GetSearch().SetConditions(true, true, false)
		app.GetSearch().SetForeground(true)
	}
	home.AdjustMail = func(name string, mail *sidecar.MailSettings) {
		if name == userHome9Phone || name == userHome9Tablet {
			mail.Profile = sidecar.MailHostProfileIos
		}
		// who receives, and what a paired device's mail holds, are read again within seconds
		mail.Remote = sidecar.DefaultMailRemoteSettings()
		mail.Remote.ListingInterval, mail.Remote.PollInterval = 2*time.Second, 2*time.Second
		mail.Remote.CallTimeout = 10 * time.Second
		if settings.AdjustMail != nil {
			settings.AdjustMail(name, mail)
		}
	}
	world := newBwWorld(t, home)
	self.bwHome = &bwHome{userVariantWorld: world, settings: home}
	if settings.Senders {
		hosts, err := world.World.StartDnsHosts(nil)
		if err != nil {
			t.Fatal(err)
		}
		self.hosts, self.clock = hosts, sidecartest.NewFakeClock(time.Now())
		sender := world.World.dnssec.sender
		self.mta = hosts.NewMta(sender.Source(worldSenderAligned), func(mta *sidecartest.RetryingMtaSettings) {
			mta.Clock, mta.Name, mta.Dane = self.clock, sender.settings.MtaHost, true
			// a quarter of an hour apart, so a run of tries stays far inside the days it keeps a message
			mta.RetryDelays = []time.Duration{15 * time.Minute}
		})
	}
	ctx, cancel := world.World.StepContext(t.Context(), settings.Timeout)
	userVariantCleanup(t, cancel)
	self.ctx = ctx
	if settings.Variant == userVariantIsland {
		// an app alone on its island: what it logs is the one log there is of a device
		self.hearAppsLog(t)
	}
	self.SignUp(ctx, t)
	if err := worldAgeNetwork(ctx, self.Network.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	return self
}

// Opens a device of Sam's on a link of its own, an island until it is joined to a store, and names it in his account.
func (self *userHome9) open(t testing.TB, name string, hostClass string, receives bool) *bwApp {
	t.Helper()
	link, err := sidecartest.NewCaseLink(self.closing.Log(), name, nil)
	if err != nil {
		t.Fatal(err)
	}
	self.links[name] = link
	device := self.openApp(self.ctx, t, name, hostClass, receives)
	self.name(t, device)
	return device
}

// What Sam's account answers the app, over the app's own session of it: a device's session does not administer it.
func userHome9Account[R any](t testing.TB, home *userHome9, what string, call func(api *sdk.Api, callback connect.ApiCallback[R])) R {
	t.Helper()
	api := home.Space.GetApi()
	previous := api.GetByJwt()
	api.SetByJwt(home.Credential)
	defer api.SetByJwt(previous)
	return userHomeAnswer(home.ctx, t, what, func(callback connect.ApiCallback[R]) { call(api, callback) })
}

// The devices of Sam's account.
func (self *userHome9) clients(t testing.TB) []*sdk.NetworkClientInfo {
	t.Helper()
	answer := userHome9Account(t, self, "the account's devices", func(api *sdk.Api, callback connect.ApiCallback[*sdk.NetworkClientsResult]) {
		api.GetNetworkClients(callback)
	})
	if answer == nil || answer.Clients == nil {
		t.Fatal("Sam's account lists no devices")
	}
	clients := []*sdk.NetworkClientInfo{}
	for i := range answer.Clients.Len() {
		clients = append(clients, answer.Clients.Get(i))
	}
	return clients
}

// Gives the device its name in Sam's account, where he reads it on every other one.
func (self *userHome9) name(t testing.TB, device *bwApp) {
	t.Helper()
	clientId := device.device.GetClientId().String()
	clients := self.clients(t)
	at := slices.IndexFunc(clients, func(client *sdk.NetworkClientInfo) bool {
		return client.ClientId != nil && client.ClientId.String() == clientId
	})
	if at < 0 || clients[at].DeviceId == nil {
		t.Fatalf("Sam's account does not list the %s", device.Name)
	}
	named := userHome9Account(t, self, "name the "+device.Name, func(api *sdk.Api, callback connect.ApiCallback[*sdk.DeviceSetNameResult]) {
		api.DeviceSetName(&sdk.DeviceSetNameArgs{DeviceId: clients[at].DeviceId, DeviceName: device.Name}, callback)
	})
	if named != nil && named.Error != nil {
		t.Fatalf("name the %s: %s", device.Name, named.Error.Message)
	}
}

// What an app calls the device a sidecar runs on, which it asks of Sam's account since his islands never tell it.
func (self *userHome9) nameOf(t testing.TB, sidecarId string) string {
	t.Helper()
	for _, client := range self.clients(t) {
		if client.SidecarIds == nil {
			continue
		}
		for i := range client.SidecarIds.Len() {
			if client.SidecarIds.Get(i).String() == sidecarId {
				return client.DeviceName
			}
		}
	}
	return ""
}

// Waits until the device's own island stands, then standOwn.
func (self *userHome9) standIsland(t testing.TB, device *bwApp) {
	t.Helper()
	self.awaitIsland(t, device)
	self.standOwn(t, device)
}

// Waits until the device keeps its own store and follows that store's log.
func (self *userHome9) awaitIsland(t testing.TB, device *bwApp) {
	t.Helper()
	core := device.app.Core()
	self.await(self.ctx, t, "the "+device.Name+"'s own island", func() error {
		if follower := core.ConfigFollower(); core.StorageMode() != sidecar.StorageModeIsland || follower == nil || follower.VerifiedState() == nil {
			return fmt.Errorf("its storage is %s", core.StorageMode())
		}
		return nil
	})
}

// Lets a device that holds its log do what a person's own device may.
func (self *userHome9) standOwn(t testing.TB, device *bwApp) {
	t.Helper()
	core := device.app.Core()
	self.await(self.ctx, t, "the "+device.Name+"'s configuration", func() error {
		if follower := core.ConfigFollower(); follower == nil || follower.VerifiedState() == nil {
			return fmt.Errorf("its storage is %s", core.StorageMode())
		}
		return nil
	})
	self.standApp(self.ctx, t, device.userSdkPhone)
	self.Phone = device.userSdkPhone
	self.AllowMail(self.ctx, t)
	device.takeActs(self.ctx, t)
	device.Mail(self.ctx, t)
}

// Joins a device to the network's store, which the receiver holds.
func (self *userHome9) join(t testing.TB, device *bwApp) {
	t.Helper()
	self.Receiver.admit(self.ctx, t, device)
	self.standApp(self.ctx, t, device.userSdkPhone)
	self.Phone = device.userSdkPhone
	version := self.Receiver.app.Core().ConfigFollower().Client().Pin().GetVersion()
	if _, err := device.app.Core().ConfigFollower().Client().WaitFor(self.ctx, version); err != nil {
		t.Fatalf("the %s follows Sam's policy: %v", device.Name, err)
	}
	self.AllowPhoneApprovals(self.ctx, t)
	device.asks = true
	device.takeActs(self.ctx, t)
	device.Mail(self.ctx, t)
}

// Turns Sam's mail on from a device that then holds it, on its island or as the network's store, and makes him sam@
// there.
func (self *userHome9) receiveOn(t testing.TB, device *bwApp) {
	t.Helper()
	if self.settings.Variant == userVariantStore {
		device.becomeStore(self.ctx, t)
		// a mailbox is searched through its index, whose files are of the store's second format, which a store on a device
		// takes from the time Sam turns it on in that device's storage settings
		turnOnUserIslandFormat2(self.ctx, t, device.app, false, false)
		awaitUserFormat2(self.ctx, t, device.Name, device.app.Core())
	}
	self.standOwn(t, device)
	device.enableMail(self.ctx, t)
	self.Receiver = device
	self.Address = device.MakeAddress(self.ctx, t, self.settings.LocalPart)
	device.awaitServing(self.ctx, t)
	self.Dns = self.route(t, self.Address)
}

// What a sender finds in DNS for address, the receiver's key among it.
func (self *userHome9) route(t testing.TB, address string) *WorldMailDns {
	t.Helper()
	key, err := self.Receiver.app.Core().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	_, domain, _ := strings.Cut(address, "@")
	records, err := self.World.AwaitMailDns(self.ctx, domain, [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatalf("the MX of %s: %v", address, err)
	}
	if self.hosts != nil {
		self.hosts.Internet().Resolver(worldDnsPublicResolver).Flush("_25._tcp.mx." + dns.CanonicalName(domain))
	}
	return records
}

// Lets Sam's mail go out at once, which a new network's waits a day for.
func (self *userHome9) ageMail(t testing.TB) {
	t.Helper()
	if err := worldAgeMailEnable(self.ctx, self.Network.NetworkId, defaultWorldSmokeMailSettings().SenderMailAge); err != nil {
		t.Fatal(err)
	}
}

// A message somebody writes to Sam.
type userHome9Letter struct {
	Subject string
	Body    string
	// a plain word of the body no other message has, "" for none
	Word string
	To   string
	// its place in the shop's queue, 0 for one the shop did not send
	id int
}

// A message somebody is about to write, whose subject and text are found nowhere else.
func (self *userHome9) letter(what string, to string) *userHome9Letter {
	self.letterCount += 1
	word := userHome9Words[self.letterCount%len(userHome9Words)]
	return &userHome9Letter{
		Subject: self.privacy.Capture.CanaryText(what + "'s subject"), Body: self.privacy.Canary(what) + " with a " + word, Word: word, To: to,
	}
}

// What each letter speaks of, a word a person would look for.
var userHome9Words = []string{"teapot", "lantern", "bicycle", "umbrella", "accordion", "hammock", "telescope", "marmalade", "snowplough", "trampoline"}

// Counts a message among those Sam's mailbox has to hold at the end.
func (self *userHome9) keep(letter *userHome9Letter) {
	self.letters, self.subjects = append(self.letters, letter), append(self.subjects, letter.Subject)
}

// The shop writes to Sam. Its server has the message until his receiver took it.
func (self *userHome9) shopWrites(t testing.TB, what string, to string) *userHome9Letter {
	t.Helper()
	letter, sender := self.letter(what, to), self.World.dnssec.sender
	from := sender.Address("orders")
	message, err := sender.Message(self.ctx, worldSenderAligned, from, to, letter.Subject, sidecar.NewId().String()+"@"+sender.Domain(), letter.Body)
	if err != nil {
		t.Fatal(err)
	}
	letter.id = self.mta.Submit(from, []string{to}, message)[0]
	self.keep(letter)
	return letter
}

// Lets the shop's server come to its next try, and make it.
func (self *userHome9) shopTries() {
	if next, queued := self.mta.NextTime(); queued {
		self.clock.Advance(max(0, next.Sub(self.clock.Now())))
		self.mta.RunDue(self.ctx)
	}
}

// Waits until the shop's server has handed a letter over, on its own schedule of retries.
func (self *userHome9) shopDelivers(t testing.TB, letters ...*userHome9Letter) {
	t.Helper()
	self.await(self.ctx, t, "the shop's server to deliver", func() error {
		self.shopTries()
		for _, letter := range letters {
			mail := self.mta.Mail(letter.id)
			if mail.State == sidecartest.RetryingMtaBounced {
				t.Fatalf("the shop's server gave a message back after %+v", mail.Attempts)
			}
			if mail.State != sidecartest.RetryingMtaDelivered {
				return fmt.Errorf("a message is %s after %+v", mail.State, mail.Attempts[max(0, len(mail.Attempts)-1):])
			}
		}
		return nil
	})
	for _, letter := range letters {
		mail := self.mta.Mail(letter.id)
		if last := mail.Attempts[len(mail.Attempts)-1]; !last.Tls || !last.TlsVerified {
			t.Errorf("Sam's receiver took a message without the key its DNS names: %+v", last)
		}
	}
}

// The shop's server tries while nobody receives: it keeps its message, and no session of its got far enough to give
// anything away.
func (self *userHome9) shopKeeps(t testing.TB, letter *userHome9Letter) {
	t.Helper()
	before := len(self.mta.Mail(letter.id).Attempts)
	self.shopTries()
	mail := self.mta.Mail(letter.id)
	if mail.State != sidecartest.RetryingMtaQueued || len(mail.Attempts) <= before {
		t.Fatalf("with the receiver asleep the shop's message is %s after %+v", mail.State, mail.Attempts)
	}
	for _, attempt := range mail.Attempts[before:] {
		if attempt.Tls || attempt.Err == nil {
			t.Errorf("with the receiver asleep somebody took the shop's session: %+v", attempt)
		}
	}
}

// Rosa's laptop, in a network of her own.
type userHome9Friend struct {
	home    *userHome9
	network *WorldNetwork
	mail    *sidecar.MailClient
	address string
}

// Opens Rosa's network, where her laptop proves what she writes.
func (self *userHome9) openRosa(t testing.TB) {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("Rosa's network: %v", err)
		}
	}
	ctx, smoke := self.ctx, defaultWorldSmokeMailSettings()
	network, err := self.World.AddNetworkBeforeMove(ctx, "rosa", 1, func(_ string, device *sidecar.SidecarSettings) { userHome9Prove(device) })
	check(err)
	// Rosa pays for a plan of her own, so evs holds her store for the whole case
	check(worldNameHostedStore(ctx, network.NetworkId, true))
	rosa := &userHome9Friend{home: self, network: network}
	laptop := network.Owner()
	check(worldAgeNetwork(ctx, network.NetworkId, smoke.SenderNetworkAge))
	_, err = self.World.SaveAclPolicy(ctx, network, laptop, worldAclPolicy(smoke.AclGrants...))
	check(err)
	_, err = self.World.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate, sidecar.SidecarActionMail)
	check(err)
	settings, err := self.World.deviceMailSettings(laptop.Name, false, smoke.Mail)
	check(err)
	settings.Send.ResolverFactory = self.senderResolver
	_, err = laptop.Sidecar().MailWith(settings)
	check(err)
	rosa.mail, err = self.World.StartMail(ctx, laptop, false, smoke.Mail)
	check(err)
	_, err = self.World.EnableMail(ctx, laptop, rosa.mail, smoke.Mail)
	check(err)
	check(worldAgeMailEnable(ctx, network.NetworkId, smoke.SenderMailAge))
	alias, err := rosa.mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "rosa"})
	check(err)
	if alias == nil || !alias.Known {
		t.Fatalf("Rosa has no address: %+v", alias)
	}
	rosa.address = alias.Address
	// it only sends, so it provides Service only while it dials smtpedge, as MAILDNS-8's laptop does
	client := laptop.Sidecar().Identity().ClientId.String()
	for _, end := range []string{
		`exit contract verification failed \(Service\)$`,
		`ack could not register contracts = Contract verification failed\.$`,
		`exit could not receive ack = Contract verification failed\.$`,
	} {
		check(self.closing.Surprises().Expect("Rosa's laptop refuses the contract of what smtpedge sends it while it dials nothing",
			sidecartest.CaseSurpriseError, `\[r\]`+client+`<-`+caseRedisId+` s\([0-9a-f-]+\) `+end, 0, 4))
	}
	check(self.World.AwaitSockets(ctx, laptop, nil))
	self.rosa = rosa
}

// Rosa writes to Sam. The message waits in her own outbox until his receiver took it.
func (self *userHome9Friend) writes(t testing.TB, what string) (*userHome9Letter, sidecar.Id) {
	t.Helper()
	letter := self.home.letter(what, self.home.Address)
	sent, err := self.mail.Send(self.home.ctx, &sidecar.MailSendArgs{From: self.address, To: []string{letter.To}, Subject: letter.Subject, Text: letter.Body})
	if err != nil || len(sent.Recipients) != 1 || sent.Recipients[0].Outcome != sidecar.MailSendQueued {
		t.Fatalf("Rosa's message to Sam: %+v, %v", sent, err)
	}
	self.home.keep(letter)
	return letter, sent.SendId
}

// Waits until Rosa's own device says outcome of a message.
func (self *userHome9Friend) awaitOutcome(t testing.TB, sendId sidecar.Id, outcome sidecar.SmtpOutcomeKind) {
	t.Helper()
	self.home.await(self.home.ctx, t, fmt.Sprintf("Rosa's message to be %v", outcome), func() error {
		result, err := self.mail.SendResult(self.home.ctx, sendId)
		if err != nil {
			return err
		}
		if len(result.Domains) != 1 || result.Domains[0].Outcome != outcome {
			said := []string{}
			for _, domain := range result.Domains {
				said = append(said, fmt.Sprintf("%v, reply %d, held %v, day limit %+v, written %s", domain.Outcome, domain.ReplyCode,
					domain.RetryAfter, domain.DayLimit, domain.UpdateTime.Format(time.TimeOnly)))
			}
			return fmt.Errorf("it is %q", said)
		}
		return nil
	})
}

// Holds a message of Rosa's to her own device while Sam's receiver is away.
func (self *userHome9Friend) requireWaits(t testing.TB, sendId sidecar.Id) {
	t.Helper()
	result, err := self.mail.SendResult(self.home.ctx, sendId)
	if err != nil || len(result.Domains) != 1 || (result.Domains[0].Outcome != sidecar.SmtpOutcomeQueued && result.Domains[0].Outcome != sidecar.SmtpOutcomeDeferred) {
		t.Errorf("Rosa's message to a receiver asleep: %+v, %v", result, err)
	}
}

// Pairs two apps as Sam does it: he opens pairing on both, starts it on one, takes it on the other, compares the one
// number both show, and says on each that it matches.
func (self *userHome9) pair(t testing.TB, first *bwApp, second *bwApp) {
	t.Helper()
	ctx := self.ctx
	number := func(pairing *sdk.SidecarPairing) string { return strings.Join(strings.Fields(pairing.Number), "") }
	peerId := func(device *bwApp) *sdk.Id {
		id, err := sdk.ParseId(device.sidecarId.String())
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	start := func(on *bwApp, with *bwApp) *sdk.SidecarPairing {
		return userHomeAnswer(ctx, t, "pair the "+on.Name+" with the "+with.Name, func(callback connect.ApiCallback[*sdk.SidecarPairing]) {
			on.app.Storage().Pairings().Start(peerId(with), callback)
		})
	}
	confirm := func(on *bwApp, pairing *sdk.SidecarPairing) {
		userVariantResult(ctx, t, "say on the "+on.Name+" that the numbers match", func(callback sdk.SidecarResultCallback) {
			on.app.Storage().Pairings().Confirm(pairing.PairingId, true, callback)
		})
	}
	for _, device := range []*bwApp{first, second} {
		userVariantResult(ctx, t, "open pairing on the "+device.Name, func(callback sdk.SidecarResultCallback) { device.app.Storage().Pairings().Open(callback) })
	}
	for _, each := range [][2]*bwApp{{first, second}, {second, first}} {
		self.await(ctx, t, "the "+each[1].Name+" on the "+each[0].Name+"'s list", func() error {
			listed, err := userHomeTry(ctx, func(callback connect.ApiCallback[*sdk.SidecarDeviceList]) {
				each[0].app.Storage().Pairings().Candidates(callback)
			})
			if err != nil {
				return err
			}
			for i := range listed.Len() {
				if id := listed.Get(i).SidecarId; id != nil && id.String() == each[1].sidecarId.String() {
					return nil
				}
			}
			return fmt.Errorf("it lists %d devices and not that one", listed.Len())
		})
	}
	start(first, second)
	awaitUserHomePairing(ctx, t, second.userSdkPhone, first.sidecarId, sidecar.IslandPairingIncoming, sidecar.IslandPairingConfirming)
	onSecond := start(second, first)
	onFirst := awaitUserHomePairing(ctx, t, first.userSdkPhone, second.sidecarId, sidecar.IslandPairingConfirming)
	if number(onFirst) == "" || number(onFirst) != number(onSecond) {
		t.Fatalf("the %s shows %q and the %s %q", first.Name, onFirst.Number, second.Name, onSecond.Number)
	}
	confirm(second, onSecond)
	confirm(first, onFirst)
	awaitUserHomePairing(ctx, t, first.userSdkPhone, second.sidecarId, sidecar.IslandPairingPaired)
	awaitUserHomePairing(ctx, t, second.userSdkPhone, first.sidecarId, sidecar.IslandPairingPaired)
}

// Where the app says Sam's mail is, and what its Burner writes for it.
type userHome9Place struct {
	Mode               string
	Copy               string
	ReceiverId         string `json:"receiver_id"`
	ReceiverOnline     bool   `json:"receiver_online"`
	OfflineSinceMillis int64  `json:"offline_since_millis"`
	Offers             []string
}

// Reads the place both ways an app does, by itself and in Burner's state, which have to agree.
func (self *userHome9) place(t testing.TB, device *bwApp) *userHome9Place {
	t.Helper()
	place := userHomeAnswer(self.ctx, t, "where the "+device.Name+" says mail is", func(callback connect.ApiCallback[*sdk.SidecarMailPlace]) {
		device.app.GetMail().GetMailPlace(callback)
	})
	state := struct{ Place *userHome9Place }{}
	text := userMailAnswer(t, &state, device.app.GetMail().Book().State)
	if place == nil || !place.Ok || state.Place == nil {
		t.Fatalf("the %s says no place for its mail: %+v %s", device.Name, place, text)
	}
	if place.Mode != state.Place.Mode {
		t.Logf("the %s's place moved from %s to %s between two reads", device.Name, place.Mode, state.Place.Mode)
	}
	return state.Place
}

// The place's line as the screen reads, with the receiver's name where the core knows only its device.
func (self *userHome9) placeWords(t testing.TB, place *userHome9Place) string {
	t.Helper()
	const unnamed = "another of your devices"
	if place.ReceiverId == "" || !strings.Contains(place.Copy, unnamed) {
		return place.Copy
	}
	return strings.Replace(place.Copy, unnamed, self.nameOf(t, place.ReceiverId), 1)
}

// Waits until the device's app shows a message, and answers its row.
func (self *userHome9) row(t testing.TB, device *bwApp, request string, subject string) *sidecar.MailInboxMessage {
	t.Helper()
	var row *sidecar.MailInboxMessage
	self.await(self.ctx, t, "a message on the "+device.Name, func() error {
		answer := userMailInbox(t, func() (string, error) { return device.app.GetMail().Inbox().List(request) })
		if !answer.Ok {
			return errors.New(answer.Code + " " + answer.Message)
		}
		at := slices.IndexFunc(answer.Messages, func(message *sidecar.MailInboxMessage) bool { return message.Subject == subject })
		if at < 0 {
			return fmt.Errorf("it lists %d others", len(answer.Messages))
		}
		row = answer.Messages[at]
		return nil
	})
	return row
}

// The first page of an inbox and of what Sam sent, as the app asks for it.
const (
	userHome9Inbox = `{"folder":"inbox","limit":50}`
	userHome9Sent  = `{"folder":"sent","limit":50}`
)

// Sam opens a message of his own in the device's Sent and reads it.
func (self *userHome9) readsSent(t testing.TB, device *bwApp, draft *sdk.SidecarDraft) {
	t.Helper()
	self.readsIn(t, device, userHome9Sent, &userHome9Letter{Subject: draft.Subject, Body: draft.Body})
}

// Sam opens a message on the device and reads it, which the close compares with what was written.
func (self *userHome9) reads(t testing.TB, device *bwApp, letter *userHome9Letter) *sidecar.MailInboxRead {
	t.Helper()
	return self.readsIn(t, device, userHome9Inbox, letter)
}

// reads, in the list a request names.
func (self *userHome9) readsIn(t testing.TB, device *bwApp, request string, letter *userHome9Letter) *sidecar.MailInboxRead {
	t.Helper()
	row := self.row(t, device, request, letter.Subject)
	answer := userMailInbox(t, func() (string, error) { return device.app.GetMail().Inbox().Read(row.Id) })
	if !answer.Ok || answer.Read == nil || !strings.Contains(answer.Read.Text, letter.Body) {
		t.Fatalf("the %s does not open a message: %s %s", device.Name, answer.Code, answer.Message)
	}
	self.closing.Screens().Showed(device.Name, letter.Subject, answer.Read.Text)
	self.closing.Screens().Says(device.Name, letter.Subject, letter.Body)
	return answer.Read
}

// Sam finds a message by a word of it on the device: at the receiver, or with kept in what the device read before.
func (self *userHome9) finds(t testing.TB, device *bwApp, letter *userHome9Letter, kept bool) {
	t.Helper()
	self.await(self.ctx, t, "the "+device.Name+"'s search to find a message", func() error {
		answer := struct {
			userMailInboxAnswer
			// the receiver is away, so only what this device kept was searched
			Kept bool
		}{}
		userMailAnswer(t, &answer, func() (string, error) {
			return device.app.GetMail().Inbox().Search(userMailJson(t, map[string]any{"text": letter.Word, "limit": 10}))
		})
		if !answer.Ok {
			return errors.New(answer.Code + " " + answer.Message)
		}
		if len(answer.Messages) != 1 || answer.Messages[0].Subject != letter.Subject || answer.Kept != kept {
			return fmt.Errorf("it finds %d messages, of what it kept alone: %t; %s", len(answer.Messages), answer.Kept, self.searchState(t, letter.Word))
		}
		return nil
	})
}

// What the receiver's own search of a word covers, for a search that does not find it.
func (self *userHome9) searchState(t testing.TB, word string) string {
	if self.Receiver == nil || self.Receiver.app == nil {
		return "no receiver is open"
	}
	ctx, cancel := context.WithTimeout(self.ctx, 10*time.Second)
	defer cancel()
	stream, err := self.Receiver.Mail(ctx, t).Search(ctx, &sidecar.MailSearchArgs{Text: word})
	if err != nil {
		return fmt.Sprintf("the %s's own search: %v", self.Receiver.Name, err)
	}
	defer stream.Close()
	hits, progress, done, err := stream.Next()
	lines := []string{fmt.Sprintf("the %s's own search: %d hits, %+v, done %t, %v", self.Receiver.Name, len(hits), progress, done, err)}
	// what it has of the index of each repo it left out, and what the repo has
	core := self.Receiver.app.Core()
	for _, excluded := range progress.Excluded {
		status, err := core.GetSearchStatus(&excluded.RepoId)
		lines = append(lines, fmt.Sprintf("its index of %s is %+v (%v)", excluded.RepoId, status, err))
		files, err := sidecar.ReadSearchTestEvsIndexFiles(ctx, core.EvsClient().Repo(excluded.RepoId), nil)
		lines = append(lines, fmt.Sprintf("the repo's index files are %q (%v)", slices.Sorted(maps.Keys(files)), err))
	}
	return strings.Join(lines, "; ")
}

// A message Sam is about to write.
func (self *userHome9) draft(what string, to ...string) *sdk.SidecarDraft {
	recipients := sdk.NewStringList()
	for _, address := range to {
		recipients.Add(address)
	}
	return &sdk.SidecarDraft{From: self.Address, To: recipients, Subject: self.privacy.Capture.CanaryText(what + "'s subject"), Body: self.privacy.Canary(what)}
}

// A letter Sam is about to write to one address.
func (self *userHome9) draftOf(letter *userHome9Letter) *sdk.SidecarDraft {
	recipients := sdk.NewStringList()
	recipients.Add(letter.To)
	return &sdk.SidecarDraft{From: self.Address, To: recipients, Subject: letter.Subject, Body: letter.Body}
}

// States the endings a laptop that falls asleep leaves at the transport, there and at the devices it was in touch with:
// what either was sending the other gets no contract, and a session one of them had begun ends within a minute. smtpedge
// starts again during the sleep, so nobody sends the first part any more of what it was sending the laptop, which wakes
// to the rest of it and ends that within a minute too.
func (self *userHome9) expectSleep(t testing.TB, asleep *bwApp, others ...*bwApp) {
	t.Helper()
	clientId := func(device *bwApp) string { return regexp.QuoteMeta(device.app.Core().Identity().ClientId.String()) }
	ids := []string{}
	for _, other := range others {
		ids = append(ids, clientId(other))
	}
	sleeper, rest := clientId(asleep), "("+strings.Join(ids, "|")+")"
	if err := self.closing.Surprises().Expect("a laptop woke to the middle of what smtpedge had been sending it before it started again",
		sidecartest.CaseSurpriseError, `\] \[r\]`+sleeper+`<-`+caseRedisId+` s\([0-9a-f-]+\) exit gap timeout expected=0 `, 0, 2); err != nil {
		t.Fatal(err)
	}
	for _, way := range [][2]string{{sleeper, rest}, {rest, sleeper}} {
		for _, end := range [][2]string{
			{"a device had something to send across a laptop's sleep",
				`\] \[s\]` + way[0] + `->\[\]\.\.\.` + way[1] + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
			{"a device had begun a session as the laptop fell asleep",
				`\] \[tls\]` + way[0] + ` client c=false ` + way[1] + ` completeHandshake failed: tls handshake timeout after 1m0s$`},
		} {
			if err := self.closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, 2*len(others)); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// One press of Send, whatever the app answers.
func (self *userHome9) press(t testing.TB, device *bwApp, draft *sdk.SidecarDraft) *sdk.SidecarResult {
	t.Helper()
	return sidecarMailResult(self.ctx, t, func(callback sdk.SidecarResultCallback) { device.app.GetMail().Send(draft, callback) })
}

// Sam presses Send, and the lid of the laptop that holds the store closes between the message's sent copy and its
// delivery.
func (self *userHome9) pressAsleep(t testing.TB, device *bwApp, draft *sdk.SidecarDraft, holder *bwApp) *sdk.SidecarResult {
	t.Helper()
	const copied = "mail.send.copy.after"
	barriers := self.World.T3().Net().Barriers()
	if err := barriers.Arm(copied, "", 0); err != nil {
		t.Fatal(err)
	}
	return sidecarMailResult(self.ctx, t, func(callback sdk.SidecarResultCallback) {
		device.app.GetMail().Send(draft, callback)
		if err := barriers.AwaitHeld(self.ctx, copied, ""); err != nil {
			t.Fatalf("the %s's message has no sent copy: %v", device.Name, err)
		}
		self.sleep(t, holder)
		if err := barriers.Release(copied); err != nil {
			t.Fatal(err)
		}
	})
}

// Sam presses Send, reads what the app asks him about the message, says yes there and presses Send again. Answers the
// send's id. A message to somebody he has already said yes to goes at the first press.
func (self *userHome9) sends(t testing.TB, device *bwApp, draft *sdk.SidecarDraft) string {
	t.Helper()
	result := self.press(t, device, draft)
	if strings.HasPrefix(result.Value, "approval_pending:") {
		self.sam.approve(self.ctx, t, device.Name, device.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{draft.To.Get(0)},
		})
		self.await(self.ctx, t, "the approved message to go", func() error {
			if result = self.press(t, device, draft); !result.Ok {
				return fmt.Errorf("the app answers %+v", result)
			}
			return nil
		})
	}
	if !result.Ok || result.Value == "" {
		t.Fatalf("the %s does not send Sam's message: %+v", device.Name, result)
	}
	return result.Value
}

// Waits until the device's app says a send reached outcome, and answers what it says of the one domain.
func (self *userHome9) sent(t testing.TB, device *bwApp, sendId string, outcome string) *sdk.SidecarSendDomain {
	t.Helper()
	id, err := sdk.ParseId(sendId)
	if err != nil {
		t.Fatalf("the send has no id: %v", err)
	}
	var domain *sdk.SidecarSendDomain
	self.await(self.ctx, t, "a message to be "+outcome+" on the "+device.Name, func() error {
		result, err := userHomeTry(self.ctx, func(callback connect.ApiCallback[*sdk.SidecarSendResult]) {
			device.app.GetMail().GetSendResult(id, callback)
		})
		if err != nil {
			return err
		}
		if !result.Ok || result.Domains.Len() != 1 || result.Domains.Get(0).Outcome != outcome {
			return fmt.Errorf("the app says %+v", result)
		}
		domain = result.Domains.Get(0)
		return nil
	})
	return domain
}

// Sam answers the shop from the device. The shop's own server takes the answer once, from his address, over TLS.
func (self *userHome9) answers(t testing.TB, device *bwApp, draft *sdk.SidecarDraft) {
	t.Helper()
	sendId := self.sends(t, device, draft)
	self.sent(t, device, sendId, sdk.SidecarSendOutcomeSent)
	self.requireTaken(t, draft)
	self.answered = append(self.answered, draft.Subject)
}

// Holds the shop's server to one copy of a message of Sam's, over TLS and to the address he wrote to.
func (self *userHome9) requireTaken(t testing.TB, draft *sdk.SidecarDraft) {
	t.Helper()
	taken := []*sidecartest.MxTransaction{}
	for _, transaction := range self.World.dnssec.sender.Mx().Transactions() {
		if strings.Contains(string(transaction.Message), draft.Subject) {
			taken = append(taken, transaction)
		}
	}
	if len(taken) != 1 {
		t.Fatalf("the shop's server took Sam's answer %d times", len(taken))
	}
	if !taken[0].Secure || !slices.Equal(taken[0].Recipients, []string{"<" + draft.To.Get(0) + ">"}) || !strings.Contains(string(taken[0].Message), draft.Body) {
		t.Errorf("the shop's server took Sam's answer for %q, TLS %t", taken[0].Recipients, taken[0].Secure)
	}
}

// Has a paired device hear of the last change and show its inbox after it, as its open inbox does within a poll, so
// that what it keeps is the inbox as it stands.
func (self *userHome9) settles(t testing.TB, device *bwApp) {
	t.Helper()
	if result := sidecarMailResult(self.ctx, t, device.app.GetMail().Inbox().Wake); !result.Ok {
		t.Fatalf("the %s does not hear of its mail's changes: %+v", device.Name, result)
	}
	if answer := userMailInbox(t, func() (string, error) { return device.app.GetMail().Inbox().List(userHome9Inbox) }); !answer.Ok {
		t.Fatalf("the %s's inbox: %s %s", device.Name, answer.Code, answer.Message)
	}
}

// Takes a device off its network, as a closed lid does.
func (self *userHome9) sleep(t testing.TB, device *bwApp) {
	t.Helper()
	if _, err := self.links[device.Name].Down(); err != nil {
		t.Fatal(err)
	}
}

// Opens the lid again, and waits until the device receives where it did.
func (self *userHome9) wake(t testing.TB, device *bwApp) {
	t.Helper()
	if _, err := self.links[device.Name].Move("wifi"); err != nil {
		t.Fatal(err)
	}
	awaitUserSdkState(self.ctx, t, device.app, sidecar.SidecarStateOnline, "")
	if device.receives {
		device.awaitServing(self.ctx, t)
	}
}

// Requires that a device whose person waits for his inbox has the store back soon after the laptop that holds it woke.
func (self *userHome9) requireBackSoon(t testing.TB, device *bwApp) {
	t.Helper()
	woke := time.Now()
	self.await(self.ctx, t, "the "+device.Name+" to reach the store of the laptop that woke", func() error {
		// the person's screen asks for the inbox, which is what brings the tries closer together
		answer, err := device.app.GetMail().Inbox().List(userHome9Inbox)
		if state := device.app.Core().StorageStatus(); !state.HolderReachable {
			return fmt.Errorf("the holder is away: %+v, the inbox %.200s %v", state, answer, err)
		}
		return nil
	})
	took := time.Since(woke)
	t.Logf("the %s had the store back %s after the laptop woke", device.Name, took)
	if self.backTimeout <= took {
		t.Errorf("the %s, whose person waited for his inbox, had the store back only %s after the laptop woke, not within %s", device.Name, took, self.backTimeout)
	}
}

// Every subject the device's inbox shows, a subject twice for a message that stands twice.
func (self *userHome9) requireInbox(t testing.TB, device *bwApp) {
	t.Helper()
	want := slices.Sorted(slices.Values(self.subjects))
	self.await(self.ctx, t, "Sam's whole inbox on the "+device.Name, func() error {
		shown := []string{}
		for _, message := range slices.Concat(device.Messages(self.ctx, t, "inbox"), device.Messages(self.ctx, t, "spam")) {
			shown = append(shown, message.Subject)
		}
		slices.Sort(shown)
		if !slices.Equal(shown, want) {
			return fmt.Errorf("it shows %d messages %q, not the %d written %q", len(shown), shown, len(want), want)
		}
		return nil
	})
}

// Waits until the device says its mail is where mode has it, and that the receiver is there or away.
func (self *userHome9) awaitPlace(t testing.TB, device *bwApp, mode string, online bool, words string) *userHome9Place {
	t.Helper()
	var place *userHome9Place
	self.await(self.ctx, t, "the "+device.Name+" to say "+words, func() error {
		// a screen that shows the inbox asks for it, which is how the device meets a receiver that went away
		device.app.GetMail().Inbox().List(userHome9Inbox)
		place = self.place(t, device)
		if shown := self.placeWords(t, place); place.Mode != mode || place.ReceiverOnline != online || !strings.Contains(shown, words) {
			return fmt.Errorf("it says %q: %+v", shown, *place)
		}
		return nil
	})
	if words != "" {
		self.closing.Screens().Showed(device.Name, "Burner's top line", self.placeWords(t, place))
		self.closing.Screens().Says(device.Name, "Burner's top line", words)
	}
	return place
}

// Holds a call of the device's mail to the refusal code, which reads the same wherever the app asks.
func requireUserHome9Refused(t testing.TB, what string, code string, answered string, message string) {
	t.Helper()
	if answered != code {
		t.Errorf("%s answered %q %s, not %s", what, answered, message, code)
	}
}

// On a device whose mail is on a receiver it cannot reach, nothing of Sam's mail shows and nothing is made or sent.
func (self *userHome9) requireElsewhere(t testing.TB, device *bwApp) {
	t.Helper()
	book, inbox := device.app.GetMail().Book(), device.app.GetMail().Inbox()
	const code = "MAIL_ON_RECEIVER"
	list := userMailInbox(t, func() (string, error) { return inbox.List(userHome9Inbox) })
	requireUserHome9Refused(t, "the "+device.Name+"'s inbox", code, list.Code, list.Message)
	found := userMailInbox(t, func() (string, error) { return inbox.Search(`{"text":"lantern"}`) })
	requireUserHome9Refused(t, "the "+device.Name+"'s search", code, found.Code, found.Message)
	made := userMailBook(t, func() (string, error) { return book.CreateCategory(`{"site":"https://kettles.example"}`) })
	requireUserHome9Refused(t, "a category on the "+device.Name, code, made.Code, made.Message)
	const unsent = "an answer from nowhere"
	self.closing.settings.Privacy.UnshownKindReasons[unsent] = "a device that has none of Sam's mail refuses the message he typed there, and keeps nothing of it to show"
	sent := self.press(t, device, self.draft(unsent, self.World.dnssec.sender.Address("orders")))
	requireUserHome9Refused(t, "a message from the "+device.Name, code, sent.Code, sent.Message)
	// nor does it take the mail over: the network has one receiver, and the mail is on it
	enabled := sidecarMailResult(self.ctx, t, device.app.GetMail().EnableNetworkMail)
	requireUserHome9Refused(t, "listening for mail on the "+device.Name, code, enabled.Code, enabled.Message)
	if status, err := device.Mail(self.ctx, t).Status(self.ctx); err == nil && (status.Receiver.Listening || status.Receiver.Serving) {
		t.Errorf("the %s listens for mail beside the receiver: %+v", device.Name, status.Receiver)
	}
}

// Sam's phone reads, searches and answers what came while the laptop is on, and makes a category from its password
// manager's sheet, whose address takes a shop's mail at once.
func (self *userHome9) liveMail(t testing.TB, phone *bwApp) {
	t.Helper()
	first := self.shopWrites(t, "the shop's offer", self.Address)
	self.shopDelivers(t, first)
	note, noteId := self.rosa.writes(t, "Rosa's note")
	self.rosa.awaitOutcome(t, noteId, sidecar.SmtpOutcomeSent)

	read := self.reads(t, phone, first)
	if read.Trust != string(sidecar.MailTrustUntrusted) || read.TlsLabel == "" {
		t.Errorf("the shop's message reads as trust %q, label %q", read.Trust, read.TlsLabel)
	}
	// another network's mail is internet mail to Sam, whoever carries it
	read = self.reads(t, phone, note)
	if read.Trust != string(sidecar.MailTrustUntrusted) || read.TlsLabel == "member-signed" {
		t.Errorf("Rosa's message reads as trust %q, label %q", read.Trust, read.TlsLabel)
	}
	self.finds(t, phone, first, false)
	self.answers(t, phone, self.draft("Sam's answer", self.World.dnssec.sender.Address("orders")))

	create := func() (string, error) {
		return phone.app.GetMail().Book().CreateCategory(`{"site":"https://kettles.example"}`)
	}
	var made *userMailBookAnswer
	if phone.asks {
		made = approveUserMailBook(self.ctx, t, self.sam, phone.Name, phone.app, "kettles", create)
	} else {
		made = userMailBook(t, create)
	}
	if !made.Ok || made.Address == "" || made.EntryId == "" || made.NoVaultEntry {
		t.Fatalf("the phone's password sheet made no category: %+v", made)
	}
	// on a device of the store the sheet draws the login's password and keeps it with the address
	drawn := userMailBook(t, func() (string, error) {
		return phone.app.GetMail().Book().GeneratePassword(`{"policy":{"length":24,"classes":["lowercase","uppercase","digits"]}}`)
	})
	password := drawn.Password
	if self.settings.Variant == userVariantIsland {
		// one Sam types, since the paired phone draws none for a mailbox that is not its own store's
		requireUserHome9Refused(t, "a password drawn on the paired phone", "MAIL_UNAVAILABLE", drawn.Code, drawn.Message)
		password = strings.ReplaceAll(sidecar.NewId().String(), "-", "")
	} else if len(password) != 24 {
		t.Fatalf("the phone's password sheet drew no password: %s %s", drawn.Code, drawn.Message)
	}
	self.privacy.Capture.AddSecret("the category's password", []byte(password))
	saved := userMailBook(t, func() (string, error) {
		return phone.app.GetMail().Book().PutEntry(userMailJson(t, map[string]any{
			"entry_id": made.EntryId, "username": made.Address, "password": password,
		}))
	})
	entry := userMailBook(t, func() (string, error) { return phone.app.GetMail().Book().Entry(made.EntryId) })
	if self.settings.Variant == userVariantIsland {
		// a paired phone reaches Sam's devices and holds no key of theirs, so his logins stay on the laptop (D-ACL-29):
		// the category's stands there with the address, and the phone shows the category without it
		const notConsented = "MAIL_NOT_CONSENTED"
		requireUserHome9Refused(t, "a login saved on the paired phone", notConsented, saved.Code, saved.Message)
		requireUserHome9Refused(t, "a login read on the paired phone", notConsented, entry.Code, entry.Message)
		self.await(self.ctx, t, "the category on the paired phone", func() error {
			state, categories := userMailBook(t, phone.app.GetMail().Book().State), []*userMailCategory{}
			if err := json.Unmarshal(state.Categories, &categories); err != nil {
				return err
			}
			if !slices.ContainsFunc(categories, func(category *userMailCategory) bool { return category.Label == made.Label }) {
				return fmt.Errorf("it shows %d categories and not that one: %+v", len(categories), state.Unavailable)
			}
			return nil
		})
		awaitUserMailCategory(self.ctx, t, self.Receiver.app, made.Label, 1)
	} else {
		if !saved.Ok {
			t.Fatalf("the phone's password sheet did not save its login: %+v", saved)
		}
		if !entry.Ok || entry.Entry == nil || entry.Entry.Address != made.Address || entry.Entry.Password != password {
			t.Fatalf("the phone's password sheet has no login for its category: ok %t, %s %s", entry.Ok, entry.Code, entry.Message)
		}
		awaitUserMailCategory(self.ctx, t, phone.app, made.Label, 1)
	}
	self.route(t, made.Address)
	receipt := self.shopWrites(t, "the kettle's receipt", made.Address)
	self.shopDelivers(t, receipt)
	self.readsIn(t, phone, userMailJson(t, map[string]any{"folder": "inbox", "burner_labels": []string{made.Label}, "limit": 50}), receipt)
}

// What the case leaves on Sam's devices, read again at the close: each message once on each, and each answer of his
// once at the shop.
func (self *userHome9) closes(t testing.TB, devices ...*bwApp) {
	t.Helper()
	effects := self.closing.Effects()
	const received, answered = "message in Sam's mail", "message at the shop"
	for _, device := range devices {
		for _, subject := range self.subjects {
			effects.Did(received, device.Name+" "+subject)
		}
	}
	effects.Read(received, func(ctx context.Context) ([]string, error) {
		shown := []string{}
		for _, device := range devices {
			for _, message := range slices.Concat(device.Messages(ctx, t, "inbox"), device.Messages(ctx, t, "spam")) {
				shown = append(shown, device.Name+" "+message.Subject)
			}
		}
		return shown, nil
	})
	if len(self.answered) == 0 {
		// a case in which Sam answers nobody: nothing of his reached the shop
		if taken := self.World.dnssec.sender.Mx().Transactions(); len(taken) != 0 {
			t.Errorf("the shop took %d messages Sam did not send", len(taken))
		}
		return
	}
	for _, subject := range self.answered {
		effects.Did(answered, subject)
	}
	effects.Read(answered, func(ctx context.Context) ([]string, error) {
		taken := []string{}
		for _, transaction := range self.World.dnssec.sender.Mx().Transactions() {
			at := slices.IndexFunc(self.answered, func(subject string) bool { return strings.Contains(string(transaction.Message), subject) })
			if at < 0 {
				taken = append(taken, "a message Sam did not send")
				continue
			}
			taken = append(taken, self.answered[at])
		}
		return taken, nil
	})
}

// Rosa's network as the close holds it: one device, whose mail to Sam is all it did.
func (self *userHome9Friend) network9() *caseNetwork {
	laptop := self.network.Owner()
	return &caseNetwork{
		network: self.network.T3Network, client: laptop.Follower().Client(),
		deviceNames: map[sidecar.Id]string{laptop.Sidecar().Identity().SidecarId: "Rosa's laptop"},
		statements: []string{
			"repo_create(mailcfg) by Rosa's laptop", "repo_create(mailbox) by Rosa's laptop",
		},
		// her notes, and her own copies of them
		draws: map[string]int64{sidecar.QuotaMeterSmtp: 1, sidecar.QuotaMeterEvs: 1},
	}
}

// The statements of the device that turned the mail on.
func (self *userHome9) mailOn(receiver *bwApp) []string {
	statements := []string{}
	for _, kind := range []string{"key_register", "repo_create(mailcfg)", "repo_create(mailbox)"} {
		statements = append(statements, kind+" by "+receiver.Name)
	}
	return statements
}

// The log of a store that receives, and that the other devices joined in turn.
func (self *userHome9) storeLog(holder *bwApp, joined ...*bwApp) []string {
	statements := append([]string{"indexer_set by " + holder.Name}, self.mailOn(holder)...)
	for _, device := range joined {
		statements = append(statements, "sidecar_admit by "+holder.Name, "key_register by "+device.Name)
	}
	return statements
}

// What Sam's mail drew at the mail edges, at least: every letter the shop's server delivered to him and every message of
// his the shop took.
func (self *userHome9) drew() map[string]int64 {
	draws := map[string]int64{}
	for _, letter := range self.letters {
		if letter.id != 0 && self.mta.Mail(letter.id).State == sidecartest.RetryingMtaDelivered {
			draws[sidecar.QuotaMeterMx] += int64(len(letter.Body))
		}
	}
	for _, transaction := range self.World.dnssec.sender.Mx().Transactions() {
		draws[sidecar.QuotaMeterSmtp] += int64(len(transaction.Message))
	}
	return draws
}

// Closes the case over the log of the first device, which holds the mail: the devices admitted to it and what they
// signed there, and Rosa's network beside it where she wrote.
func (self *userHome9) finish(t testing.TB, admitted []*bwApp, statements []string) {
	t.Helper()
	self.privacy.Check(self.ctx, t)
	names := map[sidecar.Id]string{}
	for _, device := range admitted {
		names[device.sidecarId] = device.Name
	}
	networks := []*caseNetwork{{
		network: self.Network, client: admitted[0].app.Core().ConfigFollower().Client(), community: true, reached: true,
		deviceNames: names, statements: statements, draws: self.drew(),
	}}
	if self.rosa != nil {
		networks = append(networks, self.rosa.network9())
	}
	self.closing.expect(networks...)
	self.closing.finish(self.ctx, t)
	self.run.Complete()
}

// The laptop's island holds Sam's mail and his phone has an island of its own.
func runUserHome9Island(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "HOME-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserHome9Settings(userVariantIsland)
		settings.Senders = true
		home := newUserHome9(t, run, closing, settings)
		ctx := home.ctx
		laptop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true)
		// a mailbox is searched through its index, whose files are of the store's second format: Sam turned it on in the
		// laptop's storage settings
		home.awaitIsland(t, laptop)
		turnOnUserIslandFormat2(ctx, t, laptop.app, false, false)
		awaitUserFormat2(ctx, t, laptop.Name, laptop.app.Core())
		home.receiveOn(t, laptop)
		home.ageMail(t)
		home.openRosa(t)

		// before he pairs them the phone says where the mail is, and what he can do about it
		phone := home.open(t, userHome9Phone, sdk.SidecarHostClassIos, false)
		home.standIsland(t, phone)
		place := home.awaitPlace(t, phone, sdk.SidecarMailPlaceElsewhere, true, "Mail is on "+userHome9Laptop)
		if !slices.Equal(place.Offers, []string{"pair", "store_indexer"}) {
			t.Errorf("the phone offers %q", place.Offers)
		}
		home.requireElsewhere(t, phone)

		home.pair(t, phone, laptop)
		home.awaitPlace(t, phone, sdk.SidecarMailPlacePaired, true, "Live from "+userHome9Laptop)
		home.liveMail(t, phone)

		// one he has seen in the list and not opened
		unopened := home.shopWrites(t, "the unopened letter", home.Address)
		home.shopDelivers(t, unopened)
		unopenedId := home.row(t, phone, userHome9Inbox, unopened.Subject).Id
		home.settles(t, phone)
		kept := home.letters[0]

		// the laptop sleeps
		home.expectSleep(t, laptop, phone)
		home.sleep(t, laptop)
		if place := home.awaitPlace(t, phone, sdk.SidecarMailPlacePaired, false, userHome9Laptop+" is offline"); place.OfflineSinceMillis == 0 {
			t.Error("the phone does not say since when the laptop is away")
		}
		late := home.shopWrites(t, "the late letter", home.Address)
		lateNote, lateNoteId := home.rosa.writes(t, "Rosa's late note")
		home.shopKeeps(t, late)
		home.reads(t, phone, kept)
		home.finds(t, phone, kept, true)
		if answer := userMailInbox(t, func() (string, error) { return phone.app.GetMail().Inbox().Read(unopenedId) }); answer.Ok || answer.Code != "EVS_HOLDER_OFFLINE" {
			t.Errorf("a message the phone never opened, with the laptop asleep: %t %s %s", answer.Ok, answer.Code, answer.Message)
		}
		draft := home.draft("Sam's draft", home.World.dnssec.sender.Address("orders"))
		if result := home.press(t, phone, draft); result.Ok || result.Code != "EVS_HOLDER_OFFLINE" {
			t.Errorf("Sam's draft with the laptop asleep: %+v", result)
		}
		restartBwEdge(t, run, home.World)
		home.shopKeeps(t, late)
		home.rosa.requireWaits(t, lateNoteId)

		// it wakes: the senders' own tries deliver, and Sam sends his draft
		home.wake(t, laptop)
		home.awaitPlace(t, phone, sdk.SidecarMailPlacePaired, true, "Live from "+userHome9Laptop)
		home.shopDelivers(t, late)
		home.rosa.awaitOutcome(t, lateNoteId, sidecar.SmtpOutcomeSent)
		home.reads(t, phone, late)
		home.reads(t, phone, lateNote)
		home.reads(t, phone, unopened)
		home.answers(t, phone, draft)
		home.requireInbox(t, phone)

		// the laptop becomes the network's store, which receives where the mail already is, and the phone joins it
		laptop.becomeStore(ctx, t)
		laptop.awaitServing(ctx, t)
		laptop.admit(ctx, t, phone)
		home.awaitPlace(t, phone, sdk.SidecarMailPlaceStore, false, "")
		home.route(t, home.Address)
		stored := home.shopWrites(t, "the letter to the store", home.Address)
		home.shopDelivers(t, stored)
		home.reads(t, phone, stored)
		home.requireInbox(t, phone)
		home.requireInbox(t, laptop)

		home.closes(t, laptop, phone)
		// the phone answered the shop while it was paired, and has signed nothing since the store took it in
		home.finish(t, []*bwApp{laptop, phone}, append(home.mailOn(laptop),
			"sidecar_admit by "+laptop.Name, "indexer_set by "+laptop.Name, "sidecar_admit by "+laptop.Name))
	})
}

// The laptop holds the network's store, and so receives its mail, and his other devices are joined to it.
func runUserHome9Store(t *testing.T, run *userVariantRun) {
	t.Helper()
	closing := newCaseClose(t, "HOME-9", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := defaultUserHome9Settings(userVariantStore)
		settings.Senders = true
		home := newUserHome9(t, run, closing, settings)
		laptop := home.open(t, userHome9Laptop, sdk.SidecarHostClassDesktop, true)
		home.receiveOn(t, laptop)
		home.ageMail(t)
		home.openRosa(t)
		phone, desktop := home.open(t, userHome9Phone, sdk.SidecarHostClassIos, false), home.open(t, userHome9Desktop, sdk.SidecarHostClassDesktop, false)
		for _, device := range []*bwApp{phone, desktop} {
			home.join(t, device)
		}
		home.awaitPlace(t, phone, sdk.SidecarMailPlaceStore, false, "")
		home.liveMail(t, phone)
		kept := home.letters[0]
		// his mail is open on the desktop too
		home.requireInbox(t, desktop)

		// the laptop sleeps, and with it the store, as a note to himself from the desktop has its sent copy there and not
		// yet its delivery: a deposit in his mailbox, which waits for the holder
		note := home.letter("a note from the desktop", home.Address)
		home.keep(note)
		home.expectSleep(t, laptop, phone, desktop)
		noted := home.pressAsleep(t, desktop, home.draftOf(note), laptop)
		if !noted.Ok {
			t.Fatalf("the desktop's note as the store fell asleep: %+v", noted)
		}
		if waiting, err := desktop.app.Core().EvsClient().QueueWaiting(false); err != nil || len(waiting) != 1 {
			t.Errorf("the desktop's note is not the one change waiting for the store: %d, %v", len(waiting), err)
		}
		late := home.shopWrites(t, "the late letter", home.Address)
		lateNote, lateNoteId := home.rosa.writes(t, "Rosa's late note")
		home.shopKeeps(t, late)
		home.reads(t, phone, kept)
		home.finds(t, phone, kept, false)
		draft := home.draft("Sam's draft", home.World.dnssec.sender.Address("returns"))
		if result := home.press(t, phone, draft); result.Ok {
			t.Errorf("Sam's draft to somebody new went with the laptop asleep: %+v", result)
		}
		restartBwEdge(t, run, home.World)
		home.shopKeeps(t, late)
		home.rosa.requireWaits(t, lateNoteId)

		home.wake(t, laptop)
		home.requireBackSoon(t, phone)
		home.shopDelivers(t, late)
		home.rosa.awaitOutcome(t, lateNoteId, sidecar.SmtpOutcomeSent)
		for _, letter := range []*userHome9Letter{late, lateNote, note} {
			home.reads(t, phone, letter)
		}
		home.answers(t, phone, draft)
		for _, device := range []*bwApp{phone, laptop, desktop} {
			home.requireInbox(t, device)
		}

		home.closes(t, laptop, phone, desktop)
		home.finish(t, []*bwApp{laptop, phone, desktop}, home.storeLog(laptop, phone, desktop))
	})
}
