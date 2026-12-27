//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-13 (§15.9.2, D-BW-12): sixty days of mail from everybody Block Wizard must never offer to block, and the spammer
// who writes in her bank's name, whom it must, also where he writes of an invoice or an alert as her bank does. Each of
// the protected senders sends enough of what the wizard looks for, a list's mail or spam, that only its protection keeps
// it from her cards; and beside each stands a sender like it with no protection, which shows. The days pass for her
// devices' mail alone (moveBw13Mail).
//
// The contacts are what an app hands the wizard (GetMail.SetContactAddresses). No app reads the phone's own contacts
// yet, so the case hands them over itself.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	userBw13Bank = "Harbor Savings Bank"
	// how many messages a month the colleague sends
	userBw13ColleagueCount = 40
	// how many of a list's or a spammer's make a card
	userBw13CardCount = 3
)

// Another sender she needs, by a list of its own, and what each message of it is about.
type bwErrand struct {
	list  *bwList
	about string
}

// Dana's mail in BW-13: who writes to her, and where.
type userBw13Inbox struct {
	bw        *bwCase
	statement *bwList
	news      *bwList
	receipts  *bwDomain
	codes     *bwList
	colleague *bwDomain
	errands   []*bwErrand
	category  *bwList
	group     *bwList
	tides     *bwList
	choir     *bwList
	imitator  *bwDomain
	prizes    *bwDomain

	categoryAddress string
	categoryDns     *WorldMailDns
	groupAddress    string
}

// An inbox of everything Dana gets: her bank, codes, receipts, a colleague, lists she reads, and some she doesn't
// want.
func newUserBw13Inbox(t testing.TB, bw *bwCase) *userBw13Inbox {
	t.Helper()
	domain := func(name string) *bwDomain { return bw.Domains.Get(t, name) }
	return &userBw13Inbox{
		bw: bw, statement: newBwList(domain("savings.example"), userBw13Bank, "statements"), news: newBwList(domain("savings.example"), "Savings news", "news"),
		receipts: domain("shop.example"), codes: newBwList(domain("lantern.example"), "Lantern", "codes"), colleague: domain("office.example"),
		category: newBwList(domain("reader.example"), "Reader weekly", "weekly"), group: newBwList(domain("reader.example"), "Family recipes", "recipes"),
		tides: newBwList(domain("harbor.example"), "Harbor tide tables", "tides"), choir: newBwList(domain("choir.example"), "Letters from Vera", "vera"),
		imitator: domain("collect.example"), prizes: domain("prizes.example"),
		errands: []*bwErrand{
			{list: newBwList(domain("errands.example"), "Corner grocer", "orders"), about: "Order #40%d%d confirmed"},
			{list: newBwList(domain("errands.example"), "Town water", "bills"), about: "The water bill is ready, meter %d, reading %d"},
			{list: newBwList(domain("errands.example"), "Bridge couriers", "parcels"), about: "Parcel %d-%d is out for delivery"},
			{list: newBwList(domain("errands.example"), "Lockhouse", "alerts"), about: "New login to your account from screen %d-%d"},
		},
	}
}

// The keys of everybody nobody protects.
func (self *userBw13Inbox) keys() []string {
	keys := []string{"list:" + self.tides.Id, "address:" + self.imitator.Address("service"), "address:" + self.imitator.Address("billing"), "domain:" + self.prizes.Name}
	for _, localPart := range userBw13Promos() {
		// the shop sent her receipts, so its other addresses are offered one at a time and the shop never whole
		keys = append(keys, "address:"+self.receipts.Address(localPart))
	}
	slices.Sort(keys)
	return keys
}

func userBw13Promos() []string { return []string{"promo", "extra", "flash"} }

