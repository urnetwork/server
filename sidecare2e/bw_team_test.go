//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// Several inboxes behind one network's receivers, for the Block Wizard cases about mail to more than one of them
// (INTEGRATION.md's BW-3 and BW-4, and any later one).
//
//	hosted  a Team on team_mail: indexers: Ana, who owns it, Dana and Ben, each with a laptop, two tag:mail devices an
//	        IndexerSet designates for its mail, and where a case asks for it a group inbox the three read
//	store   a Community network has one member and no Team is one (§20.4), so the same receiver rule is asked of
//	        Dana's own network: her mailbox, and group inboxes of hers in place of the other people and their group
//
// Everything a case does goes through the handles both answer to: an inbox, one transaction to several of them with
// each reply, and Dana's choice on a sender from her message menu.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/protocol/bridge"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One inbox the network's receivers deliver to: a person's own, or a group's several people read.
type bwInbox struct {
	Name    string
	Address string
	RepoId  sidecar.Id
	Group   bool
	// a device that reads it
	Mail *sidecar.MailClient
	Evs  *sidecar.EvsClient
	// a Team member and their laptop, nil on Community
	Member *WorldTeamMember
	Laptop *sidecart3.T3Device
}

// The subjects the inbox lists, newest first.
func (self *bwInbox) Subjects(ctx context.Context) ([]string, error) {
	entries := []*sidecar.MailViewEntry{}
	if self.Group {
		page, err := self.Mail.ListAddress(ctx, self.Address, nil)
		if err != nil {
			return nil, err
		}
		entries = page.Entries
	} else {
		listed, err := listBwMessages(ctx, self.Mail, sidecar.MailFolderInbox)
		if err != nil {
			return nil, err
		}
		entries = listed
	}
	subjects := []string{}
	for _, entry := range entries {
		if entry.RepoId == self.RepoId && entry.Entry != nil {
			subjects = append(subjects, entry.Entry.GetSubject())
		}
	}
	return subjects, nil
}

type bwOffice struct {
	World   *World
	Domains bwDomains
	Dns     *WorldMailDns
	Dana    *bwInbox
	// Ana's and Ben's inboxes on a Team, as many as the case asks for
	Others []*bwInbox
	// The inbox they all read, nil where the case asks for none.
	Group *bwInbox

	run      *userVariantRun
	closing  *caseClose
	settings *bwMailSettings
	mail     *WorldMailSettings
	// the network's receivers, by the key each serves its sessions on
	receivers map[[sha256.Size]byte]string
	// who signs a deposit
	receiverIds []sidecar.Id
	draws       map[string]int64
	sent        int
	// the inboxes whose person has a block set
	blocked map[*bwInbox]bool
	// Dana's home on Community, and a Team's two receivers
	home     *bwHome
	indexers []*sidecart3.T3Device
	// a Team's network and its devices' names, for the close
	team        *WorldTeam
	deviceNames map[sidecar.Id]string
	statements  []string
}

type bwOfficeSettings struct {
	// How many inboxes beside Dana's, and whether a group inbox stands besides.
	OtherCount int
	Group      bool
	Domains    []string
	Mail       *WorldMailSettings
	Sender     *bwMailSettings
}

func defaultBwOfficeSettings(otherCount int, group bool, domains ...string) *bwOfficeSettings {
	return &bwOfficeSettings{
		OtherCount: otherCount, Group: group, Domains: domains, Mail: DefaultWorldMailSettings(), Sender: defaultBwMailSettings(),
	}
}

