//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-11 (INTEGRATION.md) once more over the model of Dana's laptop (user_spam_model_test.go), which she picks for spam on
// her phone: that model hears of no decision of hers either, and what she decides on its spam teaches her filter.

package sidecare2e

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The model Dana picked reads each new message once, before she decides on it, and hears nothing of what she decides. What
// it says teaches her filter nothing, and what she decides on it does.
func TestE2eUserBw11DeskModel(t *testing.T) {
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
		page := openUserSpamChoicePage(t, phone.app, userSdkAccountApi(ctx, t, bw.Space, bw.Credential), "phone")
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
			if message.SpamReason != sidecar.MailInboxSpamReasonModel || message.SpamModel != userSpamDeskModelName || message.Verdict != "" {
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
