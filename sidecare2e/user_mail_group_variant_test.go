//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MAIL-5 (INTEGRATION.md section 11): one inbox several people of a Team read and answer.
//
//	hosted  a Team of Ana's on team_mail: indexers, one tag:mail device receiving. Ana has her first computer, a
//	        laptop with the stock `ur`, where she makes and changes the group, and a phone, where she approves what
//	        the laptop asks. Ben, Nia and Cleo each join by invitation and read on a phone.
//	store   a Community network is one person's (DESIGN.md §15.8's Invitations): the group is Dana's own, made on
//	        the device that holds the store and read on her phone too, and inviting anyone is a Team's.
//
// A group's deposit grant names a Team's receivers, so the Team's document is what lets its people write to the group.
// The group belongs to the device that made it, and its mail to nobody's own mailbox.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/smtpedgeservice"
)

const (
	userMail5Customers = "tuning-shop.example"
	userMail5Bookings  = "bookings"
	userMail5Backstage = "backstage"
	userMail5Keepsake  = "keepsake"

	userMail5Question = "Is the larger room free on Friday?"
	userMail5Booked   = "The room is booked"
)

// One person of the Team: the computer they joined with and the phone they read mail on.
type userMail5Person struct {
	Name     string
	Member   *WorldTeamMember
	Computer *sidecart3.T3Device
	Phone    *bwApp
	Address  string
}

// What the close calls the device the person reads on.
func (self *userMail5Person) screen() string {
	if self.Computer == nil {
		// one of the devices of bw_home_test.go's home
		return self.Phone.Name
	}
	return self.Name + "'s phone"
}

// One of the Team's tag:mail devices, and its mail.
type userMail5Receiver struct {
	Name       string
	Device     *sidecart3.T3Device
	Mail       *sidecar.MailClient
	SpkiSha256 []byte
}

// A Team with its own mail domain, the devices that receive its mail and the people who read it.
type userMail5Team struct {
	*userVariantWorld
	settings *bwHomeSettings
	run      *userVariantRun
	closing  *caseClose
	Privacy  *userVariantPrivacy
	Domains  bwDomains
	Dns      *WorldMailDns
	team     *WorldTeam

	// The devices that take the network's mail, and what a case sets of each before it starts.
	Receivers      []*userMail5Receiver
	adjustReceiver func(name string, settings *sidecar.SidecarSettings)

	Ana *userMail5Person
	// Ana herself, who reads each card on her phone before she answers it.
	Hand *casePerson
	// Ana's laptop, which made the groups.
	Laptop *userVariantNative
	// The group's repo and address.
	GroupId sidecar.Id
	Address string

	deviceNames map[sidecar.Id]string
	statements  []string
	// what outside senders sent the network
	mailByteCount int64
}

// What the apps' Burner shows of the network's mail.
type userMail5Book struct {
	Groups []*struct {
		Address   string     `json:"address"`
		LocalPart string     `json:"local_part"`
		RepoId    sidecar.Id `json:"repo_id"`
		Known     bool       `json:"known"`
		Manages   bool       `json:"manages"`
		Members   []*struct {
			MemberId sidecar.Id `json:"member_id"`
			Me       bool       `json:"me"`
		} `json:"members"`
	} `json:"groups"`
	People []*struct {
		MemberId sidecar.Id `json:"member_id"`
		Role     string     `json:"role"`
	} `json:"people"`
}

// What one of the Burner's acts on a group answers.
type userMail5Answer struct {
	Ok        bool         `json:"ok"`
	Code      string       `json:"code"`
	Message   string       `json:"message"`
	Address   string       `json:"address"`
	Available *bool        `json:"available"`
	Reason    string       `json:"reason"`
	RepoId    sidecar.Id   `json:"repo_id"`
	Added     []sidecar.Id `json:"added"`
	Failed    []*struct {
		MemberId sidecar.Id `json:"member_id"`
		Code     string     `json:"code"`
	} `json:"failed"`
}

// See the file's comment.
func runUserMail5(t *testing.T) {
	t.Helper()
	bw := newBwCase(t, "MAIL-5")
	if bw.run.Variant == userVariantStore {
		runUserMail5Community(t, bw)
		return
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		self := &userMail5Team{
			settings: defaultBwHomeSettings(bw.run.Variant, userMail5Customers), run: bw.run, closing: bw.closing,
			Privacy: newUserVariantPrivacy(t), deviceNames: map[sidecar.Id]string{},
		}
		self.settings.Configure = append(self.settings.Configure, bw.closing.join)
		self.userVariantWorld = newBwWorld(t, self.settings)
		ctx, cancel := self.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		self.Hand = newCasePerson(bw.closing, "ana", nil)
		self.openTeam(ctx, t, 1)

		// 1. a group, someone new, a customer, two answers and somebody later
		ben := self.join(ctx, t, "ben")
		self.makeGroup(ctx, t, userMail5Bookings, false)
		self.GroupId, self.Address = self.group(ctx, t, self.Ana, userMail5Bookings, self.Ana)
		self.addMember(ctx, t, userMail5Bookings, ben)
		question := self.Privacy.Canary("a customer's question")
		self.write(ctx, t, self.Address, userMail5Question, question)
		asked := self.allRead(ctx, t, self.GroupId, userMail5Question, "sam@"+userMail5Customers, question, self.Ana, ben)
		nia := self.addNewcomer(ctx, t, asked)
		restartBwEdge(t, self.run, self.World)
		self.answerAtOnce(ctx, t, ben, nia)
		cleo := self.addLater(ctx, t, ben, nia)

		// 2. Ben leaves the group, and the rest of Ana's inboxes
		self.removeBen(ctx, t, ben, nia, cleo)
		self.makePrivate(ctx, t, cleo)
		self.makeCustom(ctx, t, nia, cleo)
		letters := self.checkAdmin(ctx, t, nia, cleo)

		self.loseCreator(ctx, t, cleo, letters)
		self.finish(ctx, t, cleo)
	})
}

// The Team, its receivers, and Ana's laptop and phone with her own address.
func (self *userMail5Team) openTeam(ctx context.Context, t testing.TB, receiverCount int) {
	t.Helper()
	self.Domains = serveBwDomains(t, self.World, self.settings.Sender, self.settings.Domains...)
	settings := DefaultWorldTeamSettings()
	settings.Name, settings.OwnerDeviceCount, settings.Tags = "studio", 1, []string{"mail"}
	settings.Grants = []string{
		`{"src": ["autogroup:member"], "dst": ["mail:*"], "allow": ["listen", "send"]}`,
		`{"src": ["tag:mail"], "dst": ["sock:smtp/25/mx"], "allow": ["listen"]}`,
		// the studio's people write to each other's groups
		`{"src": ["autogroup:member"], "dst": ["evs:*"], "allow": ["deposit"]}`,
	}
	settings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := self.World.AddTeamNetwork(ctx, settings)
	if err != nil {
		self.World.FailProgress(t, "create the studio", err, nil)
	}
	self.team = team
	computer := team.Owner.Devices()[0]
	self.Ana = &userMail5Person{Name: "Ana", Member: team.Owner, Computer: computer}
	self.named(computer.Sidecar().Identity().SidecarId, "Ana's computer")
	self.signed("Ana's computer", "repo_create(directory)")
	self.hear(ctx, t, self.Ana)
	if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}

	self.admitReceivers(ctx, t, receiverCount)
	self.hear(ctx, t, self.Ana)
	if _, err := userDecSaveHead(ctx, computer, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return userDecSettingsHead(computer, head, func(settings *protocol.ServiceSettings) {
			settings.TeamMail = protocol.TeamMailMode_TEAM_MAIL_MODE_INDEXERS
		})
	}); err != nil {
		t.Fatalf("have the studio's mail taken by its indexers alone: %v", err)
	}
	self.hear(ctx, t, self.Ana)
	for _, receiver := range self.Receivers {
		designateUserMailIndexer(ctx, t, self.World, team, computer, receiver.Device.Sidecar().Identity().SidecarId)
		self.signed("Ana's computer", "indexer_set")
		self.hear(ctx, t, self.Ana)
	}

	side := self.sideOf(self.Ana)
	self.Laptop = side.AddNative(ctx, t, "laptop")
	self.named(self.Laptop.Binding.SidecarId, "Ana's laptop")
	self.signed("Ana's computer", "sidecar_admit")
	self.hear(ctx, t, self.Ana)
	enableUserMailOnLaptop(ctx, t, self.Laptop)
	self.hear(ctx, t, self.Ana)
	// the shared close knows the vault a member's app makes by itself, wherever it lands
	self.signed("Ana's laptop", "repo_create(mailcfg)", "repo_create(mailbox)")

	// her phone comes once her vault stands, where the laptop's requests to her are kept
	self.openPhone(ctx, t, self.Ana)
	side.Phone = self.Ana.Phone.userSdkPhone
	side.AllowPhoneApprovals(ctx, t)
	self.signed("Ana's phone", "key_register")
	self.Ana.Phone.takeActs(ctx, t)
	self.Ana.Phone.Mail(ctx, t)
	prepareUserBotFileRecord(ctx, t, self.Ana.Phone.app.Core())
	words := self.askLaptop(ctx, t, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "alias_create", Reads: []string{"ana"}}, false, "id", "create", "ana")
	self.Ana.Address = strings.TrimSpace(words)
	_, domain, ok := strings.Cut(self.Ana.Address, "@")
	if !ok || !strings.HasPrefix(self.Ana.Address, "ana@") {
		t.Fatalf("ur id create ana printed %q", words)
	}

	keys := [][]byte{}
	for _, receiver := range self.Receivers {
		self.receive(ctx, t, receiver)
		keys = append(keys, receiver.SpkiSha256)
	}
	if self.Dns, err = self.World.AwaitMailDns(ctx, domain, keys, nil); err != nil {
		t.Fatal(err)
	}
}

