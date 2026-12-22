//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-10 (INTEGRATION.md): a card offers to unsubscribe only for a list that can prove its own header, and otherwise says
// why it blocks and nothing more. Whatever Dana blocks here, no address or page a message names hears of it.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// One sender of BW-10's mail, and what its card and B19 must make of it.
type userBw10Sender struct {
	what string
	key  string
	// every one of its messages starts with it
	subject string
	folder  string
	// the server its List-Unsubscribe names, and the page there
	host string
	page string
	// why its card offers no unsubscribe, empty for the one that does
	why string
	// B19's refusal
	code string
}

// An Authentication-Results the sender wrote itself, under the name Dana's own receiver gives there.
func userBw10Claim(mxHost string, domain string, result string) string {
	return fmt.Sprintf("Authentication-Results: %s; spf=%s smtp.mailfrom=%s; dkim=%s header.d=%s header.s=s1; dmarc=%s header.from=%s",
		mxHost, result, domain, result, domain, result, domain)
}

// Dana's wizard shows a spammer, four lists that each fail one gate and one that passes them all; a list that wrote
// twice she meets from its message's menu. Every failing card says why, B19 refuses the same messages, and her blocks
// tell nobody. Then her yes to the one list that proved itself sends one request, by the same way out.
func TestE2eUserBw10(t *testing.T) {
	names := []string{"prizes.example", "harbor.example", "cedar.example", "relay.example", "orchard.example", "meadow.example", "lantern.example", "pottery.example"}
	runBwCase(t, "BW-10", nil, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, to, screens := bw.Handset, bw.Address, bw.closing.Screens()
		domain := func(name string) *bwDomain { return bw.Domains.Get(t, name) }
		senders := []*userBw10Sender{}
		deliveries := []*bwDelivery{}
		const body = "News for our readers."

		// a list whose signature covers both fields for leaving, until one of the cases below changes it
		list := func(what string, domainName string, name string, why string, code string) (*userBw10Sender, *bwList) {
			made := newBwList(domain(domainName), name, "news")
			sender := &userBw10Sender{
				what: what, key: "list:" + made.Id, subject: name + " ", folder: "inbox", host: "leave." + domainName, page: "/leave/dana-reader", why: why, code: code,
			}
			made.Unsubscribe, made.OneClick = "<https://"+sender.host+sender.page+">", true
			senders = append(senders, sender)
			return sender, made
		}

		spammer := &userBw10Sender{
			what: "a spammer", key: "address:" + domain("prizes.example").Address("lucky"), subject: "Lucky draw", folder: "spam",
			host: "leave.prizes.example", page: "/leave/dana-reader", why: "spam", code: "MAIL_UNSUBSCRIBE_SCOPE",
		}
		senders = append(senders, spammer)
		for index := range 3 {
			delivery := newBw9Forgery(domain("prizes.example"), bw.settings.Sender, "lucky", to, fmt.Sprintf("Lucky draw %d", index+1), "Answer today.")
			delivery.Message.Fields = []string{
				"List-Unsubscribe: <https://" + spammer.host + spammer.page + ">, <mailto:" + domain("prizes.example").Address("leave") + ">",
				"List-Unsubscribe-Post: List-Unsubscribe=One-Click",
			}
			deliveries = append(deliveries, delivery)
		}
		_, uncovered := list("a list whose signature leaves its header out", "harbor.example", "Harbor news", "sender_authentication", "MAIL_UNSUBSCRIBE_SIGNATURE")
		uncovered.Uncovered = true
		deliveries = append(deliveries, newBw9Issues(uncovered, to, 3, body)...)

		// its envelope passes SPF for its From, so DMARC passes; the signature over the header is another domain's
		_, foreign := list("a list another domain signs for", "cedar.example", "Cedar chess", "sender_authentication", "MAIL_UNSUBSCRIBE_SIGNATURE")
		for _, delivery := range newBw9Issues(foreign, to, 3, body) {
			delivery.Message.Signer = domain("relay.example")
			delivery.Message.Fields = append(delivery.Message.Fields, userBw10Claim(bw.Dns.MxHost, "cedar.example", "pass"))
			deliveries = append(deliveries, delivery)
		}
		twice, double := list("a list with two addresses to leave by", "orchard.example", "Orchard letters", "list_header", "MAIL_UNSUBSCRIBE_HEADER")
		for _, delivery := range newBw9Issues(double, to, 3, body) {
			delivery.Message.Fields = append(delivery.Message.Fields, "List-Unsubscribe: <https://"+twice.host+"/other/dana-reader>")
			delivery.Message.Covered = append(delivery.Message.Covered, "List-Unsubscribe")
			deliveries = append(deliveries, delivery)
		}
		website, page := list("a list with a website alone", "meadow.example", "Meadow digest", "website", "MAIL_UNSUBSCRIBE_HEADER")
		page.OneClick = false
		deliveries = append(deliveries, newBw9Issues(page, to, 3, body)...)
		rare, seldom := list("a list that wrote twice", "lantern.example", "Lantern walks", "too_few_messages", "MAIL_UNSUBSCRIBE_SCOPE")
		deliveries = append(deliveries, newBw9Issues(seldom, to, 2, body)...)
		proven, passes := list("a list that passes every gate", "pottery.example", "Pottery corner", "", "")
		for _, delivery := range newBw9Issues(passes, to, 3, body) {
			delivery.Message.Fields = append(delivery.Message.Fields, userBw10Claim(bw.Dns.MxHost, "pottery.example", "fail"))
			deliveries = append(deliveries, delivery)
		}
		hosts := []string{}
		for _, sender := range senders {
			hosts = append(hosts, sender.host)
		}
		servers := openBwListServers(t, hosts...)
		servers.Outside(t, "phone", phone.app.Core())
		servers.Outside(t, "laptop", bw.Receiver.app.Core())
		requireSilence := func(when string) {
			t.Helper()
			if sessions, dials, requests := servers.Used(); sessions != 0 || dials != 0 || requests != 0 {
				t.Errorf("%s her devices took %d exits, made %d connections and sent %d requests", when, sessions, dials, requests)
			}
			if taken := bw.bw9Taken(); len(taken) != 0 {
				t.Errorf("%s her network mailed %d messages", when, len(taken))
			}
		}
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "list name", passes.Name)
		bw.closing.Plant(capture, "list's page for her", proven.host+proven.page)
		bw.mailBw9(ctx, t, deliveries...)
		phone.AwaitMessages(ctx, t, len(deliveries)-3, 3)
		bw.Chaos(t)

		// 1 and 2. Each card's button and its reason, in the wizard or from the message's own menu.
		// She looks from the menu before she opens the wizard: an open batch is finished first, and has no room for a
		// card of a message's own.
		rareCard := phone.previewBw9(ctx, t, phone.awaitBw9Messages(ctx, t, rare.folder, rare.subject, 2)[0])
		cards := map[string]*sdk.SidecarBlockCard{}
		for _, card := range bwCards(phone.Batch(ctx, t)) {
			cards[card.Key] = card
		}
		if len(cards) != len(senders)-1 || cards[rare.key] != nil {
			t.Errorf("the wizard shows %d senders, the one that wrote twice among them: %t", len(cards), cards[rare.key] != nil)
		}
		latest := map[string]*sidecar.MailInboxMessage{}
		texts := []string{}
		for _, sender := range senders {
			held := phone.bw9Messages(ctx, t, sender.folder, sender.subject)
			if len(held) == 0 {
				t.Fatalf("the phone holds no mail of %s", sender.what)
			}
			latest[sender.key] = held[0]
			card := cards[sender.key]
			if sender == rare {
				card = rareCard
			}
			if card == nil {
				t.Errorf("the wizard has no card for %s", sender.what)
				continue
			}
			unsubscribe := "none"
			if sender.why == "" {
				unsubscribe = "post"
			}
			if card.Key != sender.key || card.Unsubscribe != unsubscribe || card.Why != sender.why {
				t.Errorf("the card of %s is %s and unsubscribes by %q (%q), not by %q (%q)", sender.what, card.Key, card.Unsubscribe, card.Why, unsubscribe, sender.why)
			}
			texts = append(texts, userBw1CardText(card)+"\n"+card.Why)
			if sender != rare && sender.why != "" {
				if answer := phone.TryDecide(ctx, t, sender.key, "unsubscribe_block"); answer.Ok {
					t.Errorf("the card of %s, which only blocks, took an unsubscribe", sender.what)
				}
			}
		}
		screens.Showed("phone", "cleanup", strings.Join(texts, "\n\n"))
		screens.Says("phone", "cleanup", "Unsubscribes, then blocks", "Blocks only", passes.Name)

		// Also: B19's Unsubscribe refuses the messages whose card only blocks.
		for _, sender := range senders {
			if sender.why == "" {
				continue
			}
			if answer := phone.unsubscribeBw9(t, latest[sender.key]); answer.Ok || answer.Code != sender.code || answer.Unsubscribe != nil {
				t.Errorf("Unsubscribe under the mail of %s answered %+v, not %s", sender.what, answer, sender.code)
			}
		}
		if pending := phone.app.GetApprovals().GetPending(); pending != nil {
			for index := range pending.Len() {
				// what she is told of her own devices is no question about a list, and the act her home's tap stood for at
				// its opening has no signed answer, so its request stays
				item := pending.Get(index)
				if item.Kind == sdk.SidecarApprovalKindRequest && !slices.Contains(bwOwnActs(), sidecar.SidecarActionKind(item.Action)) {
					t.Errorf("the refused unsubscribes left her a question about %s:\n%s", item.Action, item.Text)
				}
			}
		} else {
			t.Error("the phone could not read what it asks her")
		}
		requireSilence("before Done")

		// 1. She blocks every one that only blocks, and keeps the other.
		blocked := []string{}
		for _, sender := range senders {
			switch {
			case sender == rare:
				continue
			case sender.why == "":
				phone.Decide(ctx, t, sender.key, "keep")
			default:
				phone.Decide(ctx, t, sender.key, "block")
				blocked = append(blocked, sender.key)
			}
		}
		phone.Done(ctx, t)
		if key := phone.BlockSenderOf(ctx, t, latest[rare.key].Subject, "block"); key != rare.key {
			t.Errorf("the list that wrote twice was blocked as %s", key)
		}
		blocked = append(blocked, rare.key)
		bw.AwaitRefused(ctx, t, strings.TrimPrefix(spammer.key, "address:"))
		// her devices have worked through both Dones once the filter has learned the spammer and the list she kept
		phone.awaitBw9Trained(ctx, t, spammer.key)
		phone.awaitBw9Trained(ctx, t, proven.key)
		entries := bwEntries(t, phone.History(ctx, t))
		for _, key := range blocked {
			if entry := entries[key]; entry == nil || entry.State != "blocked" {
				t.Errorf("the history of %s reads %+v, not blocked", key, entry)
			}
		}
		for key, entry := range entries {
			// the page a website asks her to open is a link for her own tap, and no other sender has one
			want := ""
			if key == website.key {
				want = "https://" + website.host + website.page
			}
			if entry.UnsubscribeUrl != want {
				t.Errorf("the history of %s offers the page %q, not %q", key, entry.UnsubscribeUrl, want)
			}
		}
		requireSilence("after every block")

		// The silence means something: with her yes, the one list that proved itself hears from her by the same way out.
		if answer := phone.unsubscribeBw9(t, latest[proven.key]); !answer.Ok || answer.Unsubscribe == nil || answer.Unsubscribe.State != "pending" {
			t.Fatalf("Unsubscribe under the mail of %s answered %+v, not pending", proven.what, answer)
		}
		requireSilence("before her yes")
		newCasePerson(bw.closing, "dana", nil).approve(ctx, t, "phone", phone.app, &casePersonCard{
			Kind: sdk.SidecarApprovalKindRequest, Action: "mail_unsubscribe", Reads: []string{proven.host + proven.page},
		})
		bw.await(ctx, t, "the unsubscribe she approved", func() error {
			answer := phone.unsubscribeBw9(t, latest[proven.key])
			if !answer.Ok || answer.Unsubscribe == nil {
				return fmt.Errorf("it answered %s", answer.Code)
			}
			if answer.Unsubscribe.State != "sent" {
				return errors.New("it is " + answer.Unsubscribe.State)
			}
			return nil
		})
		taken := servers.Requests("")
		if len(taken) != 1 || taken[0].Host != proven.host || taken[0].Method != "POST" || taken[0].Target != proven.page || taken[0].Device != "phone" ||
			!slices.Equal(taken[0].Form["List-Unsubscribe"], []string{"One-Click"}) {
			t.Errorf("her one yes sent %d requests, the first %+v", len(taken), taken)
		}
		if mailed := bw.bw9Taken(); len(mailed) != 0 {
			t.Errorf("her network mailed %d messages", len(mailed))
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, names...)
}
