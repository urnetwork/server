//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-11 (INTEGRATION.md): what Dana's mailbox's own filter learns from the wizard. It learns her Keep and her Block on
// a Spam card, message by message and at most twenty, and nothing from a list she leaves, from the scores it gave or
// from the mail it filed itself.
//
// The model Dana picked for spam hears of no decision, and its own word teaches the filter nothing: TestE2eUserBw11Model.

package sidecare2e

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sidecar"
)

const (
	// How many of each kind Dana marks herself: what the filter needs before it speaks.
	userBw11MarkedCount = 10
	// The newsletter's issues in her Spam, and how many of them a decision may teach.
	userBw11IssueCount  = 22
	userBw11TaughtCount = 20
)

// Dana keeps a newsletter her filter had wrongly learned to dislike, then blocks a spammer and leaves a list, then
// changes the Keep to a Block. After each the filter has learned exactly what she said.
func TestE2eUserBw11(t *testing.T) {
	// under a domain that asks for nothing when DMARC fails, so her filter alone judges a forgery
	adjust := func(settings *bwHomeSettings) { settings.Sender.DmarcPolicy = "none" }
	runBwCase(t, "BW-11", adjust, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, to, screens := bw.Handset, bw.Address, bw.closing.Screens()
		domain := func(name string) *bwDomain { return bw.Domains.Get(t, name) }
		const loud = "casino winner lottery cash gamble payout jackpot bonus prize riches roulette wager"
		const quiet = "river garden kettle bicycle picnic library teapot orchard candle blanket"

		// Dana has marked ten messages of each kind, so her filter speaks. Each sender wrote once.
		deliveries := []*bwDelivery{}
		for index := range userBw11MarkedCount {
			deliveries = append(deliveries,
				newBw9Forgery(domain("strangers.example"), bw.settings.Sender, fmt.Sprintf("desk%d", index+1), to, fmt.Sprintf("Loud offer %d", index+1), loud),
				newBw9Letter(domain("friends.example"), fmt.Sprintf("friend%d", index+1), to, fmt.Sprintf("Quiet note %d", index+1), quiet))
		}
		bw.mailBw9(ctx, t, deliveries...)
		phone.Mark(ctx, t, map[string]any{"verdict": "spam"}, phone.awaitBw9Messages(ctx, t, "inbox", "Loud offer ", userBw11MarkedCount)...)
		phone.Mark(ctx, t, map[string]any{"verdict": "not_spam"}, phone.awaitBw9Messages(ctx, t, "inbox", "Quiet note ", userBw11MarkedCount)...)
		phone.requireBw9Filter(ctx, t, "once she marked ten of each", bw9Filter{Spam: userBw11MarkedCount, NotSpam: userBw11MarkedCount})

		// The newsletter's signed issues land in Spam by the filter's score alone, which teaches it nothing.
		newsletter := newBwList(domain("lantern.example"), "Lantern letter", "letter")
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "list name", newsletter.Name)
		bw.mailBw9(ctx, t, newBw9Issues(newsletter, to, userBw11IssueCount, "jackpot bonus prize")...)
		issues := phone.awaitBw9Messages(ctx, t, "spam", newsletter.Name, userBw11IssueCount)
		for _, issue := range issues {
			if issue.SpamReason != sidecar.MailInboxSpamReasonFilter || issue.Verdict != "" {
				t.Fatalf("%q is in Spam by %q with the verdict %q, not by the filter's score", issue.Subject, issue.SpamReason, issue.Verdict)
			}
		}
		learned := bw9Filter{Spam: userBw11MarkedCount, NotSpam: userBw11MarkedCount}
		phone.requireBw9Filter(ctx, t, "once it filed 22 issues as spam", learned)

		// 1. She keeps it. The filter learns its newest twenty as not spam, once each, and they move to her inbox.
		newsletterKey := "list:" + newsletter.Id
		cards := phone.answerBw9(ctx, t, map[string]string{newsletterKey: "keep"})
		screens.Showed("phone", "cleanup", userBw1CardText(cards[newsletterKey]))
		screens.Says("phone", "cleanup", newsletter.Name, "Blocks only")
		phone.awaitBw9Trained(ctx, t, newsletterKey)
		learned.NotSpam += userBw11TaughtCount
		phone.requireBw9Filter(ctx, t, "once she kept the newsletter", learned)
		slices.SortFunc(issues, func(a *sidecar.MailInboxMessage, b *sidecar.MailInboxMessage) int {
			return cmp.Or(cmp.Compare(b.TimeMillis, a.TimeMillis), cmp.Compare(a.Id, b.Id))
		})
		kept := phone.awaitBw9Messages(ctx, t, "inbox", newsletter.Name, userBw11TaughtCount)
		for _, issue := range issues[:userBw11TaughtCount] {
			if !slices.ContainsFunc(kept, func(message *sidecar.MailInboxMessage) bool {
				return message.Id == issue.Id && message.Verdict == "not_spam"
			}) {
				t.Errorf("%q, one of the newest twenty, was not taught as not spam", issue.Subject)
			}
		}
		phone.awaitBw9Messages(ctx, t, "spam", newsletter.Name, userBw11IssueCount-userBw11TaughtCount)

		// Its next issue is as loud as mail can be, and signed: it lands in her inbox because she kept the sender.
		// 2. The same words in its name, unsigned and from elsewhere, are the filter's to judge.
		const next = "The winter raffle"
		issue := &bwDelivery{From: newsletter.Bounce, To: []string{to}, Message: newsletter.Message(to, next, loud)}
		forged := &bwDelivery{From: newsletter.Bounce, To: []string{to}, Message: newsletter.Message(to, next, loud), Source: bw.settings.Sender.ForgedAddress}
		forged.Message.Changed = true
		bw.mailBw9(ctx, t, issue)
		if message := phone.awaitBw9Messages(ctx, t, "inbox", next, 1)[0]; message.SpamScore != 0 || message.Verdict != "" {
			t.Errorf("the kept newsletter's next issue has the score %d and the verdict %q", message.SpamScore, message.Verdict)
		}
		bw.Chaos(t)
		bw.mailBw9(ctx, t, forged)
		if message := phone.awaitBw9Messages(ctx, t, "spam", next, 1)[0]; message.SpamReason != sidecar.MailInboxSpamReasonSenderCheck || message.SpamScore < 500 {
			t.Errorf("the forged issue is in Spam by %q with the score %d", message.SpamReason, message.SpamScore)
		}
		if held := phone.bw9Messages(ctx, t, "inbox", next); len(held) != 1 {
			t.Errorf("her inbox holds %d issues under %q, not the signed one alone", len(held), next)
		}
		phone.requireBw9Filter(ctx, t, "once it judged a signed and a forged issue", learned)

		// 3. She blocks a spammer the filter caught, which it learns, and leaves a list, which it does not.
		const spammer = "address:deals@prizes.example"
		walks := newBwList(domain("harbor.example"), "Harbor walks", "walks")
		walks.Unsubscribe, walks.OneClick = "<https://leave.harbor.example/leave/dana-reader>", true
		servers := openBwListServers(t, "leave.harbor.example")
		servers.Outside(t, "phone", phone.app.Core())
		servers.Outside(t, "laptop", bw.Receiver.app.Core())
		deliveries = newBw9Issues(walks, to, 3, quiet)
		for index := range 3 {
			deliveries = append(deliveries, newBw9Letter(domain("prizes.example"), "deals", to, fmt.Sprintf("Spin again %d", index+1), loud))
		}
		bw.mailBw9(ctx, t, deliveries...)
		phone.awaitBw9Messages(ctx, t, "spam", "Spin again ", 3)
		phone.awaitBw9Messages(ctx, t, "inbox", walks.Name, 3)
		phone.requireBw9Filter(ctx, t, "once it filed a spammer's mail", learned)
		walksKey := "list:" + walks.Id
		cards = phone.answerBw9(ctx, t, map[string]string{spammer: "block", walksKey: "unsubscribe_block"})
		if cards[spammer].Kind != "spam" || cards[walksKey].Kind != "list" {
			t.Errorf("the cards are of kind %s and %s, not spam and list", cards[spammer].Kind, cards[walksKey].Kind)
		}
		phone.awaitBw9Trained(ctx, t, spammer)
		learned.Spam += 3
		// a device teaches a decision before it does its work, so by now the list's has had its chance
		phone.awaitBw9State(ctx, t, walksKey, "approval")
		phone.requireBw9Filter(ctx, t, "once she blocked a spammer and left a list", learned)
		if phone.bw9Record(ctx, t, walksKey).Trained {
			t.Error("leaving the list was taught to the filter")
		}
		for _, message := range phone.bw9Messages(ctx, t, "inbox", walks.Name) {
			if message.Verdict != "" {
				t.Errorf("%q has the verdict %q, which she never gave", message.Subject, message.Verdict)
			}
		}

		// Also: she turns the Keep into a Block, and the filter learns the same twenty again, as spam.
		phone.Decide(ctx, t, newsletterKey, "block")
		phone.requireBw9Filter(ctx, t, "before the change is done", learned)
		phone.Done(ctx, t)
		phone.awaitBw9Trained(ctx, t, newsletterKey)
		learned.Spam, learned.NotSpam = learned.Spam+userBw11TaughtCount, learned.NotSpam-userBw11TaughtCount
		phone.requireBw9Filter(ctx, t, "once the Keep became a Block", learned)
		phone.awaitBw9Messages(ctx, t, "spam", newsletter.Name, userBw11IssueCount)
		phone.awaitBw9State(ctx, t, newsletterKey, "blocked")
		phone.awaitBw9State(ctx, t, spammer, "blocked")
		bw.AwaitRefused(ctx, t, strings.TrimPrefix(spammer, "address:"))
		if _, _, requests := servers.Used(); requests != 0 {
			t.Errorf("the list she has not yet approved leaving was sent %d requests", requests)
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "strangers.example", "friends.example", "lantern.example", "prizes.example", "harbor.example")
}