// Runs steps on several inboxes of the variant the environment names, then closes the case.
func runBwOffice(t *testing.T, caseId string, settings *bwOfficeSettings, steps func(ctx context.Context, t testing.TB, office *bwOffice)) {
	t.Helper()
	bw := newBwCase(t, caseId)
	office := &bwOffice{
		run: bw.run, closing: bw.closing, settings: settings.Sender, mail: settings.Mail, draws: bw.draws,
		receivers: map[[sha256.Size]byte]string{}, deviceNames: map[sidecar.Id]string{}, blocked: map[*bwInbox]bool{},
	}
	if bw.run.Variant == userVariantStore {
		bw.inHome(t, func(home *bwHomeSettings) {
			home.WithoutPhone, home.Mail, home.Sender = true, settings.Mail, settings.Sender
		}, func(ctx context.Context, t testing.TB, bw *bwCase) {
			office.openCommunity(ctx, t, bw, settings)
			steps(ctx, t, office)
			bw.statements = append(bw.statements, office.statements...)
		}, settings.Domains...)
		return
	}
	e2eTestEnv().Run(t, func(t testing.TB) {
		worldSettings := DefaultWorldSettings()
		worldSettings.NetworkCount, worldSettings.Blocks = 0, userMailWorldBlocks()
		// a block set is written in evs's second format
		worldSettings.SidecarYamlLines = append(worldSettings.SidecarYamlLines, "  format2: {enabled: true, percent: 100, purge: observe, drop: observe}")
		bwZones(settings.Domains...)(worldSettings)
		bw.closing.join(worldSettings)
		office.World = NewWorld(t, worldSettings)
		defer office.World.Close()
		ctx, cancel := office.World.StepContext(t.Context(), 5*time.Minute)
		defer cancel()
		office.Domains = serveBwDomains(t, office.World, settings.Sender, settings.Domains...)
		office.openTeam(ctx, t, settings)
		steps(ctx, t, office)
		office.orderMailRepos(ctx, t)
		// a hosted mailbox keeps what the MX took on evs
		office.draws[sidecar.QuotaMeterEvs] = max(1, office.draws[sidecar.QuotaMeterEvs])
		bw.closing.expect(&caseNetwork{
			network: office.team.T3Network, client: office.client(), deviceNames: office.deviceNames,
			draws: office.draws, statements: office.statements,
		})
		bw.closing.finish(ctx, t)
		if !t.Failed() {
			bw.run.Complete()
		}
	})
}

