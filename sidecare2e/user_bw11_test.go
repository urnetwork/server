//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-11 (INTEGRATION.md): what Dana's mailbox's own filter learns from the wizard. It learns her Keep and her Block on
// a Spam card, message by message and at most twenty, and nothing from a list she leaves, from the scores it gave or
// from the mail it filed itself.
//
// The case also names the model Dana picked for spam, which hears of no decision: TestE2eUserBw11Model, over her laptop's
// own model (user_spam_model_test.go).

package sidecare2e

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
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

// The model Dana picked reads each new message once, before she decides on it, and hears nothing of what she decides. What
// it says teaches her filter nothing, and what she decides on it does.
func TestE2eUserBw11Model(t *testing.T) {
	scripted, err := computetest.NewScriptedModel(nil)
	if err != nil {
		t.Fatal(err)
	}
	var model *userSpamModel
	adjust := func(*bwHomeSettings) {
		// the devices go by the release's list as the model's own files stand in it
		manifest := scripted.Manifest()
		model = newUserSpamModel(t, manifest)
		sidecar.UseInferReleaseManifestForTest(t, manifest)
	}
	runBwCase(t, "BW-11", adjust, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, to, screens := bw.Handset, bw.Address, bw.closing.Screens()
		defer model.tellFailure(ctx, t, "laptop", bw.Receiver.Mail(ctx, t))
		if err := bw.Receiver.app.Core().SetInferLocalEngine(model); err != nil {
			t.Fatal(err)
		}
		// her laptop has the model, and the choice that she makes on the phone is for both
		page := openUserSpamPage(t, phone.app, userSdkAccountApi(ctx, t, bw.Space, bw.Credential), "phone")
		page.pick(ctx, t, sdk.SidecarMailSpamModelDevice)

		const spammer, issueCount = "address:deals@prizes.example", 3
		newsletter := newBwList(bw.Domains.Get(t, "lantern.example"), "Lantern letter", "letter")
		bw.closing.Plant(bw.World.T3().Net().Capture(), "list name", newsletter.Name)
		deliveries := newBw9Issues(newsletter, to, issueCount, "river garden kettle")
		for index := range issueCount {
			deliveries = append(deliveries, newBw9Letter(bw.Domains.Get(t, "prizes.example"), "deals", to, fmt.Sprintf("Spin again %d", index+1), "Your lucky draw waits."))
		}
		bw.mailBw9(ctx, t, deliveries...)
		for _, message := range phone.awaitBw9Messages(ctx, t, "spam", "Spin again ", issueCount) {
			if message.SpamReason != sidecar.MailInboxSpamReasonModel || message.SpamModel != userSpamModelName || message.Verdict != "" {
				t.Errorf("%q is in Spam by %q of %q with the verdict %q, not by the model she picked", message.Subject, message.SpamReason, message.SpamModel, message.Verdict)
			}
		}
		phone.awaitBw9Messages(ctx, t, "inbox", newsletter.Name, issueCount)
		bw.await(ctx, t, "the model to have read all that came", func() error {
			if read := len(model.asked(t)); read < len(deliveries) {
				return fmt.Errorf("it read %d", read)
			}
			return nil
		})
		phone.requireBw9Filter(ctx, t, "once the model said what is spam", bw9Filter{})
		bw.Chaos(t)

		// She keeps the newsletter and blocks the spammer, on the phone. Her filter learns both.
		newsletterKey := "list:" + newsletter.Id
		cards := phone.answerBw9(ctx, t, map[string]string{spammer: "block", newsletterKey: "keep"})
		if cards[spammer].Kind != "spam" || cards[newsletterKey].Kind != "list" {
			t.Errorf("the cards are of kind %s and %s, not spam and list", cards[spammer].Kind, cards[newsletterKey].Kind)
		}
		screens.Showed("phone", "cleanup", userBw1CardText(cards[newsletterKey]))
		screens.Says("phone", "cleanup", newsletter.Name, "Blocks only")
		phone.awaitBw9Trained(ctx, t, spammer)
		phone.awaitBw9Trained(ctx, t, newsletterKey)
		learned := bw9Filter{Spam: issueCount, NotSpam: issueCount}
		phone.requireBw9Filter(ctx, t, "once she decided on both", learned)
		bw.AwaitRefused(ctx, t, strings.TrimPrefix(spammer, "address:"))

		// A friend's letters and the next issue of what she keeps: the model reads the letters alone. It takes the newest first, so
		// once it reads the second letter it has been through all that lay there with the first.
		const letter, secondLetter, next = "Quiet note", "Another quiet note", "The winter raffle"
		bw.mailBw9(ctx, t, &bwDelivery{From: newsletter.Bounce, To: []string{to}, Message: newsletter.Message(to, next, "One more lucky draw.")})
		phone.awaitBw9Messages(ctx, t, "inbox", next, 1)
		for _, subject := range []string{letter, secondLetter} {
			bw.mailBw9(ctx, t, newBw9Letter(bw.Domains.Get(t, "friends.example"), "ada", to, subject, "The teapot is yours."))
			bw.await(ctx, t, "the model to read the friend's "+subject, func() error {
				if countUserSpamAsked(model.asked(t), subject) == 0 {
					return errors.New("it has not")
				}
				return nil
			})
		}

		// asked holds each question to one message and the words that ask, so no decision of hers is in any
		asked := model.asked(t)
		if len(asked) != len(deliveries)+2 {
			t.Errorf("the model was asked %d times about %d messages: %q", len(asked), len(deliveries)+2, asked)
		}
		for index := range issueCount {
			for _, subject := range []string{fmt.Sprintf("%s %d", newsletter.Name, index+1), fmt.Sprintf("Spin again %d", index+1)} {
				if count := countUserSpamAsked(asked, subject); count != 1 {
					t.Errorf("the model read %q %d times", subject, count)
				}
			}
		}
		for _, subject := range []string{next, letter, secondLetter} {
			if len(phone.bw9Messages(ctx, t, "inbox", subject)) != 1 {
				t.Errorf("%q left her inbox", subject)
			}
		}
		phone.requireBw9Filter(ctx, t, "once the model read a friend's letter", learned)
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "friends.example", "lantern.example", "prizes.example")
}
