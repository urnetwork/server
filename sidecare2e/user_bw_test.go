//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-1 to BW-4 (INTEGRATION.md): Dana cleans up her inbox a sender at a time, and only her Done takes effect; then a
// blocked sender's mail is refused inside its own SMTP session, at RCPT by its envelope or at the message's end by its
// List-Id and From, and never another person's copy with it. The outside world is bw_mail_test.go's, Dana's devices
// bw_home_test.go's.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One of the senders in Dana's inbox, and what the wizard must say of it.
type userBw1Sender struct {
	list *bwList
	// a sender with no list's name and address
	name    string
	address string
	count   int
	opened  int
	// post or mailto where its card can unsubscribe, else none
	unsubscribe string
	spam        bool
	// the address its server has, one of the settings' own where not valid
	source   netip.Addr
	subjects []string
}

// What the blocks page groups a sender's mail by: its list, or else its address.
func (self *userBw1Sender) key() string {
	if self.list != nil {
		return "list:" + self.list.Id
	}
	return "address:" + self.address
}

// Everything the sender mails to, from its own server: a spammer writes as a domain that says to refuse what it did
// not sign.
func (self *userBw1Sender) deliveries(to string) []*bwDelivery {
	deliveries := []*bwDelivery{}
	for index := range self.count {
		subject := fmt.Sprintf("%s, issue %d", self.name, index+1)
		self.subjects = append(self.subjects, subject)
		body := fmt.Sprintf("Issue %d of %s.", index+1, self.name)
		delivery := &bwDelivery{From: self.address, To: []string{to}, Source: self.source}
		switch {
		case self.list != nil:
			delivery.From, delivery.Message = self.list.Bounce, self.list.Message(to, subject, body)
		default:
			delivery.Message = &bwMessage{From: fmt.Sprintf("%q <%s>", self.name, self.address), To: to, Subject: subject, Body: body}
		}
		deliveries = append(deliveries, delivery)
	}
	return deliveries
}

// BW-1's inbox: 14 lists, 9 spammers and 7 people, in groups that arrive one after the other. The wizard ranks by
// unread mail and then by the newest, so a group that comes later stands before one with as many unread.
type userBw1Inbox struct {
	first    *userBw1Sender
	asked    []*userBw1Sender
	spammers []*userBw1Sender
	middle   []*userBw1Sender
	// the last four cards of the first dozen: a list with a website alone, one that leaves by mail, and two more
	website *userBw1Sender
	mailto  *userBw1Sender
	kept    *userBw1Sender
	passed  *userBw1Sender
	rest    []*userBw1Sender
	people  []*userBw1Sender
	hosts   []string
}

const (
	userBw1ListCount    = 14
	userBw1SpammerCount = 9
	userBw1PersonCount  = 7
	// what the first card says: 38 emails in 60 days, and 2 opened
	userBw1FirstCount  = 38
	userBw1FirstOpened = 2
)

// The senders of Dana's inbox, lists and single addresses, with the hosts where each list is left.
func newUserBw1Inbox(t testing.TB, domains bwDomains, settings *bwMailSettings) *userBw1Inbox {
	t.Helper()
	self := &userBw1Inbox{}
	lists := []*userBw1Sender{}
	for index, name := range []string{
		"Harbor tide tables", "Orchard letters", "Lantern festival notes", "Cedar chess club", "Pottery corner", "Night sky weekly",
		"Harbor book swap", "Orchard recipes", "Lantern walks", "Cedar joinery", "Moss and ferns", "Harbor choir", "Orchard bees", "Lantern poems",
	} {
		domain := domains.Get(t, []string{"harbor.example", "orchard.example"}[index%2])
		list := newBwList(domain, name, fmt.Sprintf("news%02d", index+1))
		host := fmt.Sprintf("leave%02d.%s", index+1, domain.Name)
		self.hosts = append(self.hosts, host)
		sender := &userBw1Sender{list: list, name: name, count: 3, unsubscribe: "post"}
		switch index {
		case 7:
			// a website that asks for more than one click, which nothing opens for her
			sender.unsubscribe = "none"
			list.Unsubscribe = "<https://" + host + "/preferences>"
		case 8:
			sender.unsubscribe = "mailto"
			list.Unsubscribe = "<mailto:" + domain.Address(fmt.Sprintf("leave%02d", index+1)) + ">"
		default:
			list.Unsubscribe, list.OneClick = "<https://"+host+"/leave/dana-reader-"+fmt.Sprint(index+1)+">", true
		}
		lists = append(lists, sender)
	}
	spammers := []*userBw1Sender{}
	for index := range userBw1SpammerCount {
		spammers = append(spammers, &userBw1Sender{
			name: fmt.Sprintf("Lucky draw %d", index+1), address: domains.Get(t, "prizes.example").Address(fmt.Sprintf("winner%d", index+1)),
			count: 3, unsubscribe: "none", spam: true, source: settings.ForgedAddress,
		})
	}
	for index := range userBw1PersonCount {
		self.people = append(self.people, &userBw1Sender{
			name: fmt.Sprintf("Friend %d", index+1), address: domains.Get(t, "friends.example").Address(fmt.Sprintf("friend%d", index+1)), count: 3,
		})
	}
	if len(lists) != userBw1ListCount || len(spammers) != userBw1SpammerCount {
		t.Fatalf("the inbox has %d lists and %d spammers", len(lists), len(spammers))
	}
	self.first, self.asked, self.middle = lists[0], lists[1:4], lists[4:6]
	self.kept, self.website, self.mailto = lists[6], lists[7], lists[8]
	self.spammers, self.passed = spammers[:2], spammers[2]
	self.rest = append(slices.Clone(lists[9:]), spammers[3:]...)
	self.first.count, self.first.opened = userBw1FirstCount, userBw1FirstOpened
	for _, sender := range slices.Concat(self.asked, self.spammers, self.middle, []*userBw1Sender{self.website, self.mailto, self.kept, self.passed}) {
		sender.count = 4
	}
	return self
}

// The senders in the order the wizard must show them: groups of equals, the newest group first.
func (self *userBw1Inbox) groups() [][]*userBw1Sender {
	return [][]*userBw1Sender{{self.first}, self.asked, self.spammers, self.middle, {self.website, self.mailto, self.kept, self.passed}}
}

// Mails it all to Dana, and answers how many messages belong in her Inbox and in her Spam.
func (self *userBw1Inbox) deliver(ctx context.Context, t testing.TB, bw *bwCase) (inbox int, spam int) {
	t.Helper()
	deliver := func(senders ...*userBw1Sender) {
		deliveries := []*bwDelivery{}
		for _, sender := range senders {
			deliveries = append(deliveries, sender.deliveries(bw.Address)...)
			if sender.spam {
				spam += sender.count
			} else {
				inbox += sender.count
			}
		}
		if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, deliveries...); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range deliveries {
			bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
		}
	}
	groups := self.groups()
	deliver(slices.Concat(groups[0], self.rest, self.people)...)
	for index := len(groups) - 1; 0 < index; index -= 1 {
		deliver(groups[index]...)
	}
	return inbox, spam
}

