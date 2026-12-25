//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

// MAILDNS-11's fourth step: the canary of DESIGN 15.9.1. The site's monitor, its signal and both ends of the operators'
// socket are production's. The far side of that socket, which sends from URnetwork's own test network and reads its
// mailboxes at three providers, is the operators' own program and is not in these repositories, so the case stands in
// for it with a network of the same world: each message goes out through smtpedge like anyone's, and each provider's
// Authentication-Results say what a receiver makes of the very bytes and address that reached it.

package sidecare2e

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"

	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/monitor"
)

const (
	// The provider whose mailbox gets a changed message on the canary's second day.
	maildns11Failing = "outlook"
	// The site the canary's burner is for.
	maildns11Site = "https://canary.example"
)

// The operators' network, its mailboxes and the monitor that asks after them.
type maildns11Canary struct {
	fix      *maildnsFix
	network  *maildnsFixNetwork
	burner   string
	settings *monitor.DnsCanarySettings
	signal   monitor.Signal
	receiver *sidecartest.DmarcReceiver
	// the provider that changes the network's own message on its way to the mailbox, "" for none
	changing string
	// one bridge connection at a time uses what follows
	mailboxes map[string]string
	fields    map[string]string
	senders   []string
}

// Opens the canary's network with its mail on and a burner that replies.
func openMaildns11Canary(ctx context.Context, t testing.TB, fix *maildnsFix) *maildns11Canary {
	t.Helper()
	if fix.run.Variant == "store" {
		// the canary's network is URnetwork's own, on a plan whichever variant runs: it sends six messages a day, and
		// Community sends five
		fix.prepare = func(ctx context.Context, t testing.TB, opened *maildnsFixNetwork) {
			if err := worldNameHostedStore(ctx, opened.network.NetworkId, true); err != nil {
				t.Fatal(err)
			}
			model.Testing_ExpireNetworkStorageHosting(opened.network.NetworkId)
		}
		defer func() { fix.prepare = nil }()
	}
	network := fix.open(ctx, t, "canary", false, nil)
	burner, err := network.client.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: maildns11Site})
	if err != nil || burner == nil || burner.Address == "" {
		t.Fatalf("make the canary's burner: %+v, %v", burner, err)
	}
	// the socket's folder is the operator's alone, by the path the monitor resolves
	folder, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	_, burnerDomain, _ := strings.Cut(burner.Address, "@")
	settings := monitor.DefaultDnsCanarySettings()
	settings.Dns = fix.hosts.DnsSettings()
	settings.Timeout = 30 * time.Second
	settings.MailAuth = &monitor.MailAuthSettings{
		Socket: filepath.Join(folder, "s"), NetworkDomain: network.domain, BurnerDomain: burnerDomain,
		Gmail: "mx.gmail.example", Outlook: "mx.outlook.example", Yahoo: "mx.yahoo.example",
	}
	// Gmail, Outlook and Yahoo verify every signature that signs From, as RFC 6376 section 6.1.1 asks. A message carries
	// two, and the one that outlives a masked report leaves Subject to the other.
	receiver := fix.hosts.NewReceiver(sidecartest.DmarcRfc9989, func(settings *sidecartest.DmarcReceiverSettings) { settings.AnySignedFields = true })
	return &maildns11Canary{
		fix: fix, network: network, burner: burner.Address, settings: settings, signal: monitor.NewDnsCanarySignal(),
		receiver: receiver, mailboxes: map[string]string{}, fields: map[string]string{},
	}
}

