//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// BW-14 (§15.9.2, D-BW-13): a week after Dana blocked a mailing list she takes the block back. The list's own server
// had dropped her by then, so Blocked senders holds the link to subscribe again; her receiver takes the list's mail
// within seconds of Unblock; and the wizard leaves the list alone for ninety days. The days pass for her devices' mail
// alone (moveBw13Mail).

package sidecare2e

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How a list's own server treats Dana: it mails her while she is on the list, and drops her once her mail came back
// bounceMaxCount times.
type bw14Mailer struct {
	bw             *bwCase
	list           *bwList
	bounceMaxCount int

	subscribed bool
	bounces    int
	subjects   []string
}

// Mails her the list's next issue, and answers what became of it, nil where she is not on the list.
func (self *bw14Mailer) send(ctx context.Context, t testing.TB) *bw13Answer {
	t.Helper()
	if !self.subscribed {
		return nil
	}
	subject := fmt.Sprintf("%s, issue %d", self.list.Name, len(self.subjects)+1)
	self.subjects = append(self.subjects, subject)
	answer := self.bw.send13(ctx, t, newBw13Issue(self.list, self.bw.Address, subject))
	if answer.reply.Code/100 == 5 {
		self.bounces += 1
		self.subscribed = self.bounces < self.bounceMaxCount
	}
	return answer
}

// Mails her issues that must all be taken.
func (self *bw14Mailer) deliver(ctx context.Context, t testing.TB, count int) []string {
	t.Helper()
	for range count {
		if answer := self.send(ctx, t); answer == nil || !answer.taken() {
			t.Fatalf("an issue of %s was not taken: %+v", self.list.Name, answer)
		}
	}
	return self.subjects[len(self.subjects)-count:]
}

// Opens link as Dana's browser does when an app hands it one, and answers the page's status.
func openBw14Link(ctx context.Context, t testing.TB, servers *bwListServers, link string) int {
	t.Helper()
	authority, _ := userSdkWorldAuthority(t)
	roots := x509.NewCertPool()
	roots.AddCert(authority)
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network string, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, servers.server.Listener.Addr().String())
		},
	}
	defer transport.CloseIdleConnections()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		t.Fatalf("the link %q: %v", link, err)
	}
	response, err := (&http.Client{Transport: transport}).Do(request)
	if err != nil {
		t.Fatalf("open %s: %v", link, err)
	}
	defer response.Body.Close()
	if _, err := io.Copy(io.Discard, response.Body); err != nil {
		t.Fatalf("read %s: %v", link, err)
	}
	return response.StatusCode
}