// What the app would write of one card, for the close to look at: the sender, what it sends and what the button does.
func userBw1CardText(card *sdk.SidecarBlockCard) string {
	button := "Blocks only"
	if card.Unsubscribe != "none" {
		button = "Unsubscribes, then blocks"
	}
	subjects := []string{}
	for index := range card.Subjects.Len() {
		subjects = append(subjects, card.Subjects.Get(index))
	}
	return fmt.Sprintf("%s\n%s\n%s\n%d emails in 60 days, you opened %d\n%s\n%s\n%s", card.Name, card.Key, card.Kind, card.Messages, card.Opened,
		strings.Join(subjects, "\n"), button, card.Decision)
}

// The kinds the app's native buttons tell apart, which a card's two words decide.
func (self *userBw1Sender) check(t testing.TB, card *sdk.SidecarBlockCard) {
	t.Helper()
	wantKind, wantName := "list", self.name
	if self.spam {
		wantKind = "spam"
	}
	if card.Kind != wantKind || card.Name != wantName || int(card.Messages) != self.count || int(card.Opened) != self.opened {
		t.Errorf("the card of %s reads %s %q, %d emails and %d opened, not %s, %d and %d",
			self.key(), card.Kind, card.Name, card.Messages, card.Opened, wantKind, self.count, self.opened)
	}
	// the main button's words follow from this: "Unsubscribes, then blocks", or "Blocks only" and why
	if card.Unsubscribe != self.unsubscribe || (card.Why == "") != (self.unsubscribe != "none") {
		t.Errorf("the card of %s unsubscribes by %q (%q), not %s", self.key(), card.Unsubscribe, card.Why, self.unsubscribe)
	}
	if card.Subjects.Len() != 3 || card.Reasons.Len() != 2 {
		t.Errorf("the card of %s shows %d subjects and %d reasons, not three and two", self.key(), card.Subjects.Len(), card.Reasons.Len())
	}
	shown := map[string]bool{}
	for index := range card.Subjects.Len() {
		subject := card.Subjects.Get(index)
		if !slices.Contains(self.subjects, subject) || shown[subject] {
			t.Errorf("the card of %s shows the subject %q", self.key(), subject)
		}
		shown[subject] = true
	}
}

