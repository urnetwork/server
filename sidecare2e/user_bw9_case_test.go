//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// What INTEGRATION.md's BW-9 to BW-12 read and do beside Dana's home (bw_home_test.go): her whole answer to one batch,
// one decision's own record, what her mailbox's filter has learned, and B19's Unsubscribe on one message.

package sidecare2e

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/urnetwork/connect"
	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// One message of a sender's own, from its address and signed by its domain.
func newBw9Letter(domain *bwDomain, localPart string, to string, subject string, body string) *bwDelivery {
	address := domain.Address(localPart)
	return &bwDelivery{From: address, To: []string{to}, Message: &bwMessage{
		From: address, To: to, Subject: subject, Body: body, Signer: domain,
	}}
}

// One message in the domain's name that it neither signed nor sent, which DMARC fails.
func newBw9Forgery(domain *bwDomain, settings *bwMailSettings, localPart string, to string, subject string, body string) *bwDelivery {
	delivery := newBw9Letter(domain, localPart, to, subject, body)
	delivery.Message.Signer, delivery.Source = nil, settings.ForgedAddress
	return delivery
}

// count issues of a list, each under the list's name and its own number.
func newBw9Issues(list *bwList, to string, count int, body string) []*bwDelivery {
	deliveries := []*bwDelivery{}
	for index := range count {
		deliveries = append(deliveries, &bwDelivery{
			From: list.Bounce, To: []string{to}, Message: list.Message(to, fmt.Sprintf("%s %d", list.Name, index+1), body),
		})
	}
	return deliveries
}

// Says that the case starts Dana's laptop again under the id it had. A server that was still agreeing on keys with the
// run before may finish that with the new one, which refuses the record; the two then agree anew at once. Call it while
// the laptop runs.
func (self *bwCase) restartsBw9(t testing.TB) {
	t.Helper()
	if err := self.closing.Surprises().Expect("the laptop that has just started refuses the end of a handshake its last run began", sidecartest.CaseSurpriseError,
		`\[tls\]`+self.Receiver.app.Core().Identity().ClientId.String()+` (server|client) c=(true|false) `+caseRedisId+` completeHandshake failed: local error: tls: bad record MAC$`, 0, 4); err != nil {
		t.Fatal(err)
	}
}

// Mails it all to Dana, and counts what it draws of her network's mail.
func (self *bwCase) mailBw9(ctx context.Context, t testing.TB, deliveries ...*bwDelivery) {
	t.Helper()
	if err := deliverBwMail(ctx, self.World, self.Dns, self.settings.Sender, deliveries...); err != nil {
		// the edge tells a sender nothing of why it found no receiver: its own count and the laptop's status do
		status, statusErr := self.Receiver.Mail(ctx, t).Status(ctx)
		receiver := fmt.Sprintf("no status: %v", statusErr)
		if statusErr == nil {
			receiver = fmt.Sprintf("running %t, listening %t, serving %t, %q", status.Receiver.Running, status.Receiver.Listening, status.Receiver.Serving, status.Receiver.Problem)
		}
		t.Fatalf("%v\nthe laptop's receiver: %s\nthe edge's sessions: %v", err, receiver, offlineMailWakeCounters())
	}
	for _, delivery := range deliveries {
		self.draws[sidecar.QuotaMeterMx] += int64(len(delivery.Message.Body))
	}
}

// The device's messages in folder whose subject starts with prefix, newest first.
func (self *bwApp) bw9Messages(ctx context.Context, t testing.TB, folder string, prefix string) []*sidecar.MailInboxMessage {
	t.Helper()
	return slices.DeleteFunc(self.Messages(ctx, t, folder), func(message *sidecar.MailInboxMessage) bool {
		return !strings.HasPrefix(message.Subject, prefix)
	})
}