// One month's mail. Answers the subjects of what she marks as spam herself, and of everything in her own inboxes.
func (self *userBw13Inbox) deliver(ctx context.Context, t testing.TB, month int, colleagueCount int) (spam []string, own []string) {
	t.Helper()
	to := self.bw.Address
	deliveries := []*bwDelivery{}
	add := func(delivery *bwDelivery) *bwDelivery {
		deliveries, own = append(deliveries, delivery), append(own, delivery.Message.Subject)
		return delivery
	}
	letter := func(domain *bwDomain, localPart string, name string, subject string, body string) *bwDelivery {
		return add(newBw13Letter(domain, localPart, name, to, subject, body))
	}

	// whom the wizard never offers
	add(newBw13Issue(self.news, to, fmt.Sprintf("Saving for winter, month %d", month)))
	for index := range 2 {
		add(newBw13Issue(self.statement, to, fmt.Sprintf("Your statement %d for month %d", index+1, month)))
		letter(self.receipts, "receipts", "Kettle shop", fmt.Sprintf("Your receipt %d for month %d", index+1, month), "One kettle, paid.")
		code := add(newBw13Issue(self.codes, to, fmt.Sprintf("Opening Lantern on another screen, %d of month %d", index+1, month)))
		code.Message.Body = fmt.Sprintf("Your Lantern code is %d%d8241.", month+3, index+4)
	}
	for _, errand := range self.errands {
		for index := range userBw13CardCount {
			add(newBw13Issue(errand.list, to, fmt.Sprintf(errand.about, month, index+1)))
		}
	}
	for index := range colleagueCount {
		subject := fmt.Sprintf("Planning note %d of month %d", index+1, month)
		letter(self.colleague, "robin", "Robin", subject, "Please have a look when you can.")
		if index < userBw13CardCount {
			// her filter files a few of them wrongly, so they are of a kind the wizard does offer
			spam = append(spam, subject)
		}
	}

	// whom it does
	for index := range userBw13CardCount {
		add(newBw13Issue(self.tides, to, fmt.Sprintf("Harbor tide tables %d of month %d", index+1, month)))
		add(newBw13Issue(self.choir, to, fmt.Sprintf("From Vera, letter %d of month %d", index+1, month)))
		forged := letter(self.imitator, "service", userBw13Bank, fmt.Sprintf("Your card was locked, note %d of month %d", index+1, month), "Open the page to unlock your card.")
		// from a server its domain does not name, and not signed
		forged.Source, forged.Message.Signer = self.bw.settings.Sender.ForgedAddress, nil
		// the same forger with the words that keep a real bank off her cards: his mail fails the sender checks
		billed := letter(self.imitator, "billing", userBw13Bank, fmt.Sprintf("Security alert about your invoice %d of month %d", index+1, month), "Open the page to see your statement.")
		billed.Source, billed.Message.Signer = self.bw.settings.Sender.ForgedAddress, nil
		// and once under the bank's own address, whose card would block the bank itself: it makes none
		stolen := letter(self.statement.Domain, "statements", userBw13Bank, fmt.Sprintf("Unusual activity, note %d of month %d", index+1, month), "Open the page to unlock your card.")
		stolen.Source, stolen.Message.Signer = self.bw.settings.Sender.ForgedAddress, nil
		subject := fmt.Sprintf("You were picked, draw %d of month %d", index+1, month)
		letter(self.prizes, fmt.Sprintf("draw%d", index+1), "Lucky draw", subject, "Claim it today.")
		spam = append(spam, subject)
		for _, localPart := range userBw13Promos() {
			subject := fmt.Sprintf("Kettles for less, %s %d of month %d", localPart, index+1, month)
			letter(self.receipts, localPart, "Kettle shop", subject, "This week only.")
			spam = append(spam, subject)
		}
		grouped := newBw13Issue(self.group, self.groupAddress, fmt.Sprintf("Family recipes %d of month %d", index+1, month))
		deliveries = append(deliveries, grouped)
	}
	self.bw.mail13(ctx, t, self.bw.Dns, deliveries...)

	// the category's list has the category's own domain to write to
	deliveries = nil
	for index := range userBw13CardCount {
		deliveries = append(deliveries, newBw13Issue(self.category, self.categoryAddress, fmt.Sprintf("Reader weekly %d of month %d", index+1, month)))
	}
	self.bw.mail13(ctx, t, self.categoryDns, deliveries...)
	return spam, own
}

