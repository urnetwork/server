//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-9 (INTEGRATION.md): a list that is left by mail. Dana unsubscribes on her phone, and once a device of hers can
// prove mail, one of them sends the one plain message to the address the list named, with its proof. A bounce, a body
// that asks for HTML, a Done on two devices at once and a week in which nothing can send it each end as she would expect.

package sidecare2e

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/model"
)

const (
	// How often a device looks at a waiting reply, a minute in the product.
	bw9RetryInterval = time.Second
	// How long a reply waits for one of Dana's computers (D-BW-8).
	bw9ReplyTimeout = 7 * 24 * time.Hour
)

// The stand-in for one device's prover hardware, which a case takes away and gives back: a host with no key set ready
// only queues (D-SMTP-18), as one that is busy or shut does.
type bw9Prover struct {
	*sidecartest.FakeSmtpProver
	ready *atomic.Bool
}

// See sidecar.SmtpProver.
func (self *bw9Prover) KeySet() []byte {
	if !self.ready.Load() {
		return nil
	}
	return self.FakeSmtpProver.KeySet()
}

// What proves Dana's mail, on her phone and on her laptop, both taken away and given back together: a phone proves its
// own mail (owner decisions 1197, 1214), so either may send what waits. And the edge's record of the proofs it was given.
type bw9Provers struct {
	ready atomic.Bool
	// by device name, set before the case runs and only read since
	devices map[string]*bw9Prover

	stateLock sync.Mutex
	// one each time the edge starts
	verifiers []*sidecartest.FakeSmtpProofVerifier
}

// Every send either device's prover started, and the devices that started them.
func (self *bw9Provers) Sends() (sends []*sidecartest.FakeSmtpProverSend, names []string) {
	for _, name := range []string{"laptop", "phone"} {
		for _, send := range self.devices[name].Sends() {
			sends = append(sends, send)
			names = append(names, name)
		}
	}
	return sends, names
}

// Whether the edge verified the part of send that ends the message's proof.
func (self *bw9Provers) edgeProved(send *sidecartest.FakeSmtpProverSend) bool {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(send.Parts) == 0 {
		return false
	}
	for _, verifier := range self.verifiers {
		for _, session := range verifier.Sessions() {
			for _, call := range session.Calls() {
				if call.Method == "VerifyPart" && call.Err == nil && call.Part.Last && 0 < len(call.Part.Proof) &&
					bytes.Equal(call.Part.SendId, send.Parts[0].SendId) {
					return true
				}
			}
		}
	}
	return false
}

// Exactly count replies went out, each by one send of one of Dana's devices whose proof the edge verified.
func (self *bw9Provers) requireProvenSends(t testing.TB, count int) {
	t.Helper()
	sends, names := self.Sends()
	if len(sends) != count {
		t.Errorf("Dana's devices sent %d times, not %d: %v", len(sends), count, names)
	}
	for index, send := range sends {
		if !self.edgeProved(send) {
			t.Errorf("the %s's send reached the edge with no proof of the whole message", names[index])
		}
		t.Logf("a reply left by Dana's %s", names[index])
	}
}

