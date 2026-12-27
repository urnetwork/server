//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What INTEGRATION.md's BW-13 to BW-16 read and do beside Dana's home (bw_home_test.go): one message to her with its one
// answer, the sheet "Block sender" opens from a message, weeks that pass for her devices' mail alone, and her yes to an
// unsubscribe on whichever device asks for it.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// What Dana's receiver answered one message, and whether it did so before a byte of it was sent.
type bw13Answer struct {
	reply      *sidecartest.MailReply
	atEnvelope bool
}

// The one refusal of a blocked sender.
func (self *bw13Answer) refused() bool { return self.reply.String() == bwReplyBlocked }

// Whether the message was taken.
func (self *bw13Answer) taken() bool { return !self.atEnvelope && self.reply.Is(250) }

// One message of a sender's own, signed by its domain and sent from its address.
func newBw13Letter(domain *bwDomain, localPart string, name string, to string, subject string, body string) *bwDelivery {
	address := domain.Address(localPart)
	return &bwDelivery{From: address, To: []string{to}, Message: &bwMessage{
		From: fmt.Sprintf("%q <%s>", name, address), To: to, Subject: subject, Body: body, Signer: domain,
	}}
}

// One message of a list to one reader, from the address its bounces go to.
func newBw13Issue(list *bwList, to string, subject string) *bwDelivery {
	return &bwDelivery{From: list.Bounce, To: []string{to}, Message: list.Message(to, subject, "In this one: "+subject+".")}
}

// Mails deliveries to the address dnsAnswer leads to, all of which the receiver takes, and counts what they draw of the
// network's mail.
func (self *bwCase) mail13(ctx context.Context, t testing.TB, dnsAnswer *WorldMailDns, deliveries ...*bwDelivery) {
	t.Helper()
	if err := deliverBwMail(ctx, self.World, dnsAnswer, self.settings.Sender, deliveries...); err != nil {
		t.Fatal(err)
	}
	for _, delivery := range deliveries {
		self.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
	}
}

// Sends one message over a connection of its own, and answers what the receiver said of it. One that is taken draws on
// the network's mail.
func (self *bwCase) send13(ctx context.Context, t testing.TB, delivery *bwDelivery) *bw13Answer {
	t.Helper()
	source := delivery.Source
	if !source.IsValid() {
		source = self.settings.Sender.SourceAddresses[0]
	}
	message, err := delivery.Message.Bytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mta, err := openBwMta(ctx, self.World, self.Dns, source, self.settings.Sender)
	if err != nil {
		t.Fatalf("send %q: %v", delivery.Message.Subject, err)
	}
	defer mta.Close()
	replies, err := mta.Begin(delivery.From, delivery.To...)
	if err != nil || len(replies) != len(delivery.To) {
		t.Fatalf("send %q: %v", delivery.Message.Subject, err)
	}
	for _, reply := range replies {
		if !reply.Is(250) {
			// with no recipient there is nothing to send, so no message can be taken and bounced afterwards
			if reply, err := mta.Command("DATA"); err != nil || reply.Code/100 != 5 {
				t.Errorf("DATA after a refused recipient was answered %s (%v)", reply, err)
			}
			return &bw13Answer{reply: reply, atEnvelope: true}
		}
	}
	reply, err := mta.End(message)
	if err != nil {
		t.Fatalf("the end of %q: %v", delivery.Message.Subject, err)
	}
	answer := &bw13Answer{reply: reply}
	if answer.taken() {
		self.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
	}
	return answer
}

// Sends next's messages until the receiver refuses one, or with refused false takes one, as it does once it holds
// Dana's newest block set. Answers how long that took and the subjects of every message it took on the way.
func (self *bwCase) await13(ctx context.Context, t testing.TB, what string, refused bool, next func(index int) *bwDelivery) (*bw13Answer, time.Duration, []string) {
	t.Helper()
	start := time.Now()
	taken := []string{}
	var answer *bw13Answer
	index := 0
	self.await(ctx, t, what, func() error {
		index += 1
		delivery := next(index)
		answer = self.send13(ctx, t, delivery)
		if answer.taken() {
			taken = append(taken, delivery.Message.Subject)
		}
		if refused && !answer.refused() || !refused && !answer.taken() {
			return fmt.Errorf("message %d was answered %s", index, answer.reply)
		}
		return nil
	})
	return answer, time.Since(start), taken
}