// Dana opens Block Wizard on her phone, judges eight of a dozen senders and changes her mind on one, leaves, and
// finishes on her laptop. Until her Done nothing is asked of a list, no receiver holds a block and nothing is refused.
func TestE2eUserBw1(t *testing.T) {
	runBwCase(t, "BW-1", nil, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop, screens := bw.Handset, bw.Receiver, bw.closing.Screens()
		inbox := newUserBw1Inbox(t, bw.Domains, bw.settings.Sender)
		servers := openBwListServers(t, inbox.hosts...)
		servers.Outside(t, "phone", phone.app.Core())
		servers.Outside(t, "laptop", laptop.app.Core())
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "list name", inbox.first.name)
		bw.closing.Plant(capture, "list identifier", inbox.first.list.Id)
		bw.closing.Plant(capture, "subject", inbox.first.name+", issue 1")
		inboxCount, spamCount := inbox.deliver(ctx, t, bw)
		phone.AwaitMessages(ctx, t, inboxCount, spamCount)
		firsts := slices.DeleteFunc(phone.Messages(ctx, t, "inbox"), func(message *sidecar.MailInboxMessage) bool {
			return !slices.Contains(inbox.first.subjects, message.Subject)
		})
		if len(firsts) != userBw1FirstCount {
			t.Fatalf("the phone lists %d messages of the busiest list, not %d", len(firsts), userBw1FirstCount)
		}
		listed := []string{}
		for _, message := range firsts {
			listed = append(listed, message.Subject)
		}
		screens.Showed("phone", "inbox", strings.Join(listed, "\n"))
		phone.Mark(ctx, t, map[string]any{"seen": true}, firsts[:userBw1FirstOpened]...)

		// 1. Nothing asks her to clean up: no approval, no badge, no record. Mail tools counts the first dozen.
		pending := phone.app.GetApprovals().GetPending()
		if pending == nil {
			t.Fatal("the phone could not read what it asks her")
		}
		for index := range pending.Len() {
			// what she is told of her own devices is no question about her mail, and the address she made as her home
			// opened keeps its request, which her tap stood for and no signed answer closed
			if ask := pending.Get(index); ask.Kind == sdk.SidecarApprovalKindRequest && ask.Action != "alias_create" {
				t.Errorf("before she opened anything the phone asks her about %s: %q", ask.Action, ask.Text)
			}
		}
		badges, err := phone.app.Badges()
		shown := map[string]json.RawMessage{}
		if err != nil || json.Unmarshal([]byte(badges), &shown) != nil {
			t.Fatalf("the phone's badges: %v %s", err, badges)
		}
		for name := range shown {
			if !slices.Contains([]string{"v", "burner_unread", "burner_unread_complete", "support_unread"}, name) {
				t.Errorf("the phone has a badge %s", name)
			}
		}
		for _, device := range []*bwApp{phone, laptop} {
			if count := device.ToReview(ctx, t); count != "12" {
				t.Errorf("the %s has %s senders to review, not 12", device.Name, count)
			}
		}
		if records := phone.Records(ctx, t); len(records) != 0 {
			t.Errorf("counting the senders wrote %d records", len(records))
		}
		opened := phone.Batch(ctx, t)
		cards := bwCards(opened)
		if len(cards) != 12 || int(opened.Left) != len(inbox.rest) || opened.Resumed || opened.Done {
			t.Fatalf("the wizard opened on %d cards with %d left, resumed %t, done %t", len(cards), opened.Left, opened.Resumed, opened.Done)
		}
		position, order, texts := 0, []string{}, []string{}
		for index, group := range inbox.groups() {
			for _, card := range cards[position : position+len(group)] {
				at := slices.IndexFunc(group, func(sender *userBw1Sender) bool { return sender.key() == card.Key })
				if at < 0 {
					t.Fatalf("card %d is %s, which has less unread mail or older than group %d", len(order)+1, card.Key, index+1)
				}
				group[at].check(t, card)
				order, texts = append(order, card.Key), append(texts, userBw1CardText(card))
			}
			position += len(group)
		}
		screens.Showed("phone", "cleanup", strings.Join(texts, "\n\n"))
		screens.Says("phone", "cleanup", fmt.Sprintf("%d emails in 60 days, you opened %d", userBw1FirstCount, userBw1FirstOpened), "Unsubscribes, then blocks", "Blocks only")

		// 2. Eight cards, and Back to the first, which she had kept.
		choices := map[string]string{inbox.first.key(): "keep", inbox.middle[0].key(): "later", inbox.middle[1].key(): "keep"}
		for _, sender := range inbox.asked {
			choices[sender.key()] = "unsubscribe_block"
		}
		for _, sender := range inbox.spammers {
			choices[sender.key()] = "block"
		}
		for _, key := range order[:8] {
			phone.Decide(ctx, t, key, choices[key])
		}
		choices[inbox.first.key()] = "unsubscribe_block"
		phone.Decide(ctx, t, inbox.first.key(), "unsubscribe_block")
		if answer := phone.TryDecide(ctx, t, inbox.spammers[0].key(), "unsubscribe_block"); answer.Ok {
			t.Errorf("a card whose button says Blocks only took an unsubscribe")
		}

		// 3. She leaves at card 9. Nothing has left her devices, and nobody's mail is refused. The laptop may still be at
		// a first handshake with the phone that is gone, which it gives up in a minute.
		clients := map[*bwApp]string{}
		for _, device := range []*bwApp{phone, laptop} {
			clients[device] = regexp.QuoteMeta(device.app.Core().Identity().ClientId.String())
		}
		if err := bw.closing.Surprises().Expect("the laptop began a session with the phone as she closed its app", sidecartest.CaseSurpriseError,
			`\] \[tls\]`+clients[laptop]+` client c=false `+clients[phone]+caseHandshakeUnanswered, 0, 2); err != nil {
			t.Fatal(err)
		}
		phone.Stop(ctx, t)
		bw.Chaos(t)
		userBw1RequireOpen(ctx, t, bw, servers, choices)
		for _, sender := range []*userBw1Sender{inbox.asked[0], inbox.spammers[0]} {
			late := &userBw1Sender{list: sender.list, name: sender.name + " again", address: sender.address, count: 1, source: sender.source}
			if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, late.deliveries(bw.Address)...); err != nil {
				t.Errorf("before Done %s was refused: %v", sender.key(), err)
			}
		}

		resumed := laptop.AwaitChoices(ctx, t, choices)
		keys := []string{}
		for _, card := range bwCards(resumed) {
			keys = append(keys, card.Key)
		}
		if !resumed.Resumed || resumed.Done || !slices.Equal(keys, order) {
			t.Fatalf("the laptop opened on %v (resumed %t), not her unfinished cleanup %v", keys, resumed.Resumed, order)
		}
		if early := laptop.TryDone(ctx, t, resumed.Review); early.Ok || early.Done {
			t.Errorf("Done took effect with four cards undecided")
		}
		for sender, choice := range map[*userBw1Sender]string{inbox.website: "block", inbox.mailto: "keep", inbox.kept: "keep", inbox.passed: "later"} {
			choices[sender.key()] = choice
			laptop.Decide(ctx, t, sender.key(), choice)
		}
		summary := laptop.Batch(ctx, t)
		userBw1RequireSummary(t, "the summary", summary)
		userBw1RequireOpen(ctx, t, bw, servers, choices)

		done := laptop.Done(ctx, t)
		userBw1RequireSummary(t, "Done", done)
		screens.Showed("laptop", "summary", fmt.Sprintf("%d blocked, %d kept, %d later", done.Blocked, done.Kept, done.Later))
		screens.Says("laptop", "summary", "7 blocked, 3 kept, 2 later")
		userBw1RequireDone(ctx, t, bw, inbox, choices)
		userBw1RequireAsked(ctx, t, bw, inbox, servers)

		// Later decided nothing for her: both senders come back once the ones she has not seen are through.
		seen := map[string]bool{}
		for range 3 {
			batch := laptop.Batch(ctx, t)
			if batch.Cards.Len() == 0 {
				break
			}
			for _, card := range bwCards(batch) {
				if choice := choices[card.Key]; (choice != "" && choice != "later") || seen[card.Key] || card.Decision != "" {
					t.Errorf("a later batch shows %s, decided %q before and %q now", card.Key, choice, card.Decision)
				}
				seen[card.Key] = true
				laptop.Decide(ctx, t, card.Key, "keep")
			}
			laptop.Done(ctx, t)
		}
		for _, sender := range append(slices.Clone(inbox.rest), inbox.middle[0], inbox.passed) {
			if !seen[sender.key()] {
				t.Errorf("%s never came back to her", sender.key())
			}
		}
		for _, sender := range inbox.people {
			if seen[sender.key()] || slices.Contains(order, sender.key()) {
				t.Errorf("the wizard shows a person, %s", sender.key())
			}
		}
		// "Nothing to clean up"
		if batch, count := laptop.Batch(ctx, t), laptop.ToReview(ctx, t); batch.Cards.Len() != 0 || batch.Left != 0 || count != "0" {
			t.Errorf("with every sender decided the laptop shows %d cards, %d left and %s to review", batch.Cards.Len(), batch.Left, count)
		}
		// opened on her phone, decided and finished on her laptop, and touched by nobody since
		bw.files = append(bw.files, &caseRepoFile{
			repo: laptop.app.Core().EvsClient().Repo(laptop.MailboxId(t)), path: laptop.Records(ctx, t)[inbox.website.key()].Path,
			versions: []*caseFileWrite{{deviceName: "phone", byteCount: 1}, {deviceName: "laptop", byteCount: 1}, {deviceName: "laptop", byteCount: 1}},
		})
		bw.statements = append(bw.statements, "repo_create(secret) by laptop")
	}, "harbor.example", "orchard.example", "prizes.example", "friends.example")
}

// A batch's count of what it blocked, kept and left for later, the same on every device.
func userBw1RequireSummary(t testing.TB, what string, batch *sdk.SidecarBlockBatch) {
	t.Helper()
	if batch.Blocked != 7 || batch.Kept != 3 || batch.Later != 2 || batch.Unsubscribing != 4 {
		t.Errorf("%s reads %d blocked, %d kept, %d later and unsubscribing from %d, not 7, 3, 2 and 4", what, batch.Blocked, batch.Kept, batch.Later, batch.Unsubscribing)
	}
}

// Before Done: the lists' servers have heard nothing, no block set stands for a receiver to hold, and every record of
// the batch is open with her choice so far.
func userBw1RequireOpen(ctx context.Context, t testing.TB, bw *bwCase, servers *bwListServers, choices map[string]string) {
	t.Helper()
	if sessions, dials, requests := servers.Used(); sessions != 0 || dials != 0 || requests != 0 {
		t.Errorf("before Done her devices took %d exits, made %d connections and sent %d requests", sessions, dials, requests)
	}
	if secrets := bw.Receiver.Repos(t, protocol.RepoKind_REPO_KIND_SECRET); len(secrets) != 0 {
		t.Errorf("before Done %d block sets stand", len(secrets))
	}
	records := bw.Receiver.Records(ctx, t)
	if len(records) != 12 {
		t.Errorf("the mailbox holds %d records of 12 cards", len(records))
	}
	for key, record := range records {
		if record.Finished != 0 || record.Card.Decision != choices[key] {
			t.Errorf("the record of %s reads %q, finished at %d, before Done", key, record.Card.Decision, record.Finished)
		}
	}
	if history := bw.Receiver.History(ctx, t); history.Entries.Len() != 0 || history.Count != 0 {
		t.Errorf("before Done the history lists %d decisions and %d blocks", history.Entries.Len(), history.Count)
	}
}