// Gives Dana's phone and laptop what proves mail, taken away until the case says so, and her world the edge they send
// through.
func bw9Sends(settings *bwHomeSettings) *bw9Provers {
	smoke := defaultWorldSmokeMailSettings()
	measure := smoke.Prover
	provers := &bw9Provers{devices: map[string]*bw9Prover{}}
	for _, name := range []string{"laptop", "phone"} {
		script := sidecartest.SmtpSendWorldProver(measure.DataProofByteCount)
		script.Measure = &sidecar.SmtpProverMeasure{
			DataProofBytes: measure.DataProofByteCount, DataBytesPerSecond: measure.DataBytesPerSecond,
			MeasureTime: time.Now(), UnitTime: measure.UnitTime, HeadByteCount: measure.HeadByteCount,
			HeaderRecordByteCount: measure.HeaderRecordByteCount, EnvelopeGroupCount: measure.EnvelopeGroupCount,
		}
		provers.devices[name] = &bw9Prover{FakeSmtpProver: sidecartest.NewFakeSmtpProver(script), ready: &provers.ready}
	}
	settings.Timeout = 9 * time.Minute
	settings.Blocks = append(slices.Clone(settings.Blocks), WorldBlockSmtpedge)
	settings.Configure = append(settings.Configure, func(settings *WorldSettings) {
		// the edge charges a connection once its verifier has let MAIL through, the record after EHLO's
		settings.SmtpFixtureVerifier = func(context.Context) sidecar.SmtpProofVerifier {
			verifier := sidecartest.NewFakeSmtpProofVerifier(&sidecartest.FakeSmtpProofScript{HoldAfterClientRecords: 3, MailForwardedAtClientRecord: 5})
			provers.stateLock.Lock()
			defer provers.stateLock.Unlock()
			provers.verifiers = append(provers.verifiers, verifier)
			return verifier
		}
	})
	settings.AdjustCore = func(name string, core *sidecar.SidecarSettings) {
		prover, ok := provers.devices[name]
		if !ok {
			return
		}
		core.Connect.SmtpProver = prover
		sender := core.Connect.SmtpSender
		sender.OutboxPollInterval, sender.DkimAnswerRetryInterval = time.Second, time.Second
		sender.RetryFirstTimeout, sender.RetryMaxTimeout = time.Second, 5*time.Second
	}
	settings.AdjustMail = func(name string, mail *sidecar.MailSettings) {
		mail.Vault.Block.RetryInterval = bw9RetryInterval
	}
	return provers
}

// Opens the wizard on the phone, where list has the one card and may be left by mail, and chooses that.
func (self *bwHome) chooseBw9Unsubscribe(ctx context.Context, t testing.TB, list *bwList) (string, *sdk.SidecarBlockCard) {
	t.Helper()
	cards := bwCards(self.Handset.Batch(ctx, t))
	key := "list:" + list.Id
	if len(cards) != 1 || cards[0].Key != key || cards[0].Kind != "list" || cards[0].Unsubscribe != "mailto" || cards[0].Why != "" {
		t.Fatalf("the wizard does not offer to leave %s by mail and block it: %d cards, %+v", list.Name, len(cards), cards)
	}
	self.Handset.Decide(ctx, t, key, "unsubscribe_block")
	return key, cards[0]
}

// The effect keys of the messages that wait in Dana's outbox, as the device reads it. One that a server has taken stays
// there until its approval's window ends, so that a retry finds it, and waits for nothing.
func (self *bwApp) bw9Outbox(ctx context.Context, t testing.TB) [][]byte {
	t.Helper()
	mailbox, err := self.Mail(ctx, t).SmtpMailbox()
	if err != nil {
		t.Fatal(err)
	}
	keys, err := mailbox.ListOutbox(ctx)
	if err != nil {
		t.Fatalf("the %s reads the outbox: %v", self.Name, err)
	}
	return slices.DeleteFunc(keys, func(key []byte) bool {
		outcomes, err := mailbox.ReadOutcomes(ctx, key)
		if err != nil && !errors.Is(err, sidecar.ErrSmtpMailboxNotFound) {
			t.Fatalf("the %s reads a message's outcomes: %v", self.Name, err)
		}
		return slices.ContainsFunc(outcomes, func(outcome *sidecar.SmtpDomainOutcome) bool {
			return outcome.Outcome == sidecar.SmtpOutcomeSent
		})
	})
}

// Waits until the lists' server has taken count messages, and answers the newest.
func (self *bwHome) awaitBw9Taken(ctx context.Context, t testing.TB, count int) *sidecartest.MxTransaction {
	t.Helper()
	self.await(ctx, t, fmt.Sprintf("the lists' server to take message %d", count), func() error {
		if taken := len(self.bw9Taken()); taken < count {
			return fmt.Errorf("it took %d", taken)
		}
		return nil
	})
	taken := self.bw9Taken()
	if len(taken) != count {
		t.Fatalf("the lists' server took %d messages, not %d", len(taken), count)
	}
	return taken[count-1]
}