// The Team: its people, its two receivers and its inboxes, each one served and known before it answers.
func (self *bwOffice) openTeam(ctx context.Context, t testing.TB, settings *bwOfficeSettings) {
	t.Helper()
	world := self.World
	teamSettings := DefaultWorldTeamSettings()
	teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "studio", 1, []string{"mail"}
	teamSettings.Grants = []string{
		`{"src": ["autogroup:member"], "dst": ["mail:*"], "allow": ["listen", "send"]}`,
		`{"src": ["tag:mail"], "dst": ["sock:smtp/25/mx"], "allow": ["listen"]}`,
	}
	teamSettings.SidecarLimits["config_bases_per_min"] = 6000
	team, err := world.AddTeamNetwork(ctx, teamSettings)
	if err != nil {
		world.FailProgress(t, "create the studio", err, nil)
	}
	self.team = team
	owner := team.Owner.Devices()[0]
	self.named(owner, "Ana's laptop")
	self.statements = append(self.statements, "repo_create(directory) by Ana's laptop")
	// a client lets go of what stands before its last base but one, and each step below may save one
	hear := func() {
		t.Helper()
		if err := self.closing.hearLog(ctx, self.client()); err != nil {
			t.Fatalf("read the studio's log so far: %v", err)
		}
	}
	hear()
	if err := worldAgeNetwork(ctx, team.NetworkId, defaultWorldSmokeMailSettings().SenderNetworkAge); err != nil {
		t.Fatal(err)
	}
	openMailbox := func(person *bwInbox) {
		t.Helper()
		mail, alias := openUserEnc4Mailbox(ctx, t, world, person.Laptop, strings.ToLower(person.Name), self.mail)
		person.Mail, person.Address, person.RepoId = mail, alias.Address, alias.MailboxRepoId
		if person.Evs, err = person.Laptop.EvsClient(); err != nil {
			t.Fatal(err)
		}
		signer := " by " + person.Name + "'s laptop"
		if person.Member == team.Owner {
			self.statements = append(self.statements, "repo_create(mailcfg)"+signer)
		}
		self.statements = append(self.statements, "repo_create(vault)"+signer, "repo_create(mailbox)"+signer)
		hear()
	}
	// Ana turns the studio's mail on, and then sets who receives it
	people := []*bwInbox{{Name: "Ana", Member: team.Owner, Laptop: owner}}
	openMailbox(people[0])

	enroll := func(name string) *bwInbox {
		member, laptop := enrollUserTeam4Member(ctx, t, world, team, owner, name, bridge.MemberRole_MEMBER_ROLE_MEMBER)
		title := strings.ToUpper(name[:1]) + name[1:]
		self.named(laptop, title+"'s laptop")
		self.statements = append(self.statements, "member_admit by Ana's laptop", "sidecar_admit by Ana's laptop")
		hear()
		return &bwInbox{Name: title, Member: member, Laptop: laptop}
	}
	self.Dana = enroll("dana")
	if 1 < settings.OtherCount {
		people = append(people, enroll("ben"))
	}
	self.Others = people[:settings.OtherCount]

	indexers, err := team.AddTagged(ctx, owner, "mail", 2)
	if err != nil {
		t.Fatalf("admit the studio's two mail indexers: %v", err)
	}
	if _, err := userDecSaveHead(ctx, owner, func(head *sidecar.ConfigHead) (*sidecar.ConfigHead, error) {
		return userDecSettingsHead(owner, head, func(settings *protocol.ServiceSettings) {
			settings.TeamMail = protocol.TeamMailMode_TEAM_MAIL_MODE_INDEXERS
		})
	}); err != nil {
		t.Fatalf("have the studio's mail taken by its indexers alone: %v", err)
	}
	hear()
	self.indexers = indexers
	for index, indexer := range indexers {
		name := []string{"first indexer", "second indexer"}[index]
		self.named(indexer, name)
		self.receiverIds = append(self.receiverIds, indexer.Sidecar().Identity().SidecarId)
		self.statements = append(self.statements, "sidecar_admit by Ana's laptop")
	}
	for _, indexer := range indexers {
		designateUserMailIndexer(ctx, t, world, team, owner, indexer.Sidecar().Identity().SidecarId)
		self.statements = append(self.statements, "indexer_set by Ana's laptop")
		hear()
	}

	// each of the others turns their own mail on afterward, their mailbox made since the config's newest base: the
	// indexers owe it its mail from its creation on
	for _, person := range append(slices.Clone(people[1:]), self.Dana) {
		openMailbox(person)
	}
	if settings.Group {
		memberIds := []sidecar.Id{}
		for _, person := range append(slices.Clone(people), self.Dana) {
			memberIds = append(memberIds, person.Member.MemberId)
		}
		self.Group = self.openGroup(ctx, t, people[0], "bookings", memberIds...)
		// Dana reads it on her own laptop
		self.Group.Mail, self.Group.Evs = self.Dana.Mail, self.Dana.Evs
		hear()
	}

	spkiSha256s := [][]byte{}
	for _, indexer := range indexers {
		if _, err := world.InstallApprovalGate(ctx, indexer); err != nil {
			t.Fatal(err)
		}
		// a person's block set is hers: an indexer reads it with a receipt in its own record, which a daemon binds as it
		// starts to follow the network
		userDay4Record(ctx, t, indexer, false)
		mail, err := world.StartMail(ctx, indexer, true, self.mail)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := world.AwaitMailReceiver(ctx, indexer, mail, self.mail); err != nil {
			t.Fatal(err)
		}
		key, err := indexer.Sidecar().TlsDeviceKey()
		if err != nil {
			t.Fatal(err)
		}
		spki := key.SpkiSha256()
		self.receivers[spki] = self.deviceNames[indexer.Sidecar().Identity().SidecarId]
		spkiSha256s = append(spkiSha256s, spki[:])
	}
	_, domain, _ := strings.Cut(self.Dana.Address, "@")
	if self.Dns, err = world.AwaitMailDns(ctx, domain, spkiSha256s, nil); err != nil {
		t.Fatal(err)
	}
	self.awaitKnown(ctx, t)
}