// After Done: every choice is in bw/ and finished, one block set stands, the history lists each decision with its
// state, and the blocked senders are refused.
func userBw1RequireDone(ctx context.Context, t testing.TB, bw *bwCase, inbox *userBw1Inbox, choices map[string]string) {
	t.Helper()
	laptop := bw.Receiver
	states := map[string][]string{"keep": {"kept"}, "block": {"blocked"}, "later": {"later"}, "unsubscribe_block": {"pending", "approval"}}
	records := laptop.Records(ctx, t)
	for key, choice := range choices {
		record := records[key]
		if record == nil || record.Finished == 0 || record.Card.Decision != choice || !slices.Contains(states[choice], record.State) {
			t.Errorf("after Done the record of %s, which she answered %s, reads %+v", key, choice, record)
		}
	}
	if len(records) != len(choices) {
		t.Errorf("after Done the mailbox holds %d records of %d choices", len(records), len(choices))
	}
	if secrets := laptop.Repos(t, protocol.RepoKind_REPO_KIND_SECRET); len(secrets) != 1 {
		t.Errorf("after Done %d block sets stand, not one", len(secrets))
	}
	history := laptop.History(ctx, t)
	entries := bwEntries(t, history)
	texts := []string{}
	for key, choice := range choices {
		entry := entries[key]
		if choice == "later" {
			if entry != nil {
				t.Errorf("the history lists %s, which she put off", key)
			}
			continue
		}
		if entry == nil || entry.Card.Decision != choice || !slices.Contains(states[choice], entry.State) || entry.Time == 0 {
			t.Errorf("the history of %s, which she answered %s, reads %+v", key, choice, entry)
			continue
		}
		texts = append(texts, entry.Card.Name+": "+entry.State)
	}
	if len(entries) != 10 || history.Count != 7 {
		t.Errorf("the history lists %d decisions and %d blocks, not 10 and 7", len(entries), history.Count)
	}
	slices.Sort(texts)
	bw.closing.Screens().Showed("laptop", "history", strings.Join(texts, "\n"))

	// each sender's next message, by what it says of itself: an address by its envelope, a list by its List-Id at the end
	bw.AwaitRefused(ctx, t, inbox.spammers[0].address)
	mta := bw.dial(ctx, t, 0)
	defer mta.Close()
	for _, sender := range []*userBw1Sender{inbox.first, inbox.asked[1], inbox.website, inbox.mailto, inbox.kept, inbox.middle[0]} {
		choice := choices[sender.key()]
		message, err := sender.list.Message(bw.Address, sender.name+" after the cleanup", "One more issue.").Bytes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if replies, err := mta.Begin(sender.list.Bounce, bw.Address); err != nil || !replies[0].Is(250) {
			t.Fatalf("a list's bounce address was answered %v (%v)", replies, err)
		}
		reply, err := mta.End(message)
		if err != nil {
			t.Fatal(err)
		}
		if blocked := choice == "block" || choice == "unsubscribe_block"; blocked != (reply.String() == bwReplyBlocked) || !blocked && !reply.Is(250) {
			t.Errorf("after Done %s, which she answered %s, was answered %s", sender.key(), choice, reply)
		}
	}
}

// The lists' servers can be reached, so their silence before Done means something: her yes to one of the four requests
// sends that one alone.
func userBw1RequireAsked(ctx context.Context, t testing.TB, bw *bwCase, inbox *userBw1Inbox, servers *bwListServers) {
	t.Helper()
	list := inbox.asked[0].list
	host := inbox.hosts[1]
	bw.await(ctx, t, "the four lists to wait for her", func() error {
		waiting := 0
		if pending := bw.Receiver.app.GetApprovals().GetPending(); pending != nil {
			for index := range pending.Len() {
				if pending.Get(index).Action == "mail_unsubscribe" {
					waiting += 1
				}
			}
		}
		if waiting != 4 {
			return fmt.Errorf("the laptop asks her about %d", waiting)
		}
		return nil
	})
	newCasePerson(bw.closing, "dana", nil).approve(ctx, t, "laptop", bw.Receiver.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "mail_unsubscribe", Reads: []string{host},
	})
	bw.await(ctx, t, list.Name+"'s server to hear from her", func() error {
		if taken := servers.Requests(host); len(taken) != 1 {
			return fmt.Errorf("it took %d requests", len(taken))
		}
		return nil
	})
	request := servers.Requests(host)[0]
	if request.Method != "POST" || request.Device != "laptop" || !slices.Equal(request.Form["List-Unsubscribe"], []string{"One-Click"}) {
		t.Errorf("%s was sent %s with the form %v by the %s", list.Name, request.Method, request.Form, request.Device)
	}
	if _, _, requests := servers.Used(); requests != 1 {
		t.Errorf("her one yes sent %d requests", requests)
	}
}