// Waits until the device's folder holds a message under each of subjects.
func awaitBw13Subjects(ctx context.Context, t testing.TB, device *bwApp, folder string, subjects ...string) []*sidecar.MailInboxMessage {
	t.Helper()
	var found []*sidecar.MailInboxMessage
	device.home.await(ctx, t, fmt.Sprintf("%d messages in the %s's %s", len(subjects), device.Name, folder), func() error {
		found = slices.DeleteFunc(device.Messages(ctx, t, folder), func(message *sidecar.MailInboxMessage) bool {
			return !slices.Contains(subjects, message.Subject)
		})
		for _, subject := range subjects {
			if !slices.ContainsFunc(found, func(message *sidecar.MailInboxMessage) bool { return message.Subject == subject }) {
				return fmt.Errorf("it does not hold %q", subject)
			}
		}
		return nil
	})
	return found
}

// Every subject the device lists, wherever it filed the message: everything outside Trash, and Trash.
func bw13Held(ctx context.Context, t testing.TB, device *bwApp) []string {
	t.Helper()
	mail := device.Mail(ctx, t)
	subjects := []string{}
	for _, folder := range []sidecar.MailFolder{sidecar.MailFolderAll, sidecar.MailFolderInbox, sidecar.MailFolderSpam, sidecar.MailFolderTrash} {
		entries, err := listBwMessages(ctx, mail, folder)
		if err != nil {
			t.Fatalf("list the %s's mail folder %d: %v", device.Name, folder, err)
		}
		for _, entry := range entries {
			subjects = append(subjects, entry.Entry.GetSubject())
		}
	}
	return subjects
}

// Marks messages on the device, as many as one tap may name at a time.
func markBw13(ctx context.Context, t testing.TB, device *bwApp, mark map[string]any, messages []*sidecar.MailInboxMessage) {
	t.Helper()
	const flagMaxCount = 32
	for part := range slices.Chunk(messages, flagMaxCount) {
		device.Mark(ctx, t, mark, part...)
	}
}

// Opens a message on the device as a tap on it does: it is read, and marked seen.
func openBw13Message(ctx context.Context, t testing.TB, device *bwApp, message *sidecar.MailInboxMessage) *sidecar.MailInboxRead {
	t.Helper()
	answer, err := device.app.GetMail().Inbox().Read(message.Id)
	opened := struct {
		Ok   bool                   `json:"ok"`
		Read *sidecar.MailInboxRead `json:"read"`
	}{}
	if err != nil || json.Unmarshal([]byte(answer), &opened) != nil || !opened.Ok || opened.Read == nil {
		t.Fatalf("the %s did not open %q: %v %s", device.Name, message.Subject, err, answer)
	}
	device.Mark(ctx, t, map[string]any{"seen": true}, message)
	return opened.Read
}

// A message's id as the wizard's calls take it.
func bw13MessageId(t testing.TB, message *sidecar.MailInboxMessage) *sdk.Id {
	t.Helper()
	ref, err := sidecar.ParseMailMessageRef(message.Id)
	if err != nil {
		t.Fatal(err)
	}
	messageId, err := sdk.ParseId(ref.Id.String())
	if err != nil {
		t.Fatal(err)
	}
	return messageId
}

// The one card "Block sender" shows for a message before Dana chooses. Cancel leaves it at that.
func previewBw13Sender(ctx context.Context, t testing.TB, device *bwApp, message *sidecar.MailInboxMessage) *sdk.SidecarBlockCard {
	t.Helper()
	batch := bwAnswer(ctx, t, "preview the sender of "+message.Subject, func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
		device.app.GetMail().PreviewBlockSender(bw13MessageId(t, message), callback)
	})
	if batch == nil || !batch.Ok || batch.Cards == nil || batch.Cards.Len() != 1 {
		t.Fatalf("the sender of %q has no one card on the %s: %+v", message.Subject, device.Name, batch)
	}
	return batch.Cards.Get(0)
}