// Dana's own network on Community: her mailbox, and group inboxes of hers in the others' places.
func (self *bwOffice) openCommunity(ctx context.Context, t testing.TB, bw *bwCase, settings *bwOfficeSettings) {
	t.Helper()
	core := bw.Receiver.app.Core()
	self.home, self.World, self.Domains, self.Dns = bw.bwHome, bw.World, bw.Domains, bw.Dns
	self.Dana = &bwInbox{Name: "Dana", Address: bw.Address, RepoId: bw.Receiver.MailboxId(t), Mail: bw.Receiver.Mail(ctx, t), Evs: core.EvsClient()}
	key, err := core.TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	self.receivers[key.SpkiSha256()] = "laptop"
	self.receiverIds = []sidecar.Id{bw.Receiver.sidecarId}
	for _, name := range []string{"club", "choir"}[:settings.OtherCount] {
		self.Others = append(self.Others, self.openGroup(ctx, t, self.Dana, name, bw.Network.MemberId()))
	}
	if settings.Group {
		self.Group = self.openGroup(ctx, t, self.Dana, "household", bw.Network.MemberId())
	}
	self.awaitKnown(ctx, t)
}

// A laptop makes its person's vault and mailbox side by side, so either may come first in the log: the statements say
// which did.
func (self *bwOffice) orderMailRepos(ctx context.Context, t testing.TB) {
	t.Helper()
	client := self.client()
	if err := self.closing.hearLog(ctx, client); err != nil {
		t.Fatal(err)
	}
	entries := []*sidecar.BridgeConfigEntry{}
	for _, heard := range self.closing.heardEntries(client, client.Pin().GetVersion()) {
		entries = append(entries, heard.BridgeConfigEntry)
	}
	seen := map[sidecar.Id]bool{}
	for _, create := range bwRepoCreates(t, entries) {
		if create.Kind != protocol.RepoKind_REPO_KIND_MAILBOX && create.Kind != protocol.RepoKind_REPO_KIND_VAULT || seen[create.Signer] {
			continue
		}
		seen[create.Signer] = true
		name := self.deviceNames[create.Signer]
		vault := slices.Index(self.statements, "repo_create(vault) by "+name)
		if create.Kind == protocol.RepoKind_REPO_KIND_MAILBOX && 0 <= vault && vault+1 < len(self.statements) {
			slices.Reverse(self.statements[vault : vault+2])
		}
	}
}

func (self *bwOffice) named(device *sidecart3.T3Device, name string) {
	self.deviceNames[device.Sidecar().Identity().SidecarId] = name
}

// A group inbox owner makes, which each of memberIds reads, its maker the first of them.
func (self *bwOffice) openGroup(ctx context.Context, t testing.TB, owner *bwInbox, name string, memberIds ...sidecar.Id) *bwInbox {
	t.Helper()
	repo, err := mailCreateGroup(ctx, owner.Mail, name, memberIds[0], self.mail)
	if err != nil {
		t.Fatalf("make the group inbox %s: %v", name, err)
	}
	signer := " by laptop"
	if owner.Laptop != nil {
		signer = " by " + self.deviceNames[owner.Laptop.Sidecar().Identity().SidecarId]
	}
	self.statements = append(self.statements, "repo_create"+signer, "repo_grant"+signer, "repo_grant"+signer)
	for index, memberId := range memberIds[1:] {
		if err := owner.Mail.AddGroupMember(ctx, name, memberId); err != nil {
			t.Fatalf("add member %d to %s: %v", index+2, name, err)
		}
		self.statements = append(self.statements, "repo_grant"+signer)
	}
	inbox := &bwInbox{Name: name, RepoId: repo.RepoId(), Group: true, Mail: owner.Mail, Evs: owner.Evs}
	awaitBw(ctx, t, self.mail.Timeout, "the group inbox "+name, func() error {
		groups, err := owner.Mail.Groups(ctx)
		if err != nil {
			return err
		}
		for _, group := range groups {
			if group.RepoId == inbox.RepoId && group.Known {
				inbox.Address = group.Address
				return nil
			}
		}
		return fmt.Errorf("none of %d groups is it", len(groups))
	})
	return inbox
}