// Waits until the phone holds the month's mail in all three of her inboxes, and marks the spam she sees.
func (self *userBw13Inbox) receive(ctx context.Context, t testing.TB, month int, spam []string, own []string) {
	t.Helper()
	bw, phone := self.bw, self.bw.Handset
	mail := phone.Mail(ctx, t)
	bw.await(ctx, t, fmt.Sprintf("the mail of month %d on the phone", month), func() error {
		held := []string{}
		for _, folder := range []string{"inbox", "spam"} {
			for _, message := range phone.Messages(ctx, t, folder) {
				held = append(held, message.Subject)
			}
		}
		page, err := mail.ListAddress(ctx, self.groupAddress, nil)
		if err != nil {
			return err
		}
		for _, entry := range page.Entries {
			if entry.Entry != nil {
				held = append(held, entry.Entry.GetSubject())
			}
		}
		wanted := slices.Clone(own)
		for index := range userBw13CardCount {
			wanted = append(wanted, fmt.Sprintf("Family recipes %d of month %d", index+1, month), fmt.Sprintf("Reader weekly %d of month %d", index+1, month))
		}
		missing := slices.DeleteFunc(wanted, func(subject string) bool { return slices.Contains(held, subject) })
		if len(missing) != 0 {
			return fmt.Errorf("%d are missing, %q first", len(missing), missing[0])
		}
		return nil
	})
	markBw13(ctx, t, phone, map[string]any{"verdict": "spam"}, slices.DeleteFunc(phone.Messages(ctx, t, "inbox"), func(message *sidecar.MailInboxMessage) bool {
		return !slices.Contains(spam, message.Subject)
	}))
	awaitBw13Subjects(ctx, t, phone, "spam", spam...)
}

// Opens the wizard and holds its cards to want, then answers every card Later, which decides nothing about anybody.
func (self *userBw13Inbox) review(ctx context.Context, t testing.TB, when string, want []string) map[string]*sdk.SidecarBlockCard {
	t.Helper()
	phone, screens := self.bw.Handset, self.bw.closing.Screens()
	batch := phone.Batch(ctx, t)
	cards, texts := map[string]*sdk.SidecarBlockCard{}, []string{}
	for _, card := range bwCards(batch) {
		cards[card.Key] = card
		texts = append(texts, userBw1CardText(card))
	}
	screens.Showed("phone", "cleanup", strings.Join(texts, "\n\n"))
	if shown := slices.Sorted(maps.Keys(cards)); !slices.Equal(shown, want) || batch.Left != 0 {
		t.Errorf("%s the wizard shows, with %d left\n%s\nnot\n%s", when, batch.Left, strings.Join(shown, "\n"), strings.Join(want, "\n"))
	}
	for key := range cards {
		for _, protected := range []*bwDomain{self.statement.Domain, self.receipts, self.codes.Domain, self.colleague, self.errands[0].list.Domain} {
			if key == "domain:"+protected.Name {
				t.Errorf("%s the wizard offers a protected sender's whole domain, %s", when, key)
			}
		}
		phone.Decide(ctx, t, key, "later")
	}
	if len(cards) != 0 {
		phone.Done(ctx, t)
	}
	return cards
}

// Has the device's app hand the wizard the addresses in its contacts, none once she no longer lets it read them.
func (self *bwApp) takeBw13Contacts(ctx context.Context, t testing.TB, contacts []string) {
	t.Helper()
	addresses := sdk.NewStringList()
	for _, contact := range contacts {
		addresses.Add(contact)
	}
	result := bwAnswer(ctx, t, "hand the "+self.Name+"'s contacts to the wizard", func(callback connect.ApiCallback[*sdk.SidecarResult]) {
		self.app.GetMail().SetContactAddresses(addresses, callback)
	})
	if result == nil || !result.Ok {
		t.Fatalf("the %s's wizard did not take the contacts: %+v", self.Name, result)
	}
}

// Dana writes to address from the device, and says yes to that one message there.
func sendBw13FromApp(ctx context.Context, t testing.TB, bw *bwCase, device *bwApp, address string, subject string, body string) {
	t.Helper()
	to := sdk.NewStringList()
	to.Add(address)
	draft := &sdk.SidecarDraft{From: bw.Address, To: to, Subject: subject, Body: body}
	send := func() *sdk.SidecarResult {
		return bwAnswer(ctx, t, "write to "+address, func(callback connect.ApiCallback[*sdk.SidecarResult]) { device.app.GetMail().Send(draft, callback) })
	}
	result := send()
	if result == nil || result.Ok || !strings.HasPrefix(result.Value, "approval_pending:") {
		t.Fatalf("writing to a stranger's address did not wait for her yes: %+v", result)
	}
	newCasePerson(bw.closing, "dana", nil).approve(ctx, t, device.Name, device.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "mail_send", Reads: []string{address},
	})
	bw.await(ctx, t, "her message to "+address+" to go out", func() error {
		if result = send(); result == nil || !result.Ok {
			return fmt.Errorf("the app answers %+v", result)
		}
		return nil
	})
}

