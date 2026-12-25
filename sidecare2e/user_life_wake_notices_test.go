//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// LIFE-7's other kinds of notice (QD-1684, QD-1757): Sam's iPhone and Android phone sleep while mail arrives, Ben asks
// for one of Sam's repos, somebody enters Sam's recovery code and support answers. user_life_wake_test.go has the store
// change, the approval and the background window, user_life_wake_retire_test.go the removed and the logged-out phone.

package sidecare2e

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/evsservice"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/pushservice"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	life7MailSubject   = "The kiln is free on Thursday"
	life7MailBody      = "Bring the two glazed bowls before noon."
	life7RequestReason = "I need the firing log for Thursday."
	life7HelpText      = "The panel stops at the last step of the setup."
	life7HelpReply     = "A person at support has your report and is looking."
)

// One of Sam's phones: the device with its own link, and its registration with its maker's push service.
type life7Phone struct {
	*userLifeWakePhone
	device *casePhone
	name   string
	// how many messages its vendor had taken when it last fell asleep
	before int
}

// The phone as platform's push service reaches it, under a token of its own.
func openLife7Phone(ctx context.Context, t testing.TB, world *World, device *casePhone, name string, platform string) *life7Phone {
	t.Helper()
	host := world.T3().Host()
	identity := device.app.Core().Identity()
	phone := &life7Phone{
		device: device, name: name,
		userLifeWakePhone: &userLifeWakePhone{
			userRecordApprovalWake: &userRecordApprovalWake{
				redis: host.Redis, clientId: connect.Id(identity.ClientId), settled: make(chan *pushservice.WakeSettled, 256),
				vendor: newCaseWakeVendor(world, platform),
			},
			phone: device.userSdkPhone, platform: platform, sidecarId: identity.SidecarId,
		},
	}
	phone.setToken(ctx, t, "fixture-life7-"+platform+"-"+sidecar.NewId().String())
	return phone
}

// The person puts the phone away: its app closes. What wakes it from here on is counted from here.
func (self *life7Phone) rest(ctx context.Context, t testing.TB) {
	t.Helper()
	self.sleep(ctx, t)
	self.countFromHere(ctx, t)
}

// The person swipes the app away. Its process ends with nothing said to any service: the phone's network is cut before
// the app goes.
func (self *life7Phone) forceQuit(ctx context.Context, t testing.TB) {
	t.Helper()
	at := self.device.link.Link()
	if _, err := self.device.link.Down(); err != nil {
		t.Fatal(err)
	}
	self.sleep(ctx, t)
	if _, err := self.device.link.Move(at); err != nil {
		t.Fatal(err)
	}
	self.countFromHere(ctx, t)
}

// Waits for the phone's own rate windows to pass, then marks what it has been sent so far.
func (self *life7Phone) countFromHere(ctx context.Context, t testing.TB) {
	t.Helper()
	awaitPassiveVaultT3(t, ctx, self.name+"'s wake windows to pass", func(ctx context.Context) (bool, error) {
		row, err := self.redis.HashGetAll(ctx, pushservice.WakeRateKey(self.clientId))
		if err != nil {
			return false, err
		}
		for field := range row {
			if field == "w" || strings.HasPrefix(field, "fcm:") {
				return false, nil
			}
		}
		return true, nil
	})
	tail, found, err := pushservice.ReadHintTail(ctx, self.redis, self.clientId)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		self.cursor = tail.Id
	}
	self.before = len(self.vendor.Submissions())
}

// Opens the phone's app again, as its wake or its person does.
func (self *life7Phone) reopen(ctx context.Context, t testing.TB) {
	t.Helper()
	self.openWithApp(ctx, t, self.device.open)
	if _, err := self.phone.app.Core().ConfigFollower().WaitStanding(ctx); err != nil {
		t.Fatalf("%s did not stand in its network again: %v", self.name, err)
	}
}