func (self *bwOffice) inboxes() []*bwInbox {
	inboxes := append([]*bwInbox{self.Dana}, self.Others...)
	if self.Group != nil {
		inboxes = append(inboxes, self.Group)
	}
	return inboxes
}

// Waits until every receiver knows every address: each reads the network's aliases when it next looks for one.
func (self *bwOffice) awaitKnown(ctx context.Context, t testing.TB) {
	t.Helper()
	for _, inbox := range self.inboxes() {
		self.AwaitReply(ctx, t, "nobody@mta.sender.example", inbox, "250 ")
	}
}

// Waits until every one of the network's receivers answers RCPT from from to inbox with reply, or what starts with it.
// Nothing is sent.
func (self *bwOffice) AwaitReply(ctx context.Context, t testing.TB, from string, inbox *bwInbox, reply string) {
	t.Helper()
	waiting := maps.Clone(self.receivers)
	awaitBw(ctx, t, self.mail.Timeout, fmt.Sprintf("every receiver to answer %s to %s with %q", from, inbox.Name, reply), func() error {
		mta, err := self.dial(ctx)
		if err != nil {
			return err
		}
		defer mta.Close()
		replies, err := mta.Begin(from, inbox.Address)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(replies[0].String(), reply) {
			return fmt.Errorf("the %s answered %s%s", self.receivers[mta.Receiver], replies[0], self.blockSetsOf(ctx, inbox))
		}
		delete(waiting, mta.Receiver)
		if len(waiting) != 0 {
			return fmt.Errorf("%d receivers are not asked yet", len(waiting))
		}
		return nil
	})
}

// The block set the Team's receivers hold for inbox and the one its person wrote, for a failure that turns on them.
func (self *bwOffice) blockSetsOf(ctx context.Context, inbox *bwInbox) string {
	if inbox.Laptop == nil {
		return ""
	}
	text := strings.Builder{}
	written, err := inbox.Mail.BlockPublicationForTest(ctx)
	if err != nil || written == nil {
		return fmt.Sprintf("; no set is written (%v)", err)
	}
	fmt.Fprintf(&text, "; set %d is written for", written.Version)
	for _, receiverId := range written.Receivers {
		fmt.Fprintf(&text, " the %s", self.deviceNames[receiverId])
	}
	for _, indexer := range self.indexers {
		mail, err := indexer.Sidecar().Mail()
		if err != nil {
			continue
		}
		version := uint64(0)
		if held := mail.BlockSetForTest(inbox.RepoId); held != nil {
			version = held.Version
		}
		fmt.Fprintf(&text, ", the %s holds %d (%s)", self.deviceNames[indexer.Sidecar().Identity().SidecarId], version, mail.BlockProblemForTest(written.Repo))
	}
	return text.String()
}

// A sender's connection, each from the next of the senders' addresses.
func (self *bwOffice) dial(ctx context.Context) (*bwMta, error) {
	source := self.settings.SourceAddresses[self.sent%len(self.settings.SourceAddresses)]
	self.sent += 1
	return openBwMta(ctx, self.World, self.Dns, source, self.settings)
}