// Ana's computer admits count devices as tag:mail.
func (self *userMail5Team) admitReceivers(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	tagId, ok := self.team.TagId("mail")
	if !ok {
		t.Fatal("the studio's document names no tag:mail")
	}
	devices, err := self.team.AddSidecarsWith(ctx, &sidecart3.T3EnrollArgs{
		Root: self.team.Owner.Root, Tags: []string{hex.EncodeToString(tagId.Bytes())}, Count: count, Settings: self.adjustReceiver,
	})
	if err != nil {
		t.Fatalf("enroll the studio's mail indexers: %v", err)
	}
	if err := self.team.AdmitTaggedDevices(ctx, self.Ana.Computer, "mail", devices); err != nil {
		t.Fatalf("admit the studio's mail indexers: %v", err)
	}
	for index, device := range devices {
		receiver := &userMail5Receiver{Name: "the indexer", Device: device}
		if 1 < count {
			receiver.Name = fmt.Sprintf("indexer %d", index+1)
		}
		self.Receivers = append(self.Receivers, receiver)
		self.named(device.Sidecar().Identity().SidecarId, receiver.Name)
		self.signed("Ana's computer", "sidecar_admit")
	}
}

// Has a receiver's daemon, just started, take the network's mail.
func (self *userMail5Team) receive(ctx context.Context, t testing.TB, receiver *userMail5Receiver) {
	t.Helper()
	if _, err := self.World.InstallApprovalGate(ctx, receiver.Device); err != nil {
		t.Fatalf("%s's approvals: %v", receiver.Name, err)
	}
	mail, err := self.World.StartMail(ctx, receiver.Device, true, self.settings.Mail)
	if err != nil {
		t.Fatalf("%s's mail: %v", receiver.Name, err)
	}
	receiver.Mail = mail
	if _, err := self.World.AwaitMailReceiver(ctx, receiver.Device, mail, self.settings.Mail); err != nil {
		t.Fatalf("%s's receiver: %v", receiver.Name, err)
	}
	key, err := receiver.Device.Sidecar().TlsDeviceKey()
	if err != nil {
		t.Fatalf("%s's TLS key: %v", receiver.Name, err)
	}
	digest := key.SpkiSha256()
	receiver.SpkiSha256 = digest[:]
}

// Keeps a device's name for the case's close.
func (self *userMail5Team) named(sidecarId sidecar.Id, name string) {
	self.deviceNames[sidecarId] = name
}

// The statements a device signed into the Team's log, in their order.
func (self *userMail5Team) signed(device string, kinds ...string) {
	for _, kind := range kinds {
		self.statements = append(self.statements, kind+" by "+device)
	}
}

// The world as one person signs in to it.
func (self *userMail5Team) sideOf(person *userMail5Person) *userVariantWorld {
	side := *self.userVariantWorld
	side.Network, side.Owner, side.Phone = self.team.T3Network, person.Computer, nil
	side.Credential = strings.TrimPrefix(person.Member.Root, "Bearer ")
	return &side
}

// The person's phone, admitted from their own computer.
func (self *userMail5Team) openPhone(ctx context.Context, t testing.TB, person *userMail5Person) {
	t.Helper()
	side := self.sideOf(person)
	home := &bwHome{userVariantWorld: side, settings: self.settings}
	person.Phone = home.openApp(ctx, t, strings.ToLower(person.Name)+"-phone", sdk.SidecarHostClassIos, false)
	self.named(person.Phone.sidecarId, person.Name+"'s phone")
	userFindAdmitPhone(ctx, t, person.Computer, person.Phone.app)
	self.signed(person.Name+"'s computer", "sidecar_admit")
	side.standApp(ctx, t, person.Phone.userSdkPhone)
}

// Someone new joins the Team by Ana's invitation, turns their mail on and makes their address on their phone.
func (self *userMail5Team) join(ctx context.Context, t testing.TB, name string) *userMail5Person {
	t.Helper()
	member, computer := enrollUserTeam4Member(ctx, t, self.World, self.team, self.Ana.Computer, name, bridge.MemberRole_MEMBER_ROLE_MEMBER)
	person := &userMail5Person{Name: strings.ToUpper(name[:1]) + name[1:], Member: member, Computer: computer}
	self.named(computer.Sidecar().Identity().SidecarId, person.Name+"'s computer")
	self.signed("Ana's computer", "member_admit", "sidecar_admit")
	self.openPhone(ctx, t, person)
	self.follow(ctx, t, person)
	person.Phone.takeActs(ctx, t)
	person.Phone.Mail(ctx, t)
	person.Address = makeUserStart1Address(ctx, t, person.Phone.app, name)
	self.signed(person.Name+"'s phone", "repo_create(mailbox)")
	return person
}

// Waits until people's devices hold the Team's log as it stands.
func (self *userMail5Team) follow(ctx context.Context, t testing.TB, people ...*userMail5Person) {
	t.Helper()
	config := self.Ana.Computer.Follower().Client()
	self.hear(ctx, t, self.Ana)
	version := config.Pin().GetVersion()
	for _, person := range people {
		for name, client := range map[string]*sidecar.ConfigClient{
			"computer": person.Computer.Follower().Client(), "phone": person.Phone.app.Core().ConfigFollower().Client(),
		} {
			if _, err := client.WaitFor(ctx, version); err != nil {
				t.Fatalf("%s's %s follows the studio to %d: %v", person.Name, name, version, err)
			}
		}
		self.hear(ctx, t, person)
	}
}

// Keeps what the person's computer holds of the Team's log for the close, before a new base lets go of it.
func (self *userMail5Team) hear(ctx context.Context, t testing.TB, person *userMail5Person) {
	t.Helper()
	if err := self.closing.hearLog(ctx, person.Computer.Follower().Client()); err != nil {
		t.Fatalf("read the studio's log on %s's computer: %v", person.Name, err)
	}
}

// Gives the close, which reads the log on Cleo's computer, the entries from before it held any as Ana's laptop held
// them. The close holds each entry to the chain through to Cleo's own.
func (self *userMail5Team) shareHeard(cleo *userMail5Person) {
	self.closing.stateLock.Lock()
	defer self.closing.stateLock.Unlock()
	heard := self.closing.heardLogs[cleo.Computer.Follower().Client()]
	for n, entry := range self.closing.heardLogs[self.Ana.Computer.Follower().Client()] {
		if heard[n] == nil {
			heard[n] = entry
		}
	}
}