// Waits for the message that the notice named by match sends the sleeping phone: one, of class, with a version and
// nothing else in it.
func (self *life7Phone) awaitWake(ctx context.Context, t testing.TB, what string, class string, match func(hint *protocol.PushHint) bool) {
	t.Helper()
	hintId, version := "", uint64(0)
	awaitPassiveVaultT3(t, ctx, self.name+"'s notice of "+what, func(ctx context.Context) (bool, error) {
		entries, err := self.redis.StreamRange(ctx, pushservice.HintStreamKey(self.clientId), self.cursor, 256)
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			hint, err := pushservice.ParseHintEntry(entry)
			if err != nil {
				return false, err
			}
			topicClass, wakes := pushservice.WakeTopicClass(hint.GetTopic())
			if wakes && topicClass == class && match(hint) {
				hintId, version = entry.Id, hint.GetVersion()
				return true, nil
			}
		}
		return false, nil
	})
	queued := userLifeRetirementQueueRow(ctx, t, self.userLifeWakePhone, hintId, class, version)
	settled := queued.awaitSettlement(ctx, t, self.userLifeWakePhone, self.name)
	if settled.Acked && settled.Result == pushservice.WakeSettledCoalesced && settled.Platform == self.platform {
		// one wake a client a window (DESIGN 19.4): another notice of this phone's came within this one's window and was
		// sent after this one was written, so its message is the one that wakes the phone for both. One sent before this
		// notice stands for nothing: the phone may have read its news by then
		wakes := self.vendor.Submissions()[self.before:]
		index := slices.IndexFunc(wakes, func(wake *sidecartest.FakeWakeSubmission) bool { return queued.hintMs <= wake.At.UnixMilli() })
		if index < 0 {
			t.Fatalf("%s's wake for %s joined another's, and none of the %d messages since it slept was sent after the notice", self.name, what, len(wakes))
		}
		joined := wakes[index]
		t.Logf("%s was woken for %s by the message of class %s at %d, sent in the same window", self.name, what, joined.Payload.TopicClass, joined.Payload.Version)
		return
	}
	if settled.Acked && settled.Result == pushservice.WakeSettledCapped && settled.Platform == sdk.SidecarPushPlatformFcm && self.platform == settled.Platform {
		// FCM takes one message a window for a device and topic (DESIGN 19.4): another notice of this class had its
		// message less than a window before this one was written, and that message is the one that woke the phone
		since := queued.hintMs - life7FcmWindow.Milliseconds()
		if !slices.ContainsFunc(self.vendor.Submissions()[self.before:], func(wake *sidecartest.FakeWakeSubmission) bool {
			return wake.Payload.TopicClass == class && since <= wake.At.UnixMilli()
		}) {
			t.Fatalf("%s's wake for %s was capped, and no message of class %s was sent in the window before the notice", self.name, what, class)
		}
		t.Logf("%s was woken for %s by the message of class %s that filled the window's cap", self.name, what, class)
		return
	}
	if !settled.Acked || settled.Result != pushservice.WakeSettledSent || settled.Platform != self.platform {
		t.Fatalf("%s's wake for %s settled as %+v", self.name, what, settled)
	}
	count := 0
	for _, wake := range self.vendor.Submissions()[self.before:] {
		if wake.Payload.TopicClass == class && wake.Payload.Version == version {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%s was sent %d messages for %s, want one", self.name, count, what)
	}
	t.Logf("%s was woken for %s by one message of class %s", self.name, what, class)
}

// What a vendor's message of class at version is, to the byte.
func life7WakeBody(platform string, token string, class string, version uint64) string {
	if platform == sdk.SidecarPushPlatformApns {
		return fmt.Sprintf(`{"aps":{"content-available":1},"t":%q,"v":%d}`, class, version)
	}
	return fmt.Sprintf(`{"message":{"token":%q,"data":{"t":%q,"v":"%d"},"android":{"priority":"high"}}}`, token, class, version)
}

// Every message the phone's vendor ever took: a class and a version alone, to its own token, and never the same one
// twice.
func (self *life7Phone) checkMessages(t testing.TB, classes ...string) {
	t.Helper()
	sent, seen := map[string]bool{}, map[string]bool{}
	for _, wake := range self.vendor.Submissions() {
		if string(wake.Body) != life7WakeBody(self.platform, self.token, wake.Payload.TopicClass, wake.Payload.Version) || wake.Token != self.token {
			t.Errorf("%s's vendor was sent %q", self.name, wake.Body)
		}
		key := fmt.Sprintf("%s %d", wake.Payload.TopicClass, wake.Payload.Version)
		if sent[key] {
			t.Errorf("%s was woken twice for %s", self.name, key)
		}
		sent[key], seen[wake.Payload.TopicClass] = true, true
	}
	for _, class := range classes {
		if !seen[class] {
			t.Errorf("%s was never woken for a notice of class %s", self.name, class)
		}
	}
}

// Whether the phone's client holds a lease on the repo that wakes it for any of its changes.
func (self *life7Phone) leases(ctx context.Context, repoId sidecar.Id) (bool, error) {
	leases, err := evsservice.ReadLeases(ctx, self.redis, repoId)
	return slices.ContainsFunc(leases, func(lease *evsservice.EvsLease) bool {
		return connect.Id(lease.ClientId) == self.clientId && time.Now().Before(lease.ExpiresAt)
	}), err
}