// One message in one transaction: what each recipient was answered, and what the message's end was, "" where every
// recipient was refused and so no byte of it was sent. chunkByteCount sends it by BDAT, 0 by DATA.
func (self *bwOffice) Send(ctx context.Context, t testing.TB, from string, message *bwMessage, chunkByteCount int, to ...*bwInbox) ([]string, string) {
	t.Helper()
	content, err := message.Bytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mta, err := self.dial(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer mta.Close()
	addresses := []string{}
	for _, inbox := range to {
		addresses = append(addresses, inbox.Address)
	}
	answers, err := mta.Begin(from, addresses...)
	if err != nil {
		t.Fatalf("%q: %v", message.Subject, err)
	}
	replies, taken := []string{}, false
	for _, answer := range answers {
		replies = append(replies, answer.String())
		taken = taken || answer.Is(250)
	}
	if !taken {
		return replies, ""
	}
	end := mta.End
	if 0 < chunkByteCount {
		end = func(content []byte) (*sidecartest.MailReply, error) { return mta.EndChunks(content, chunkByteCount) }
	}
	reply, err := end(content)
	if err != nil {
		t.Fatalf("%q: the message's end: %v", message.Subject, err)
	}
	if reply.Is(250) {
		self.draws[sidecar.QuotaMeterMx] += int64(len(message.Body))
	}
	return replies, reply.String()
}

// Holds one transaction's replies to want, each a whole reply or what one starts with, and its end to wantEnd.
func (self *bwOffice) RequireSend(ctx context.Context, t testing.TB, from string, message *bwMessage, to []*bwInbox, want []string, wantEnd string) {
	t.Helper()
	self.requireSend(ctx, t, from, message, 0, to, want, wantEnd)
}

func (self *bwOffice) requireSend(ctx context.Context, t testing.TB, from string, message *bwMessage, chunkByteCount int, to []*bwInbox, want []string, wantEnd string) {
	t.Helper()
	replies, end := self.Send(ctx, t, from, message, chunkByteCount, to...)
	for index, inbox := range to {
		if !strings.HasPrefix(replies[index], want[index]) {
			t.Errorf("%q: RCPT to %s was answered %q, not %q", message.Subject, inbox.Name, replies[index], want[index])
		}
	}
	if !strings.HasPrefix(end, wantEnd) || wantEnd == bwReplyBlocked && end != bwReplyBlocked {
		t.Errorf("%q: the message's end was answered %q, not %q", message.Subject, end, wantEnd)
	}
}

// Waits until each inbox lists subject.
func (self *bwOffice) AwaitHeld(ctx context.Context, t testing.TB, subject string, inboxes ...*bwInbox) {
	t.Helper()
	for _, inbox := range inboxes {
		awaitBw(ctx, t, self.mail.Timeout, fmt.Sprintf("%q in %s's inbox", subject, inbox.Name), func() error {
			subjects, err := inbox.Subjects(ctx)
			if err == nil && !slices.Contains(subjects, subject) {
				err = fmt.Errorf("it holds %q", subjects)
			}
			return err
		})
	}
}

// Holds inbox to none of subjects.
func (self *bwOffice) RequireNotHeld(ctx context.Context, t testing.TB, inbox *bwInbox, subjects ...string) {
	t.Helper()
	held, err := inbox.Subjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, subject := range subjects {
		if slices.Contains(held, subject) {
			t.Errorf("%s's inbox holds %q", inbox.Name, subject)
		}
	}
}

// The deposits the network's receivers have made into inbox.
func (self *bwOffice) Deposits(ctx context.Context, t testing.TB, inbox *bwInbox) int {
	t.Helper()
	count := 0
	for _, receiverId := range self.receiverIds {
		count += countOfflineMailDeposits(t, ctx, inbox.Evs.Repo(inbox.RepoId), receiverId, nil)
	}
	return count
}

// Blocks the sender of the newest message under subject from inbox's message menu, and answers the card it was done on.
func (self *bwOffice) Block(ctx context.Context, t testing.TB, inbox *bwInbox, subject string) *sidecar.MailBlockCard {
	t.Helper()
	var messageId sidecar.Id
	awaitBw(ctx, t, self.mail.Timeout, fmt.Sprintf("%q in %s's inbox", subject, inbox.Name), func() error {
		entries, err := listBwMessages(ctx, inbox.Mail, sidecar.MailFolderInbox)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.RepoId == inbox.RepoId && entry.Entry.GetSubject() == subject {
				messageId, err = sidecar.IdFromBytes(entry.Entry.GetId())
				return err
			}
		}
		return errors.New("it is not there")
	})
	awaitBw(ctx, t, self.mail.Timeout, inbox.Name+"'s laptop to hear that evs takes the second format", func() error {
		if !inbox.Evs.Format2Admitted() {
			return errors.New("it has not")
		}
		return nil
	})
	batch, err := inbox.Mail.BlockSender(ctx, messageId)
	if err != nil || len(batch.Cards) != 1 {
		t.Fatalf("%s's card for the sender of %q: %v (%+v)", inbox.Name, subject, err, batch)
	}
	card := batch.Cards[0]
	if err := inbox.Mail.DecideBlock(ctx, card.Key, "block"); err != nil {
		t.Fatalf("%s blocks %s: %v", inbox.Name, card.Key, err)
	}
	if done, err := inbox.Mail.FinishBlockBatch(ctx); err != nil || !done.Done {
		t.Fatalf("%s's Done on %s: %v (%+v)%s", inbox.Name, card.Key, err, done, self.indexersOf(ctx, inbox))
	}
	if inbox.Laptop != nil && !self.blocked[inbox] {
		signer := " by " + self.deviceNames[inbox.Laptop.Sidecar().Identity().SidecarId]
		self.statements = append(self.statements, "repo_create(secret)"+signer, "evs_share"+signer, "evs_share"+signer)
	} else if !self.blocked[inbox] {
		self.statements = append(self.statements, "repo_create(secret) by laptop")
	}
	self.blocked[inbox] = true
	return card
}