// Two days of the canary. On the first every provider passes both of its messages. On the second one provider's mailbox
// gets a message whose signature fails, which warns the rota of that provider and of nothing else.
func (self *maildns11Canary) runDays(ctx context.Context, t testing.TB, sam *maildnsFixNetwork) {
	t.Helper()
	routeCount := 6 * len(self.settings.Dns.SendingAddresses)
	first := time.Now().UTC().Truncate(24 * time.Hour).Add(5 * time.Minute)
	for index, changing := range []string{"", maildns11Failing} {
		self.changing = changing
		clear(self.fields)
		at := first.Add(time.Duration(index) * 24 * time.Hour)
		// the first tick of a day sends, and reads what has arrived by then
		if alerts := self.tick(ctx, t, at); len(alerts) != 0 && index == 0 {
			t.Errorf("messages on their way warned the rota: %+v", alerts)
		}
		userRecoveryWait(ctx, t, "the canary's messages at the providers", func() (bool, error) {
			arrived := 0
			for _, mailbox := range self.mailboxes {
				if self.arrived(mailbox) != nil {
					arrived++
				}
			}
			return arrived == (index+1)*routeCount, fmt.Errorf("%d arrived", arrived)
		})
		alerts := self.tick(ctx, t, at.Add(time.Minute))
		if len(self.fields) != routeCount {
			t.Fatalf("the canary read %d fields of %d messages", len(self.fields), routeCount)
		}
		failed := 0
		for route, field := range self.fields {
			domain := self.settings.MailAuth.NetworkDomain
			if strings.Contains(route, "burner") {
				domain = self.settings.MailAuth.BurnerDomain
			}
			if !strings.Contains(field, "; spf=pass ") {
				t.Errorf("the message by %s has no passing SPF: %s", route, field)
			}
			if passed := strings.Contains(field, "; dkim=pass header.d="+domain+" ") && strings.HasSuffix(field, "; dmarc=pass"); !passed {
				failed++
				if changing == "" || !strings.HasPrefix(route, changing) || !strings.Contains(field, "; dkim=fail header.d="+domain+" ") {
					t.Errorf("the message by %s reads %s", route, field)
				}
			}
		}
		if changing == "" {
			if len(alerts) != 0 || failed != 0 {
				t.Errorf("a day whose messages pass warned the rota: %+v", alerts)
			}
			continue
		}
		if len(alerts) != 1 || alerts[0].Target != changing || alerts[0].Severity != monitor.SeverityWarn || failed != 1 {
			t.Fatalf("a failed signature at %s, one of %d, gave the rota %+v", changing, failed, alerts)
		}
		told, err := json.Marshal(alerts)
		if err != nil {
			t.Fatal(err)
		}
		for _, private := range []string{self.network.domain, self.burner, self.network.address, sam.domain, "header.d", self.settings.MailAuth.Socket} {
			if strings.Contains(string(told), private) {
				t.Errorf("the rota's warning holds %q: %s", private, told)
			}
		}
	}

	// The canary read its own network's messages alone, though Sam's lie in the same shop.
	b := "@b." + self.network.domain
	for _, sender := range self.senders {
		if !strings.HasSuffix(sender, b) {
			t.Errorf("the canary read a message from %s", sender)
		}
	}
	if len(self.senders) != 2*routeCount {
		t.Errorf("the canary read %d messages, and sent %d", len(self.senders), 2*routeCount)
	}
	shop := self.fix.world.dnssec.sender
	if !slices.ContainsFunc(shop.Mx().Transactions(), func(transaction *sidecartest.MxTransaction) bool {
		return strings.Contains(transaction.Sender, sam.domain)
	}) {
		t.Error("no message of Sam's lies beside the canary's")
	}
}

// One tick of the site's monitor at now, its bridge listening, and what it tells the rota of the test mail. The DNS
// canary's own alerts are left aside: this world runs no host for it.
func (self *maildns11Canary) tick(ctx context.Context, t testing.TB, now time.Time) []monitor.Alert {
	t.Helper()
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: self.settings.MailAuth.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		conn, err := listener.AcceptUnix()
		if err == nil {
			err = monitor.ServeMailAuth(ctx, conn, now, self.settings, self)
		}
		served <- err
	}()
	alerts, err := self.signal.Run(ctx, monitor.SignalSettings{
		Environment: "e2e", Source: &worldDnsLogSource{hosts: self.fix.hosts}, LogServices: []string{"taskworker"}, DnsCanary: self.settings,
		Now: func() time.Time { return now },
	})
	listener.Close()
	if serveErr := <-served; err != nil || serveErr != nil && !errors.Is(serveErr, net.ErrClosed) {
		t.Fatalf("the canary's tick at %v: %v, %v", now, err, serveErr)
	}
	return slices.DeleteFunc(alerts, func(alert monitor.Alert) bool { return alert.Class != "mail-dns-authentication" })
}

