//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-5 (D-BW-2 to D-BW-4): a block names one list, one address or a spam domain, never more. Dana cleans up on her
// phone; her laptop takes her mail. The mail comes from a list that writes from two addresses, a spammer with four
// addresses at a domain of its own, another with four at a public mailbox provider, and one that shows her bank's name.

package sidecare2e

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// What a card's key may be: a list, one address or a domain, in lowercase, and nothing the message only came by.
func checkBw5Key(t testing.TB, card *sdk.SidecarBlockCard, home string, carriers ...string) {
	t.Helper()
	kind, value, _ := strings.Cut(card.Key, ":")
	domain := value[strings.LastIndex(value, "@")+1:]
	if value == "" || value != strings.ToLower(value) || strings.ContainsAny(value, " \"<>") {
		t.Errorf("a card has the key %q", card.Key)
	}
	if domain == home || strings.HasSuffix(domain, "."+home) {
		t.Errorf("a card names a domain of Dana's own network: %q", card.Key)
	}
	for _, carrier := range carriers {
		if domain == carrier {
			t.Errorf("a card is keyed by the domain that only carried or signed the mail: %q", card.Key)
		}
	}
	switch at := strings.Count(value, "@"); {
	case kind == "list" && at == 0, kind == "address" && at == 1:
	case kind == "domain" && at == 0 && strings.Contains(value, ".") && value != sidecar.MailPublicInboxDomainForTest() && card.Kind == "spam":
	default:
		t.Errorf("a %s card has the key %q", card.Kind, card.Key)
	}
}