// Holds one unsubscribe to §15.9.2's reply: one plain message from the address the list mails, to the URI's address and
// no other, with the subject and the text wanted, over TLS.
func (self *bwHome) requireBw9Reply(t testing.TB, taken *sidecartest.MxTransaction, to string, subject string, text string) {
	t.Helper()
	if !taken.Secure || !slices.Equal(taken.Recipients, []string{"<" + to + ">"}) {
		t.Fatalf("the unsubscribe went to %q (TLS %t), not to %s alone", taken.Recipients, taken.Secure, to)
	}
	if sender := strings.Trim(taken.Sender, "<>"); !strings.HasPrefix(sender, "bounces+") || strings.Contains(sender, self.Address) {
		t.Errorf("the unsubscribe's envelope names %q", sender)
	}
	message, err := mail.ReadMessage(bytes.NewReader(taken.Message))
	if err != nil {
		t.Fatalf("the unsubscribe is no message: %v", err)
	}
	from, err := message.Header.AddressList("From")
	if err != nil || len(from) != 1 || !strings.EqualFold(from[0].Address, self.Address) {
		t.Errorf("the unsubscribe is from %v, not Dana's address: %v", from, err)
	}
	if addressed, err := message.Header.AddressList("To"); err != nil || len(addressed) != 1 || addressed[0].Address != to {
		t.Errorf("the unsubscribe is addressed to %v: %v", addressed, err)
	}
	if got := message.Header.Get("Subject"); got != subject {
		t.Errorf("the unsubscribe's subject is %q, not %q", got, subject)
	}
	for _, name := range []string{"Cc", "Bcc", "Reply-To"} {
		if value := message.Header.Get(name); value != "" {
			t.Errorf("the unsubscribe carries %s: %s", name, value)
		}
	}
	kind, _, err := mime.ParseMediaType(message.Header.Get("Content-Type"))
	if err != nil || kind != "text/plain" {
		t.Errorf("the unsubscribe is %q: %v", message.Header.Get("Content-Type"), err)
	}
	body, err := io.ReadAll(message.Body)
	if err != nil || strings.TrimSpace(string(body)) != text {
		t.Errorf("the unsubscribe says %q, not %q: %v", body, text, err)
	}
}

// The connections of today's quota Dana's network has used, as her own session reads them.
func (self *bwHome) bw9Connections(ctx context.Context, t testing.TB) int64 {
	t.Helper()
	status := userTeamDomainCall[model.SmtpStatusResult](t, ctx, self.World, http.MethodGet, "/smtp/status", "Bearer "+self.Credential, nil)
	if status.Today == nil {
		t.Fatalf("the network's mail status counts no day: %+v", status)
	}
	return status.Today.ConnectionCount
}

// An unsubscribe leaves nothing that would let the list's address be mailed again, and nothing in Dana's Sent.
func (self *bwHome) requireBw9NoTrace(ctx context.Context, t testing.TB, to string) {
	t.Helper()
	client := self.Handset.Mail(ctx, t)
	if client.ApprovedRecipients().ApprovedAll(ctx, self.Address, []string{to}) {
		t.Errorf("the unsubscribe approved later mail to %s", to)
	}
	repo := self.Handset.app.Core().EvsClient().Repo(self.Handset.MailboxId(t))
	if listing, err := repo.List(ctx, &sidecar.EvsReadArgs{Path: "rcpt", Fresh: true}); !errors.Is(err, sidecar.ErrEvsPathAbsent) {
		t.Errorf("the mailbox holds approved recipients: %+v, %v", listing, err)
	}
	if sent, err := listBwMessages(ctx, client, sidecar.MailFolderSent); err != nil || len(sent) != 0 {
		t.Errorf("Dana's Sent holds %d messages: %v", len(sent), err)
	}
}