// Dana has the same cleanup open on her phone and on her laptop, both opened at once, and taps Done on both at once:
// one takes effect, and the other device shows what came of it.
func TestE2eUserBw1TwoDevices(t *testing.T) {
	runBwCase(t, "BW-1", nil, func(ctx context.Context, t testing.TB, bw *bwCase) {
		domain := bw.Domains.Get(t, "harbor.example")
		senders := []*userBw1Sender{}
		deliveries := []*bwDelivery{}
		for index, name := range []string{"Harbor tide tables", "Harbor book swap", "Harbor choir"} {
			sender := &userBw1Sender{list: newBwList(domain, name, fmt.Sprintf("news%02d", index+1)), name: name, count: 3}
			senders, deliveries = append(senders, sender), append(deliveries, sender.deliveries(bw.Address)...)
		}
		bw.closing.Plant(bw.World.T3().Net().Capture(), "list name", senders[0].name)
		if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, deliveries...); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range deliveries {
			bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
		}
		devices := []*bwApp{bw.Handset, bw.Receiver}
		for _, device := range devices {
			device.AwaitMessages(ctx, t, len(deliveries), 0)
		}
		both := func(ask func(device *bwApp) *sdk.SidecarBlockBatch) []*sdk.SidecarBlockBatch {
			answers := make([]*sdk.SidecarBlockBatch, len(devices))
			var group sync.WaitGroup
			for index, device := range devices {
				group.Go(func() { answers[index] = ask(device) })
			}
			group.Wait()
			return answers
		}
		opened := both(func(device *bwApp) *sdk.SidecarBlockBatch { return device.TryBatch(ctx, t) })
		keys := [][]string{}
		for index, batch := range opened {
			if batch == nil || !batch.Ok || batch.Cards == nil {
				t.Fatalf("the %s could not open the wizard while the other device did: %+v", devices[index].Name, batch)
			}
			shown := []string{}
			for _, card := range bwCards(batch) {
				shown = append(shown, card.Key)
			}
			keys = append(keys, shown)
		}
		if len(keys[0]) != len(senders) || !slices.Equal(keys[0], keys[1]) {
			t.Fatalf("the two devices opened %v and %v", keys[0], keys[1])
		}
		choices := map[string]string{}
		for index, key := range keys[0] {
			// each device takes some of the cards
			choices[key] = []string{"block", "keep", "block"}[index]
			devices[index%2].Decide(ctx, t, key, choices[key])
		}
		reviews := map[*bwApp]string{}
		for _, device := range devices {
			reviews[device] = device.AwaitChoices(ctx, t, choices).Review
		}
		took := 0
		for index, batch := range both(func(device *bwApp) *sdk.SidecarBlockBatch { return device.TryDone(ctx, t, reviews[device]) }) {
			switch {
			case batch != nil && batch.Ok && batch.Done:
				took += 1
				if batch.Blocked != 2 || batch.Kept != 1 {
					t.Errorf("Done on the %s reads %d blocked and %d kept", devices[index].Name, batch.Blocked, batch.Kept)
				}
			case batch == nil || batch.Message == "":
				t.Errorf("the %s's Done was refused with no words: %+v", devices[index].Name, batch)
			}
		}
		if took != 1 {
			t.Errorf("Done took effect %d times", took)
		}
		for _, device := range devices {
			texts := []string{}
			bw.await(ctx, t, "the result on the "+device.Name, func() error {
				entries := bwEntries(t, device.History(ctx, t))
				texts = texts[:0]
				for _, key := range keys[0] {
					entry := entries[key]
					if entry == nil || entry.Card.Decision != choices[key] {
						return fmt.Errorf("its history of %s reads %+v, not %s", key, entry, choices[key])
					}
					texts = append(texts, entry.Card.Name+": "+entry.State)
				}
				return nil
			})
			bw.closing.Screens().Showed(device.Name, "history", strings.Join(texts, "\n"))
			if batch := device.Batch(ctx, t); batch.Cards.Len() != 0 {
				t.Errorf("the %s still shows %d cards", device.Name, batch.Cards.Len())
			}
		}
		bw.closing.Screens().Says("phone", "history", senders[0].name)
		bw.closing.Screens().Says("laptop", "history", senders[0].name)

		// what either of them blocked is refused, through an edge that has just started too
		bw.Chaos(t)
		bw.await(ctx, t, "the laptop to hold the set of that Done", func() error {
			publication, err := bw.Handset.Mail(ctx, t).BlockPublicationForTest(ctx)
			if err != nil {
				return err
			}
			set := bw.Receiver.Mail(ctx, t).BlockSetForTest(bw.Handset.MailboxId(t))
			if publication == nil || set == nil || set.Version < publication.Version {
				return fmt.Errorf("the phone published %+v and the laptop holds %+v", publication, set)
			}
			return nil
		})
		for _, sender := range senders {
			if choices[sender.key()] != "block" {
				continue
			}
			if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, newBw5ListDelivery(sender.list, bw.Address, sender.name+" again")); !answer.blocked() {
				t.Errorf("%s was answered %q", sender.name, answer.Reply)
			}
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "harbor.example")
}

// The block set's own statement in the log, by whichever of her two devices was the first to publish it.
func userBwSecretBy(t testing.TB, bw *bwCase) string {
	t.Helper()
	signer := bw.Receiver.SecretSigner(t)
	for _, device := range []*bwApp{bw.Handset, bw.Receiver} {
		if device != nil && device.sidecarId == signer {
			return "repo_create(secret) by " + device.Name
		}
	}
	t.Fatalf("%s, no device of Dana's, made her block set", signer)
	return ""
}

// A sender's connection, open until the case ends it.
func (self *bwCase) dial(ctx context.Context, t testing.TB, source int) *bwMta {
	t.Helper()
	mta, err := openBwMta(ctx, self.World, self.Dns, self.settings.Sender.SourceAddresses[source], self.settings.Sender)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mta.Close() })
	return mta
}

// The deposits Dana's receiver has made into her mailbox.
func (self *bwCase) deposits(ctx context.Context, t testing.TB) int {
	t.Helper()
	repo := self.Receiver.app.Core().EvsClient().Repo(self.Receiver.MailboxId(t))
	return countOfflineMailDeposits(t, ctx, repo, self.Receiver.sidecarId, nil)
}

// BW-2's blocks: a spam domain and one address at a shop, both made in her wizard.
func userBw2Block(ctx context.Context, t testing.TB, bw *bwCase) {
	t.Helper()
	laptop := bw.Receiver
	offers, shop, friends := bw.Domains.Get(t, "offers.example"), bw.Domains.Get(t, "shop.example"), bw.Domains.Get(t, "friends.example")
	const shopSubject = "Thirty new kettles"
	deliveries := []*bwDelivery{
		{From: shop.Address("deals"), To: []string{bw.Address}, Message: &bwMessage{
			From: shop.Address("deals"), To: bw.Address, Subject: shopSubject, Body: "Kettles in every color.", Signer: shop,
		}},
		{From: friends.Address("robin"), To: []string{bw.Address}, Message: &bwMessage{
			From: friends.Address("robin"), To: bw.Address, Subject: "Saturday", Body: "Shall we walk along the river?", Signer: friends,
		}},
	}
	offerSubjects := []string{}
	for index := range 3 {
		subject := fmt.Sprintf("You were picked %d", index+1)
		offerSubjects = append(offerSubjects, subject)
		address := offers.Address(fmt.Sprintf("team%d", index+1))
		deliveries = append(deliveries, &bwDelivery{From: address, To: []string{bw.Address}, Message: &bwMessage{
			From: address, To: bw.Address, Subject: subject, Body: "Answer today.", Signer: offers,
		}})
	}
	if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, deliveries...); err != nil {
		t.Fatal(err)
	}
	for _, delivery := range deliveries {
		bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
	}
	laptop.AwaitMessages(ctx, t, len(deliveries), 0)
	laptop.Mark(ctx, t, map[string]any{"verdict": "spam"}, slices.DeleteFunc(laptop.Messages(ctx, t, "inbox"), func(message *sidecar.MailInboxMessage) bool {
		return !slices.Contains(offerSubjects, message.Subject)
	})...)
	laptop.AwaitMessages(ctx, t, 2, len(offerSubjects))
	cards := bwCards(laptop.Batch(ctx, t))
	if len(cards) != 1 || cards[0].Key != "domain:"+offers.Name || cards[0].Kind != "spam" || cards[0].Unsubscribe != "none" {
		t.Fatalf("the wizard shows %+v, not the spam domain alone", cards)
	}
	bw.closing.Screens().Showed("laptop", "cleanup", userBw1CardText(cards[0]))
	bw.closing.Screens().Says("laptop", "cleanup", offers.Name, "Blocks only")
	laptop.Decide(ctx, t, cards[0].Key, "block")
	laptop.Done(ctx, t)
	if key := laptop.BlockSenderOf(ctx, t, shopSubject, "block"); key != "address:"+shop.Address("deals") {
		t.Fatalf("blocking the shop's sender blocked %s", key)
	}
	bw.AwaitRefused(ctx, t, shop.Address("deals"))
	bw.statements = append(bw.statements, "repo_create(secret) by laptop")
}