// Runs one of Ana's commands on her laptop as she types it, with her yes to its question where it asks one. Where card
// names what the command waits for, she approves that on her phone and types the command again. Its last words.
func (self *userMail5Team) askLaptop(ctx context.Context, t testing.TB, card *casePersonCard, asks bool, args ...string) string {
	t.Helper()
	command := "ur " + strings.Join(args, " ")
	run := func() (string, error) {
		if !asks {
			return self.Laptop.run(ctx, args...)
		}
		terminal := self.Laptop.Terminal(ctx, t, args...)
		terminal.Await("[y/N] ")
		terminal.Answer("yes")
		return terminal.End()
	}
	words, err := run()
	if card == nil {
		if err != nil {
			t.Fatalf("%s: %v\n%s", command, err, words)
		}
		return words
	}
	const waits = "approval pending: run ur approve "
	if err == nil || !strings.Contains(words, waits) {
		t.Fatalf("%s did not wait for Ana's phone: %v\n%s", command, err, words)
	}
	self.closing.Screens().Showed("Ana's laptop", command, words)
	self.closing.Screens().Says("Ana's laptop", command, strings.TrimSpace(waits))
	self.hear(ctx, t, self.Ana)
	self.Hand.approve(ctx, t, "Ana's phone", self.Ana.Phone.app, card)
	userRecoveryWait(ctx, t, command+" after Ana's yes", func() (bool, error) {
		if words, err = run(); err != nil && !strings.Contains(words, waits) {
			t.Fatalf("%s after Ana's yes: %v\n%s", command, err, words)
		}
		return err == nil, err
	})
	return words
}

// Ana makes a group on her laptop and joins it herself.
func (self *userMail5Team) makeGroup(ctx context.Context, t testing.TB, name string, private bool) {
	t.Helper()
	args := []string{"id", "group-create", name}
	if private {
		args = append(args, "--private")
	}
	words := self.askLaptop(ctx, t, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "alias_create", Reads: []string{name}}, true, args...)
	if !strings.Contains(words, "the group "+name+" is created") {
		t.Errorf("ur id group-create %s ends with %q", name, words)
	}
	self.signed("Ana's laptop", "repo_create", "repo_grant")
	self.addMember(ctx, t, name, self.Ana)
}

// Adds a person to a group of the Team, at Ana's laptop.
func (self *userMail5Team) addMember(ctx context.Context, t testing.TB, name string, person *userMail5Person) {
	t.Helper()
	memberId := person.Member.MemberId.String()
	words := self.askLaptop(ctx, t, nil, true, "id", "group-add", name, memberId)
	if !strings.Contains(words, "member "+memberId+" is in the group "+name) {
		t.Errorf("ur id group-add %s ends with %q", name, words)
	}
	self.signed("Ana's laptop", "repo_grant")
	self.follow(ctx, t, person)
}

// The Burner of a person's phone.
func (self *userMail5Person) book(t testing.TB) *userMail5Book {
	t.Helper()
	answer, err := self.Phone.app.GetMail().Book().State()
	book := &userMail5Book{}
	if err != nil || json.Unmarshal([]byte(answer), book) != nil {
		t.Fatalf("%s's Burner was answered %q: %v", self.Name, answer, err)
	}
	return book
}

// Waits until reader's phone shows the group name with members and nobody else, and answers its repo and its address.
func (self *userMail5Team) group(ctx context.Context, t testing.TB, reader *userMail5Person, name string, members ...*userMail5Person) (sidecar.Id, string) {
	t.Helper()
	want := []sidecar.Id{}
	for _, member := range members {
		want = append(want, member.Member.MemberId)
	}
	slices.SortFunc(want, sidecar.Id.Cmp)
	var repoId sidecar.Id
	address := ""
	awaitBw(ctx, t, self.settings.Mail.Timeout, "the group "+name+" on "+reader.Name+"'s phone", func() error {
		for _, group := range reader.book(t).Groups {
			if group.LocalPart != name || !group.Known {
				continue
			}
			held := []sidecar.Id{}
			for _, member := range group.Members {
				held = append(held, member.MemberId)
				if member.Me != (member.MemberId == reader.Member.MemberId) {
					t.Errorf("%s's phone takes the wrong member of %s for its person", reader.Name, name)
				}
			}
			slices.SortFunc(held, sidecar.Id.Cmp)
			if !slices.Equal(held, want) {
				return fmt.Errorf("it has %d members, not %d", len(held), len(want))
			}
			repoId, address = group.RepoId, group.Address
			return nil
		}
		return errors.New("the Burner does not show it")
	})
	return repoId, address
}

// A customer's letter from outside, once the network's receiver takes the address.
func (self *userMail5Team) write(ctx context.Context, t testing.TB, address string, subject string, body string) {
	t.Helper()
	customers := self.Domains.Get(t, userMail5Customers)
	from := customers.Address("sam")
	self.awaitReply(ctx, t, address, true)
	if err := deliverBwMail(ctx, self.World, self.Dns, self.settings.Sender, &bwDelivery{
		From: from, To: []string{address}, Message: &bwMessage{From: from, To: address, Subject: subject, Body: body, Signer: customers},
	}); err != nil {
		t.Fatalf("%q to %s: %v", subject, address, err)
	}
	self.mailByteCount += int64(len(body))
}

// Waits until the network's MX takes mail for address, or refuses it. Nothing is sent.
func (self *userMail5Team) awaitReply(ctx context.Context, t testing.TB, address string, taken bool) {
	t.Helper()
	awaitUserMail5Reply(ctx, t, self.World, self.Dns, self.settings, address, taken)
}

// Waits until the MX takes, or refuses, mail for address.
func awaitUserMail5Reply(ctx context.Context, t testing.TB, world *World, dnsAnswer *WorldMailDns, settings *bwHomeSettings, address string, taken bool) {
	t.Helper()
	awaitBw(ctx, t, settings.Mail.Timeout, fmt.Sprintf("the MX's answer to RCPT %s, taken %t", address, taken), func() error {
		mta, err := openBwMta(ctx, world, dnsAnswer, settings.Sender.SourceAddresses[0], settings.Sender)
		if err != nil {
			return err
		}
		defer mta.Close()
		replies, err := mta.Begin("sam@"+userMail5Customers, address)
		if err != nil {
			return err
		}
		if replies[0].Is(250) != taken {
			return errors.New("it was " + replies[0].String())
		}
		return nil
	})
}

// The inbox of a person's phone: their own mail and their groups'.
func (self *userMail5Person) inbox(t testing.TB) ([]*sidecar.MailInboxMessage, error) {
	t.Helper()
	answer, err := self.Phone.app.GetMail().Inbox().List(`{"folder":"inbox","limit":50}`)
	page := readUserDecInbox(t, self.Name+"'s inbox", answer, err)
	if !page.Ok {
		return nil, fmt.Errorf("%s: %s", page.Code, page.Message)
	}
	return page.Messages, nil
}