// What the app's push handler has to notify from after a wake of class evs: the inbox's counts and its newest message.
func (self *life7Phone) mailAtWake(ctx context.Context, t testing.TB) *sidecar.MailInboxUnread {
	t.Helper()
	unread := &sidecar.MailInboxUnread{}
	answered := make(chan string, 1)
	s12SdkResult(ctx, t, "read the mail at "+self.name+"'s wake", func(callback sdk.SidecarResultCallback) {
		self.phone.app.GetMail().Inbox().Wake(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
			value := ""
			if result != nil {
				value = result.Value
			}
			answered <- value
			callback.Result(result, err)
		}))
	})
	if err := json.Unmarshal([]byte(<-answered), unread); err != nil {
		t.Fatalf("%s's inbox answered its wake with no state: %v", self.name, err)
	}
	return unread
}

// The woken phone fetches the message, shows it once, and finds no second one when the same wake comes again.
func (self *life7Phone) showMail(ctx context.Context, t testing.TB, closing *caseClose, address string) {
	t.Helper()
	awaitUserMailShopSdkMail(t, ctx, self.phone.app.Core())
	message := awaitUserDecMessage(ctx, t, self.phone.app, "inbox", life7MailSubject)
	for range 2 {
		unread := self.mailAtWake(ctx, t)
		if unread.NewestId != message.Id || len(unread.Addresses) != 1 || unread.Addresses[0].Address != address || unread.Addresses[0].Unread != 1 {
			state, _ := json.Marshal(unread)
			t.Fatalf("%s's wake reads %s, want one new message at %s", self.name, state, address)
		}
	}
	closing.Screens().Reads(self.name, "mail", func(context.Context) (string, error) {
		return self.phone.app.GetMail().Inbox().Read(message.Id)
	})
	closing.Screens().Says(self.name, "mail", life7MailBody)
}

// The cards of kind on the phone that say all of reads.
func (self *life7Phone) cards(t testing.TB, kind string, reads ...string) int {
	t.Helper()
	pending := self.phone.app.GetApprovals().GetPending()
	if pending == nil {
		t.Fatalf("%s's approvals did not read", self.name)
	}
	count := 0
	for index := range pending.Len() {
		if item := pending.Get(index); item.Kind == kind {
			text, err := casePersonCardText(item)
			if err != nil {
				t.Fatal(err)
			}
			if casePersonReads(text, reads) {
				count++
			}
		}
	}
	return count
}

// Binds the phone's directory and its request component, as TEAM-6's admin phone has them, until the app closes.
func (self *life7Phone) bindDirectory(ctx context.Context, t testing.TB, world *World, repoId sidecar.Id, subject sidecar.Id) *sidecar.DirectoryClient {
	t.Helper()
	core, api := self.phone.app.Core(), world.T3().Api()
	record, directory, config := bindUserTeam6Phone(ctx, t, self.phone.app)
	bearer := "Bearer " + api.ClientToken(core.Identity().ClientId)
	if core.BindDirectoryRequests(&sidecar.DirectoryRequestsBinding{
		Limits: userTeam6Limits(api, bearer), Land: record.Flush,
		Statements: &userTeam6Authority{api: api, bearer: bearer, core: core, config: config, repoId: repoId, subject: subject},
	}) == nil {
		t.Fatalf("%s's request component did not bind", self.name)
	}
	return directory
}

// The window in which FCM takes one message for a device and topic, a minute in production.
const life7FcmWindow = 500 * time.Millisecond