// The sheet Dana goes on with from the message's menu: its one card, open for her choice.
func openBw13Sheet(ctx context.Context, t testing.TB, device *bwApp, message *sidecar.MailInboxMessage) *sdk.SidecarBlockCard {
	t.Helper()
	batch := bwAnswer(ctx, t, "block the sender of "+message.Subject, func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
		device.app.GetMail().BlockSender(bw13MessageId(t, message), callback)
	})
	if batch == nil || !batch.Ok || batch.Cards == nil || batch.Cards.Len() != 1 {
		t.Fatalf("the sheet of %q did not open on the %s: %+v", message.Subject, device.Name, batch)
	}
	return batch.Cards.Get(0)
}

// Dana's Unblock on the device's list of blocked senders.
func (self *bwApp) unblock13(ctx context.Context, t testing.TB, key string) {
	t.Helper()
	userVariantResult(ctx, t, "unblock "+key+" on the "+self.Name, func(callback sdk.SidecarResultCallback) {
		self.app.GetMail().Unblock(key, callback)
	})
}

// The history's entry of one key, which it must have.
func bw13Entry(t testing.TB, history *sdk.SidecarBlockHistory, key string) *sdk.SidecarBlockEntry {
	t.Helper()
	entry := bwEntries(t, history)[key]
	if entry == nil {
		t.Fatalf("the history has no entry of %s:\n%s", key, bw13HistoryText(t, history))
	}
	return entry
}

// The mailbox's record of one key, which it must have.
func readBw13Record(ctx context.Context, t testing.TB, device *bwApp, key string) *bwRecord {
	t.Helper()
	record := device.Records(ctx, t)[key]
	if record == nil {
		t.Fatalf("the mailbox has no record of %s", key)
	}
	return record
}

// The history's rows as text, for the close to look at: who, by what key, and what stands.
func bw13HistoryText(t testing.TB, history *sdk.SidecarBlockHistory) string {
	t.Helper()
	rows := []string{}
	for _, entry := range bwEntries(t, history) {
		rows = append(rows, entry.Card.Name+" "+entry.Card.Key+": "+entry.State)
	}
	slices.Sort(rows)
	return strings.Join(rows, "\n")
}

// Waits until one of Dana's devices asks her about the one unsubscribe under way, and answers yes there. Either may:
// the first of them to take the job up asks.
func (self *bwCase) approveUnsubscribe13(ctx context.Context, t testing.TB, reads ...string) {
	t.Helper()
	var asking *bwApp
	self.await(ctx, t, "a device to ask about the unsubscribe", func() error {
		for _, device := range []*bwApp{self.Handset, self.Receiver} {
			pending := device.app.GetApprovals().GetPending()
			if pending == nil {
				continue
			}
			for index := range pending.Len() {
				if pending.Get(index).Action == "mail_unsubscribe" {
					asking = device
					return nil
				}
			}
		}
		return errors.New("neither the phone nor the laptop asks")
	})
	newCasePerson(self.closing, "dana", nil).approve(ctx, t, asking.Name, asking.app, &casePersonCard{
		Kind: sdk.SidecarApprovalKindRequest, Action: "mail_unsubscribe", Reads: reads,
	})
}

// Has Dana's devices' mail, and nothing else of theirs, run on a clock the case moves: the wizard's sixty and ninety
// days are read from it. Their tokens and signed writes stay on the servers' time. The outside zones are signed for the
// whole span, since a receiver checks them by its mail's clock.
func moveBw13Mail(settings *bwHomeSettings, span time.Duration) *sidecartest.CaseClock {
	clock := sidecartest.NewCaseClock(nil, nil)
	adjust := settings.AdjustMail
	settings.AdjustMail = func(name string, mail *sidecar.MailSettings) {
		if adjust != nil {
			adjust(name, mail)
		}
		mail.SetClockForTest(clock)
	}
	settings.Configure = append(settings.Configure, func(world *WorldSettings) {
		if world.Dnssec == nil {
			world.Dnssec = defaultWorldDnssecSettings()
		}
		world.Dnssec.SignatureValidity = max(world.Dnssec.SignatureValidity, span)
	})
	return clock
}

// Moves her devices' mail to at. A sender's session must not be open across it, since its timeouts run on that clock.
func stepBw13Mail(ctx context.Context, t testing.TB, clock *sidecartest.CaseClock, at time.Time) {
	t.Helper()
	if err := clock.AdvanceTo(ctx, at); err != nil {
		t.Fatalf("pass the days until %s: %v", at.UTC(), err)
	}
}