// Opens a message on the person's phone, or answers the app's code for not opening it.
func (self *userMail5Person) open(t testing.TB, messageId string) (*sidecar.MailInboxRead, string) {
	t.Helper()
	answer, err := self.Phone.app.GetMail().Inbox().Read(messageId)
	opened := &struct {
		Ok   bool                   `json:"ok"`
		Code string                 `json:"code"`
		Read *sidecar.MailInboxRead `json:"read"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), opened) != nil {
		t.Fatalf("a message on %s's phone was answered %q: %v", self.Name, answer, err)
	}
	if !opened.Ok || opened.Read == nil {
		return nil, opened.Code
	}
	return opened.Read, ""
}

// Holds people's phones to one message under subject in the repo, the same for all of them, from its writer and with its
// text. Answers it.
func (self *userMail5Team) allRead(ctx context.Context, t testing.TB, repoId sidecar.Id, subject string, from string, body string, people ...*userMail5Person) *sidecar.MailInboxMessage {
	t.Helper()
	return awaitUserMail5AllRead(ctx, t, self.closing, self.settings.Mail.Timeout, repoId, subject, from, body, people...)
}

// Waits until each person's phone shows the one message of subject, holds them all to the same sender and text, and
// answers it.
func awaitUserMail5AllRead(ctx context.Context, t testing.TB, closing *caseClose, timeout time.Duration, repoId sidecar.Id, subject string, from string, body string, people ...*userMail5Person) *sidecar.MailInboxMessage {
	t.Helper()
	// a colleague's is signed by their device, with no server's word for how it came
	const memberSigned = "member-signed"
	member, trust := !strings.HasSuffix(from, "@"+userMail5Customers), string(sidecar.MailTrustUntrusted)
	if member {
		trust = string(sidecar.MailTrustMember)
	}
	var first *sidecar.MailInboxMessage
	for _, person := range people {
		var message *sidecar.MailInboxMessage
		awaitBw(ctx, t, timeout, fmt.Sprintf("%q on %s's phone", subject, person.Name), func() error {
			messages, err := person.inbox(t)
			if err != nil {
				return err
			}
			held := []*sidecar.MailInboxMessage{}
			for _, each := range messages {
				if each.Subject == subject {
					held = append(held, each)
				}
			}
			if len(held) == 0 {
				return fmt.Errorf("it is not among %d", len(messages))
			}
			if 1 < len(held) {
				t.Fatalf("%s's phone shows %q %d times", person.Name, subject, len(held))
			}
			message = held[0]
			return nil
		})
		if first == nil {
			first = message
		}
		if message.Id != first.Id || message.RepoId != repoId {
			t.Errorf("%s reads %q as %s in %s, and the first reader as %s in %s", person.Name, subject, message.Id, message.RepoId, first.Id, repoId)
		}
		if !strings.Contains(message.From, from) || message.Trust != trust || (message.TlsLabel == memberSigned) != member {
			t.Errorf("%s's phone shows %q from %q as %s, %s, not from %s as %s", person.Name, subject, message.From, message.Trust, message.TlsLabel, from, trust)
		}
		opened, code := person.open(t, message.Id)
		if opened == nil {
			t.Fatalf("%s's phone does not open %q: %s", person.Name, subject, code)
		}
		if strings.TrimSpace(opened.Text) != body {
			t.Errorf("%s reads %q with another text of %d bytes", person.Name, subject, len(opened.Text))
		}
		closing.Screens().Showed(person.screen(), subject, message.From+"\n"+opened.Text)
		closing.Screens().Says(person.screen(), subject, from, body)
	}
	return first
}

// Holds a person's phone to none of subjects in its inbox.
func (self *userMail5Person) requireNone(t testing.TB, subjects ...string) {
	t.Helper()
	messages, err := self.inbox(t)
	if err != nil {
		t.Fatalf("%s's inbox: %v", self.Name, err)
	}
	for _, message := range messages {
		if slices.Contains(subjects, message.Subject) {
			t.Errorf("%s's inbox shows %q", self.Name, message.Subject)
		}
	}
}

// Someone Ana invites is nobody the group can take until they joined the network, and reads nothing of it until added.
func (self *userMail5Team) addNewcomer(ctx context.Context, t testing.TB, asked *sidecar.MailInboxMessage) *userMail5Person {
	t.Helper()
	self.follow(ctx, t, self.Ana)
	if known := len(self.Ana.book(t).People); known != 2 {
		t.Errorf("Ana's Burner offers %d people for a group before Nia joins, not Ben and herself", known)
	}
	nia := self.join(ctx, t, "nia")
	self.follow(ctx, t, self.Ana)
	awaitBw(ctx, t, self.settings.Mail.Timeout, "Nia among the people Ana's Burner offers", func() error {
		for _, person := range self.Ana.book(t).People {
			if person.MemberId == nia.Member.MemberId && person.Role == "member" {
				return nil
			}
		}
		return errors.New("she is not there")
	})
	nia.requireNone(t, userMail5Question)
	if opened, code := nia.open(t, asked.Id); opened != nil || code == "" {
		t.Error("joining the network opened the group's mail to Nia")
	}
	if worldEvsAccess(nia.Computer, self.GroupId).Rights.Has(sidecar.AclEvsRead) {
		t.Error("joining the network gave Nia's computer the group's repo")
	}
	self.addMember(ctx, t, userMail5Bookings, nia)
	return nia
}

// Ben and Ana answer the customer's message at the same moment. Each answer reaches everyone once, says who wrote it, and
// goes from device to repo: no server sends it, and the network's sending limit does not move.
func (self *userMail5Team) answerAtOnce(ctx context.Context, t testing.TB, ben *userMail5Person, nia *userMail5Person) {
	t.Helper()
	asked := self.allRead(ctx, t, self.GroupId, userMail5Question, "sam@"+userMail5Customers, self.openedText(ctx, t, ben, userMail5Question), self.Ana, ben, nia)
	opened, code := ben.open(t, asked.Id)
	if opened == nil {
		t.Fatalf("Ben does not open the customer's question: %s", code)
	}
	if opened.ReplyFrom != self.Address || opened.AddressKind != "group" {
		t.Errorf("Ben's phone offers to answer from %q, a %s, not from the group", opened.ReplyFrom, opened.AddressKind)
	}
	now := time.Now()
	before, err := model.GetSmtpStatus(ctx, self.team.NetworkId, now, nil)
	if err != nil || before == nil || before.Today == nil {
		t.Fatalf("read the studio's sending limit: %v", err)
	}
	answers := []*userMail5Reply{
		{person: ben, subject: "Re: Friday, from Ben", body: "It is free from noon."},
		{person: self.Ana, subject: "Re: Friday, from Ana", body: "I can open it early."},
	}
	sendUserMail5AtOnce(ctx, t, self.Address, answers...)
	for _, answer := range answers {
		self.allRead(ctx, t, self.GroupId, answer.subject, answer.person.Address, answer.body, self.Ana, ben, nia)
		if sent := awaitUserDecMessage(ctx, t, answer.person.Phone.app, "sent", answer.subject); sent.RepoId == self.GroupId {
			t.Errorf("%s's own copy of the answer is in the group's repo", answer.person.Name)
		}
	}
	after, err := model.GetSmtpStatus(ctx, self.team.NetworkId, now, nil)
	if err != nil || after == nil || after.Today == nil || *after.Today != *before.Today {
		t.Errorf("answering inside the network moved its sending limit from %+v to %+v: %v", before, after, err)
	}
	if sends, err := model.FindSmtpSends(ctx, &smtpedgeservice.SmtpJoinKey{NetworkId: sidecar.Id(self.team.NetworkId)}); err != nil || len(sends) != 0 {
		t.Errorf("answering inside the network left %d records of mail sent: %v", len(sends), err)
	}
}

// The text of the message under subject as a person's phone opens it.
func (self *userMail5Team) openedText(ctx context.Context, t testing.TB, person *userMail5Person, subject string) string {
	t.Helper()
	message := awaitUserDecMessage(ctx, t, person.Phone.app, "inbox", subject)
	opened, code := person.open(t, message.Id)
	if opened == nil {
		t.Fatalf("%s's phone does not open %q: %s", person.Name, subject, code)
	}
	return strings.TrimSpace(opened.Text)
}

// One person's answer to the group, from their own address.
type userMail5Reply struct {
	person  *userMail5Person
	subject string
	body    string
}

// Sends every reply to address before any of them is answered.
func sendUserMail5AtOnce(ctx context.Context, t testing.TB, address string, replies ...*userMail5Reply) {
	t.Helper()
	waits := []func(){}
	for _, reply := range replies {
		to := sdk.NewStringList()
		to.Add(address)
		callback, results := connect.NewBlockingApiCallback[*sdk.SidecarResult](ctx)
		reply.person.Phone.app.GetMail().Send(&sdk.SidecarDraft{From: reply.person.Address, To: to, Subject: reply.subject, Body: reply.body}, callback)
		waits = append(waits, func() {
			t.Helper()
			select {
			case answer := <-results:
				if answer.Error != nil || answer.Result == nil || !answer.Result.Ok {
					t.Fatalf("%s's phone sends %q: %v %+v", reply.person.Name, reply.subject, answer.Error, answer.Result)
				}
			case <-ctx.Done():
				t.Fatalf("%s's phone sends %q: %v", reply.person.Name, reply.subject, ctx.Err())
			}
		})
	}
	for _, wait := range waits {
		wait()
	}
}

// One of the Burner's acts on a group from a person's phone.
func (self *userMail5Person) act(t testing.TB, what string, call func(request string) (string, error), request map[string]any) *userMail5Answer {
	t.Helper()
	encoded, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := call(string(encoded))
	acted := &userMail5Answer{}
	if err != nil || json.Unmarshal([]byte(answer), acted) != nil {
		t.Fatalf("%s on %s's phone was answered %q: %v", what, self.Name, answer, err)
	}
	return acted
}

// Cleo joins the network, and the group later: only who manages it may add her, and then she reads all that came before.
func (self *userMail5Team) addLater(ctx context.Context, t testing.TB, ben *userMail5Person, nia *userMail5Person) *userMail5Person {
	t.Helper()
	cleo := self.join(ctx, t, "cleo")
	cleo.requireNone(t, userMail5Question, "Re: Friday, from Ben", "Re: Friday, from Ana")

	burner := ben.Phone.app.GetMail().Book()
	added := ben.act(t, "adding Cleo", burner.AddGroupMembers, map[string]any{
		"group": userMail5Bookings, "expected_repo_id": self.GroupId.String(), "member_ids": []string{cleo.Member.MemberId.String()},
	})
	if added.Ok || len(added.Added) != 0 || len(added.Failed) != 1 || added.Failed[0].MemberId != cleo.Member.MemberId || added.Failed[0].Code != "MAIL_REFUSED" {
		t.Errorf("Ben, who only reads the group, added Cleo: %+v", added)
	}
	removed := ben.act(t, "removing Ana", burner.RemoveGroupMember, map[string]any{
		"group": userMail5Bookings, "expected_repo_id": self.GroupId.String(), "member_id": self.Ana.Member.MemberId.String(),
	})
	if removed.Ok || removed.Code != "MAIL_REFUSED" {
		t.Errorf("Ben, who only reads the group, removed Ana: %+v", removed)
	}
	self.group(ctx, t, self.Ana, userMail5Bookings, self.Ana, ben, nia)
	for _, group := range ben.book(t).Groups {
		if group.LocalPart == userMail5Bookings && group.Manages {
			t.Error("Ben's Burner offers him to change the group")
		}
	}

	self.addMember(ctx, t, userMail5Bookings, cleo)
	for _, message := range []struct{ subject, from string }{
		{subject: userMail5Question, from: "sam@" + userMail5Customers},
		{subject: "Re: Friday, from Ben", from: ben.Address},
		{subject: "Re: Friday, from Ana", from: self.Ana.Address},
	} {
		self.allRead(ctx, t, self.GroupId, message.subject, message.from, self.openedText(ctx, t, ben, message.subject), ben, cleo)
	}
	return cleo
}

// Ana takes Ben out of the group. The group's next letter reaches everyone but him, while his own mail goes on.
func (self *userMail5Team) removeBen(ctx context.Context, t testing.TB, ben *userMail5Person, nia *userMail5Person, cleo *userMail5Person) {
	t.Helper()
	memberId := ben.Member.MemberId.String()
	words := self.askLaptop(ctx, t, nil, true, "id", "group-rm", userMail5Bookings, memberId)
	if !strings.Contains(words, "member "+memberId+" is out of the group "+userMail5Bookings) {
		t.Errorf("ur id group-rm ends with %q", words)
	}
	self.signed("Ana's laptop", "repo_revoke")
	self.follow(ctx, t, self.Ana, ben, nia, cleo)
	self.group(ctx, t, cleo, userMail5Bookings, self.Ana, nia, cleo)

	booked := self.Privacy.Canary("a customer's thanks")
	self.write(ctx, t, self.Address, userMail5Booked, booked)
	next := self.allRead(ctx, t, self.GroupId, userMail5Booked, "sam@"+userMail5Customers, booked, self.Ana, nia, cleo)
	// a letter of his own that left after it: once his phone has that one, it is past the group's
	const own = "Your tickets"
	self.write(ctx, t, ben.Address, own, "They are at the door.")
	personal := awaitUserDecMessage(ctx, t, ben.Phone.app, "inbox", own)
	if personal.RepoId == self.GroupId {
		t.Error("Ben's own letter went to the group")
	}
	ben.requireNone(t, userMail5Booked)
	if opened, code := ben.open(t, next.Id); opened != nil || code == "" {
		t.Error("Ben's phone opens what the group got after he left it")
	}
	if worldEvsAccess(ben.Computer, self.GroupId).Rights.Has(sidecar.AclEvsRead) || !worldEvsAccess(cleo.Computer, self.GroupId).Rights.Has(sidecar.AclEvsRead) {
		t.Error("the removal did not end Ben's way in alone")
	}
	groupRead := controlPlaneRepoScope(self.GroupId, "r")
	if granted, err := controlPlaneGrantedScopes(ctx, self.World, cleo.Computer, WorldBlockEvs, []string{groupRead}); err != nil || !granted[groupRead] {
		t.Errorf("the service gives Cleo's computer %v of the group's repo: %v", granted, err)
	}
	if granted, err := controlPlaneGrantedScopes(ctx, self.World, ben.Computer, WorldBlockEvs, []string{groupRead}); err == nil {
		t.Errorf("the service still gives Ben's computer %v of the group's repo", granted)
	} else if _, code := controlPlaneApiRefusal(err); code != "invalid_scope" {
		t.Errorf("Ben's computer was refused the group's repo as %v, not invalid_scope", err)
	}
}

// Ana makes a group the rest of the studio is told only the being of: the directory marks it private, and names nothing.
func (self *userMail5Team) makePrivate(ctx context.Context, t testing.TB, cleo *userMail5Person) {
	t.Helper()
	self.makeGroup(ctx, t, userMail5Backstage, true)
	repoId, address := self.group(ctx, t, self.Ana, userMail5Backstage, self.Ana)
	self.follow(ctx, t, self.Ana, cleo)
	if worldEvsAccess(cleo.Computer, repoId).Rights.Has(sidecar.AclEvsRead) {
		t.Error("Cleo's computer may read Ana's private group")
	}
	_, directory := bindUserMailTeamDirectory(t, ctx, cleo.Computer, self.team.DirectoryId(), cleo.Computer.Follower().Client().Pin().GetVersion(), self.settings.Mail)
	checkUserMailPrivateDirectory(t, ctx, directory, repoId, self.Laptop.Binding.SidecarId, self.settings.Mail)
	const surprise = "A surprise for Cleo"
	secret := self.Privacy.Canary("a private group's letter")
	self.write(ctx, t, address, surprise, secret)
	letter := self.allRead(ctx, t, repoId, surprise, "sam@"+userMail5Customers, secret, self.Ana)
	if opened, code := cleo.open(t, letter.Id); opened != nil || code == "" {
		t.Error("Cleo's phone opens the private group's letter")
	}
}

// What mail_alias_create and mail_alias_delete answer.
type userMail5AliasWrite struct {
	Status     string `json:"status"`
	ApprovalId string `json:"approval_id"`
	Address    string `json:"address"`
}

// A custom address of the group, which Ana has her assistant make and take away over the laptop's MCP server.
func (self *userMail5Team) makeCustom(ctx context.Context, t testing.TB, nia *userMail5Person, cleo *userMail5Person) {
	t.Helper()
	const alias = "studio"
	session, closeSession := openUserBot3LaptopMcp(ctx, t, self.Laptop.s5NativeUr)
	defer closeSession()
	ask := func(tool string, action string, done string, args map[string]any) *userMail5AliasWrite {
		t.Helper()
		written := &userMail5AliasWrite{}
		readUserRecordMcp(ctx, t, session, tool, args, written)
		if written.Status != "approval_pending" || written.ApprovalId == "" {
			t.Fatalf("%s did not wait for Ana: %+v", tool, written)
		}
		card := self.Hand.approve(ctx, t, "Ana's phone", self.Ana.Phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindRequest, Action: action, Reads: []string{alias},
		})
		if card.ApprovalId.String() != written.ApprovalId {
			t.Errorf("Ana approved %s, not the request %s of %s", card.ApprovalId, written.ApprovalId, tool)
		}
		userRecoveryWait(ctx, t, tool+" after Ana's yes", func() (bool, error) {
			written = &userMail5AliasWrite{}
			readUserRecordMcp(ctx, t, session, tool, args, written)
			return written.Status == done, fmt.Errorf("it is %s", written.Status)
		})
		return written
	}
	made := ask("mail_alias_create", "alias_create", "created", map[string]any{"alias": alias, "group": userMail5Bookings})
	if !strings.HasPrefix(made.Address, alias+"@") {
		t.Fatalf("mail_alias_create made %q", made.Address)
	}
	listed := &struct {
		Aliases []*struct {
			Address string     `json:"address"`
			Alias   string     `json:"alias"`
			Kind    string     `json:"kind"`
			Mailbox sidecar.Id `json:"mailbox"`
			Creator sidecar.Id `json:"creator"`
			Known   bool       `json:"known"`
		} `json:"aliases"`
	}{}
	readUserRecordMcp(ctx, t, session, "mail_aliases", map[string]any{}, listed)
	found := 0
	for _, each := range listed.Aliases {
		if each.Address != made.Address {
			continue
		}
		found++
		if each.Alias != alias || each.Kind != "group" || each.Mailbox != self.GroupId || each.Creator != self.Laptop.Binding.SidecarId || !each.Known {
			t.Errorf("mail_aliases lists the custom address as %+v", each)
		}
	}
	if found != 1 {
		t.Errorf("mail_aliases lists the custom address %d times among %d", found, len(listed.Aliases))
	}

	const calendar = "The rehearsal calendar"
	self.write(ctx, t, made.Address, calendar, "Please send it to me.")
	letter := self.allRead(ctx, t, self.GroupId, calendar, "sam@"+userMail5Customers, "Please send it to me.", self.Ana, nia, cleo)
	if letter.Address != made.Address || letter.AddressKind != "group" {
		t.Errorf("the letter to the custom address landed at %q, a %s", letter.Address, letter.AddressKind)
	}
	// what arrived after the private group's letter is here, and that is not
	cleo.requireNone(t, "A surprise for Cleo")

	ask("mail_alias_delete", "alias_delete", "deleted", map[string]any{"alias": alias})
	self.awaitReply(ctx, t, made.Address, false)
	self.awaitReply(ctx, t, self.Address, true)
}

// One letter to an address behind the studio's admin inbox.
type userMail5AdminLetter struct {
	subject string
	body    string
	repoId  sidecar.Id
}

// admin@ is nobody's to take as an address of their own: the app says so before Ana asks, and so does the laptop. She
// makes the inbox behind it, and from then on every Owner and Admin of the studio reads what comes to admin@,
// postmaster@ and abuse@, and nobody else does (DESIGN 15.8, "The admin inbox").
func (self *userMail5Team) checkAdmin(ctx context.Context, t testing.TB, others ...*userMail5Person) []*userMail5AdminLetter {
	t.Helper()
	requireUserMail5AdminReserved(t, self.Ana)
	groupCount := len(self.Ana.book(t).Groups)
	for _, args := range [][]string{{"id", "create", "admin"}, {"id", "create", "postmaster"}} {
		words, err := self.Laptop.run(ctx, args...)
		if err == nil || !strings.Contains(words, "reserved") {
			t.Errorf("ur %s: %v\n%s", strings.Join(args, " "), err, words)
		}
	}
	_, domain, _ := strings.Cut(self.Ana.Address, "@")
	addresses := []string{"admin@" + domain, "postmaster@" + domain, "abuse@" + domain}
	self.Ana.requireAdminInbox(ctx, t, addresses[0], sidecar.MailAdminInboxAbsent, false)
	for _, address := range addresses {
		self.awaitReply(ctx, t, address, false)
	}

	words := self.askLaptop(ctx, t, &casePersonCard{Kind: sdk.SidecarApprovalKindRequest, Action: "alias_create", Reads: []string{"admin"}}, true, "id", "admin-create")
	if !strings.Contains(words, addresses[0]+" takes mail, and postmaster@ and abuse@ with it") {
		t.Errorf("ur id admin-create ends with %q", words)
	}
	// the inbox, what its receivers deposit in it, and what its Owners and Admins read of it
	self.signed("Ana's laptop", "repo_create", "repo_grant", "repo_grant")
	repoId := self.Ana.requireAdminInbox(ctx, t, addresses[0], sidecar.MailAdminInboxStanding, true)
	if after := len(self.Ana.book(t).Groups); after != groupCount {
		t.Errorf("making the admin inbox left %d groups more", after-groupCount)
	}
	letters := []*userMail5AdminLetter{}
	for _, address := range addresses {
		local, _, _ := strings.Cut(address, "@")
		letter := &userMail5AdminLetter{subject: "To the studio's " + local, body: self.Privacy.Canary("a letter to " + local), repoId: repoId}
		self.write(ctx, t, address, letter.subject, letter.body)
		self.allRead(ctx, t, repoId, letter.subject, "sam@"+userMail5Customers, letter.body, self.Ana)
		letters = append(letters, letter)
	}
	for _, person := range others {
		self.follow(ctx, t, person)
		if stranger := person.requireAdminInbox(ctx, t, addresses[0], sidecar.MailAdminInboxStanding, false); stranger != repoId {
			t.Errorf("%s's phone sees admin@ deliver to %s, not %s", person.Name, stranger, repoId)
		}
		for _, letter := range letters {
			person.requireNone(t, letter.subject)
		}
		if worldEvsAccess(person.Computer, repoId).Rights.Has(sidecar.AclEvsRead) {
			t.Errorf("%s, a member, may read the studio's admin inbox", person.Name)
		}
	}
	return letters
}

// Waits until the person's phone shows the network's admin inbox as far as state, holds what its Burner says of it to
// whether they read it, and answers the repo its mail goes to.
func (self *userMail5Person) requireAdminInbox(ctx context.Context, t testing.TB, address string, state sidecar.MailAdminInboxState, reads bool) sidecar.Id {
	t.Helper()
	var inbox *sidecar.MailAdminInbox
	userRecoveryWait(ctx, t, self.Name+"'s phone to show admin@ as "+string(state), func() (bool, error) {
		var err error
		if inbox, err = self.Phone.Mail(ctx, t).AdminInbox(ctx); err != nil {
			return false, err
		}
		return inbox.State == state && inbox.Reads == reads, fmt.Errorf("it is %s, read here %t", inbox.State, inbox.Reads)
	})
	answer, err := self.Phone.app.GetMail().Book().State()
	shown := &struct {
		AdminInbox *struct {
			Address string `json:"address"`
			State   string `json:"state"`
			Reads   bool   `json:"reads"`
		} `json:"admin_inbox"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), shown) != nil || shown.AdminInbox == nil {
		t.Fatalf("%s's Burner shows no admin inbox: %v", self.Name, err)
	}
	if shown.AdminInbox.Address != address || shown.AdminInbox.State != string(state) || shown.AdminInbox.Reads != reads {
		t.Errorf("%s's Burner shows admin@ as %+v, not %s and read here %t", self.Name, *shown.AdminInbox, state, reads)
	}
	return inbox.RepoId
}

