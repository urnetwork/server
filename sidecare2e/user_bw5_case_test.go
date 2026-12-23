//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What INTEGRATION.md's BW-5 to BW-8 read and do beside Dana's home (bw_home_test.go): a message's one answer at her
// MX, and the block set's tags as anybody with its key would compute them.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Gives a case its whole bound, and has each device of a Community network take storage format 2: a block set is a
// versionless file, which is of that format, and a store on a device of the owner's takes none until she turns it on.
// change, nil for none, makes the case's own changes.
func adjustBw5Home(caseId string, change func(settings *bwHomeSettings)) func(settings *bwHomeSettings) {
	return func(settings *bwHomeSettings) {
		settings.Timeout = caseBound(caseId)
		if settings.Variant == userVariantStore {
			settings.AdjustCore = func(name string, core *sidecar.SidecarSettings) { core.Storage.Format2 = true }
		}
		if change != nil {
			change(settings)
		}
	}
}

// What a receiver answered one message, and whether it did so before the message was sent.
type bw5Answer struct {
	Reply      string
	AtEnvelope bool
}

// The one refusal of a blocked sender.
func (self *bw5Answer) blocked() bool { return self.Reply == bwReplyBlocked }

// Whether the message was taken.
func (self *bw5Answer) taken() bool { return !self.AtEnvelope && strings.HasPrefix(self.Reply, "250") }

// Sends one message over a connection of its own, and answers what the receiver said of it.
func sendBw5Mail(ctx context.Context, t testing.TB, world *World, dns *WorldMailDns, settings *bwMailSettings, delivery *bwDelivery) *bw5Answer {
	t.Helper()
	source := delivery.Source
	if !source.IsValid() {
		source = settings.SourceAddresses[0]
	}
	message, err := delivery.Message.Bytes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mta, err := openBwMta(ctx, world, dns, source, settings)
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
			return &bw5Answer{Reply: reply.String(), AtEnvelope: true}
		}
	}
	reply, err := mta.End(message)
	if err != nil {
		t.Fatalf("the end of %q: %v", delivery.Message.Subject, err)
	}
	return &bw5Answer{Reply: reply.String()}
}

// One message of a sender's own, signed by its domain and sent from its address.
func newBw5Delivery(domain *bwDomain, localPart string, name string, to string, subject string, body string) *bwDelivery {
	address := domain.Address(localPart)
	from := address
	if name != "" {
		from = fmt.Sprintf("%q <%s>", name, address)
	}
	return &bwDelivery{From: address, To: []string{to}, Message: &bwMessage{From: from, To: to, Subject: subject, Body: body, Signer: domain}}
}

// One message of a list to one reader, from the address its bounces go to.
func newBw5ListDelivery(list *bwList, to string, subject string) *bwDelivery {
	return &bwDelivery{From: list.Bounce, To: []string{to}, Message: list.Message(to, subject, "What the list says: "+subject+".")}
}

// The messages of folder on the device whose subjects start with one of prefixes.
func listBw5Subjects(ctx context.Context, t testing.TB, device *bwApp, folder string, prefixes ...string) []*sidecar.MailInboxMessage {
	t.Helper()
	return slices.DeleteFunc(device.Messages(ctx, t, folder), func(message *sidecar.MailInboxMessage) bool {
		return !slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(message.Subject, prefix) })
	})
}

// Waits until folder on the device holds the message under subject.
func awaitBw5Message(ctx context.Context, t testing.TB, device *bwApp, folder string, subject string) *sidecar.MailInboxMessage {
	t.Helper()
	var found *sidecar.MailInboxMessage
	device.home.await(ctx, t, fmt.Sprintf("%q in the %s's %s", subject, device.Name, folder), func() error {
		for _, message := range device.Messages(ctx, t, folder) {
			if message.Subject == subject {
				found = message
				return nil
			}
		}
		return errors.New("the folder does not hold it")
	})
	return found
}

// Dana marks every message whose subject starts with one of prefixes as spam, and waits until her Spam holds them.
func markBw5Spam(ctx context.Context, t testing.TB, device *bwApp, prefixes ...string) {
	t.Helper()
	marked := listBw5Subjects(ctx, t, device, "inbox", prefixes...)
	want := len(marked) + len(listBw5Subjects(ctx, t, device, "spam", prefixes...))
	// one verdict names at most this many messages
	const flagMaxCount = 32
	for messages := range slices.Chunk(marked, flagMaxCount) {
		device.Mark(ctx, t, map[string]any{"verdict": "spam"}, messages...)
	}
	device.home.await(ctx, t, "the marked messages in Spam", func() error {
		if held := len(listBw5Subjects(ctx, t, device, "spam", prefixes...)); held != want {
			return fmt.Errorf("it holds %d of %d", held, want)
		}
		return nil
	})
}

