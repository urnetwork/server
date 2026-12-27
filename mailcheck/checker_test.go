package mailcheck

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/monitor"
)

// What the monitor reads of one delivery.
type testDelivery struct {
	Route   monitor.MailAuthRoute `json:"route"`
	Pending bool                  `json:"pending"`
	Results string                `json:"results"`
	Spam    bool                  `json:"spam"`
}

// Asks for today on the socket, as the monitor does.
func askTestDay(t *testing.T, settings *Settings) []testDelivery {
	t.Helper()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: settings.Bridge.MailAuth.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	query, err := json.Marshal(struct {
		Day       string   `json:"day"`
		Challenge [32]byte `json:"challenge"`
	}{server.NowUtc().Format(time.DateOnly), [32]byte{1}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(query); err != nil {
		t.Fatal(err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Deliveries []testDelivery `json:"deliveries"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatalf("the answer %q: %v", data, err)
	}
	return report.Deliveries
}

// Asks for day through SendOnce, one route for each sending address and provider.
func askTestRoutes(t *testing.T, settings *Settings, checker *Checker, day string) map[monitor.MailAuthRoute]*testDelivery {
	t.Helper()
	deliveries := map[monitor.MailAuthRoute]*testDelivery{}
	for _, sending := range settings.Bridge.Dns.SendingAddresses {
		for _, provider := range Providers() {
			route := monitor.MailAuthRoute{Address: sending.Address, Provider: provider}
			delivery := &testDelivery{Route: route}
			deliveries[route] = delivery
			receipt, err := checker.SendOnce(t.Context(), day, route)
			if err != nil {
				if strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "@") {
					t.Errorf("an error names what is private: %v", err)
				}
				continue
			}
			if gotDay, gotRoute := receipt.Delivery(); gotDay != day || gotRoute != route {
				t.Fatalf("a receipt for %s %v", gotDay, gotRoute)
			}
			if delivery.Results, delivery.Pending, err = receipt.AuthenticationResults(t.Context()); err != nil {
				t.Fatal(err)
			}
			delivery.Spam = receipt.(monitor.MailAuthSpamReceipt).Spam()
		}
	}
	return deliveries
}

// The whole day over the monitor's socket: the first question sends one mail for each sending address and provider and
// answers pending; once they arrived, each answer is the provider's own field alone, on one line, with the spam mark.
// Later questions and a restart send nothing more, and read the same.
func TestDayOverTheSocket(t *testing.T) {
	mail, settings := newTestMail(t)
	settings.ReadInterval = 10 * time.Millisecond
	sender, addresses := &testSender{outcome: sendQueued}, &testAddresses{}
	sender.arrive = func(provider string, messageId string) {
		folder := "INBOX"
		if provider == Yahoo {
			folder = settings.Mailboxes[Yahoo].SpamFolder
		}
		mail.deliver(t, provider, folder, messageId,
			"Authentication-Results: "+provider+".service;\r\n\tdkim=pass header.d="+testDomain+";\r\n spf=pass", "Received: from an.address.example",
			"Authentication-Results: "+provider+".service; dkim=forged")
	}
	for run := range 2 {
		func() {
			checker, journal := newTestChecker(t, settings, sender, addresses)
			defer journal.Close()
			listener, err := listenPrivate(settings.Bridge.MailAuth.Socket)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			served := make(chan error, 1)
			go func() { served <- serve(ctx, settings, listener, checker) }()
			defer func() {
				cancel()
				if err := <-served; err != nil {
					t.Error(err)
				}
			}()
			for _, delivery := range askTestDay(t, settings) {
				if !delivery.Pending || delivery.Results != "" || delivery.Spam {
					t.Fatalf("run %d: the first answer %+v", run, delivery)
				}
			}
			deadline := time.Now().Add(20 * time.Second)
			for {
				deliveries := askTestDay(t, settings)
				if len(deliveries) != 6 {
					t.Fatalf("%d deliveries", len(deliveries))
				}
				if !slices.ContainsFunc(deliveries, func(delivery testDelivery) bool { return delivery.Pending }) {
					for _, delivery := range deliveries {
						want := delivery.Route.Provider + ".service; dkim=pass header.d=" + testDomain + "; spf=pass"
						if delivery.Results != want || delivery.Spam != (delivery.Route.Provider == Yahoo) {
							t.Errorf("run %d: %+v", run, delivery)
						}
					}
					break
				}
				if deadline.Before(time.Now()) {
					t.Fatalf("run %d still waits: %+v", run, deliveries)
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		if sender.sentCount() != 6 {
			t.Fatalf("run %d: %d mails were sent", run, sender.sentCount())
		}
	}
	slices.Sort(sender.texts)
	if len(slices.Compact(sender.texts)) != 6 {
		t.Error("two mails have one text")
	}
	if opened := mail.openedFolders(); !slices.Equal(opened, []string{"read Bulk", "read INBOX", "read Junk", "read [Gmail]/Spam"}) {
		t.Errorf("opened %q", opened)
	}
	journal, err := os.ReadFile(filepath.Join(settings.StateFolder, "journal.json"))
	if err != nil || strings.Contains(string(journal), "private") || strings.Contains(string(journal), "dkim") {
		t.Errorf("the journal holds %s, %v", journal, err)
	}
}

// A run that ended while a mail was being asked for doesn't know whether it went: it isn't sent again that day, and
// reads as failed. The next day sends as ever.
func TestCrashDuringASendRepeatsNothing(t *testing.T) {
	_, settings := newTestMail(t)
	journal, err := OpenJournal(settings.StateFolder)
	if err != nil {
		t.Fatal(err)
	}
	crashed := monitor.MailAuthRoute{Address: netip.MustParseAddr("192.0.2.1"), Provider: Gmail}
	const day, next = "2026-01-02", "2026-01-03"
	if err := journal.put(deliveryKey(day, crashed), &Entry{State: stateSending, Time: time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC)}); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenJournal(settings.StateFolder); err != errJournalHeld {
		t.Fatalf("two programs hold one journal: %v", err)
	}
	journal.Close()

	sender := &testSender{outcome: sendQueued}
	checker, _ := newTestChecker(t, settings, sender, &testAddresses{})
	checker.now = func() time.Time { return time.Date(2026, 1, 2, 0, 3, 0, 0, time.UTC) }
	for range 2 {
		for route, delivery := range askTestRoutes(t, settings, checker, day) {
			if delivery.Pending == (route == crashed) {
				t.Errorf("%v reads %+v", route, delivery)
			}
		}
		checker.round(t.Context())
	}
	if sender.sentCount() != 5 {
		t.Errorf("%d mails were sent", sender.sentCount())
	}
	askTestRoutes(t, settings, checker, next)
	checker.round(t.Context())
	if sender.sentCount() != 11 {
		t.Errorf("%d mails were sent in two days", sender.sentCount())
	}
}

// What `ur` answers decides whether a mail is asked for again: one that didn't go for now is, after a while; one that
// was refused, or that nobody knows of, isn't, and reads as failed.
func TestSendOutcomes(t *testing.T) {
	for _, test := range []struct {
		outcome sendOutcome
		pending bool
	}{{sendUnapproved, true}, {sendLater, true}, {sendRefused, false}, {sendUncertain, false}} {
		_, settings := newTestMail(t)
		sender := &testSender{outcome: test.outcome}
		checker, _ := newTestChecker(t, settings, sender, &testAddresses{})
		now := time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC)
		checker.now = func() time.Time { return now }
		askTestRoutes(t, settings, checker, "2026-01-02")
		checker.round(t.Context())
		checker.round(t.Context())
		if sender.sentCount() != 6 {
			t.Errorf("outcome %d: asked %d times at once", test.outcome, sender.sentCount())
		}
		for route, delivery := range askTestRoutes(t, settings, checker, "2026-01-02") {
			if delivery.Pending != test.pending || delivery.Results != "" {
				t.Errorf("outcome %d: %v reads %+v", test.outcome, route, delivery)
			}
		}
		now = now.Add(settings.SendInterval)
		sender.outcome = sendQueued
		checker.round(t.Context())
		if again := sender.sentCount() == 12; again != test.pending {
			t.Errorf("outcome %d: asked %d times in all", test.outcome, sender.sentCount())
		}
	}
}

// A mail that arrived by another address than the one it tests, or by an edge that knows no test address, is no proof.
func TestStrayAddressFails(t *testing.T) {
	for _, taken := range []netip.Addr{{}, netip.MustParseAddr("192.0.2.2")} {
		mail, settings := newTestMail(t)
		sender := &testSender{outcome: sendQueued, arrive: func(provider string, messageId string) {
			mail.deliver(t, provider, "INBOX", messageId, "Authentication-Results: x; spf=pass")
		}}
		checker, _ := newTestChecker(t, settings, sender, &testAddresses{taken: &taken})
		askTestRoutes(t, settings, checker, "2026-01-02")
		checker.round(t.Context())
		for route, delivery := range askTestRoutes(t, settings, checker, "2026-01-02") {
			if delivery.Pending || (delivery.Results != "") != (taken == route.Address) {
				t.Errorf("taken by %v: %v reads %+v", taken, route, delivery)
			}
		}
	}
}

// A mailbox that refuses the sign-in keeps its own deliveries waiting, and once it takes it they are read.
func TestRefusedSignInWaits(t *testing.T) {
	mail, settings := newTestMail(t)
	sender := &testSender{outcome: sendQueued, arrive: func(provider string, messageId string) {
		mail.deliver(t, provider, "INBOX", messageId, "Authentication-Results: x; spf=pass")
	}}
	checker, _ := newTestChecker(t, settings, sender, &testAddresses{})
	settings.Mailboxes[Gmail].AppPassword = "another"
	askTestRoutes(t, settings, checker, "2026-01-02")
	checker.round(t.Context())
	for route, delivery := range askTestRoutes(t, settings, checker, "2026-01-02") {
		if delivery.Pending != (route.Provider == Gmail) {
			t.Errorf("%v reads %+v", route, delivery)
		}
	}
	if said := checker.said["read "+Gmail]; said != "Gmail's test mailbox: "+errMailboxSignIn.Error() {
		t.Errorf("the log says %q", said)
	}
	settings.Mailboxes[Gmail].AppPassword = testPassword
	checker.round(t.Context())
	for route, delivery := range askTestRoutes(t, settings, checker, "2026-01-02") {
		if delivery.Pending || delivery.Results == "" {
			t.Errorf("%v reads %+v", route, delivery)
		}
	}
}

// After a week the program's own messages leave the mailboxes, and nothing else does.
func TestOldTestMailIsCleared(t *testing.T) {
	t.Run("uidplus", func(t *testing.T) { runOldTestMailIsCleared(t, imap.CapMove, imap.CapUIDPlus) })
	t.Run("plain", func(t *testing.T) { runOldTestMailIsCleared(t, imap.CapMove) })
}

func runOldTestMailIsCleared(t *testing.T, caps ...imap.Cap) {
	mail, settings := newTestMail(t, caps...)
	arrived := map[string]int{}
	sender := &testSender{outcome: sendQueued, arrive: func(provider string, messageId string) {
		arrived[provider]++
		folder := "INBOX"
		if arrived[provider] == 2 {
			folder = settings.Mailboxes[provider].SpamFolder
		}
		mail.deliver(t, provider, folder, messageId, "Authentication-Results: x; spf=pass")
	}}
	checker, journal := newTestChecker(t, settings, sender, &testAddresses{})
	now := time.Date(2026, 1, 2, 0, 1, 0, 0, time.UTC)
	checker.now = func() time.Time { return now }
	for _, provider := range Providers() {
		// a person's own, one that only looks like the program's, and one that a person put into the trash
		mail.deliver(t, provider, "INBOX", "someone@else.example")
		mail.deliver(t, provider, "INBOX", "aaaaaaaaaaaaaaaaaaaaaaaaaa@"+testDomain)
		mail.deliver(t, provider, settings.Mailboxes[provider].TrashFolder, "other@else.example")
	}
	foreign := monitor.MailAuthRoute{Address: netip.MustParseAddr("192.0.2.9"), Provider: Yahoo}
	if err := journal.put(deliveryKey("2026-01-01", foreign), &Entry{State: stateSent, Time: now, MessageId: "someone@else.example"}); err != nil {
		t.Fatal(err)
	}
	askTestRoutes(t, settings, checker, "2026-01-02")
	checker.round(t.Context())
	sender.arrive = nil
	for _, day := range []int{6, 7} {
		now = time.Date(2026, 1, 2+day, 0, 1, 0, 0, time.UTC)
		askTestRoutes(t, settings, checker, now.Format(time.DateOnly))
		checker.round(t.Context())
		for _, provider := range Providers() {
			inbox, spam, trash := mail.count(t, provider, "INBOX"), mail.count(t, provider, settings.Mailboxes[provider].SpamFolder), mail.count(t, provider, settings.Mailboxes[provider].TrashFolder)
			want := []int{3, 1, 1}
			if day == 7 {
				want = []int{2, 0, 1}
			}
			if !slices.Equal([]int{inbox, spam, trash}, want) {
				t.Errorf("%s after %d days: %d in the inbox, %d in spam, %d in the trash", provider, day, inbox, spam, trash)
			}
		}
	}
	for key, entry := range journal.all() {
		if strings.HasPrefix(key, "2026-01-01") || strings.HasPrefix(key, "2026-01-02") {
			t.Errorf("the journal keeps %s %+v", key, entry)
		}
	}
}