// The words the Burner answers a person who checks admin@ with.
func requireUserMail5AdminReserved(t testing.TB, person *userMail5Person) {
	t.Helper()
	answer, err := person.Phone.app.GetMail().Book().CheckAddress("admin")
	checked := &userMail5Answer{}
	if err != nil || json.Unmarshal([]byte(answer), checked) != nil {
		t.Fatalf("checking admin@ was answered %q: %v", answer, err)
	}
	if !checked.Ok || checked.Available == nil || *checked.Available || checked.Reason != "reserved" || !strings.HasPrefix(checked.Address, "admin@") {
		t.Errorf("%s's Burner says of admin@: %s", person.Name, answer)
	}
}

// The app's answer to an act that would take a shared inbox's keys along.
type userMail5Held struct {
	Ok     bool   `json:"ok"`
	Denied bool   `json:"denied"`
	Code   string `json:"code"`
	Plan   struct {
		Inboxes []struct {
			RepoId sidecar.Id `json:"repo_id"`
			Inbox  string     `json:"inbox"`
			Keys   string     `json:"keys"`
			Holds  bool       `json:"holds"`
		} `json:"inboxes"`
	} `json:"plan"`
}

// Ana keeps a group she alone reads. The app Cleo would remove her with names that inbox, and not the one Cleo reads
// too, and holds the removal with the server asked for nothing, since nobody could read Ana's group again. `ur admin
// members remove` on Ana's laptop holds it alike.
func (self *userMail5Team) holdForLastReader(ctx context.Context, t testing.TB, cleo *userMail5Person) {
	t.Helper()
	self.makeGroup(ctx, t, userMail5Keepsake, false)
	keepsakeId, _ := self.group(ctx, t, self.Ana, userMail5Keepsake, self.Ana)
	self.follow(ctx, t, cleo)
	// Cleo signs in to the app, which asks the server as her
	space := newUserStart5EntryPhoneSpace(t, self.World)
	defer space.Close()
	space.GetApi().SetByJwt(strings.TrimPrefix(cleo.Member.Root, "Bearer "))
	cleo.Phone.app.Team().SetApi(space.GetApi())
	defer cleo.Phone.app.Team().SetApi(nil)
	answer, err := cleo.Phone.app.Team().RemoveMember(`{"member_id":"` + self.team.Owner.MemberId.String() + `"}`)
	held := &userMail5Held{}
	if err != nil || json.Unmarshal([]byte(answer), held) != nil || held.Ok || held.Denied || held.Code != "inbox_keys" {
		t.Fatalf("Cleo's app answered the removal of a group's last reader with %s: %v", answer, err)
	}
	named := false
	for _, inbox := range held.Plan.Inboxes {
		if inbox.RepoId == self.GroupId {
			t.Errorf("the removal names the group Cleo reads: %+v", inbox)
		}
		named = named || inbox.RepoId == keepsakeId && inbox.Keys == sidecar.InboxKeysNobody && inbox.Holds
	}
	if !named {
		t.Errorf("the removal does not name the group Ana alone reads: %s", answer)
	}
	// Ana types her own removal on her laptop, whose ur names the same inbox and asks nothing
	const command = "ur admin members remove"
	leaving := self.Laptop.Terminal(ctx, t, "admin", "members", "remove", self.team.Owner.MemberId.String())
	words, err := leaving.End()
	if err == nil || strings.Contains(words, "[y/N]") {
		t.Fatalf("%s of a group's last reader: %v\n%s", command, err, words)
	}
	notice := (&sidecar.InboxKeys{RepoId: keepsakeId, Inbox: protocol.RepoInbox_REPO_INBOX_GROUP, Keys: sidecar.InboxKeysNobody}).Notice()
	for _, want := range []string{notice, "nothing changed: a shared inbox named above would lose its keys", "--lose-inboxes"} {
		if !strings.Contains(words, want) {
			t.Errorf("%s does not say %q:\n%s", command, want, words)
		}
	}
	if strings.Contains(words, self.GroupId.String()+": nobody else reads it") {
		t.Errorf("%s says that nobody but Ana reads the group Cleo reads:\n%s", command, words)
	}
	self.closing.Screens().Showed("Ana's laptop", command, words)
	self.closing.Screens().Says("Ana's laptop", command, keepsakeId.String())
	if model.GetNetworkMember(ctx, server.Id(self.team.Owner.MemberId)) == nil {
		t.Fatal("a held removal ended Ana's membership at the server")
	}
}