// Waits until folder on the device holds count messages whose subject starts with prefix, and answers them.
func (self *bwApp) awaitBw9Messages(ctx context.Context, t testing.TB, folder string, prefix string, count int) []*sidecar.MailInboxMessage {
	t.Helper()
	var held []*sidecar.MailInboxMessage
	self.home.await(ctx, t, fmt.Sprintf("%d of %q in the %s's %s", count, prefix, self.Name, folder), func() error {
		if held = self.bw9Messages(ctx, t, folder, prefix); len(held) != count {
			return fmt.Errorf("it holds %d", len(held))
		}
		return nil
	})
	return held
}

// Dana answers the wizard's whole batch on the device, which must hold exactly the senders choices names, and taps
// Done. The cards as she saw them are answered.
func (self *bwApp) answerBw9(ctx context.Context, t testing.TB, choices map[string]string) map[string]*sdk.SidecarBlockCard {
	t.Helper()
	cards := map[string]*sdk.SidecarBlockCard{}
	order := []string{}
	for _, card := range bwCards(self.Batch(ctx, t)) {
		cards[card.Key] = card
		order = append(order, card.Key)
	}
	if want := slices.Sorted(maps.Keys(choices)); !slices.Equal(slices.Sorted(maps.Keys(cards)), want) {
		t.Fatalf("the %s's wizard shows\n%s\nnot\n%s", self.Name, strings.Join(order, "\n"), strings.Join(want, "\n"))
	}
	for _, key := range order {
		self.Decide(ctx, t, key, choices[key])
	}
	self.Done(ctx, t)
	return cards
}

// What one decision's record says beyond bwRecord: the messages it was made on, and whether the filter learned them.
type bw9Record struct {
	Refs    []string `json:"refs"`
	Trained bool     `json:"trained"`
}

// The decision on key as the mailbox holds it now.
func (self *bwApp) bw9Record(ctx context.Context, t testing.TB, key string) *bw9Record {
	t.Helper()
	known := self.Records(ctx, t)[key]
	if known == nil {
		t.Fatalf("the mailbox holds no record of %s", key)
	}
	var content bytes.Buffer
	repo := self.app.Core().EvsClient().Repo(self.MailboxId(t))
	if _, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: known.Path, Fresh: true}, &content); err != nil {
		t.Fatalf("read the record of %s: %v", key, err)
	}
	record := &bw9Record{}
	if err := json.Unmarshal(content.Bytes(), record); err != nil {
		t.Fatalf("the record of %s does not read: %v", key, err)
	}
	return record
}

// Waits until one of Dana's devices has taught her filter the decision on key.
func (self *bwApp) awaitBw9Trained(ctx context.Context, t testing.TB, key string) {
	t.Helper()
	self.home.await(ctx, t, "her decision on "+key+" to reach her filter", func() error {
		if !self.bw9Record(ctx, t, key).Trained {
			return errors.New("no device has taught it yet")
		}
		return nil
	})
}

// How many messages Dana's filter has learned as spam and as not spam.
type bw9Filter struct {
	Spam    int
	NotSpam int
}

// The filter as the mailbox holds it now, one that learned nothing where it holds none.
func (self *bwApp) bw9Filter(ctx context.Context, t testing.TB) bw9Filter {
	t.Helper()
	var content bytes.Buffer
	repo := self.app.Core().EvsClient().Repo(self.MailboxId(t))
	_, err := repo.ReadHead(ctx, &sidecar.EvsReadArgs{
		Path: sidecar.MailSpamModelPath, MaxByteCount: int64(sidecar.DefaultMailSpamModelSettings().MaxByteCount), Fresh: true,
	}, &content)
	if errors.Is(err, sidecar.ErrEvsPathAbsent) {
		return bw9Filter{}
	}
	if err != nil {
		t.Fatalf("read the mailbox's filter: %v", err)
	}
	model, err := sidecar.ParseMailSpamModel(content.Bytes(), nil)
	if err != nil {
		t.Fatalf("the mailbox's filter does not read: %v", err)
	}
	spam, notSpam := model.MessageCounts()
	return bw9Filter{Spam: int(spam), NotSpam: int(notSpam)}
}