// The vendors of phones behind production's sender. Only its waits are short, and the hourly cap is out of the way:
// TestE2eUserLife7HostedRetiredPhones and TestE2eUserLife7TwoNetworks reach the caps.
func startLife7Sender(ctx context.Context, t testing.TB, world *World, configure func(settings *pushservice.WakeSenderSettings), phones ...*life7Phone) *pushservice.WakeSender {
	t.Helper()
	host := world.T3().Host()
	settings := pushservice.DefaultWakeSenderSettings()
	settings.ReadBlock = 250 * time.Millisecond
	settings.ClientWindow = 100 * time.Millisecond
	settings.FcmWindow = life7FcmWindow
	settings.ApnsWindowMaxCount = 64
	settings.MaxAge = 3 * time.Minute
	if configure != nil {
		configure(settings)
	}
	vendors := []pushservice.WakeVendor{}
	for _, phone := range phones {
		if !slices.ContainsFunc(vendors, func(vendor pushservice.WakeVendor) bool { return vendor.Platform() == phone.platform }) {
			vendors = append(vendors, phone.vendor)
		}
	}
	sender, err := pushservice.NewWakeSender(ctx, &pushservice.WakeSenderArgs{
		Redis: host.Redis, Vendors: vendors, Consumer: "life7-notices", Settings: settings, Clock: host.ClockOrReal(),
		Enabled: func() bool { return server.CurrentSidecarConfig().Wake() },
		Settled: func(settled *pushservice.WakeSettled) {
			for _, phone := range phones {
				if settled.ClientId == phone.clientId {
					select {
					case phone.settled <- settled:
					default:
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sender
}

// The person's help on the phone: support's desk on one side, the app's own Support on the other.
type life7Help struct {
	policy   *sidecar.ComputePolicyStore
	registry *sidecar.ComputeDisclosureRegistry
	support  *worldSupport
}

// Gives the phone's app its support client, which speaks to the desk, and hears what it notifies its person of.
func (self *life7Help) open(ctx context.Context, t testing.TB, phone *life7Phone) (*sidecar.ComputeDisclosureAcks, chan string) {
	t.Helper()
	core := phone.phone.app.Core()
	acks, check := userHelpCoreDisclosure(t, core, core.EvsClient(), core.ConfigFollower(), self.registry)
	// an app listens before its client's first read is answered
	desk, listening := *self.support.HttpClient(), make(chan struct{})
	desk.Transport = &life7DeskTransport{transport: desk.Transport, listening: listening}
	client, _ := openUserHelpClient(t, ctx, core, self.policy, check, &desk, phone.name)
	if err := sidecar.InstallSupportClientForTest(core, client); err != nil {
		t.Fatalf("put %s's support client at the desk's address: %v", phone.name, err)
	}
	notified := make(chan string, 16)
	subscription, err := phone.phone.app.Support().AddNotificationListener(life7NotificationListener(func(notification string) { notified <- notification }))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(subscription.Close)
	close(listening)
	return acks, notified
}

// The way to the desk, shut until the app listens for its notifications.
type life7DeskTransport struct {
	transport http.RoundTripper
	listening chan struct{}
}

// Waits until the desk listens, then sends the request.
func (self *life7DeskTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	select {
	case <-self.listening:
	case <-request.Context().Done():
		return nil, request.Context().Err()
	}
	transport := self.transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	return transport.RoundTrip(request)
}

// Lets a func hear the app's notifications.
type life7NotificationListener func(notification string)

// Hands the notification to the function.
func (self life7NotificationListener) OnNotification(notificationJson string) { self(notificationJson) }

// The person accepts support's notice on the phone and sends their report from there. Answers the entry it opened.
func (self *life7Help) write(ctx context.Context, t testing.TB, phone *life7Phone) string {
	t.Helper()
	acks, _ := self.open(ctx, t, phone)
	userRecoveryWait(ctx, t, "support's notice accepted on "+phone.name, func() (bool, error) {
		err := acks.Ack(ctx, &sidecar.ComputeDisclosureAckArgs{Id: sidecar.SupportDisclosureId, Version: 1, Origin: sidecar.SidecarActConfirmed})
		return err == nil, err
	})
	message := phone.phone.app.Support().NewMessage()
	message.SetText(life7HelpText)
	message.SetKind("bug")
	answers := make(chan error, 1)
	message.Send(life7SendCallback(func(answer string, err error) {
		if err == nil && !strings.Contains(answer, sidecar.SupportOutcomeQueued) {
			err = fmt.Errorf("the app answered %s", answer)
		}
		answers <- err
	}))
	select {
	case err := <-answers:
		if err != nil {
			t.Fatalf("send Sam's report from %s: %v", phone.name, err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	entry := ""
	awaitUserHelp(t, ctx, "Sam's report on support's desk", func() bool {
		messages := self.support.Messages()
		if len(messages) == 1 {
			entry = messages[0].Entry
		}
		return entry != ""
	})
	return entry
}

// Lets a func take the one answer of a send.
type life7SendCallback func(answer string, err error)

// Hands the answer to the function.
func (self life7SendCallback) Result(answerJson string, err error) { self(answerJson, err) }

// The app's answer to a wake of class support: how many notifications it raised.
func (self *life7Help) wake(ctx context.Context, t testing.TB, phone *life7Phone) string {
	t.Helper()
	raised := make(chan string, 1)
	s12SdkResult(ctx, t, "read support at "+phone.name+"'s wake", func(callback sdk.SidecarResultCallback) {
		phone.phone.app.Support().Wake(s12SdkCallback(func(result *sdk.SidecarResult, err error) {
			value := ""
			if result != nil {
				value = result.Value
			}
			raised <- value
			callback.Result(result, err)
		}))
	})
	return <-raised
}

// LIFE-7's mail, directory request, recovery and support reply. With chaos the first request the iPhone makes when one of
// them opens its app fails.
func TestE2eUserLife7EachNotice(t *testing.T) {
	run := newUserVariantRun(t, "LIFE-7", "default")
	closing := newCaseClose(t, "LIFE-7", nil)
	closing.leaveOut("the case counts each notice where it can repeat: at the phone's vendor, on its stream and on its screen", sidecartest.CaseCheckOnce)
	closing.leaveOut("the case charges nothing: a wake, a card and a word to support cost their network no byte of its own", sidecartest.CaseCheckMoney)
	closing.leaveOut("the case reads the request it answered, the proposal it refused and the report it sent by their own ids", sidecartest.CaseCheckRecord)
	requireUserSdkFixture(t)
	e2eTestEnv().Run(t, func(t testing.TB) {
		world, space := newUserSdkWorld(t, func(settings *WorldSettings) {
			settings.Blocks = userMailWorldBlocks()
			settings.Dnssec.Sender = defaultWorldInternetSenderSettings()
			settings.SidecarYamlLines = append(settings.SidecarYamlLines, "  wake: {enabled: true}")
			closing.join(settings)
		})
		// after the phones, which close first
		userVariantCleanup(t, world.Close)
		userVariantCleanup(t, space.Close)
		ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		mailSettings := DefaultWorldMailSettings()

		// Sam's studio: Sam's laptop, which takes the mail in, Sam's two phones, and Ben, who works there.
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "sam-studio", 1, []string{"mail"}
		teamSettings.Grants = defaultWorldSmokeMailSettings().AclGrants
		teamSettings.SidecarLimits["config_bases_per_min"] = 6000
		teamSettings.SidecarLimits[sidecar.DirectoryLimitRequestsPending] = 20
		teamSettings.SidecarLimits[sidecar.DirectoryLimitRequestsPerDay] = 50
		teamSettings.SidecarLimits[sidecar.DirectoryLimitRequestsPerRun] = 5
		teamSettings.SidecarLimits[sidecar.DirectoryLimitTargetPending] = 100
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatalf("open Sam's studio: %v", err)
		}
		if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
			t.Fatal(err)
		}
		laptop := team.Owner.Devices()[0]
		if _, err := world.InstallDeviceGate(ctx, laptop, sidecar.SidecarActionAliasCreate); err != nil {
			t.Fatal(err)
		}
		laptopMail, err := world.StartMail(ctx, laptop, true, mailSettings)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.EnableMail(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		alias, err := laptopMail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "sam"})
		if err != nil || alias == nil || !alias.Known {
			t.Fatalf("make Sam's address: %v", err)
		}
		if _, err := world.AwaitMailReceiver(ctx, laptop, laptopMail, mailSettings); err != nil {
			t.Fatal(err)
		}
		mailboxId, ok := worldMemberMailboxId(laptop)
		if !ok {
			t.Fatal("Sam's laptop has no mailbox")
		}
		benMember, ben := joinUserTeam6Member(ctx, t, world, team, "ben")
		// Sam's own vault, where a yes to support's notice is kept
		if _, err := createWorldMemberVault(ctx, team.WorldNetwork); err != nil {
			t.Fatalf("make Sam's vault: %v", err)
		}

		openPhone := func(name string, platform string) *life7Phone {
			t.Helper()
			device := openCasePhone(ctx, t, world, closing, team.T3Network, name, nil, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
			userVariantCleanup(t, func() { device.close(t) })
			userFindAdmitPhone(ctx, t, laptop, device.app)
			awaitUserMailShopSdkMail(t, ctx, device.app.Core())
			return openLife7Phone(ctx, t, world, device, name, platform)
		}
		iphone, android := openPhone("iphone", sdk.SidecarPushPlatformApns), openPhone("android", sdk.SidecarPushPlatformFcm)
		phones := []*life7Phone{iphone, android}

		// what the notices are of: a repo Ben cannot read, Sam's recovery code, and Sam's report to support
		repo, err := team.CreateRepo(ctx, laptop, protocol.RepoKind_REPO_KIND_GENERAL)
		if err != nil {
			t.Fatal(err)
		}
		repoId := repo.RepoId()
		// a request for a repo is answered by the repo's admins alone: Sam makes the two phones its admins beside the laptop
		for _, phone := range phones {
			if _, err := team.FileStatement(ctx, laptop, bridge.SignedType_SIGNED_REPO_ADMIN, &protocol.RepoAdmin{
				RepoId: repoId.Bytes(), SidecarId: phone.sidecarId.Bytes(), Change: protocol.RepoAdminChange_REPO_ADMIN_CHANGE_ADD,
			}); err != nil {
				t.Fatalf("make the %s an admin of the repo: %v", phone.name, err)
			}
		}
		laptopRecord, laptopDirectory := userDayTeamRecord(ctx, t, laptop)
		if _, err := laptopDirectory.AnnounceRepo(ctx, &sidecar.DirectoryRepoAnnounceArgs{
			RepoId: repoId, DisplayName: "Firing log", Private: true, Confirmed: true,
		}); err != nil {
			t.Fatalf("list the repo Ben may ask for: %v", err)
		}
		if err := laptopRecord.Flush(ctx); err != nil {
			t.Fatal(err)
		}
		rotation := rotateUserRecoveryCode(ctx, t, laptop.Sidecar(), team.Owner.MemberId, false)
		defer clear(rotation.Words)
		closing.plantRecoveryCode(rotation.Words)
		host := world.T3().Host()
		wake, err := pushservice.NewWakeEnqueuer(host.Redis, nil, host.ClockOrReal(), func() bool { return server.CurrentSidecarConfig().Wake() }, nil)
		if err != nil {
			t.Fatal(err)
		}
		help := &life7Help{support: openWorldSupportWithWakes(ctx, t, world, userHelpHost, wake)}
		help.policy, help.registry = userHelpPolicy(t)
		for _, phone := range phones {
			help.support.admit(phone.phone.app.Core().Identity(), team.Owner.MemberId, "fixture-"+phone.name)
		}
		for _, phone := range phones {
			if _, err := phone.phone.app.Core().ConfigFollower().Client().WaitFor(ctx, laptop.Follower().Client().Pin().GetVersion()); err != nil {
				t.Fatal(err)
			}
		}
		entry := help.write(ctx, t, iphone)

		sender := startLife7Sender(ctx, t, world, nil, phones...)
		defer sender.Close()
		sam := newCasePerson(closing, "sam", nil)
		const noticeCount = 4
		fails := func(notice uint64, phone *life7Phone, service string) (over func()) {
			t.Helper()
			if phone != iphone {
				return func() {}
			}
			return run.Disturb(t, world, notice, noticeCount, sidecart3.T3ApiFault{Service: service, Status: run.faultStatus(noticeCount), Count: 1, Match: userAskedBy(sidecar.Id(phone.clientId))})
		}

		// 1. Mail from outside. Sam swiped the app away on the Android phone, so its vendor's message finds nobody there.
		for _, phone := range phones {
			awaitPassiveVaultT3(t, ctx, phone.name+"'s own lease on Sam's mailbox", func(ctx context.Context) (bool, error) { return phone.leases(ctx, mailboxId) })
		}
		iphone.rest(ctx, t)
		android.forceQuit(ctx, t)
		life7DeliverMail(ctx, t, world, laptop, laptopMail, alias.Address, mailSettings)
		isMailbox := func(hint *protocol.PushHint) bool { return hint.GetTopic() == sidecar.PushTopicEvs(mailboxId) }
		for _, phone := range phones {
			phone.awaitWake(ctx, t, "the mail", sdk.SidecarWakeClassEvs, isMailbox)
			over := fails(0, phone, WorldBlockEvs)
			phone.reopen(ctx, t)
			phone.showMail(ctx, t, closing, alias.Address)
			over()
		}

		// 2. Ben asks to read the repo. Each phone shows Sam the one request; the answer on one clears the other's.
		for _, phone := range phones {
			phone.leaseRequests(ctx, t, team.DirectoryId(), repoId)
			phone.rest(ctx, t)
		}
		request := life7AskForRepo(ctx, t, world, ben, repoId)
		isDirectory := func(hint *protocol.PushHint) bool { return hint.GetTopic() == sidecar.PushTopicEvs(team.DirectoryId()) }
		directories := []*sidecar.DirectoryClient{}
		for index, phone := range phones {
			phone.awaitWake(ctx, t, "Ben's request", sdk.SidecarWakeClassEvs, isDirectory)
			over := fails(1, phone, WorldBlockEvs)
			phone.reopen(ctx, t)
			directory := phone.bindDirectory(ctx, t, world, repoId, benMember.MemberId)
			directories = append(directories, directory)
			if err := directory.Sync(ctx); err != nil {
				t.Fatalf("%s reads the directory at its wake: %v", phone.name, err)
			}
			item := awaitUserRecordApprovalItem(ctx, t, phone.phone.app.GetApprovals(), request)
			if item.Kind != sdk.SidecarApprovalKindAccessRequest || item.AccessRequest == nil || item.AccessRequest.SubjectId.String() != benMember.MemberId.String() {
				t.Fatalf("%s shows %s for Ben's request", phone.name, item.Kind)
			}
			if count := phone.cards(t, sdk.SidecarApprovalKindAccessRequest); count != 1 {
				t.Fatalf("%s shows Ben's one request %d times", phone.name, count)
			}
			over()
			if index == 0 {
				continue
			}
			pending, err := directory.Requests().Get(ctx, request)
			if err != nil {
				t.Fatal(err)
			}
			sam.approve(ctx, t, phone.name, phone.phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindAccessRequest, Reads: []string{repoId.String()}})
			// what the open app's next syncs do: they read the answer back and write it on the notice the others read
			awaitUserTeam6DecisionNotice(ctx, t, directory, pending, sidecar.DirectoryRequestApproved)
		}
		if _, err := worldKeysAwaitGeneration(ctx, ben, repoId, 1, defaultWorldKeysSettings()); err != nil {
			t.Fatalf("Ben was let in and has no key for the repo: %v", err)
		}
		for index, phone := range phones {
			awaitPassiveVaultT3(t, ctx, phone.name+"'s card to go once Ben's request was answered", func(ctx context.Context) (bool, error) {
				return phone.cards(t, sdk.SidecarApprovalKindAccessRequest) == 0, directories[index].Sync(ctx)
			})
		}

		// 3. Somebody enters Sam's recovery code on a device of theirs.
		challenger := openUserSdkPhoneWithRoot(ctx, t, space, strings.TrimPrefix(team.Owner.Root, "Bearer "), sdk.SidecarComponentEvs)
		defer challenger.close(t)
		awaitUserRecoveryJoining(ctx, t, challenger.app.Core())
		challengerId := challenger.app.GetSidecarId().String()
		for _, phone := range phones {
			phone.rest(ctx, t)
		}
		code, err := sidecar.ParseRecoveryCode(strings.Join(rotation.Words, " "))
		if err != nil {
			t.Fatal(err)
		}
		recovery, err := challenger.app.Core().RecoverWithCode(ctx, code, sidecar.SidecarActConfirmed)
		if err != nil || recovery == nil || !recovery.Proposal || len(recovery.StatementId) == 0 {
			t.Fatalf("enter Sam's code on the other device: %+v, %v", recovery, err)
		}
		if err := laptop.Follower().Client().CatchUp(ctx); err != nil {
			t.Fatal(err)
		}
		proposedAt := laptop.Follower().Client().Pin().GetVersion()
		for index, phone := range phones {
			phone.awaitWake(ctx, t, "the recovery", sidecar.PushTopicTeam, func(hint *protocol.PushHint) bool { return proposedAt <= hint.GetVersion() })
			over := fails(2, phone, "")
			phone.reopen(ctx, t)
			if err := phone.phone.app.Core().ConfigFollower().Client().CatchUp(ctx); err != nil {
				t.Fatal(err)
			}
			over()
			if index == 0 {
				veto := sam.decline(ctx, t, phone.name, phone.phone.app, &casePersonCard{Kind: sdk.SidecarApprovalKindRecoveryWindow, Reads: []string{challengerId}})
				if hex.EncodeToString(veto.ProposalId) != hex.EncodeToString(recovery.StatementId) {
					t.Fatal("the card on the iphone was of another recovery")
				}
			}
			// answered on the first phone, so the second has nothing left to ask
			awaitPassiveVaultT3(t, ctx, phone.name+"'s recovery card to go once it was answered", func(ctx context.Context) (bool, error) {
				return phone.cards(t, sdk.SidecarApprovalKindRecoveryWindow) == 0, phone.phone.app.Core().ConfigFollower().Client().CatchUp(ctx)
			})
		}

		// 4. Support answers Sam's report.
		for _, phone := range phones {
			phone.rest(ctx, t)
		}
		if _, err := help.support.Desk("Rae Fixture").Reply(ctx, entry, life7HelpReply); err != nil {
			t.Fatal(err)
		}
		for _, phone := range phones {
			phone.awaitWake(ctx, t, "support's reply", sdk.SidecarWakeClassSupport, func(hint *protocol.PushHint) bool {
				named := &protocol.SupportHint{}
				return proto.Unmarshal(hint.GetHint(), named) == nil && named.GetEntry() == entry
			})
			over := fails(3, phone, "")
			phone.reopen(ctx, t)
			over()
			_, notified := help.open(ctx, t, phone)
			// the opened app's own read and this one race for the reply; the app is told of it once
			help.wake(ctx, t, phone)
			if raised := help.wake(ctx, t, phone); raised != "0" {
				t.Fatalf("%s raised %s more notifications when it was woken again", phone.name, raised)
			}
			notification := ""
			select {
			case notification = <-notified:
			case <-ctx.Done():
				t.Fatalf("%s was given no notification for support's reply", phone.name)
			}
			if 0 < len(notified) {
				t.Fatalf("%s was given a second notification for support's one reply: %s", phone.name, <-notified)
			}
			if !strings.Contains(notification, entry) || strings.Contains(notification, life7HelpReply) {
				t.Fatalf("%s's app was given %s to notify from", phone.name, notification)
			}
			closing.Screens().Reads(phone.name, "support", func(context.Context) (string, error) {
				return phone.phone.app.Support().Conversation("")
			})
			closing.Screens().Says(phone.name, "support", life7HelpReply)
		}
		if _, errs := help.support.wakes(); len(errs) != 0 {
			t.Fatalf("support's pushes were refused: %v", errs)
		}

		for _, phone := range phones {
			phone.checkMessages(t, sdk.SidecarWakeClassEvs, sidecar.PushTopicTeam, sdk.SidecarWakeClassSupport)
			// the app has started again since it showed the mail, and shows it as before once its mailbox is up
			awaitUserMailShopSdkMail(t, ctx, phone.phone.app.Core())
			awaitUserDecMessage(ctx, t, phone.phone.app, "inbox", life7MailSubject)
		}
		capture := world.T3().Net().Capture()
		closing.Plant(capture, "mail", life7MailBody)
		closing.finish(ctx, t)
		run.Complete()
	})
}

// Leases the requests for the repo on the phone, which its approvals view follows.
func (self *life7Phone) leaseRequests(ctx context.Context, t testing.TB, directoryId sidecar.Id, repoId sidecar.Id) {
	t.Helper()
	prefix, err := sidecar.DirectoryNoticePrefix(&protocol.RequestTarget{RepoId: repoId.Bytes()})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := self.phone.app.Core().EvsClient().Repo(directoryId).Subscribe(ctx, &sidecar.EvsSubscribeArgs{
		RefName: sidecar.DirectoryCardsRefName(), Paths: []string{strings.TrimSuffix(prefix, "/")},
	}); err != nil {
		t.Fatalf("follow the requests for the repo on %s: %v", self.name, err)
	}
}

// Ben asks on his laptop to read the repo, his own act.
func life7AskForRepo(ctx context.Context, t testing.TB, world *World, ben *sidecart3.T3Device, repoId sidecar.Id) sidecar.Id {
	t.Helper()
	record, directory := userDayTeamRecord(ctx, t, ben)
	if ben.Sidecar().BindDirectoryRequests(&sidecar.DirectoryRequestsBinding{
		Limits: userTeam6Limits(world.T3().Api(), ben.Bearer()), Land: record.Flush,
	}) == nil {
		t.Fatal("Ben's laptop has no request component")
	}
	if err := directory.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	filed, err := directory.Request(ctx, &sidecar.DirectoryRequestAsk{
		Target: &protocol.RequestTarget{RepoId: repoId.Bytes()}, Role: uint32(protocol.RepoGrantRole_REPO_GRANT_ROLE_READER),
		Reason: life7RequestReason, FiledBy: sidecar.DirectoryFiledByPerson, ForMember: true,
	})
	if err != nil || filed == nil {
		t.Fatalf("Ben asks to read the repo: %v", err)
	}
	if err := record.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	return filed.RequestId
}

// One message for Sam from a stranger's mail server, taken in by the laptop.
func life7DeliverMail(ctx context.Context, t testing.TB, world *World, laptop *sidecart3.T3Device, mail *sidecar.MailClient, address string, settings *WorldMailSettings) {
	t.Helper()
	key, err := laptop.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	dns, err := world.AwaitMailDns(ctx, address[strings.LastIndex(address, "@")+1:], [][]byte{spki[:]}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sender := world.dnssec.sender
	from := sender.Address("kiln")
	message, err := sender.Message(ctx, worldSenderAligned, from, address, life7MailSubject, "life7-kiln@"+sender.Domain(), life7MailBody)
	if err != nil {
		t.Fatal(err)
	}
	source := *settings
	source.SenderAddress, source.SenderHelo = sender.Source(worldSenderAligned), sender.settings.MtaHost
	deliverOfflineMailBeforeDataRetries(t, ctx, world, &WorldMailDelivery{Dns: dns, From: from, To: []string{address}, Message: message}, &source)
	if _, err := world.AwaitMailMessage(ctx, laptop, mail, life7MailSubject, nil, settings); err != nil {
		t.Fatal(err)
	}
}