// The key server answers Cleo's phone nothing yet, so the phone holds no key of the admin inbox and of the studio's record,
// both of which she reads as an Owner by now. Its app would not make Ana a member: their keys would go with Ana's reading
// of them, and the app says so of each.
func (self *userMail5Team) holdForAdminInbox(t testing.TB, cleo *userMail5Person, repoId sidecar.Id) {
	t.Helper()
	anaId := self.team.Owner.MemberId
	answer, err := cleo.Phone.app.Team().ChangeRole(`{"member_id":"` + anaId.String() + `","role":"member"}`)
	held := &userMail5Held{}
	if err != nil || json.Unmarshal([]byte(answer), held) != nil || held.Ok || held.Code != "inbox_keys" {
		t.Fatalf("Cleo's app answered the end of Ana's ownership, which takes the admin inbox's keys along, with %s: %v", answer, err)
	}
	want := map[sidecar.Id]string{repoId: "admin", self.team.RecordId(): sidecar.InboxKindRecord}
	if len(held.Plan.Inboxes) != len(want) {
		t.Errorf("Cleo's app does not say that the admin inbox %s and the record %s wait for their keys, and nothing else: %s", repoId, self.team.RecordId(), answer)
	}
	for _, inbox := range held.Plan.Inboxes {
		if want[inbox.RepoId] != inbox.Inbox || inbox.Keys != sidecar.InboxKeysWaiting || !inbox.Holds {
			t.Errorf("Cleo's app does not say that the %s %s waits for its keys: %s", want[inbox.RepoId], inbox.RepoId, answer)
		}
	}
	if role := cleo.Phone.app.Core().ConfigFollower().Client().State().Member(anaId).GetRole(); role != bridge.MemberRole_MEMBER_ROLE_OWNER {
		t.Errorf("a held role change left Ana %s", role)
	}
}

