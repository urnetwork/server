//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-15 (§15.9.2, D-BW-2, D-BW-11, D-BW-13): Dana blocks one person from the message she is reading. The sheet has Block
// and Cancel and no Unsubscribe; the person's next message is refused before it is sent, and their own server's bounce
// tells them so. The shop's list message on the same line leaves the list too, and is refused with the same words.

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
	"github.com/urnetwork/sidecar/protocol"
)

// The notice a sender's own server writes to them when a message was refused: the reply word for word, and what came
// back (RFC 3464). Dana's network writes no such notice.
func bw15Bounce(delivery *bwDelivery, answer *bw13Answer) string {
	return strings.Join([]string{
		"To: " + delivery.From, "Subject: Undelivered mail returned to sender", "",
		"Final-Recipient: rfc822; " + delivery.To[0], "Action: failed",
		"Diagnostic-Code: smtp; " + answer.reply.String(), "",
		"Subject: " + delivery.Message.Subject, "", delivery.Message.Body,
	}, "\n")
}

// BW-15.
func TestE2eUserBw15(t *testing.T) {
	const (
		person    = "Sam Lee"
		shop      = "Kettle and Company"
		leaveHost = "leave.shop.example"
		refused   = "Shall we try next week instead?"
	)
	runBwCase(t, "BW-15", nil, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop, screens := bw.Handset, bw.Receiver, bw.closing.Screens()
		friends := bw.Domains.Get(t, "friends.example")
		sam := friends.Address("sam.lee")
		list := newBwList(bw.Domains.Get(t, "shop.example"), shop, "news")
		list.Unsubscribe, list.OneClick = "<https://"+leaveHost+"/leave/dana>", true
		servers := openBwListServers(t, leaveHost)
		servers.Outside(t, "phone", phone.app.Core())
		servers.Outside(t, "laptop", laptop.app.Core())
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "blocked person", sam)
		bw.closing.Plant(capture, "blocked list", list.Id)
		bw.closing.Plant(capture, "refused subject", refused)
		letter := func(subject string) *bwDelivery {
			return newBw13Letter(friends, "sam.lee", person, bw.Address, subject, "Hello Dana. "+subject)
		}
		issue := func(index int) *bwDelivery {
			return newBw13Issue(list, bw.Address, fmt.Sprintf("Kettle news %d", index))
		}

		bw.mail13(ctx, t, bw.Dns, letter("Lunch on Friday?"), issue(1), issue(2), issue(3))
		letters := awaitBw13Subjects(ctx, t, phone, "inbox", "Lunch on Friday?")
		issues := awaitBw13Subjects(ctx, t, phone, "inbox", "Kettle news 1", "Kettle news 2", "Kettle news 3")

		// 1. She reads Sam's message on her phone and taps "Block sender". The sheet names one person and has no
		// Unsubscribe, and Cancel leaves everything as it was.
		if read := openBw13Message(ctx, t, phone, letters[0]); read.ListMail || !strings.Contains(read.Text, "Lunch on Friday?") {
			t.Errorf("Sam's message opened as a list's (%t) with the text %q", read.ListMail, read.Text)
		}
		checkPerson := func(what string, card *sdk.SidecarBlockCard) {
			t.Helper()
			if card.Kind != "person" || card.Name != person || card.Key != "address:"+sam || card.Unsubscribe != "none" || card.Why != "not_a_list" {
				t.Errorf("%s reads %+v, not one person with only Block", what, card)
			}
		}
		checkPerson("the preview of Sam", previewBw13Sender(ctx, t, phone, letters[0]))
		if records, secrets := phone.Records(ctx, t), phone.Repos(t, protocol.RepoKind_REPO_KIND_SECRET); len(records) != 0 || len(secrets) != 0 {
			t.Errorf("a sheet she cancelled left %d records and %d block sets", len(records), len(secrets))
		}
		if answer := bw.send13(ctx, t, letter("Or on Saturday?")); !answer.taken() {
			t.Errorf("after Cancel Sam's message was answered %s", answer.reply)
		}
		awaitBw13Subjects(ctx, t, laptop, "inbox", "Or on Saturday?")

		// She blocks them after all.
		sheet := openBw13Sheet(ctx, t, phone, letters[0])
		checkPerson("Sam's sheet", sheet)
		screens.Showed("phone", "block sheet", userBw1CardText(sheet))
		if answer := phone.TryDecide(ctx, t, sheet.Key, "unsubscribe_block"); answer == nil || answer.Ok {
			t.Errorf("a person's sheet took an unsubscribe: %+v", answer)
		}
		phone.Decide(ctx, t, sheet.Key, "block")
		if done := phone.Done(ctx, t); done.Blocked != 1 || done.Unsubscribing != 0 {
			t.Errorf("blocking Sam reads %d blocked and unsubscribing from %d", done.Blocked, done.Unsubscribing)
		}
		bw.AwaitRefused(ctx, t, sam)
		bw.Chaos(t)

		// 2. Sam's next message is refused at RCPT, before a byte of it leaves their server, and that server's bounce
		// brings them the reply.
		next := letter(refused)
		answer := bw.send13(ctx, t, next)
		if !answer.atEnvelope {
			t.Errorf("Sam's message was answered %s at its end, not at RCPT", answer.reply)
		}
		userBw2RequireNeutral(t, bw, sam, answer.reply)
		screens.Showed("Sam's mail", "bounce", bw15Bounce(next, answer))
		screens.Says("Sam's mail", "bounce", bwReplyBlocked, refused)

		// One address tag: nobody else at Sam's provider is refused, and Sam is however their message travels.
		if answer := bw.send13(ctx, t, newBw13Letter(friends, "sam.leeds", "Sam Leeds", bw.Address, "The other Sam", "Good morning.")); !answer.taken() {
			t.Errorf("another person at Sam's provider was answered %s", answer.reply)
		}
		forwarded := letter("By way of another address")
		forwarded.From = friends.Address("forwarder")
		if answer := bw.send13(ctx, t, forwarded); !answer.refused() || answer.atEnvelope {
			t.Errorf("Sam's message in another envelope was answered %s (at the envelope %t)", answer.reply, answer.atEnvelope)
		}
		if history := phone.History(ctx, t); history.Count != 1 || history.Entries.Len() != 1 {
			t.Errorf("blocking one person made %d blocks in %d entries", history.Count, history.Entries.Len())
		}

		// The same line on the shop's newsletter leaves the list as well.
		opened := issues[slices.IndexFunc(issues, func(message *sidecar.MailInboxMessage) bool { return message.Subject == "Kettle news 3" })]
		if read := openBw13Message(ctx, t, phone, opened); !read.ListMail {
			t.Error("the shop's newsletter opened as a person's message")
		}
		listSheet := openBw13Sheet(ctx, t, phone, opened)
		if listSheet.Kind != "list" || listSheet.Name != shop || listSheet.Key != "list:"+list.Id || listSheet.Unsubscribe != "post" || listSheet.Why != "" {
			t.Errorf("the shop's sheet reads %+v, not a list to leave and block", listSheet)
		}
		screens.Showed("phone", "block sheet", userBw1CardText(listSheet))
		screens.Says("phone", "block sheet", person, sam, "Blocks only", shop, "Unsubscribes, then blocks")
		phone.Decide(ctx, t, listSheet.Key, "unsubscribe_block")
		if done := phone.Done(ctx, t); done.Blocked != 1 || done.Unsubscribing != 1 {
			t.Errorf("leaving the shop reads %d blocked and unsubscribing from %d", done.Blocked, done.Unsubscribing)
		}
		bw.approveUnsubscribe13(ctx, t, leaveHost)
		bw.await(ctx, t, "the shop to hear that she leaves", func() error {
			if taken := servers.Requests(leaveHost); len(taken) != 1 || taken[0].Method != "POST" {
				return fmt.Errorf("it took %d requests", len(taken))
			}
			return nil
		})
		listAnswer, took, passed := bw.await13(ctx, t, "the shop's newsletter to be refused", true, func(index int) *bwDelivery { return issue(3 + index) })
		t.Logf("the shop's newsletter was refused %s after her yes, with %d more taken before", took, len(passed))
		if listAnswer.atEnvelope || listAnswer.reply.String() != answer.reply.String() {
			t.Errorf("the shop was answered %s (at the envelope %t), and Sam %s", listAnswer.reply, listAnswer.atEnvelope, answer.reply)
		}
		userBw2RequireNeutral(t, bw, list.Id, listAnswer.reply)

		// What was refused is in no folder on either device, and in no store: no deposit waits to be filed, and each
		// device holds the messages that were taken and nothing else.
		bw.await(ctx, t, "every deposit to be filed", func() error {
			if standing := bw.deposits(ctx, t); standing != 0 {
				return fmt.Errorf("%d wait", standing)
			}
			return nil
		})
		taken := slices.Sorted(slices.Values(append([]string{
			"Lunch on Friday?", "Kettle news 1", "Kettle news 2", "Kettle news 3", "Or on Saturday?", "The other Sam",
		}, passed...)))
		awaitBw13Subjects(ctx, t, phone, "inbox", append([]string{"The other Sam", "Or on Saturday?"}, passed...)...)
		for _, device := range []*bwApp{phone, laptop} {
			held := []string{}
			bw.await(ctx, t, "the messages that were taken on the "+device.Name, func() error {
				if held = slices.Compact(slices.Sorted(slices.Values(bw13Held(ctx, t, device)))); len(held) < len(taken) {
					return fmt.Errorf("it holds %d of %d", len(held), len(taken))
				}
				return nil
			})
			if !slices.Equal(held, taken) {
				t.Errorf("the %s holds %q, not what was taken, %q", device.Name, held, taken)
			}
		}
		if sent, err := listBwMessages(ctx, laptop.Mail(ctx, t), sidecar.MailFolderSent); err != nil || len(sent) != 0 {
			t.Errorf("Dana's network wrote %d messages of its own about the refused ones (%v)", len(sent), err)
		}

		// Blocked senders, on her other device: Sam is there as Blocked, and Unblock lets them write again.
		var entry *sdk.SidecarBlockEntry
		bw.await(ctx, t, "Sam among the laptop's blocked senders", func() error {
			history := laptop.History(ctx, t)
			entry = bwEntries(t, history)["address:"+sam]
			if entry == nil || entry.State != "blocked" || entry.Card.Name != person || entry.Card.Kind != "person" || history.Count != 2 {
				return fmt.Errorf("its entry of Sam reads %+v among %d blocks", entry, history.Count)
			}
			screens.Showed("laptop", "blocked senders", bw13HistoryText(t, history))
			return nil
		})
		screens.Says("laptop", "blocked senders", person+" address:"+sam+": blocked", shop+" list:"+list.Id)
		bw.files = append(bw.files, &caseRepoFile{
			repo: laptop.app.Core().EvsClient().Repo(laptop.MailboxId(t)), path: readBw13Record(ctx, t, laptop, "address:"+sam).Path,
			// opened, answered and finished on her phone, unblocked on her laptop
			versions: []*caseFileWrite{{deviceName: "phone", byteCount: 1}, {deviceName: "phone", byteCount: 1}, {deviceName: "phone", byteCount: 1}, {deviceName: "laptop", byteCount: 1}},
		})
		laptop.unblock13(ctx, t, "address:"+sam)
		back, took, _ := bw.await13(ctx, t, "Sam's mail to be taken again", false, func(index int) *bwDelivery {
			return letter(fmt.Sprintf("Lunch at last, try %d", index))
		})
		t.Logf("Sam's message was taken %s after Unblock: %s", took, back.reply)
		bw.await(ctx, t, "Sam's message on the phone", func() error {
			for _, subject := range bw13Held(ctx, t, phone) {
				if strings.HasPrefix(subject, "Lunch at last") {
					return nil
				}
			}
			return errors.New("the phone does not hold it")
		})
		if history := laptop.History(ctx, t); history.Count != 1 || bw13Entry(t, history, "address:"+sam).State != "unblocked" {
			t.Errorf("after Unblock the laptop lists\n%s", bw13HistoryText(t, history))
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "friends.example", "shop.example")
}