// What BW-11 holds beyond her own filter: the model Dana picked for spam receives none of her decisions. It is her
// phone's (user_mail_spam_model_test.go), which keeps all that it is asked, and it judges the mail that she decides on.
func TestE2eUserBw11Model(t *testing.T) {
	const issueCount = 3
	const newsletterName, walksName, prize, next, note = "Lantern letter", "Harbor walks", "Spin again", "The winter raffle", "A note from a friend"
	const spammer = "address:deals@prizes.example"
	// the model finds the newsletter and the spammer to be spam, and lets the list through
	read, answers := []string{}, map[string]string{next: "yes"}
	for index := range issueCount {
		for _, name := range []string{newsletterName, prize, walksName} {
			subject := fmt.Sprintf("%s %d", name, index+1)
			read = append(read, subject)
			if name != walksName {
				answers[subject] = "Yes."
			}
		}
	}
	var engine *userSpamEngine
	runBwCase(t, "BW-11", func(*bwHomeSettings) { engine = newUserSpamEngine(t, answers) }, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, to, screens := bw.Handset, bw.Address, bw.closing.Screens()
		page := openUserSpamPage(ctx, t, phone)
		defer page.close()
		engine.install(ctx, t, phone, page)
		newsletter := newBwList(bw.Domains.Get(t, "lantern.example"), newsletterName, "letter")
		bw.closing.Plant(bw.World.T3().Net().Capture(), "list name", newsletter.Name)
		walks := newBwList(bw.Domains.Get(t, "harbor.example"), walksName, "walks")
		walks.Unsubscribe, walks.OneClick = "<https://leave.harbor.example/leave/dana-reader>", true
		servers := openBwListServers(t, "leave.harbor.example")
		servers.Outside(t, "phone", phone.app.Core())
		servers.Outside(t, "laptop", bw.Receiver.app.Core())

		// The model reads each message once, and files two of the three senders' as spam. That is its word and not hers, so
		// the filter learns nothing of it.
		deliveries := slices.Concat(newBw9Issues(newsletter, to, issueCount, "Six pages on lamps."), newBw9Issues(walks, to, issueCount, "A walk by the harbor."))
		for index := range issueCount {
			deliveries = append(deliveries, newBw9Letter(bw.Domains.Get(t, "prizes.example"), "deals", to, fmt.Sprintf("%s %d", prize, index+1), "One more turn."))
		}
		bw.mailBw9(ctx, t, deliveries...)
		for _, name := range []string{newsletterName, prize} {
			for _, message := range phone.awaitBw9Messages(ctx, t, "spam", name, issueCount) {
				requireUserSpamModel(t, phone, message, userSpamModelName)
			}
		}
		phone.awaitBw9Messages(ctx, t, "inbox", walksName, issueCount)
		engine.awaitAsked(ctx, t, "before she decides", read...)
		phone.requireBw9Filter(ctx, t, "once the model filed six messages as spam", bw9Filter{})
		bw.Chaos(t)

		// She keeps the newsletter, blocks the spammer and leaves the list. Her filter learns the first two.
		newsletterKey, walksKey := "list:"+newsletter.Id, "list:"+walks.Id
		cards := phone.answerBw9(ctx, t, map[string]string{newsletterKey: "keep", spammer: "block", walksKey: "unsubscribe_block"})
		screens.Showed("phone", "cleanup", userBw1CardText(cards[newsletterKey]))
		screens.Says("phone", "cleanup", newsletter.Name, "Blocks only")
		for key, kind := range map[string]string{newsletterKey: "spam", spammer: "spam", walksKey: "list"} {
			if cards[key].Kind != kind {
				t.Errorf("the card of %s is of kind %s, not %s", key, cards[key].Kind, kind)
			}
		}
		phone.awaitBw9Trained(ctx, t, newsletterKey)
		phone.awaitBw9Trained(ctx, t, spammer)
		phone.awaitBw9State(ctx, t, walksKey, "approval")
		phone.awaitBw9State(ctx, t, spammer, "blocked")
		learned := bw9Filter{Spam: issueCount, NotSpam: issueCount}
		phone.requireBw9Filter(ctx, t, "once she kept, blocked and left", learned)
		for _, message := range phone.awaitBw9Messages(ctx, t, "inbox", newsletterName, issueCount) {
			if message.Verdict != sidecar.MailInboxVerdictNotSpam || message.SpamModel != "" {
				t.Errorf("%q, which she kept, has the verdict %q and the model %q", message.Subject, message.Verdict, message.SpamModel)
			}
		}

		// The model hears of none of it: not of the decisions, not of a message again, and not of what the newsletter, which
		// she keeps, sends next. A stranger's letter is its next question.
		bw.mailBw9(ctx, t, &bwDelivery{From: newsletter.Bounce, To: []string{to}, Message: newsletter.Message(to, next, "A raffle for every reader.")},
			newBw9Letter(bw.Domains.Get(t, "friends.example"), "ada", to, note, "The lamp is lit."))
		phone.awaitBw9Messages(ctx, t, "inbox", next, 1)
		engine.awaitAsked(ctx, t, "after she decided", append(read, note)...)
		bw.AwaitRefused(ctx, t, strings.TrimPrefix(spammer, "address:"))
		phone.requireBw9Filter(ctx, t, "once the model read the next letter", learned)
		if _, _, requests := servers.Used(); requests != 0 {
			t.Errorf("the list she has not yet approved leaving was sent %d requests", requests)
		}
		engine.awaitAsked(ctx, t, "at the end", append(read, note)...)
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "friends.example", "lantern.example", "prizes.example", "harbor.example")
}