// BW-14.
func TestE2eUserBw14(t *testing.T) {
	const (
		day      = 24 * time.Hour
		host     = "lists.harbor.example"
		joinLink = "https://" + host + "/join/tide-tables"
		// a member device's reader key stands for seven days of the device's own time, which does not move here, and her
		// phone seals a block set only to one that still stands by its mail's clock
		week = 7*day - time.Hour
		// "within seconds": from her Unblock to the list's next message taken
		unblockTimeout = 30 * time.Second
	)
	var clock *sidecartest.CaseClock
	runBwCase(t, "BW-14", func(settings *bwHomeSettings) { clock = moveBw13Mail(settings, 200*day) }, func(ctx context.Context, t testing.TB, bw *bwCase) {
		phone, laptop, screens := bw.Handset, bw.Receiver, bw.closing.Screens()
		harbor := bw.Domains.Get(t, "harbor.example")
		tables := newBwList(harbor, "Harbor tide tables", "tides")
		tables.Unsubscribe, tables.OneClick, tables.Subscribe = "<https://"+host+"/leave/tide-tables>", true, "<"+joinLink+">"
		choir := newBwList(harbor, "Harbor choir", "choir")
		servers := openBwListServers(t, host)
		servers.Outside(t, "phone", phone.app.Core())
		servers.Outside(t, "laptop", laptop.app.Core())
		capture := bw.World.T3().Net().Capture()
		bw.closing.Plant(capture, "blocked list", tables.Id)
		bw.closing.Plant(capture, "list name", tables.Name)
		tablesKey, choirKey := "list:"+tables.Id, "list:"+choir.Id
		blocked := &bw14Mailer{bw: bw, list: tables, bounceMaxCount: 2, subscribed: true}
		kept := &bw14Mailer{bw: bw, list: choir, bounceMaxCount: 2, subscribed: true}

		// A week ago she blocked one list and kept another.
		first := append(slices.Clone(blocked.deliver(ctx, t, 3)), kept.deliver(ctx, t, 3)...)
		awaitBw13Subjects(ctx, t, phone, "inbox", first...)
		if cards := bwCards(phone.Batch(ctx, t)); len(cards) != 2 {
			t.Fatalf("the wizard shows %d cards, not her two lists", len(cards))
		}
		phone.Decide(ctx, t, tablesKey, "block")
		phone.Decide(ctx, t, choirKey, "keep")
		if done := phone.Done(ctx, t); done.Blocked != 1 || done.Kept != 1 {
			t.Fatalf("Done reads %d blocked and %d kept", done.Blocked, done.Kept)
		}
		blockTime := readBw13Record(ctx, t, phone, tablesKey).Finished
		bw.await(ctx, t, "the list's mail to come back", func() error {
			if answer := blocked.send(ctx, t); !answer.refused() {
				return fmt.Errorf("its issue was answered %s", answer.reply)
			}
			return nil
		})
		if answer := blocked.send(ctx, t); answer == nil || !answer.refused() || blocked.subscribed {
			t.Fatalf("the list's second issue was answered %+v, and she is on the list: %t", answer, blocked.subscribed)
		}
		stepBw13Mail(ctx, t, clock, clock.Now().Add(week))
		bw.Chaos(t)
		if answer := blocked.send(ctx, t); answer != nil {
			t.Fatalf("the list still mails her: %s", answer.reply)
		}

		// 1. Blocked senders lists it, with the link that has the list take her back. Opening the link is all that
		// Subscribe again does: the block stands, and nothing of hers changes.
		history := phone.History(ctx, t)
		entry := bw13Entry(t, history, tablesKey)
		if entry.State != "blocked" || entry.Card.Decision != "block" || entry.Time != blockTime || entry.SubscribeUrl != joinLink || history.Count != 1 {
			t.Fatalf("the phone's entry of the blocked list reads %+v among %d blocks", entry, history.Count)
		}
		if ago := clock.Now().Sub(time.UnixMilli(entry.Time)); ago < week || 7*day < ago {
			t.Errorf("the block reads %s old, not a week", ago)
		}
		if kept := bw13Entry(t, history, choirKey); kept.State != "kept" || kept.SubscribeUrl != "" {
			t.Errorf("the phone's entry of the list she kept reads %+v", kept)
		}
		screens.Showed("phone", "blocked senders", bw13HistoryText(t, history)+"\n"+entry.SubscribeUrl)
		if status := openBw14Link(ctx, t, servers, entry.SubscribeUrl); status != http.StatusOK {
			t.Errorf("the list's page answered %d", status)
		}
		blocked.subscribed, blocked.bounces = true, 0
		if taken := servers.Requests(host); len(taken) != 1 || taken[0].Method != http.MethodGet || taken[0].Target != "/join/tide-tables" || taken[0].Device != "" {
			t.Errorf("the list's server took %d requests, not her browser's one", len(taken))
		}
		if sessions, dials, _ := servers.Used(); sessions != 0 || dials != 0 {
			t.Errorf("her devices themselves took %d exits and made %d connections", sessions, dials)
		}
		if record := readBw13Record(ctx, t, phone, tablesKey); record.State != "blocked" || record.Finished != blockTime {
			t.Errorf("subscribing again changed the block's record: %+v", record)
		}
		if answer := blocked.send(ctx, t); !answer.refused() {
			t.Errorf("subscribed again and still blocked, the list's issue was answered %s", answer.reply)
		}

		// She taps Unblock.
		unblockTime := clock.Now()
		phone.unblock13(ctx, t, tablesKey)

		// 2. Her receiver has the new set within seconds, and the list's next message is taken.
		blocked.bounces = 0
		started := time.Now()
		bw.await(ctx, t, "the list's mail to be taken", func() error {
			// an issue refused on the way does not take her off the list again
			blocked.subscribed = true
			if answer := blocked.send(ctx, t); !answer.taken() {
				return fmt.Errorf("its issue was answered %s", answer.reply)
			}
			return nil
		})
		took := time.Since(started)
		t.Logf("the list's mail was taken %s after Unblock", took)
		if unblockTimeout < took {
			t.Errorf("the receiver took %s to load the new block set", took)
		}
		awaitBw13Subjects(ctx, t, phone, "inbox", blocked.subjects[len(blocked.subjects)-1])

		// The history keeps both the block and the unblock.
		history = phone.History(ctx, t)
		entry = bw13Entry(t, history, tablesKey)
		record := readBw13Record(ctx, t, phone, tablesKey)
		if entry.State != "unblocked" || entry.Card.Decision != "block" || entry.Time < unblockTime.UnixMilli() || history.Count != 0 {
			t.Errorf("after Unblock the phone's entry reads %+v among %d blocks", entry, history.Count)
		}
		if record.State != "unblocked" || record.Card.Decision != "block" || record.Finished != blockTime {
			t.Errorf("after Unblock the record reads %+v, not the block of %d taken back", record, blockTime)
		}
		screens.Showed("phone", "blocked senders", bw13HistoryText(t, history))
		screens.Says("phone", "blocked senders", tables.Name+" "+tablesKey+": blocked", joinLink, tables.Name+" "+tablesKey+": unblocked", choir.Name+" "+choirKey+": kept")

		// Change on the list she kept: the wizard's rules and its Done again. Until Done the Keep stands.
		if answer := phone.TryDecide(ctx, t, choirKey, "unsubscribe_block"); answer == nil || answer.Ok {
			t.Errorf("Change offered to leave a list that names no way to: %+v", answer)
		}
		phone.Decide(ctx, t, choirKey, "block")
		if history := phone.History(ctx, t); history.Count != 0 || bw13Entry(t, history, choirKey).State != "kept" {
			t.Errorf("before Done the Change reads\n%s", bw13HistoryText(t, history))
		}
		awaitBw13Subjects(ctx, t, phone, "inbox", kept.deliver(ctx, t, 1)...)
		summary := phone.Batch(ctx, t)
		if cards := bwCards(summary); len(cards) != 1 || cards[0].Key != choirKey || cards[0].Decision != "block" || summary.Blocked != 1 || summary.Done {
			t.Errorf("the summary of the Change reads %+v", summary)
		}
		if done := phone.Done(ctx, t); done.Blocked != 1 || done.Kept != 0 || done.Later != 0 {
			t.Errorf("Done on the Change reads %d blocked, %d kept and %d later", done.Blocked, done.Kept, done.Later)
		}
		bw.await(ctx, t, "the changed list's mail to come back", func() error {
			kept.subscribed = true
			if answer := kept.send(ctx, t); !answer.refused() {
				return fmt.Errorf("its issue was answered %s", answer.reply)
			}
			return nil
		})
		bw.await(ctx, t, "both decisions on the laptop", func() error {
			history := laptop.History(ctx, t)
			entries := bwEntries(t, history)
			if history.Count != 1 || entries[choirKey] == nil || entries[choirKey].State != "blocked" || entries[tablesKey] == nil || entries[tablesKey].State != "unblocked" {
				return fmt.Errorf("it lists\n%s", bw13HistoryText(t, history))
			}
			screens.Showed("laptop", "blocked senders", bw13HistoryText(t, history))
			return nil
		})
		screens.Says("laptop", "blocked senders", choir.Name+" "+choirKey+": blocked", tables.Name+" "+tablesKey+": unblocked")
		if secrets := phone.Repos(t, protocol.RepoKind_REPO_KIND_SECRET); len(secrets) != 1 {
			t.Errorf("a block, an unblock and a change made %d block sets", len(secrets))
		}

		// The wizard does not offer the list for ninety days, however much of it she leaves unread, and then does.
		requireReview := func(what string, want string) {
			t.Helper()
			for _, device := range []*bwApp{phone, laptop} {
				if count := device.ToReview(ctx, t); count != want {
					t.Errorf("%s the %s has %s senders to review, not %s", what, device.Name, count, want)
				}
			}
		}
		requireReview("right after Unblock", "0")
		stepBw13Mail(ctx, t, clock, unblockTime.Add(60*day))
		late := blocked.deliver(ctx, t, 3)
		awaitBw13Subjects(ctx, t, phone, "inbox", late...)
		awaitBw13Subjects(ctx, t, laptop, "inbox", late...)
		requireReview("sixty days after Unblock", "0")
		stepBw13Mail(ctx, t, clock, unblockTime.Add(89*day))
		requireReview("eighty-nine days after Unblock", "0")
		if batch := phone.Batch(ctx, t); batch.Cards.Len() != 0 {
			t.Errorf("within ninety days the wizard shows %s", bwCards(batch)[0].Key)
		}
		stepBw13Mail(ctx, t, clock, unblockTime.Add(91*day))
		requireReview("ninety-one days after Unblock", "1")
		cards := bwCards(phone.Batch(ctx, t))
		if len(cards) != 1 || cards[0].Key != tablesKey || int(cards[0].Messages) != len(late) || cards[0].Decision != "" {
			t.Errorf("after ninety days the wizard shows %d cards, not the list again: %+v", len(cards), cards)
		} else if !strings.Contains(userBw1CardText(cards[0]), late[0]) {
			t.Errorf("the list's card does not show its newest issues:\n%s", userBw1CardText(cards[0]))
		}
		bw.statements = append(bw.statements, userBwSecretBy(t, bw))
	}, "harbor.example")
}