// Ana, whose laptop made the group, hands the studio to Cleo and leaves it. The group's address was hers to keep, so it
// takes no more mail, and what it held stays with the people who read it. The admin inbox was the studio's, so Cleo, who
// owns it now, reads what came to it before her.
func (self *userMail5Team) loseCreator(ctx context.Context, t testing.TB, cleo *userMail5Person, letters []*userMail5AdminLetter) {
	t.Helper()
	adminMail := func() {
		t.Helper()
		self.hear(ctx, t, cleo)
		for _, letter := range letters {
			self.allRead(ctx, t, letter.repoId, letter.subject, "sam@"+userMail5Customers, letter.body, cleo)
		}
	}
	self.holdForLastReader(ctx, t, cleo)
	keyless, err := self.World.T3().Api().AddFault(sidecart3.T3ApiFault{Service: WorldBlockGkm, PathPrefix: "/gkm/", Status: http.StatusServiceUnavailable,
		Match: userAskedBy(cleo.Phone.app.Core().Identity().ClientId)})
	if err != nil {
		t.Fatal(err)
	}
	defer keyless.Stop()
	// Ana goes once Cleo reads the studio's admin mail: until then Ana's devices alone hold its keys, and nobody could
	// give them to Cleo after
	departUserMailGroupCreator(t, ctx, self.World, self.team, self.Ana.Computer, cleo.Member, cleo.Computer, cleo.Phone.Mail(ctx, t), self.Address, func() {
		t.Helper()
		self.follow(ctx, t, cleo)
		self.holdForAdminInbox(t, cleo, letters[0].repoId)
		if keyless.Stop() == 0 {
			t.Error("Cleo's phone asked the key server for nothing")
		}
		adminMail()
	})
	self.signed("Ana's computer", "admin_set")
	self.signed("Cleo's computer", "admin_set", "member_revoke")
	self.awaitReply(ctx, t, self.Address, false)
	self.allRead(ctx, t, self.GroupId, userMail5Question, "sam@"+userMail5Customers, self.openedText(ctx, t, cleo, userMail5Question), cleo)
	adminMail()
}