// The network's mail indexers as inbox's laptop reads them, for a failure that turns on them.
func (self *bwOffice) indexersOf(ctx context.Context, inbox *bwInbox) string {
	if inbox.Laptop == nil {
		return ""
	}
	text := strings.Builder{}
	for _, indexer := range inbox.Laptop.Follower().VerifiedState().Indexers() {
		services, err := indexer.OpenServices(userEnc4ConfigKeys(ctx, inbox.Laptop))
		fmt.Fprintf(&text, "\n%s, store %t: %v (%v)", self.deviceNames[indexer.SidecarId], indexer.Store, services, err)
	}
	status, err := inbox.Mail.Status(ctx)
	if err == nil {
		fmt.Fprintf(&text, "\nits mail tells who indexes: %t", status.MailIndexerKnown)
	}
	return text.String()
}

// What inbox's person has before them of a card: whose mail it is, by its name and its address or list.
func (self *bwOffice) ShowCard(inbox *bwInbox, card *sidecar.MailBlockCard) {
	device := "laptop"
	if inbox.Laptop != nil {
		device = self.deviceNames[inbox.Laptop.Sidecar().Identity().SidecarId]
	}
	_, sender, _ := strings.Cut(card.Key, ":")
	self.closing.Screens().Showed(device, "block "+card.Key, card.Name+"\n"+sender)
	self.closing.Screens().Says(device, "block "+card.Key, sender)
}

// Another address of a person's, whose mail their one mailbox takes.
func (self *bwOffice) AddAddress(ctx context.Context, t testing.TB, inbox *bwInbox, localPart string) *bwInbox {
	t.Helper()
	alias, err := inbox.Mail.CreateAlias(ctx, &sidecar.MailAliasCreateArgs{LocalPart: localPart})
	if err != nil || alias == nil || !alias.Known || alias.MailboxRepoId != inbox.RepoId {
		t.Fatalf("make %s's address %s: %v (%+v)", inbox.Name, localPart, err, alias)
	}
	added := *inbox
	added.Name, added.Address = inbox.Name+" at "+localPart, alias.Address
	return &added
}

// Waits until every receiver answers the end of message, sent from from to inbox alone, with reply. Each try sends it.
func (self *bwOffice) AwaitEnd(ctx context.Context, t testing.TB, from string, message *bwMessage, inbox *bwInbox, reply string) {
	t.Helper()
	content, err := message.Bytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	waiting := maps.Clone(self.receivers)
	awaitBw(ctx, t, self.mail.Timeout, fmt.Sprintf("every receiver to answer %q to %s with %q", message.Subject, inbox.Name, reply), func() error {
		mta, err := self.dial(ctx)
		if err != nil {
			return err
		}
		defer mta.Close()
		replies, err := mta.Begin(from, inbox.Address)
		if err != nil || !replies[0].Is(250) {
			return fmt.Errorf("RCPT was answered %v (%v)", replies, err)
		}
		if waiting[mta.Receiver] == "" {
			return fmt.Errorf("%d receivers are not asked yet", len(waiting))
		}
		answer, err := mta.End(content)
		if err != nil {
			return err
		}
		if answer.String() != reply {
			return fmt.Errorf("the %s answered %s", self.receivers[mta.Receiver], answer)
		}
		delete(waiting, mta.Receiver)
		if len(waiting) != 0 {
			return fmt.Errorf("%d receivers are not asked yet", len(waiting))
		}
		return nil
	})
}