// What a refusal may not hold: Dana's name or address, or why.
func userBw2RequireNeutral(t testing.TB, bw *bwCase, from string, reply *sidecartest.MailReply) {
	t.Helper()
	if text := reply.String(); text != bwReplyBlocked {
		t.Errorf("RCPT from %s was answered %q, not %q", from, text, bwReplyBlocked)
	}
	for _, word := range []string{"dana", bw.Address, "block", "spam", "list"} {
		if strings.Contains(strings.ToLower(reply.String()), strings.ToLower(word)) {
			t.Errorf("the refusal of %s says %q", from, word)
		}
	}
}

// Mail from the address and the domain Dana blocked is refused at RCPT, to her alone and before a byte of it is sent,
// with one text for every block; an unrelated sender's is taken on the same connection, and a null reverse-path's is.
func TestE2eUserBw2(t *testing.T) {
	runBwCase(t, "BW-2", func(settings *bwHomeSettings) { settings.WithoutPhone = true }, func(ctx context.Context, t testing.TB, bw *bwCase) {
		userBw2Block(ctx, t, bw)
		capture := bw.World.T3().Net().Capture()
		// mxedge carries the session sealed: neither who wrote nor what they were told is in anything a service holds
		bw.closing.Plant(capture, "blocked address", bw.Domains.Get(t, "shop.example").Address("deals"))
		capture.Forbid("refusal", []byte(bwReplyBlocked))
		deposited := bw.deposits(ctx, t)
		bw.Chaos(t)
		mta := bw.dial(ctx, t, 0)
		for _, from := range []string{
			bw.Domains.Get(t, "shop.example").Address("deals"), "DEALS@Shop.Example",
			bw.Domains.Get(t, "offers.example").Address("team1"), bw.Domains.Get(t, "offers.example").Address("never-seen"),
			bw.Domains.Get(t, "spring.offers.example").Address("bounce"),
		} {
			replies, err := mta.Begin(from, bw.Address)
			if err != nil {
				t.Fatal(err)
			}
			userBw2RequireNeutral(t, bw, from, replies[0])
			// with no recipient there is nothing to send, so no message can be taken and bounced afterwards
			if reply, err := mta.Command("DATA"); err != nil || reply.Code/100 != 5 {
				t.Errorf("DATA after a refused recipient was answered %s (%v)", reply, err)
			}
			if err := mta.Abandon(); err != nil {
				t.Fatal(err)
			}
		}
		if after := bw.deposits(ctx, t); after != deposited {
			t.Errorf("the refused transactions started %d deposits", after-deposited)
		}
		bw.closing.Screens().Showed("laptop", "blocked sender", bw.Domains.Get(t, "shop.example").Address("deals"))

		// another sender at the shop, and a stranger, on the same connection
		accepted := []string{"The shop's other desk", "A stranger's letter"}
		for index, domain := range []*bwDomain{bw.Domains.Get(t, "shop.example"), bw.Domains.Get(t, "strangers.example")} {
			from := domain.Address("hello")
			message, err := (&bwMessage{From: from, To: bw.Address, Subject: accepted[index], Body: "Good morning.", Signer: domain}).Bytes(ctx)
			if err != nil {
				t.Fatal(err)
			}
			replies, err := mta.Begin(from, bw.Address)
			if err != nil || !replies[0].Is(250) {
				t.Fatalf("%s, whom nobody blocked, was answered %v (%v)", from, replies, err)
			}
			if reply, err := mta.End(message); err != nil || !reply.Is(250) {
				t.Fatalf("%s's message was answered %s (%v)", from, reply, err)
			}
		}
		bw.Receiver.AwaitMessages(ctx, t, 4, 3)

		// A notice's null reverse-path is taken whoever it speaks of.
		replies, err := mta.Begin("", bw.Address)
		if err != nil || !replies[0].Is(250) {
			t.Errorf("a null reverse-path was answered %v (%v)", replies, err)
		}
		if err := mta.Abandon(); err != nil {
			t.Error(err)
		}
	}, "offers.example", "spring.offers.example", "shop.example", "friends.example", "strangers.example")
}

// BW-2's live leg: a real Gmail and a real Outlook account, each blocked by Dana, get a bounce that names the refusal.
func TestE2eUserBw2Live(t *testing.T) {
	t.Skip("not run: needs the live leg's Gmail and Outlook test accounts and a network that takes mail from the internet on port 25")
}

// Dana's laptop goes away while a blocked sender's session is open. Its next one, taken as soon as the laptop answers
// again, is refused as before: the laptop has her blocks before it takes its first recipient.
func TestE2eUserBw2ReceiverRestart(t *testing.T) {
	runBwCase(t, "BW-2", func(settings *bwHomeSettings) { settings.WithoutPhone = true }, func(ctx context.Context, t testing.TB, bw *bwCase) {
		userBw2Block(ctx, t, bw)
		from := bw.Domains.Get(t, "shop.example").Address("deals")
		bw.closing.Plant(bw.World.T3().Net().Capture(), "blocked address", from)
		bw.closing.Screens().Showed("laptop", "blocked sender", from)
		deposited := bw.deposits(ctx, t)
		open := bw.dial(ctx, t, 0)
		replies, err := open.Begin(from, bw.Address)
		if err != nil {
			t.Fatal(err)
		}
		userBw2RequireNeutral(t, bw, from, replies[0])

		// The laptop draws new provide keys at each start, so it refuses the contract that a service's client still
		// holds for the run before, and ends that one sequence. The client opens another, as the retry below shows.
		receiver := regexp.QuoteMeta(bw.Receiver.app.Core().Identity().ClientId.String())
		for _, end := range []string{
			`exit contract verification failed \(Service\)$`,
			`ack could not register contracts = Contract verification failed\.$`,
			`exit could not receive ack = Contract verification failed\.$`,
		} {
			if err := bw.closing.Surprises().Expect("the restarted laptop refuses a contract made for its last run",
				sidecartest.CaseSurpriseError, `\] \[r\]`+receiver+`<-`+caseRedisId+` s\([0-9a-f-]+\) `+end, 0, 4); err != nil {
				t.Fatal(err)
			}
		}
		bw.Receiver.Stop(ctx, t)
		if err := open.Abandon(); err == nil {
			t.Error("the session outlived the laptop's app")
		}
		bw.Chaos(t)
		// the sender's queue is waiting before the laptop is back, so its retry is the first session there is
		type answer struct {
			replies []*sidecartest.MailReply
			err     error
		}
		retried := make(chan answer, 1)
		go func() {
			mta, err := openBwMta(ctx, bw.World, bw.Dns, bw.settings.Sender.SourceAddresses[1], bw.settings.Sender)
			if err != nil {
				retried <- answer{err: err}
				return
			}
			defer mta.Close()
			replies, err := mta.Begin(from, bw.Address)
			retried <- answer{replies: replies, err: err}
		}()
		bw.Receiver.Start(ctx, t)
		select {
		case answer := <-retried:
			if answer.err != nil || len(answer.replies) != 1 {
				t.Fatalf("the sender's retry: %v", answer.err)
			}
			userBw2RequireNeutral(t, bw, from, answer.replies[0])
		case <-ctx.Done():
			t.Fatalf("the sender's retry never ended: %v", ctx.Err())
		}
		if after := bw.deposits(ctx, t); after != deposited {
			t.Errorf("the restart let %d of a blocked sender's messages in", after-deposited)
		}
	}, "offers.example", "shop.example", "friends.example")
}