// The notice the list's server sends back once it finds it cannot deliver what it took, in the form Postfix gives it.
func bw9Notice(returned *sidecartest.MxTransaction, domain string, to string) []byte {
	const boundary = "4bW9notice/mx.sender.example"
	lines := []string{
		"From: MAILER-DAEMON@" + domain + " (Mail Delivery System)",
		"To: " + strings.Trim(returned.Sender, "<>"),
		"Subject: Undelivered Mail Returned to Sender",
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"Message-ID: <" + sidecar.NewId().String() + "@mx.sender.example>",
		"Auto-Submitted: auto-replied",
		"MIME-Version: 1.0",
		"Content-Type: multipart/report; report-type=delivery-status;",
		"\tboundary=\"" + boundary + "\"",
		"",
		"This is a MIME-encapsulated message.",
		"",
		"--" + boundary,
		"Content-Description: Notification",
		"Content-Type: text/plain; charset=us-ascii",
		"",
		"I'm sorry to have to inform you that your message could not",
		"be delivered to one or more recipients.",
		"",
		"--" + boundary,
		"Content-Description: Delivery report",
		"Content-Type: message/delivery-status",
		"",
		"Reporting-MTA: dns; mx.sender.example",
		"X-Postfix-Queue-ID: 4bW9notice",
		"Arrival-Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"",
		"Final-Recipient: rfc822; " + to,
		"Original-Recipient: rfc822;" + to,
		"Action: failed",
		"Status: 5.1.1",
		"Diagnostic-Code: X-Postfix; unknown user",
		"",
		"--" + boundary,
		"Content-Description: Undelivered Message",
		"Content-Type: message/rfc822",
		"",
	}
	notice := []byte(strings.Join(lines, "\r\n") + "\r\n")
	notice = append(notice, bytes.TrimRight(returned.Message, "\r\n")...)
	return append(notice, "\r\n\r\n--"+boundary+"--\r\n"...)
}

// Delivers message to the envelope address of one of Dana's own sends, from the null reverse path a notice has.
func (self *bwHome) bounceBw9(ctx context.Context, t testing.TB, returned *sidecartest.MxTransaction, message []byte) {
	t.Helper()
	bounce := strings.Trim(returned.Sender, "<>")
	_, domain, ok := strings.Cut(bounce, "@")
	if !ok {
		t.Fatalf("the send has no envelope sender: %q", returned.Sender)
	}
	answer, err := self.World.AwaitMailDns(ctx, domain, self.Dns.TlsaSpkiSha256s, nil)
	if err != nil {
		t.Fatalf("the MX of Dana's bounce address: %v", err)
	}
	mta, err := openBwMta(ctx, self.World, answer, self.settings.Sender.SourceAddresses[0], self.settings.Sender)
	if err != nil {
		t.Fatal(err)
	}
	defer mta.Close()
	replies, err := mta.Begin("", bounce)
	if err != nil || len(replies) != 1 || !replies[0].Is(250) {
		t.Fatalf("Dana's receiver did not take a notice to her bounce address: %+v, %v", replies, err)
	}
	if reply, err := mta.End(message); err != nil || !reply.Is(250) {
		t.Fatalf("Dana's receiver did not take the notice: %s, %v", reply, err)
	}
}

// Holds Dana's receiver to refusing another issue of the list, as it does whatever became of the unsubscribe.
func (self *bwHome) requireBw9Refused(ctx context.Context, t testing.TB, list *bwList) {
	t.Helper()
	message, err := list.Message(self.Address, list.Name+" again", "News for our readers.").Bytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mta, err := openBwMta(ctx, self.World, self.Dns, self.settings.Sender.SourceAddresses[0], self.settings.Sender)
	if err != nil {
		t.Fatal(err)
	}
	defer mta.Close()
	replies, err := mta.Begin(list.Bounce, self.Address)
	if err != nil || len(replies) != 1 {
		t.Fatalf("offer %s another issue: %+v, %v", list.Name, replies, err)
	}
	reply := replies[0]
	if reply.Is(250) {
		// a list is known by its List-Id, which comes with the message
		if reply, err = mta.End(message); err != nil {
			t.Fatal(err)
		}
	}
	if reply.String() != bwReplyBlocked {
		t.Fatalf("Dana's receiver answered another issue of %s with %s", list.Name, reply)
	}
}

// The Message-ID of a message the lists' server took, less its brackets.
func bw9MessageId(t testing.TB, taken *sidecartest.MxTransaction) string {
	t.Helper()
	message, err := mail.ReadMessage(bytes.NewReader(taken.Message))
	if err != nil {
		t.Fatal(err)
	}
	messageId := strings.Trim(message.Header.Get("Message-Id"), "<>")
	if messageId == "" {
		t.Fatal("the unsubscribe has no Message-ID")
	}
	return messageId
}