// BW-5.
func TestE2eUserBw5(t *testing.T) {
	const bankName = "Harbor Savings Bank"
	const atlas, atlasKey = "The atlas you asked for", "address:nora+orders@xn--bcher-kva.example"
	// a provider of mailboxes to people with nothing in common, by the product's own list
	mailboxes := sidecar.MailPublicInboxDomainForTest()
	publicLocals := []string{"prize.desk", "winner.office", "lucky.draw", "claims.team"}
	parcelLocals := []string{"promo", "extra", "flash"}
	runBwCase(t, "BW-5", adjustBw5Home("BW-5", nil), func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, to := bw.Handset, bw.Address
		domain := func(name string) *bwDomain { return bw.Domains.Get(t, name) }
		_, home, _ := strings.Cut(to, "@")

		// Weeks of mail.
		deliveries := []*bwDelivery{}
		send := func(domainName string, localPart string, name string, subject string) *bwDelivery {
			delivery := newBw5Delivery(domain(domainName), localPart, name, to, subject, "What the message says: "+subject+".")
			deliveries = append(deliveries, delivery)
			return delivery
		}
		list := newBwList(domain("harbor.example"), "Harbor news", "news")
		moved := *list
		moved.Domain, moved.From, moved.Bounce = domain("pier.example"), domain("pier.example").Address("letters"), domain("pier.example").Address("letters-bounces")
		for index, from := range []*bwList{list, &moved, list, &moved} {
			deliveries = append(deliveries, newBw5ListDelivery(from, to, fmt.Sprintf("Harbor news %d", index+1)))
		}
		for index, localPart := range []string{"deal", "sale", "best", "gold"} {
			delivery := send("offers.example", localPart, "Offers", fmt.Sprintf("Offer %d for you", index+1))
			switch index {
			case 2:
				// in another domain's envelope: its own signature passes DMARC
				delivery.From = domain("relay.example").Address("bounces")
			case 3:
				// under another domain's signature: its own SPF passes DMARC
				delivery.Message.Signer = domain("relay.example")
			}
		}
		for _, localPart := range publicLocals {
			for index := range 3 {
				send(mailboxes, localPart, "Prize office", fmt.Sprintf("Prize %s %d", localPart, index+1))
			}
		}
		for index := range 3 {
			send("collect.example", "payee", bankName, fmt.Sprintf("Payment due %d", index+1))
		}
		for index, localPart := range []string{"chess", "choir", "garden", "rowing"} {
			send("club.example", localPart, "Club", fmt.Sprintf("Club evening %d", index+1)).Message.Fields = []string{"Precedence: bulk"}
		}
		send("parcel.example", "orders", "Parcel shop", "Your receipt for one lamp")
		for _, localPart := range parcelLocals {
			for index := range 3 {
				send("parcel.example", localPart, "Parcel shop", fmt.Sprintf("Parcel %s %d", localPart, index+1))
			}
		}
		send("xn--bcher-kva.example", "nora", "", atlas).Message.From = "Nora <Nora+Orders@Xn--Bcher-Kva.Example>"
		if err := deliverBwMail(ctx, bw.World, bw.Dns, bw.settings.Sender, deliveries...); err != nil {
			t.Fatal(err)
		}
		for _, delivery := range deliveries {
			bw.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
		}
		bw.await(ctx, t, "every message on the phone", func() error {
			if held := len(phone.Messages(ctx, t, "inbox")) + len(phone.Messages(ctx, t, "spam")); held != len(deliveries) {
				return fmt.Errorf("it holds %d of %d", held, len(deliveries))
			}
			return nil
		})
		markBw5Spam(ctx, t, phone, "Offer ", "Prize ", "Payment due ", "Parcel ")

		// What "Block sender" offers from one message, whoever wrote it. Nothing is decided here.
		messages := append(phone.Messages(ctx, t, "inbox"), phone.Messages(ctx, t, "spam")...)
		for _, sender := range []struct {
			subject string
			key     string
			kind    string
		}{
			{subject: atlas, key: atlasKey, kind: "person"},
			{subject: "Club evening 1", key: "address:chess@club.example", kind: "other"},
			{subject: "Club evening 4", key: "address:rowing@club.example", kind: "other"},
			{subject: "Harbor news 2", key: "list:news.harbor.example", kind: "list"},
			{subject: "Your receipt for one lamp", key: "address:orders@parcel.example", kind: "person"},
			{subject: "Parcel promo 1", key: "address:promo@parcel.example", kind: "spam"},
			{subject: "Offer 3 for you", key: "domain:offers.example", kind: "spam"},
			{subject: "Offer 4 for you", key: "domain:offers.example", kind: "spam"},
			{subject: "Prize lucky.draw 1", key: "address:lucky.draw@" + mailboxes, kind: "spam"},
		} {
			at := slices.IndexFunc(messages, func(message *sidecar.MailInboxMessage) bool { return message.Subject == sender.subject })
			if at < 0 {
				t.Errorf("the phone does not hold %q", sender.subject)
				continue
			}
			batch := previewBw5Sender(ctx, t, phone, messages[at])
			if batch == nil || !batch.Ok || batch.Cards == nil || batch.Cards.Len() != 1 {
				t.Errorf("the sender of %q has no one card: %+v", sender.subject, batch)
				continue
			}
			card := batch.Cards.Get(0)
			checkBw5Key(t, card, home, "relay.example")
			if card.Key != sender.key || card.Kind != sender.kind {
				t.Errorf("the sender of %q is %s of kind %s, not %s of kind %s", sender.subject, card.Key, card.Kind, sender.key, sender.kind)
			}
		}

		// 1 to 3. The wizard, batch after batch, until nobody is left to review: she blocks every card.
		blocked, cards := []string{}, map[string]*sdk.SidecarBlockCard{}
		for batch := phone.Batch(ctx, t); 0 < batch.Cards.Len(); batch = phone.Batch(ctx, t) {
			for _, card := range bwCards(batch) {
				if cards[card.Key] != nil {
					t.Fatalf("the wizard offered %s again", card.Key)
				}
				checkBw5Key(t, card, home, "relay.example")
				cards[card.Key] = card
				phone.Decide(ctx, t, card.Key, "block")
				blocked = append(blocked, card.Key)
			}
			phone.Done(ctx, t)
		}
		want := []string{"list:news.harbor.example", "domain:offers.example", "address:payee@collect.example"}
		for _, localPart := range publicLocals {
			want = append(want, "address:"+localPart+"@"+mailboxes)
		}
		for _, localPart := range parcelLocals {
			// a shop whose receipt she got is never offered whole
			want = append(want, "address:"+localPart+"@parcel.example")
		}
		slices.Sort(want)
		slices.Sort(blocked)
		if !slices.Equal(blocked, want) {
			t.Fatalf("the wizard's cards were\n%s\nnot\n%s", strings.Join(blocked, "\n"), strings.Join(want, "\n"))
		}
		for key, shown := range map[string]*sdk.SidecarBlockCard{
			"list:news.harbor.example":      {Name: "Harbor news", Kind: "list", Messages: 4},
			"domain:offers.example":         {Name: "offers.example", Kind: "spam", Messages: 4},
			"address:payee@collect.example": {Name: bankName, Kind: "spam", Messages: 3},
		} {
			if card := cards[key]; card.Name != shown.Name || card.Kind != shown.Kind || card.Messages != shown.Messages {
				t.Errorf("the card of %s reads %s %q with %d emails, not %s %q with %d", key, card.Kind, card.Name, card.Messages, shown.Kind, shown.Name, shown.Messages)
			}
		}
		// a bookshop's address from its message: in lowercase and A-labels, with its tag kept
		if key := phone.BlockSenderOf(ctx, t, atlas, "block"); key != atlasKey {
			t.Errorf("the bookshop was blocked as %s", key)
		}
		blocked = append(blocked, atlasKey)
		bw.Chaos(t)

		// A message in the name of her own network names nobody to block.
		forged := newBw5Delivery(domain("collect.example"), "payee.two", "", to, "Your mailbox is full", "Sign in to keep your mail.")
		forged.Message.From = "Post office <post@" + home + ">"
		if answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, forged); answer.taken() {
			folder := "spam"
			bw.await(ctx, t, "the forged message on the phone", func() error {
				for _, folder = range []string{"spam", "inbox"} {
					if len(listBw5Subjects(ctx, t, phone, folder, forged.Message.Subject)) == 1 {
						return nil
					}
				}
				return fmt.Errorf("neither Inbox nor Spam holds it")
			})
			if batch := previewBw5Sender(ctx, t, phone, awaitBw5Message(ctx, t, phone, folder, forged.Message.Subject)); batch == nil || batch.Ok {
				t.Errorf("a message in the name of Dana's own network offered a card: %+v", batch)
			}
		} else if answer.blocked() || !strings.HasPrefix(answer.Reply, "5") {
			t.Errorf("a message in the name of Dana's own network was answered %q", answer.Reply)
		}

		// The set her receiver matches by: a tag for each block, and none for what a block must not widen to.
		publication := readBw5Publication(ctx, t, phone.Mail(ctx, t))
		set, took := awaitBw5Set(ctx, t, "the laptop", bw.Receiver.Mail(ctx, t), phone.MailboxId(t), publication.Version)
		t.Logf("the laptop's receiver held set %d %s after it was asked for", set.Version, took)
		checkBw5Set(t, "the laptop's receiver", set, blocked, []string{
			"domain:" + mailboxes, "domain:harbor.example", "domain:pier.example", "domain:relay.example", "domain:collect.example",
			"domain:parcel.example", "domain:club.example", "domain:xn--bcher-kva.example", "address:nora@xn--bcher-kva.example",
			"address:news@harbor.example", "address:letters@pier.example", "address:bounces@relay.example",
			"address:statements@savings.example", "address:orders@parcel.example", "domain:example",
		})

		// What each block refuses, and what it leaves alone.
		jobs := newBwList(domain("harbor.example"), "Harbor jobs", "jobs")
		jobs.From = list.From
		single := func(domainName string, localPart string, name string, subject string) *bwDelivery {
			return newBw5Delivery(domain(domainName), localPart, name, to, subject, "What the message says: "+subject+".")
		}
		hidden := single("collect.example", "payee", "", "Payment due 5")
		hidden.From = domain("relay.example").Address("bounces")
		attempts := []struct {
			why      string
			delivery *bwDelivery
			refused  bool
			// refused at RCPT, by the envelope alone
			envelope bool
		}{
			{why: "the list from its first address", delivery: newBw5ListDelivery(list, to, "Harbor news 5"), refused: true},
			{why: "the list from its second address", delivery: newBw5ListDelivery(&moved, to, "Harbor news 6"), refused: true},
			{why: "another list from the first list's address", delivery: newBw5ListDelivery(jobs, to, "Harbor jobs 1")},
			{why: "a new address at a subdomain of the spam domain", delivery: single("spring.offers.example", "fresh", "", "One more offer"), refused: true, envelope: true},
			{why: "a new address at the spam domain", delivery: single("offers.example", "another", "", "Still an offer"), refused: true, envelope: true},
			{why: "the domain that carried some of the spam", delivery: single("relay.example", "service", "", "Relay service notes")},
			{why: "a blocked public mailbox", delivery: single(mailboxes, publicLocals[0], "", "One more prize"), refused: true, envelope: true},
			{why: "another person's mailbox at the public provider", delivery: single(mailboxes, "ada.friend", "Ada", "Dinner on Sunday")},
			{why: "the sender under the bank's name, without the name", delivery: single("collect.example", "payee", "", "Payment due 4"), refused: true, envelope: true},
			{why: "the same sender in another envelope", delivery: hidden, refused: true},
			{why: "the bank itself, under the same name", delivery: single("savings.example", "statements", bankName, "Your savings in autumn")},
			{why: "the shop's receipts", delivery: single("parcel.example", "orders", "Parcel shop", "Your receipt for a chair")},
			{why: "bulk mail nobody blocked", delivery: single("club.example", "chess", "Club", "Club evening 5")},
			{why: "the bookshop's blocked address in capitals", delivery: single("xn--bcher-kva.example", "NORA+Orders", "", "Another atlas"), refused: true, envelope: true},
			{why: "the bookshop's address without the tag", delivery: single("xn--bcher-kva.example", "nora", "", "A letter from Nora")},
		}
		accepted, refused := []string{}, []string{}
		for _, attempt := range attempts {
			answer := sendBw5Mail(ctx, t, bw.World, bw.Dns, bw.settings.Sender, attempt.delivery)
			switch {
			case attempt.refused:
				refused = append(refused, attempt.delivery.Message.Subject)
				if !answer.blocked() || answer.AtEnvelope != attempt.envelope {
					t.Errorf("%s was answered %q, at the envelope %t, not refused at the envelope %t", attempt.why, answer.Reply, answer.AtEnvelope, attempt.envelope)
				}
			case !answer.taken():
				t.Errorf("%s was refused: %q", attempt.why, answer.Reply)
			default:
				accepted = append(accepted, attempt.delivery.Message.Subject)
			}
		}
		held := []string{}
		bw.await(ctx, t, "what the blocks leave alone on the phone", func() error {
			held = held[:0]
			for _, folder := range []string{"inbox", "spam", "trash"} {
				for _, message := range phone.Messages(ctx, t, folder) {
					held = append(held, message.Subject)
				}
			}
			for _, subject := range accepted {
				if !slices.Contains(held, subject) {
					return fmt.Errorf("no folder holds %q", subject)
				}
			}
			return nil
		})
		for _, subject := range refused {
			if slices.Contains(held, subject) {
				t.Errorf("%q was refused and is in Dana's mail", subject)
			}
		}

		// The history names each choice by the same key.
		history := phone.History(ctx, t)
		entries, texts := bwEntries(t, history), []string{}
		if int(history.Count) != len(blocked) || len(entries) != len(blocked) {
			t.Errorf("the history counts %d and lists %d of %d blocks", history.Count, len(entries), len(blocked))
		}
		for _, key := range blocked {
			entry := entries[key]
			if entry == nil || entry.State != "blocked" {
				t.Errorf("the history of %s reads %+v", key, entry)
				continue
			}
			texts = append(texts, entry.Card.Name+" "+key)
		}
		bw.closing.Screens().Showed("phone", "history", strings.Join(texts, "\n"))
		bw.closing.Screens().Says("phone", "history", bankName+" address:payee@collect.example", "Harbor news list:news.harbor.example")
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "display name", bankName)
		bw.closing.Plant(capture, "list", "news.harbor.example")
		bw.closing.Plant(capture, "sender", "payee@collect.example")
		bw.files = append(bw.files, &caseRepoFile{
			repo: phone.app.Core().EvsClient().Repo(phone.MailboxId(t)), path: phone.Records(ctx, t)[atlasKey].Path,
			// opened, answered and finished
			versions: []*caseFileWrite{{deviceName: "phone", byteCount: 1}, {deviceName: "phone", byteCount: 1}, {deviceName: "phone", byteCount: 1}},
		})
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "harbor.example", "pier.example", "offers.example", "spring.offers.example", "relay.example", mailboxes, "collect.example",
		"savings.example", "club.example", "parcel.example", "xn--bcher-kva.example")
}