// The most blocks a mailbox holds, 5,000: the check at RCPT is as quick as with one, and asks no storage, which is away
// while the senders call.
func TestE2eUserBw2FiveThousand(t *testing.T) {
	const blockMaxCount = 5000
	runBwCase(t, "BW-2", func(settings *bwHomeSettings) { settings.WithoutPhone = true }, func(ctx context.Context, t testing.TB, bw *bwCase) {
		userBw2Block(ctx, t, bw)
		laptop := bw.Receiver
		crowd := bw.Domains.Get(t, "strangers.example")
		addresses := []string{}
		for index := range blockMaxCount - 2 {
			addresses = append(addresses, crowd.Address(fmt.Sprintf("sender-%04d", index)))
		}
		bw.closing.Plant(bw.World.T3().Net().Capture(), "blocked address", addresses[0])
		look := laptop.holdMailPass(ctx, t)
		defer look()
		began := time.Now()
		if err := laptop.Mail(ctx, t).AddAddressBlocksForTest(ctx, addresses, 250); err != nil {
			t.Fatalf("fill Dana's block set: %v", err)
		}
		t.Logf("%d blocks were filed in %s", len(addresses), time.Since(began))
		history := laptop.History(ctx, t)
		if history.Count != blockMaxCount || history.Entries.Len() != blockMaxCount {
			t.Fatalf("the history lists %d blocks of %d entries, not %d", history.Count, history.Entries.Len(), blockMaxCount)
		}
		bw.closing.Screens().Showed("laptop", "history", bwEntries(t, history)["address:"+addresses[0]].Card.Name)
		// one more says that the set is full, and which blocks are oldest
		if err := laptop.Mail(ctx, t).AddAddressBlocksForTest(ctx, []string{crowd.Address("one-more")}); !errors.Is(err, sidecar.ErrMailBlockFull) {
			t.Errorf("block %d was answered %v", blockMaxCount+1, err)
		}
		if history.Oldest == nil || history.Oldest.Len() == 0 {
			t.Error("a full block set names no oldest block to undo")
		}
		look()
		bw.Chaos(t)
		bw.AwaitRefused(ctx, t, addresses[len(addresses)-1])

		mta := bw.dial(ctx, t, 0)
		// The receiver has met Dana's address and read her network's status and limits in this session.
		if replies, err := mta.Begin(crowd.Address("not-one-of-them"), bw.Address); err != nil || !replies[0].Is(250) {
			t.Fatalf("a sender she did not block was answered %v (%v)", replies, err)
		}
		if err := mta.Abandon(); err != nil {
			t.Fatal(err)
		}
		resume := bw.withoutStorage(t)
		defer resume()
		slowest := time.Duration(0)
		for index, from := range []string{addresses[0], addresses[len(addresses)/2], addresses[len(addresses)-1], bw.Domains.Get(t, "offers.example").Address("team9"), crowd.Address("not-one-of-them")} {
			started := time.Now()
			replies, err := mta.Begin(from, bw.Address)
			if err != nil {
				t.Fatal(err)
			}
			slowest = max(slowest, time.Since(started))
			if index < 4 {
				userBw2RequireNeutral(t, bw, from, replies[0])
			} else if !replies[0].Is(250) {
				t.Errorf("without storage a sender she did not block was answered %s", replies[0])
			}
			if err := mta.Abandon(); err != nil {
				t.Fatal(err)
			}
		}
		// MAIL and RCPT together, far inside the five minutes a sender waits for each (RFC 5321 §4.5.3.2)
		if limit := 5 * time.Second; limit < slowest {
			t.Errorf("a check against %d blocks took %s", blockMaxCount, slowest)
		}
		t.Logf("the slowest MAIL and RCPT against %d blocks took %s with the store away", blockMaxCount, slowest)
	}, "offers.example", "shop.example", "friends.example", "strangers.example")
}

// The newsletter of a case about several inboxes, its first issue taken for to in one transaction while nobody has
// blocked anybody, so nothing is split; and a shop's mail to Dana, whom she blocks beside it, so that a receiver that
// refuses the shop at RCPT is known to hold her block of the newsletter too.
func userBw3Letters(ctx context.Context, t testing.TB, office *bwOffice, to ...*bwInbox) *bwList {
	t.Helper()
	list := newBwList(office.Domains.Get(t, "harbor.example"), "Harbor tide tables", "tides")
	first := list.Message(to[0].Address, "Tides, issue 1", "High water at nine.")
	want := []string{}
	for range to {
		want = append(want, "250 ")
	}
	office.RequireSend(ctx, t, list.Bounce, first, to, want, "250 ")
	office.AwaitHeld(ctx, t, first.Subject, to...)
	return list
}

// The shop's address, which Dana blocks after the newsletter.
func userBw3Shop(t testing.TB, office *bwOffice) string {
	t.Helper()
	return office.Domains.Get(t, "shop.example").Address("deals")
}

// Dana blocks the newsletter by its List-Id and the shop by its address, and every receiver holds both.
func userBw3Block(ctx context.Context, t testing.TB, office *bwOffice, list *bwList) {
	t.Helper()
	dana := office.Dana
	shop := office.Domains.Get(t, "shop.example")
	kettles := &bwMessage{From: userBw3Shop(t, office), To: dana.Address, Subject: "Thirty new kettles", Body: "Kettles in every color.", Signer: shop}
	office.RequireSend(ctx, t, kettles.From, kettles, []*bwInbox{dana}, []string{"250 "}, "250 ")
	office.AwaitHeld(ctx, t, kettles.Subject, dana)
	for _, block := range []struct{ subject, key string }{
		{subject: "Tides, issue 1", key: "list:" + list.Id},
		{subject: kettles.Subject, key: "address:" + kettles.From},
	} {
		card := office.Block(ctx, t, dana, block.subject)
		if card.Key != block.key {
			t.Fatalf("blocking the sender of %q blocked %s", block.subject, card.Key)
		}
		office.ShowCard(dana, card)
	}
	office.closing.Plant(office.World.T3().Net().Capture(), "blocked list", list.Name)
	office.closing.Plant(office.World.T3().Net().Capture(), "blocked address", kettles.From)
	office.AwaitReply(ctx, t, kettles.From, dana, bwReplyBlocked)
}