// Holds the filter's counts to want, after what.
func (self *bwApp) requireBw9Filter(ctx context.Context, t testing.TB, what string, want bw9Filter) {
	t.Helper()
	if got := self.bw9Filter(ctx, t); got != want {
		t.Errorf("%s, the filter has learned %d messages as spam and %d as not spam, not %d and %d", what, got.Spam, got.NotSpam, want.Spam, want.NotSpam)
	}
}

// Waits until the device reads from the store again, once the laptop that holds a Community network's store is back:
// until it has found the laptop it says that the store's holder is offline, and nothing else.
func (self *bwApp) awaitBw9Holder(ctx context.Context, t testing.TB) {
	t.Helper()
	self.home.await(ctx, t, "the "+self.Name+" to find the store's holder again", func() error {
		history := bwAnswer(ctx, t, "open the "+self.Name+"'s history", func(callback connect.ApiCallback[*sdk.SidecarBlockHistory]) {
			self.app.GetMail().GetBlockHistory(callback)
		})
		switch {
		case history != nil && history.Ok:
			return nil
		case history == nil || history.Code != sidecar.EvsHolderOfflineCode:
			t.Fatalf("the %s's history did not open: %+v", self.Name, history)
		}
		return errors.New(history.Message)
	})
}

// Waits until the device's history says state of key, and answers its entry.
func (self *bwApp) awaitBw9State(ctx context.Context, t testing.TB, key string, state string) *sdk.SidecarBlockEntry {
	t.Helper()
	var entry *sdk.SidecarBlockEntry
	self.home.await(ctx, t, "the "+self.Name+"'s history to say "+state+" of "+key, func() error {
		entry = bwEntries(t, self.History(ctx, t))[key]
		if entry == nil {
			return errors.New("it does not name the sender")
		}
		if entry.State != state {
			return fmt.Errorf("it says %q (%s)", entry.State, entry.Failure)
		}
		return nil
	})
	return entry
}

// The card "Block sender" would show for message, with nothing written.
func (self *bwApp) previewBw9(ctx context.Context, t testing.TB, message *sidecar.MailInboxMessage) *sdk.SidecarBlockCard {
	t.Helper()
	ref, err := sidecar.ParseMailMessageRef(message.Id)
	if err != nil {
		t.Fatal(err)
	}
	messageId, err := sdk.ParseId(ref.Id.String())
	if err != nil {
		t.Fatal(err)
	}
	batch := bwAnswer(ctx, t, "preview the sender of "+message.Subject, func(callback connect.ApiCallback[*sdk.SidecarBlockBatch]) {
		self.app.GetMail().PreviewBlockSender(messageId, callback)
	})
	if batch == nil || !batch.Ok || batch.Cards == nil || batch.Cards.Len() != 1 {
		t.Fatalf("the sender of %q has no one card: %+v", message.Subject, batch)
	}
	return batch.Cards.Get(0)
}

// What B19's Unsubscribe answered.
type bw9Unsubscribe struct {
	Ok          bool   `json:"ok"`
	Code        string `json:"code"`
	Unsubscribe *struct {
		State  string `json:"state"`
		Status int    `json:"status"`
	} `json:"unsubscribe"`
}

// Dana's tap on Unsubscribe under message.
func (self *bwApp) unsubscribeBw9(t testing.TB, message *sidecar.MailInboxMessage) *bw9Unsubscribe {
	t.Helper()
	answer, err := self.app.GetMail().Inbox().Unsubscribe(message.Id)
	unsubscribe := &bw9Unsubscribe{}
	if err != nil || json.Unmarshal([]byte(answer), unsubscribe) != nil {
		t.Fatalf("Unsubscribe under %q: %v %s", message.Subject, err, answer)
	}
	return unsubscribe
}

// The mail the outside world's own server took, oldest first: what Dana's network sent.
func (self *bwHome) bw9Taken() []*sidecartest.MxTransaction {
	return self.World.dnssec.sender.Mx().Transactions()
}