// Holds the network's log to one block set for each of the people who blocked anybody, and each to its own person's
// devices and the receivers: nobody else's device may read it, so none can tell whom they blocked, or that they did.
func (self *bwOffice) RequireBlockSets(t testing.TB, people ...*bwInbox) {
	t.Helper()
	acl, err := self.state().Acl()
	if err != nil {
		t.Fatal(err)
	}
	sets := map[sidecar.Id]sidecar.Id{}
	for _, repoId := range acl.RepoIds() {
		repo := acl.Repo(repoId)
		if repo.GetKind() != protocol.RepoKind_REPO_KIND_SECRET {
			continue
		}
		memberId, err := sidecar.IdFromBytes(repo.GetOwnerMemberId())
		if err != nil {
			t.Fatalf("a block set that is no member's: %v", err)
		}
		if _, held := sets[memberId]; held {
			t.Error("one person has two block sets")
		}
		sets[memberId] = repoId
	}
	if len(sets) != len(people) {
		t.Errorf("the network has %d block sets, not %d", len(sets), len(people))
	}
	for _, person := range people {
		if person.Member == nil {
			continue
		}
		repoId, held := sets[person.Member.MemberId]
		if !held {
			t.Errorf("%s has no block set", person.Name)
			continue
		}
		for _, other := range append([]*bwInbox{self.Dana}, self.Others...) {
			if reads := worldEvsAccess(other.Laptop, repoId).Rights.Has(sidecar.AclEvsRead); reads != (other.Member == person.Member) {
				t.Errorf("%s's laptop may read %s's block set: %t", other.Name, person.Name, reads)
			}
		}
	}
}

// The network's log as Dana's laptop verifies it.
func (self *bwOffice) state() *sidecar.ConfigState {
	if self.team != nil {
		return self.Dana.Laptop.Follower().Client().State()
	}
	return self.client().State()
}

// Who read the network's log from its first entry on, as the close does.

func (self *bwOffice) client() *sidecar.ConfigClient {
	if self.team != nil {
		// the owner's laptop signed the log's first entry, and the others joined after it
		return self.team.Owner.Devices()[0].Follower().Client()
	}
	return self.home.Receiver.app.Core().ConfigFollower().Client()
}

// Holds what the other people's laptops and the receivers logged to nothing that names a sender Dana blocked.
func (self *bwOffice) RequireUnnamed(t testing.TB, list *bwList, address string) {
	t.Helper()
	if self.team == nil {
		// one person's network has no other person's device, and the close reads its log for the planted names
		return
	}
	devices := slices.Clone(self.indexers)
	for _, other := range self.Others {
		devices = append(devices, other.Laptop)
	}
	capture := self.World.T3().Net().Capture()
	for _, device := range devices {
		lines := capture.Bodies(sidecartest.PrivacyClassLog, "sidecar "+device.Name)
		for _, line := range lines {
			for _, name := range []string{list.Name, list.Id, list.From, list.Bounce, address} {
				if strings.Contains(strings.ToLower(string(line)), strings.ToLower(name)) {
					t.Errorf("the %s's log names %s", self.deviceNames[device.Sidecar().Identity().SidecarId], name)
				}
			}
		}
		if len(lines) == 0 {
			t.Errorf("no log of the %s was kept to read", self.deviceNames[device.Sidecar().Identity().SidecarId])
		}
	}
}

// A run with chaos loses the MX's edge between two of the case's sessions.
func (self *bwOffice) Chaos(t testing.TB) {
	t.Helper()
	restartBwEdge(t, self.run, self.World)
}