// Dana blocked a list by its List-Id, which only its message shows. One transaction to her and to another inbox takes
// her RCPT and puts the other's off, and the message is refused at its last byte with nothing of it kept; the sender's
// next transaction brings the other inbox its copy.
func TestE2eUserBw3(t *testing.T) {
	runBwOffice(t, "BW-3", defaultBwOfficeSettings(1, false, "harbor.example", "shop.example", "strangers.example"), func(ctx context.Context, t testing.TB, office *bwOffice) {
		dana, other := office.Dana, office.Others[0]
		// no inbox of the first transaction has a block set, and it was not split
		list := userBw3Letters(ctx, t, office, dana, other)
		userBw3Block(ctx, t, office, list)
		office.Chaos(t)
		deposited := office.Deposits(ctx, t, dana)
		issue := func(to *bwInbox, number int) *bwMessage {
			return list.Message(to.Address, fmt.Sprintf("Tides, issue %d", number), fmt.Sprintf("High water, issue %d.", number))
		}

		both := []*bwInbox{dana, other}
		second := issue(dana, 2)
		office.RequireSend(ctx, t, list.Bounce, second, both, []string{"250 ", bwReplySplit}, bwReplyBlocked)
		office.RequireSend(ctx, t, list.Bounce, second, []*bwInbox{other}, []string{"250 "}, "250 ")
		office.AwaitHeld(ctx, t, second.Subject, other)

		// the other inbox first: hers is the one put off, and the copy already on its way is never refused for her
		third := issue(other, 3)
		office.RequireSend(ctx, t, list.Bounce, third, []*bwInbox{other, dana}, []string{"250 ", bwReplySplit}, "250 ")
		office.RequireSend(ctx, t, list.Bounce, third, []*bwInbox{dana}, []string{"250 "}, bwReplyBlocked)
		office.AwaitHeld(ctx, t, third.Subject, other)

		// the same by BDAT, refused at its last chunk
		fourth := issue(dana, 4)
		office.requireSend(ctx, t, list.Bounce, fourth, 256, both, []string{"250 ", bwReplySplit}, bwReplyBlocked)

		// two addresses in one From, the second of them blocked, from an envelope sender that is not
		strangers := office.Domains.Get(t, "strangers.example")
		pair := &bwMessage{
			From: strangers.Address("hello") + ", " + userBw3Shop(t, office), To: dana.Address,
			Subject: "From the two of us", Body: "Good morning from us both.", Signer: strangers,
		}
		office.RequireSend(ctx, t, strangers.Address("hello"), pair, []*bwInbox{dana}, []string{"250 "}, bwReplyBlocked)

		if after := office.Deposits(ctx, t, dana); after != deposited {
			t.Errorf("the refused messages left %d deposits in Dana's mailbox", after-deposited)
		}
		office.RequireNotHeld(ctx, t, dana, second.Subject, third.Subject, fourth.Subject, pair.Subject)

		// two of Dana's own addresses are one mailbox with one block set, whichever way the message goes
		errands := office.AddAddress(ctx, t, dana, "errands")
		own := []*bwInbox{dana, errands}
		office.AwaitReply(ctx, t, "nobody@mta.sender.example", errands, "250 ")
		fifth := issue(dana, 5)
		office.RequireSend(ctx, t, list.Bounce, fifth, own, []string{"250 ", "250 "}, bwReplyBlocked)
		letter := &bwMessage{From: strangers.Address("hello"), To: dana.Address, Subject: "A stranger's letter", Body: "Good morning.", Signer: strangers}
		office.RequireSend(ctx, t, letter.From, letter, own, []string{"250 ", "250 "}, "250 ")
		office.AwaitHeld(ctx, t, letter.Subject, dana)
		office.RequireNotHeld(ctx, t, dana, fifth.Subject)
	})
}

// A newsletter Dana blocked still reaches everybody else its sender writes to: another inbox, and the group inbox she
// reads herself. In one transaction to all of them hers alone is refused. When another person blocks it too, each has a
// block set of their own, and the rest still receive it.
func TestE2eUserBw4(t *testing.T) {
	runBwOffice(t, "BW-4", defaultBwOfficeSettings(2, true, "harbor.example", "shop.example"), func(ctx context.Context, t testing.TB, office *bwOffice) {
		dana, ana, ben, group := office.Dana, office.Others[0], office.Others[1], office.Group
		list := userBw3Letters(ctx, t, office, dana, ana, ben, group)
		userBw3Block(ctx, t, office, list)
		office.Chaos(t)
		deposited := office.Deposits(ctx, t, dana)
		issue := func(to *bwInbox, number int) *bwMessage {
			return list.Message(to.Address, fmt.Sprintf("Tides, issue %d", number), fmt.Sprintf("High water, issue %d.", number))
		}

		// to each alone
		for index, inbox := range []*bwInbox{ana, group} {
			alone := issue(inbox, index+2)
			office.RequireSend(ctx, t, list.Bounce, alone, []*bwInbox{inbox}, []string{"250 "}, "250 ")
			office.AwaitHeld(ctx, t, alone.Subject, inbox)
		}
		// to all three in one transaction, hers first
		all := issue(dana, 4)
		office.RequireSend(ctx, t, list.Bounce, all, []*bwInbox{dana, ana, group}, []string{"250 ", bwReplySplit, bwReplySplit}, bwReplyBlocked)
		office.RequireSend(ctx, t, list.Bounce, all, []*bwInbox{ana, group}, []string{"250 ", "250 "}, "250 ")
		office.AwaitHeld(ctx, t, all.Subject, ana, group)
		if after := office.Deposits(ctx, t, dana); after != deposited {
			t.Errorf("the newsletter left %d deposits in Dana's mailbox", after-deposited)
		}
		office.RequireNotHeld(ctx, t, dana, "Tides, issue 2", "Tides, issue 3", all.Subject)
		office.RequireBlockSets(t, dana)
		office.RequireUnnamed(t, list, userBw3Shop(t, office))

		if ana.Member == nil {
			// On Community every inbox of the network is Dana's: her mailbox has the one block set, her groups none.
			return
		}
		card := office.Block(ctx, t, ana, all.Subject)
		if card.Key != "list:"+list.Id {
			t.Fatalf("Ana blocked %s, not the newsletter", card.Key)
		}
		office.ShowCard(ana, card)
		office.RequireBlockSets(t, dana, ana)
		// Ana's block has reached a receiver once its end refuses her alone
		last := issue(ben, 5)
		office.AwaitEnd(ctx, t, list.Bounce, issue(ana, 6), ana, bwReplyBlocked)
		office.RequireSend(ctx, t, list.Bounce, last, []*bwInbox{ben, dana, ana}, []string{"250 ", bwReplySplit, bwReplySplit}, "250 ")
		office.AwaitHeld(ctx, t, last.Subject, ben)
		for _, blocked := range []*bwInbox{dana, ana} {
			office.RequireSend(ctx, t, list.Bounce, last, []*bwInbox{blocked}, []string{"250 "}, bwReplyBlocked)
			office.RequireNotHeld(ctx, t, blocked, last.Subject)
		}
	})
}