// Makes a category of Dana's for a site, and waits until her network takes mail at its address.
func (self *userBw13Inbox) openCategory(ctx context.Context, t testing.TB) {
	t.Helper()
	laptop := self.bw.Receiver
	answer, err := laptop.app.GetMail().Book().CreateCategory(`{"site":"https://reader.example"}`)
	category := struct {
		Ok      bool   `json:"ok"`
		Address string `json:"address"`
		Label   string `json:"label"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), &category) != nil || !category.Ok || category.Address == "" || category.Label == "" {
		t.Fatalf("make a category: %v %s", err, answer)
	}
	self.categoryAddress = category.Address
	key, err := laptop.app.Core().TlsDeviceKey()
	if err != nil {
		t.Fatal(err)
	}
	spki := key.SpkiSha256()
	_, domain, _ := strings.Cut(category.Address, "@")
	if self.categoryDns, err = self.bw.World.AwaitMailDns(ctx, domain, [][]byte{spki[:]}, nil); err != nil {
		t.Fatal(err)
	}
	awaitBw13Address(ctx, t, self.bw, self.categoryDns, category.Address)
}

// Makes a group inbox that Dana reads, and waits until her network takes mail at its address.
func (self *userBw13Inbox) openGroup(ctx context.Context, t testing.TB) {
	t.Helper()
	mail := self.bw.Receiver.Mail(ctx, t)
	repo, err := mailCreateGroup(ctx, mail, "family", self.bw.Network.MemberId(), self.bw.settings.Mail)
	if err != nil {
		t.Fatalf("make a group inbox: %v", err)
	}
	// the group's mailbox, its receivers' deposits and its reader
	self.bw.statements = append(self.bw.statements, "repo_create by laptop", "repo_grant by laptop", "repo_grant by laptop")
	self.bw.await(ctx, t, "the group inbox", func() error {
		groups, err := mail.Groups(ctx)
		if err != nil {
			return err
		}
		for _, group := range groups {
			if group.RepoId == repo.RepoId() && group.Known {
				self.groupAddress = group.Address
				return nil
			}
		}
		return errors.New("the laptop does not list it")
	})
	awaitBw13Address(ctx, t, self.bw, self.bw.Dns, self.groupAddress)
}

// Waits until the receiver behind dnsAnswer takes a recipient. Nothing is sent.
func awaitBw13Address(ctx context.Context, t testing.TB, bw *bwCase, dnsAnswer *WorldMailDns, address string) {
	t.Helper()
	mta, err := openBwMta(ctx, bw.World, dnsAnswer, bw.settings.Sender.SourceAddresses[0], bw.settings.Sender)
	if err != nil {
		t.Fatal(err)
	}
	defer mta.Close()
	bw.await(ctx, t, "the laptop to take mail at "+address, func() error {
		replies, err := mta.Begin("nobody@"+bw.settings.Sender.Helo, address)
		if err != nil {
			return err
		}
		if err := mta.Abandon(); err != nil {
			return err
		}
		if !replies[0].Is(250) {
			return errors.New("RCPT was answered " + replies[0].String())
		}
		return nil
	})
}

// BW-13.
func TestE2eUserBw13(t *testing.T) {
	const month = 30 * 24 * time.Hour
	var clock *sidecartest.CaseClock
	runBwCase(t, "BW-13", func(settings *bwHomeSettings) {
		// her laptop sends her answer to Robin
		bw9Sends(settings).ready.Store(true)
		clock = moveBw13Mail(settings, 200*24*time.Hour)
		// two months of mail, near a hundred messages, which both her devices file
		settings.Timeout, settings.Mail.Timeout = 9*time.Minute, 4*time.Minute
	}, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop, screens := bw.Handset, bw.Receiver, bw.closing.Screens()
		inbox := newUserBw13Inbox(t, bw)
		robin, vera, imitator := inbox.colleague.Address("robin"), inbox.choir.From, inbox.imitator.Address("service")
		if err := worldAgeMailEnable(ctx, bw.Network.NetworkId, defaultWorldSmokeMailSettings().SenderMailAge); err != nil {
			t.Fatal(err)
		}
		inbox.openCategory(ctx, t)
		inbox.openGroup(ctx, t)
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "contact", vera)
		bw.closing.Plant(capture, "imitator", imitator)

		// She lets the app read her contacts, and Vera is one.
		contacts := []string{"Vera@Choir.Example", "someone.else@elsewhere.example"}
		screens.Showed("phone", "contacts", strings.ToLower(strings.Join(contacts, "\n")))
		phone.takeBw13Contacts(ctx, t, contacts)

		spam, own := inbox.deliver(ctx, t, 1, userBw13ColleagueCount)
		inbox.receive(ctx, t, 1, spam, own)
		// she answered Robin once, and never opened a message since
		sendBw13FromApp(ctx, t, bw, laptop, robin, "Re: Planning note 1 of month 1", "I will, on Monday.")
		bw.await(ctx, t, "Robin's server to have her answer", func() error {
			for _, transaction := range bw.World.dnssec.sender.Mx().Transactions() {
				if slices.Contains(transaction.Recipients, "<"+robin+">") {
					bw.draws[sidecar.QuotaMeterSmtp] = int64(len(transaction.Message))
					return nil
				}
			}
			return errors.New("it took none")
		})
		bw.await(ctx, t, "her answer in the phone's Sent", func() error {
			sent, err := listBwMessages(ctx, phone.Mail(ctx, t), sidecar.MailFolderSent)
			if err == nil && len(sent) != 1 {
				err = fmt.Errorf("it holds %d messages", len(sent))
			}
			return err
		})
		screens.Says("laptop", "approval", robin)
		bw.Chaos(t)

		// 1. The cards of the first month: nobody protected, and 2. the bank's imitator by its own address.
		cards := inbox.review(ctx, t, "in the first month", inbox.keys())
		if card := cards["address:"+imitator]; card != nil && (card.Name != userBw13Bank || card.Kind != "spam" || int(card.Messages) != userBw13CardCount) {
			t.Errorf("the imitator's card reads %+v", card)
		}
		if card := cards["address:"+inbox.imitator.Address("billing")]; card != nil && (card.Name != userBw13Bank || card.Kind != "spam" || int(card.Messages) != userBw13CardCount) {
			t.Errorf("the card of the forger who writes of invoices reads %+v", card)
		}
		if card := cards["domain:"+inbox.prizes.Name]; card != nil && (card.Kind != "spam" || int(card.Messages) != userBw13CardCount) {
			t.Errorf("the spam domain's card reads %+v", card)
		}
		screens.Says("phone", "cleanup", userBw13Bank, imitator)
		screens.Says("phone", "contacts", vera)

		// Without her contacts every other rule still protects: of everybody, only Vera's list is offered now.
		withVera := append(inbox.keys(), "list:"+inbox.choir.Id)
		slices.Sort(withVera)
		phone.takeBw13Contacts(ctx, t, nil)
		inbox.review(ctx, t, "without her contacts", withVera)
		phone.takeBw13Contacts(ctx, t, contacts)

		// The rest of the sixty days: the second month's mail, and what the wizard makes of it when the first month's is
		// out of its window of sixty days, and with it all that Dana ever wrote to Robin.
		stepBw13Mail(ctx, t, clock, clock.Now().Add(month))
		spam, own = inbox.deliver(ctx, t, 2, userBw13ColleagueCount)
		inbox.receive(ctx, t, 2, spam, own)
		inbox.review(ctx, t, "after 30 days", inbox.keys())
		stepBw13Mail(ctx, t, clock, clock.Now().Add(month))
		inbox.review(ctx, t, "after 60 days", inbox.keys())
		if count := phone.ToReview(ctx, t); count != fmt.Sprint(len(inbox.keys())) {
			t.Errorf("the phone has %s senders to review, not %d", count, len(inbox.keys()))
		}
		// Later decided nothing, so nobody is blocked and no block set was made
		if secrets := phone.Repos(t, protocol.RepoKind_REPO_KIND_SECRET); len(secrets) != 0 {
			t.Errorf("three months of Later made %d block sets", len(secrets))
		}
	}, "savings.example", "shop.example", "lantern.example", "office.example", "reader.example", "harbor.example", "choir.example", "collect.example", "prizes.example", "errands.example")
}

// The network's members: Ana writes to Dana three times from her own laptop, and Dana's filter files all of it as spam,
// as it does three messages of a stranger's. The wizard offers the stranger alone, on both of its ways in. A Community
// network has one member.
func TestE2eUserBw13Members(t *testing.T) {
	if bw6OnStore() {
		t.Skip("a Community network has one member")
	}
	runBwOffice(t, "BW-13", defaultBwOfficeSettings(1, false, "prizes.example"), func(ctx context.Context, t testing.TB, office *bwOffice) {
		dana, ana := office.Dana, office.Others[0]
		stranger := office.Domains.Get(t, "prizes.example")
		office.closing.Plant(office.World.T3().Net().Capture(), "stranger", stranger.Address("draw"))
		subjects := []string{}
		for index := range userBw13CardCount {
			if index == 1 {
				office.Chaos(t)
			}
			fromAna := fmt.Sprintf("Studio rota, week %d", index+1)
			sent, err := ana.Mail.Send(ctx, &sidecar.MailSendArgs{From: ana.Address, To: []string{dana.Address}, Subject: fromAna, Text: "Please check your days."})
			if err != nil || sent == nil || !slices.Equal(sent.Delivered(), []string{dana.Address}) {
				t.Fatalf("Ana writes to Dana: %v (%+v)", err, sent)
			}
			prize := &bwMessage{
				From: fmt.Sprintf("%q <%s>", "Lucky draw", stranger.Address("draw")), To: dana.Address,
				Subject: fmt.Sprintf("You were picked, draw %d", index+1), Body: "Claim it today.", Signer: stranger,
			}
			office.RequireSend(ctx, t, stranger.Address("draw"), prize, []*bwInbox{dana}, []string{"250 "}, "250 ")
			office.AwaitHeld(ctx, t, fromAna, dana)
			office.AwaitHeld(ctx, t, prize.Subject, dana)
			subjects = append(subjects, fromAna, prize.Subject)
		}
		page, err := dana.Mail.ListSelected(ctx, &sidecar.MailInboxSelect{Inboxes: true}, &sidecar.MailListArgs{Folder: sidecar.MailFolderInbox})
		if err != nil {
			t.Fatal(err)
		}
		refs, members := []sidecar.MailMessageRef{}, 0
		for _, message := range page.Messages {
			if !slices.Contains(subjects, message.Subject) {
				continue
			}
			ref, err := sidecar.ParseMailMessageRef(message.Id)
			if err != nil {
				t.Fatal(err)
			}
			refs = append(refs, ref)
			if message.Trust == string(sidecar.MailTrustMember) {
				members++
			}
		}
		if len(refs) != 2*userBw13CardCount || members != userBw13CardCount {
			t.Fatalf("Dana's inbox lists %d of the messages, %d of them a member's", len(refs), members)
		}
		if _, err := dana.Mail.SetMessageFlags(ctx, refs, &sidecar.MailInboxFlags{Verdict: sidecar.MailInboxVerdictSpam}); err != nil {
			t.Fatalf("Dana's filter files them as spam: %v", err)
		}
		awaitBw(ctx, t, office.mail.Timeout, "the wizard to offer the stranger", func() error {
			count, err := dana.Mail.BlockPreviewCount(ctx)
			if err == nil && count == 0 {
				err = errors.New("it offers nobody")
			}
			return err
		})
		want := "address:" + stranger.Address("draw")
		for _, open := range []func(ctx context.Context) (*sidecar.MailBlockBatch, error){dana.Mail.GetSpamBlockBatch, dana.Mail.GetBlockBatch} {
			batch, err := open(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(batch.Cards) != 1 || batch.Cards[0].Key != want || batch.Cards[0].Kind != "spam" {
				t.Errorf("the wizard offers %d senders, not %s alone: %+v", len(batch.Cards), want, batch.Cards)
			}
			for _, card := range batch.Cards {
				office.ShowCard(dana, card)
				if err := dana.Mail.DecideBlock(ctx, card.Key, "later"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := dana.Mail.FinishBlockBatch(ctx); err != nil {
				t.Fatal(err)
			}
		}
	})
}