// What "Block sender" would show for a message. Nothing is written.
func previewBw5Sender(ctx context.Context, t testing.TB, device *bwApp, message *sidecar.MailInboxMessage) *sdk.SidecarBlockBatch {
	t.Helper()
	ref, err := sidecar.ParseMailMessageRef(message.Id)
	if err != nil {
		t.Fatal(err)
	}
	messageId, err := sdk.ParseId(ref.Id.String())
	if err != nil {
		t.Fatal(err)
	}
	return bwAnswer(ctx, t, "preview the sender of "+message.Subject, func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
		device.app.GetMail().PreviewBlockSender(messageId, callback)
	})
}

// The tag a set holds for one sender: the first 16 bytes of the HMAC-SHA-256 of its kind, a zero byte and its value.
func bw5Tag(key []byte, card string) []byte {
	kind, value, _ := strings.Cut(card, ":")
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s\x00%s", kind, value)
	return mac.Sum(nil)[:16]
}

// Whether the set holds the tag of a card's key, as "address:ada@harbor.example".
func bw5SetHolds(set *sidecar.MailBlockSetForTest, card string) bool {
	tag := bw5Tag(set.Key, card)
	return slices.ContainsFunc(set.Tags, func(held []byte) bool { return bytes.Equal(held, tag) })
}

// Holds a set to the format every receiver reads: sorted, without a repeat, padded to a power of two of at least 64, and
// with a tag for each of the cards and for none of others.
func checkBw5Set(t testing.TB, what string, set *sidecar.MailBlockSetForTest, cards []string, others []string) {
	t.Helper()
	if set == nil {
		t.Errorf("%s holds no block set", what)
		return
	}
	if len(set.Key) != 32 {
		t.Errorf("%s has a key of %d bytes", what, len(set.Key))
	}
	want := 64
	for want < len(cards) {
		want *= 2
	}
	if len(set.Tags) != want {
		t.Errorf("%s holds %d tags for %d senders, not %d", what, len(set.Tags), len(cards), want)
	}
	if set.Active != (0 < len(cards)) {
		t.Errorf("%s reads active %t for %d senders", what, set.Active, len(cards))
	}
	for index, tag := range set.Tags {
		if len(tag) != 16 {
			t.Errorf("%s has a tag of %d bytes", what, len(tag))
		}
		if 0 < index && 0 <= bytes.Compare(set.Tags[index-1], tag) {
			t.Errorf("%s is out of order at tag %d", what, index)
			break
		}
	}
	missing := []string{}
	for _, card := range cards {
		if !bw5SetHolds(set, card) {
			missing = append(missing, card)
		}
	}
	if len(missing) != 0 {
		t.Errorf("%s lacks the tags of %d of %d senders, %s first", what, len(missing), len(cards), missing[0])
	}
	for _, card := range others {
		if bw5SetHolds(set, card) {
			t.Errorf("%s holds a tag for %s", what, card)
		}
	}
}

// Waits until a receiver's own copy of the mailbox's set is at version or later, and answers it with how long it took.
func awaitBw5Set(ctx context.Context, t testing.TB, what string, receiver *sidecar.MailClient, mailboxId sidecar.Id, version uint64) (*sidecar.MailBlockSetForTest, time.Duration) {
	t.Helper()
	start := time.Now()
	var set *sidecar.MailBlockSetForTest
	userRecoveryWait(ctx, t, fmt.Sprintf("block set %d at %s", version, what), func() (bool, error) {
		set = receiver.BlockSetForTest(mailboxId)
		if set == nil {
			return false, errors.New("it holds no set")
		}
		return version <= set.Version, fmt.Errorf("it holds set %d", set.Version)
	})
	return set, time.Since(start)
}

// Stops a device's app until its Start. The app draws new provide keys at each start, so it refuses the contract that a
// service's client still holds for the run before and ends that one sequence, as BW-1 states of its laptop.
func stopBw5App(ctx context.Context, t testing.TB, bw *bwCase, device *bwApp) {
	t.Helper()
	receiver := regexp.QuoteMeta(device.app.Core().Identity().ClientId.String())
	for _, end := range []string{
		`exit contract verification failed \(Service\)$`,
		`ack could not register contracts = Contract verification failed\.$`,
		`exit could not receive ack = Contract verification failed\.$`,
	} {
		if err := bw.closing.Surprises().Expect("the restarted "+device.Name+" refuses a contract made for its last run",
			sidecartest.CaseSurpriseError, `\] \[r\]`+receiver+`<-`+caseRedisId+` s\([0-9a-f-]+\) `+end, 0, 4); err != nil {
			t.Fatal(err)
		}
	}
	device.Stop(ctx, t)
}

// The receipt of the owner's last block set, which her own devices alone read.
func readBw5Publication(ctx context.Context, t testing.TB, mail *sidecar.MailClient) *sidecar.MailBlockPublicationForTest {
	t.Helper()
	publication, err := mail.BlockPublicationForTest(ctx)
	if err != nil || publication == nil {
		t.Fatalf("read the receipt of the block set: %+v %v", publication, err)
	}
	return publication
}