// The message that reached mailbox, nil before it does.
func (self *maildns11Canary) arrived(mailbox string) *sidecartest.MxTransaction {
	for _, transaction := range self.fix.world.dnssec.sender.Mx().Transactions() {
		if slices.Contains(transaction.Recipients, "<"+mailbox+">") {
			return transaction
		}
	}
	return nil
}

// The route's provider, and whether its sender is a burner or the network.
func maildns11Route(route monitor.MailAuthRoute) string {
	from := "network"
	if route.Burner {
		from = "burner"
	}
	return route.Provider + " " + from
}

// See monitor.MailAuthSender: one message a day by each route, each to a mailbox that gets no other.
func (self *maildns11Canary) SendOnce(ctx context.Context, day string, route monitor.MailAuthRoute) (monitor.MailAuthReceipt, error) {
	key := day + " " + route.Address.String() + " " + maildns11Route(route)
	mailbox, sent := self.mailboxes[key]
	if !sent {
		mailbox = self.fix.world.dnssec.sender.Address(strings.ReplaceAll(maildns11Route(route)+" "+day, " ", "-"))
		const subject, text = "URnetwork's delivery test", "This is a test of URnetwork's own mail."
		var err error
		if route.Burner {
			_, err = self.network.client.Reply(ctx, &sidecar.MailReplyArgs{From: self.burner, To: []string{mailbox}, Subject: subject, Text: text})
		} else {
			_, err = self.network.client.Send(ctx, &sidecar.MailSendArgs{From: self.network.address, To: []string{mailbox}, Subject: subject, Text: text})
		}
		if err != nil {
			return nil, err
		}
		self.mailboxes[key] = mailbox
	}
	return &maildns11Receipt{canary: self, day: day, route: route, mailbox: mailbox}, nil
}

// The one message a route sent on a day.
type maildns11Receipt struct {
	canary  *maildns11Canary
	day     string
	route   monitor.MailAuthRoute
	mailbox string
}

// See monitor.MailAuthReceipt.
func (self *maildns11Receipt) Delivery() (string, monitor.MailAuthRoute) {
	return self.day, self.route
}

// The field the provider adds: what a receiver decides of the message as it came, from the address it came from.
func (self *maildns11Receipt) AuthenticationResults(ctx context.Context) (string, bool, error) {
	canary := self.canary
	transaction := canary.arrived(self.mailbox)
	if transaction == nil {
		return "", true, nil
	}
	if transaction.Source != self.route.Address {
		return "", false, fmt.Errorf("the message came from %s, not by %s", transaction.Source, self.route.Address)
	}
	mail := sidecartest.DmarcMailOf(transaction)
	if canary.changing == self.route.Provider && !self.route.Burner {
		mail.Message = append(mail.Message, "A line the signature does not cover.\r\n"...)
	}
	verdict, err := canary.receiver.Judge(ctx, mail)
	if err != nil {
		return "", false, err
	}
	service := map[string]string{"gmail": canary.settings.MailAuth.Gmail, "outlook": canary.settings.MailAuth.Outlook, "yahoo": canary.settings.MailAuth.Yahoo}[self.route.Provider]
	field := service + "; spf=" + verdict.SpfResult + " smtp.mailfrom=" + verdict.SpfDomain
	for _, signature := range verdict.DkimResults {
		field += "; dkim=" + signature.Result + " header.d=" + signature.Domain + " header.s=" + signature.Selector
	}
	dmarc := "fail"
	if verdict.Pass {
		dmarc = "pass"
	}
	field += "; dmarc=" + dmarc
	if _, read := canary.fields[maildns11Route(self.route)]; !read {
		canary.senders = append(canary.senders, mail.MailFrom)
	}
	canary.fields[maildns11Route(self.route)] = field
	return field, false, nil
}