// Hands the close the Team's network, what its mail drew and what its log holds.
func (self *userMail5Team) finish(ctx context.Context, t testing.TB, cleo *userMail5Person) {
	t.Helper()
	self.Privacy.Check(ctx, t)
	self.shareHeard(cleo)
	self.closing.expect(&caseNetwork{
		network: self.team.T3Network, client: cleo.Computer.Follower().Client(), deviceNames: self.deviceNames,
		draws:      map[string]int64{sidecar.QuotaMeterMx: self.mailByteCount, sidecar.QuotaMeterEvs: self.mailByteCount},
		statements: self.statements,
	})
	self.closing.finish(ctx, t)
	if !t.Failed() {
		self.run.Complete()
	}
}

// A group on Community is one person's on all their devices.
func runUserMail5Community(t *testing.T, bw *bwCase) {
	t.Helper()
	const household = "household"
	var privacy *userVariantPrivacy
	bw.inHome(t, func(settings *bwHomeSettings) {
		privacy = newUserVariantPrivacy(t)
	}, func(ctx context.Context, t testing.TB, _ *bwCase) {
		member := &WorldTeamMember{MemberId: bw.Network.MemberId()}
		laptop := &userMail5Person{Name: "Dana", Member: member, Phone: bw.Receiver, Address: bw.Address}
		phone := &userMail5Person{Name: "Dana", Member: member, Phone: bw.Handset, Address: bw.Address}
		dana := newCasePerson(bw.closing, "dana", nil)
		// the laptop keeps its requests to Dana in her vault, where her phone reads them
		for _, device := range []*bwApp{bw.Handset, bw.Receiver} {
			prepareUserBotFileRecord(ctx, t, device.app.Core())
		}
		request := map[string]any{"local_part": household, "display_name": "Household", "member_ids": []string{member.MemberId.String()}}
		made := laptop.act(t, "making a group", bw.Receiver.app.GetMail().Book().CreateGroup, request)
		if !made.Ok || made.RepoId == (sidecar.Id{}) || !slices.Equal(made.Added, []sidecar.Id{member.MemberId}) {
			t.Fatalf("the laptop made the group as %+v", made)
		}
		// both devices are on Dana's store, where a name is given once
		if taken := phone.act(t, "making the group again", bw.Handset.app.GetMail().Book().CreateGroup, request); taken.Ok || taken.Code != "MAIL_TAKEN" {
			t.Errorf("the phone made the laptop's group again: %+v", taken)
		}
		bw.statements = append(bw.statements, "repo_create by laptop", "repo_grant by laptop", "repo_grant by laptop")
		_, domain, _ := strings.Cut(bw.Address, "@")
		address := household + "@" + domain
		awaitUserMail5Reply(ctx, t, bw.World, bw.Dns, bw.settings, address, true)

		customers := bw.Domains.Get(t, userMail5Customers)
		sent := int64(0)
		write := func(to string, subject string, body string) {
			t.Helper()
			if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, &bwDelivery{
				From: customers.Address("sam"), To: []string{to},
				Message: &bwMessage{From: customers.Address("sam"), To: to, Subject: subject, Body: body, Signer: customers},
			}); err != nil {
				t.Fatalf("%q to %s: %v", subject, to, err)
			}
			sent += int64(len(body))
		}
		allRead := func(subject string, from string, body string) *sidecar.MailInboxMessage {
			t.Helper()
			return awaitUserMail5AllRead(ctx, t, bw.closing, bw.settings.Mail.Timeout, made.RepoId, subject, from, body, laptop, phone)
		}
		question := privacy.Canary("a customer's question")
		write(address, userMail5Question, question)
		allRead(userMail5Question, customers.Address("sam"), question)
		bw.Chaos(t)

		// both devices answer at the same moment
		answers := []*userMail5Reply{
			{person: laptop, subject: "Re: Friday, from the laptop", body: "It is free from noon."},
			{person: phone, subject: "Re: Friday, from the phone", body: "I can open it early."},
		}
		sendUserMail5AtOnce(ctx, t, address, answers...)
		for _, answer := range answers {
			allRead(answer.subject, bw.Address, answer.body)
		}
		if sends, err := model.FindSmtpSends(ctx, &smtpedgeservice.SmtpJoinKey{NetworkId: sidecar.Id(bw.Network.NetworkId)}); err != nil || len(sends) != 0 {
			t.Errorf("answering inside the network left %d records of mail sent: %v", len(sends), err)
		}

		// a custom address of the group, taken away again with Dana's yes on the phone
		mail := bw.Receiver.Mail(ctx, t)
		custom, err := mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: "studio", Group: household})
		if err != nil || custom == nil || !custom.Known || custom.MailboxRepoId != made.RepoId {
			t.Fatalf("make the group's custom address: %v (%+v)", err, custom)
		}
		awaitUserMail5Reply(ctx, t, bw.World, bw.Dns, bw.settings, custom.Address, true)
		write(custom.Address, "The rehearsal calendar", "Please send it to me.")
		if letter := allRead("The rehearsal calendar", customers.Address("sam"), "Please send it to me."); letter.Address != custom.Address {
			t.Errorf("the letter to the custom address landed at %q", letter.Address)
		}
		var pending *sidecar.ApprovalPendingError
		if err := mail.DeleteAlias(ctx, "studio", sidecar.MailConfigActionArgs{}); !errors.As(err, &pending) {
			t.Fatalf("taking the custom address away did not wait for Dana: %v", err)
		}
		if card := dana.approve(ctx, t, "phone", bw.Handset.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindRequest, Action: "alias_delete", Reads: []string{"studio"},
		}); card.ApprovalId.String() != pending.ApprovalId.String() {
			t.Errorf("Dana approved %s, not the request %s", card.ApprovalId, pending.ApprovalId)
		}
		userRecoveryWait(ctx, t, "the custom address to go", func() (bool, error) {
			err := mail.DeleteAlias(ctx, "studio", sidecar.MailConfigActionArgs{})
			return err == nil, err
		})
		awaitUserMail5Reply(ctx, t, bw.World, bw.Dns, bw.settings, custom.Address, false)
		requireUserMail5AdminReserved(t, phone)

		// admin@ comes to Dana's own mailbox once she makes it
		adminAddress := "admin@" + domain
		makeAdmin := func(person *userMail5Person) *userMail5Answer {
			t.Helper()
			return person.act(t, "making admin@", func(string) (string, error) {
				return person.Phone.app.GetMail().Book().CreateAdminInbox()
			}, map[string]any{})
		}
		laptop.requireAdminInbox(ctx, t, adminAddress, sidecar.MailAdminInboxAbsent, false)
		awaitUserMail5Reply(ctx, t, bw.World, bw.Dns, bw.settings, adminAddress, false)
		if taken := makeAdmin(laptop); !taken.Ok || taken.Address != adminAddress {
			t.Fatalf("the laptop made admin@ as %+v", taken)
		}
		mailboxId := laptop.requireAdminInbox(ctx, t, adminAddress, sidecar.MailAdminInboxStanding, true)
		for _, local := range []string{"admin", "postmaster", "abuse"} {
			awaitUserMail5Reply(ctx, t, bw.World, bw.Dns, bw.settings, local+"@"+domain, true)
			subject, body := "To the household's "+local, privacy.Canary("a letter to "+local)
			write(local+"@"+domain, subject, body)
			awaitUserMail5AllRead(ctx, t, bw.closing, bw.settings.Mail.Timeout, mailboxId, subject, customers.Address("sam"), body, laptop, phone)
		}

		// anybody else is a Team's to invite
		status, answer, err := bw.World.T3().Api().Call(ctx, http.MethodPost, "/network/member-invite", "Bearer "+bw.Credential,
			&model.CreateNetworkMemberInviteArgs{Email: "nia@" + userMail5Customers, Role: model.NetworkMemberRoleMember, ExpireDays: 7})
		if err != nil || !bytes.Contains(answer, []byte(model.TeamTierLimitKey)) || bytes.Contains(answer, []byte("invite_bearer")) {
			t.Errorf("Dana's Community network invited somebody: %d %s: %v", status, answer, err)
		}

		requireUserMailCommunity(ctx, t, bw)
		bw.draws[sidecar.QuotaMeterMx] = sent
		privacy.Check(ctx, t)
	}, userMail5Customers)
}