// Waits until the device shows count notices from a list's server among Dana's mail.
func (self *bwApp) awaitBw9Notices(ctx context.Context, t testing.TB, count int) {
	t.Helper()
	client := self.Mail(ctx, t)
	self.home.await(ctx, t, "the notice on the "+self.Name, func() error {
		found := 0
		for _, folder := range []sidecar.MailFolder{sidecar.MailFolderInbox, sidecar.MailFolderSpam} {
			entries, err := listBwMessages(ctx, client, folder)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				if entry.Entry.GetSubject() == "Undelivered Mail Returned to Sender" {
					found++
				}
			}
		}
		if found != count {
			return fmt.Errorf("it shows %d", found)
		}
		return nil
	})
}

// Dana leaves three lists by mail. The first takes her message and returns it later; the second is left on both of her
// devices at once and asks for HTML; the third is never told, because her laptop goes off before it can send.
func TestE2eUserBw9(t *testing.T) {
	if product := sidecar.DefaultMailBlockSettings(); product.ReplyTimeout != bw9ReplyTimeout {
		t.Fatalf("a reply waits %s for one of her computers, not 7 days", product.ReplyTimeout)
	}
	var prover *bw9Provers
	var clock *sidecartest.CaseClock
	runBwCase(t, "BW-9", func(settings *bwHomeSettings) {
		prover = bw9Sends(settings)
		clock = moveBw13Mail(settings, 2*bw9ReplyTimeout)
	}, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop, to, screens := bw.Handset, bw.Receiver, bw.Address, bw.closing.Screens()
		devices := []*bwApp{phone, laptop}
		if err := worldAgeMailEnable(ctx, bw.Network.NetworkId, defaultWorldSmokeMailSettings().SenderMailAge); err != nil {
			t.Fatal(err)
		}
		const news = "News for our readers."
		showed := func(device *bwApp, when string, entry *sdk.SidecarBlockEntry) {
			t.Helper()
			screens.Showed(device.Name, "the history "+when, entry.Card.Name+": "+entry.State+" "+entry.Failure)
			screens.Says(device.Name, "the history "+when, entry.Card.Name, entry.State)
		}

		// a list that names one address to leave by, a cc that nobody asked for, and other addresses to answer
		harborDomain := bw.Domains.Get(t, "harbor.example")
		harbor := newBwList(harborDomain, "Harbor news", "news")
		harborLeave := harborDomain.Address("leave")
		harbor.Unsubscribe = "<mailto:" + harborLeave + "?subject=unsubscribe&cc=" + harborDomain.Address("archive") + ">"
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "list name", harbor.Name)
		bw.closing.Plant(capture, "list identifier", harbor.Id)
		issues := newBw9Issues(harbor, to, 3, news)
		for _, issue := range issues {
			issue.Message.Fields = append(issue.Message.Fields, "Reply-To: "+harborDomain.Address("editor"))
		}
		bw.mailBw9(ctx, t, issues...)
		phone.awaitBw9Messages(ctx, t, "inbox", harbor.Name, 3)

		// 1. Dana leaves and blocks it on her phone; one message waits for her laptop, which sends it.
		harborKey, card := bw.chooseBw9Unsubscribe(ctx, t, harbor)
		screens.Showed("phone", "cleanup", userBw1CardText(card))
		screens.Says("phone", "cleanup", harbor.Name, "Unsubscribes, then blocks")
		if summary := phone.Done(ctx, t); summary.Unsubscribing != 1 || summary.Blocked != 1 {
			t.Errorf("Done's summary counts %d unsubscribes and %d blocks", summary.Unsubscribing, summary.Blocked)
		}
		phone.awaitBw9State(ctx, t, harborKey, "queued")
		if waiting := phone.bw9Outbox(ctx, t); len(waiting) != 1 {
			t.Errorf("%d messages wait in Dana's outbox, not one", len(waiting))
		}
		if sends, names := prover.Sends(); len(bw.bw9Taken()) != 0 || len(sends) != 0 {
			t.Fatalf("the unsubscribe left before a device could prove it: %d messages, sends by %v", len(bw.bw9Taken()), names)
		}
		if bw.run.Chaos {
			if err := bw.World.Restart(WorldBlockSmtpedge); err != nil {
				t.Fatalf("restart the mail edge: %v", err)
			}
			bw.run.AddFaults(1)
		}
		prover.ready.Store(true)

		// 2. The list's server receives that message and nothing else.
		reply := bw.awaitBw9Taken(ctx, t, 1)
		bw.requireBw9Reply(t, reply, harborLeave, "unsubscribe", "unsubscribe")
		bw.closing.Effects().Did("unsubscribe", harborKey)
		if taken := bw.bw9Taken(); len(taken) != 1 {
			t.Errorf("the lists' server took %d messages for one unsubscribe", len(taken))
		}
		prover.requireProvenSends(t, 1)

		// 3. The history says so on both devices, and a later bounce turns it.
		for _, device := range devices {
			showed(device, "once it is sent", device.awaitBw9State(ctx, t, harborKey, "unsubscribe_sent"))
		}
		if count := bw.bw9Connections(ctx, t); count != 1 {
			t.Errorf("the unsubscribe used %d connections of the day's quota", count)
		}
		bw.requireBw9NoTrace(ctx, t, harborLeave)
		// a stranger's notice names no message of Dana's
		other := *reply
		_, home, _ := strings.Cut(to, "@")
		other.Message = bytes.Replace(reply.Message, []byte(bw9MessageId(t, reply)), []byte(strings.Repeat("a", 26)+"@"+home), 1)
		bw.bounceBw9(ctx, t, reply, bw9Notice(&other, harborDomain.Name, harborLeave))
		phone.awaitBw9Notices(ctx, t, 1)
		phone.awaitBw9State(ctx, t, harborKey, "unsubscribe_sent")
		bw.bounceBw9(ctx, t, reply, bw9Notice(reply, harborDomain.Name, harborLeave))
		for _, device := range devices {
			entry := device.awaitBw9State(ctx, t, harborKey, "unsubscribe_failed")
			if entry.Failure != "bounce" {
				t.Errorf("the %s gives %q as the reason", device.Name, entry.Failure)
			}
			showed(device, "once it bounced", entry)
		}
		bw.requireBw9Refused(ctx, t, harbor)

		// Also: a URI whose body asks for HTML, and Done on both devices at once. One message leaves, in plain text.
		orchardDomain := bw.Domains.Get(t, "orchard.example")
		orchard := newBwList(orchardDomain, "Orchard letter", "letter")
		orchardLeave := orchardDomain.Address("leave")
		orchard.Unsubscribe = "<mailto:" + orchardLeave + "?subject=Leave%20the%20letter&body=%3Chtml%3E%3Cb%3ERemove%20me%3C%2Fb%3E%3C%2Fhtml%3E&content-type=text%2Fhtml>"
		bw.mailBw9(ctx, t, newBw9Issues(orchard, to, 3, news)...)
		phone.awaitBw9Messages(ctx, t, "inbox", orchard.Name, 3)
		orchardKey, _ := bw.chooseBw9Unsubscribe(ctx, t, orchard)
		bw.await(ctx, t, "the choice on the laptop", func() error {
			if cards := bwCards(laptop.Batch(ctx, t)); len(cards) != 1 || cards[0].Key != orchardKey || cards[0].Decision != "unsubscribe_block" {
				return fmt.Errorf("it shows %d cards", len(cards))
			}
			return nil
		})
		// each Done is on the summary its own device shows
		reviews, answers := []string{}, make([]*sdk.SidecarBlockBatch, len(devices))
		for _, device := range devices {
			reviews = append(reviews, device.Batch(ctx, t).Review)
		}
		var group sync.WaitGroup
		for index, device := range devices {
			group.Go(func() { answers[index] = device.TryDone(ctx, t, reviews[index]) })
		}
		group.Wait()
		done := 0
		for index, answer := range answers {
			switch {
			case answer != nil && answer.Ok && answer.Done:
				done += 1
			case answer == nil || answer.Message == "":
				t.Errorf("the %s's Done was refused with no words: %+v", devices[index].Name, answer)
			}
		}
		if done != 1 {
			t.Errorf("%d of two Dones on one batch took effect", done)
		}
		bw.requireBw9Reply(t, bw.awaitBw9Taken(ctx, t, 2), orchardLeave, "Leave the letter", "<html><b>Remove me</b></html>")
		bw.closing.Effects().Did("unsubscribe", orchardKey)
		prover.requireProvenSends(t, 2)
		for _, device := range devices {
			device.awaitBw9State(ctx, t, orchardKey, "unsubscribe_sent")
		}
		if count := bw.bw9Connections(ctx, t); count != 2 {
			t.Errorf("two unsubscribes used %d connections of the day's quota", count)
		}

		// The laptop goes off right after Dana's Done and stays off for the seven days the reply has.
		prover.ready.Store(false)
		bw.restartsBw9(t)
		meadowDomain := bw.Domains.Get(t, "meadow.example")
		meadow := newBwList(meadowDomain, "Meadow digest", "digest")
		meadow.Unsubscribe = "<mailto:" + meadowDomain.Address("leave") + ">"
		bw.mailBw9(ctx, t, newBw9Issues(meadow, to, 3, news)...)
		phone.awaitBw9Messages(ctx, t, "inbox", meadow.Name, 3)
		meadowKey, _ := bw.chooseBw9Unsubscribe(ctx, t, meadow)
		phone.Done(ctx, t)
		phone.awaitBw9State(ctx, t, meadowKey, "queued")
		laptop.Stop(ctx, t)
		stepBw13Mail(ctx, t, clock, clock.Now().Add(bw9ReplyTimeout))
		if bw.settings.Variant == userVariantHosted {
			// on Community the laptop is also the store, so there is nothing for the phone to read or write until it is back
			if entry := phone.awaitBw9State(ctx, t, meadowKey, "unsubscribe_failed"); entry.Failure != "timeout" {
				t.Errorf("the phone gives %q as the reason", entry.Failure)
			}
		}
		prover.ready.Store(true)
		laptop.Start(ctx, t)
		if bw.settings.Variant == userVariantStore {
			phone.awaitBw9Holder(ctx, t)
		}
		for _, device := range devices {
			entry := device.awaitBw9State(ctx, t, meadowKey, "unsubscribe_failed")
			if entry.Failure != "timeout" {
				t.Errorf("the %s gives %q as the reason", device.Name, entry.Failure)
			}
			showed(device, "once nobody could send it", entry)
		}
		bw.await(ctx, t, "Dana's outbox to empty", func() error {
			if waiting := laptop.bw9Outbox(ctx, t); len(waiting) != 0 {
				return fmt.Errorf("%d messages wait", len(waiting))
			}
			return nil
		})
		bw.requireBw9Refused(ctx, t, meadow)
		if history := phone.History(ctx, t); history.Count != 3 {
			t.Errorf("%d blocks hold, not three", history.Count)
		}

		// Nothing but the two unsubscribes ever left Dana's network, and neither device tried a third.
		prover.requireProvenSends(t, 2)
		if taken := bw.bw9Taken(); len(taken) != 2 {
			t.Errorf("the lists' server took %d messages, not 2", len(taken))
		}
		for _, taken := range bw.bw9Taken() {
			bw.draws[sidecar.QuotaMeterSmtp] += int64(len(taken.Message))
		}
		bw.closing.Effects().Read("unsubscribe", func(context.Context) ([]string, error) {
			keys := []string{}
			for _, taken := range bw.bw9Taken() {
				switch strings.Trim(strings.Join(taken.Recipients, " "), "<>") {
				case harborLeave:
					keys = append(keys, harborKey)
				case orchardLeave:
					keys = append(keys, orchardKey)
				default:
					keys = append(keys, "to "+strings.Join(taken.Recipients, " "))
				}
			}
			return keys, nil
		})
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "harbor.example", "orchard.example", "meadow.example")
}
