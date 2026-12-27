//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// MAIL-8 (INTEGRATION.md section 11): a Team whose mail comes to its own two servers.
//
// The Team is MAIL-5's, with two tag:mail indexers. Ana turns strict mail on with the stock `ur` on her laptop and names
// the servers through api with her own credential, since neither `ur` nor an app has the direct MX yet. Each server runs
// the receiver ur daemon runs, which binds the address api assigned it, and mxedge's own prober decides when it counts.
//
// What stands in is the internet: a container has no public address, so userMail8Internet says who holds which address
// and carries TCP 25 to it. The customer's domains are signed by keys of their own, and the senders look them up, hold
// the answers to DNSSEC and the servers to their TLSA records, as a DANE sender does.

package sidecare2e

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/smtp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/miekg/dns"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/api/handlers"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/mxedgeservice"
)

const (
	// Ana's domain whose MX is her own two servers, and the one whose MX is the routers' in strict mode.
	userMail8Direct = "studio-front.example"
	userMail8Strict = "studio-post.example"
	// What a message says of how it came where URnetwork could not have redirected it.
	userMail8StrictWords = "could not redirect a DANE-validating sender's mail"
)

// What a case sets of the servers and the internet in front of a Team's own mail servers.
type userMail8Settings struct {
	// How often the edge probes a server and a server reads its assignment, minutes in production.
	ProbeInterval  time.Duration
	StatusInterval time.Duration
	// How long a server's own certificate lasts, a month in production.
	CertificateLifetime time.Duration
	// The bound on a daemon's end.
	StopTimeout time.Duration
	// The addresses the internet reaches the servers at, public ones as the edge asks. Nothing outside the case's own
	// loopback is ever dialed.
	Addresses []netip.Addr
	// Where the first server is once its line shares another's address: behind the carrier, and in the home.
	PrivateAddresses []netip.Addr
}

// The values the case runs with.
func defaultUserMail8Settings() *userMail8Settings {
	return &userMail8Settings{
		ProbeInterval: 2 * time.Second, StatusInterval: 2 * time.Second, CertificateLifetime: 40 * time.Second, StopTimeout: 30 * time.Second,
		Addresses:        []netip.Addr{netip.MustParseAddr("11.22.33.4"), netip.MustParseAddr("11.22.33.5")},
		PrivateAddresses: []netip.Addr{netip.MustParseAddr("100.64.7.9"), netip.MustParseAddr("192.168.7.9")},
	}
}

// A Team that runs mail servers of its own, and what senders on the internet wrote to it.
type userMail8Team struct {
	*userMail5Team
	front    *userMail8Settings
	internet *userMail8Internet
	// Ana's own mailbox.
	mailboxId sidecar.Id
	subjects  []string
	// each letter as its sender wrote it, which every try sends alike
	written map[*bwDelivery][]byte
}

// See the file's comment.
func runUserMail8(t *testing.T) {
	t.Helper()
	requireUserSdkFixture(t)
	run := newUserVariantRun(t, "MAIL-8", userVariantHosted)
	closing := newCaseClose(t, "MAIL-8", nil)
	e2eTestEnv().Run(t, func(t testing.TB) {
		front := defaultUserMail8Settings()
		self := &userMail8Team{
			userMail5Team: &userMail5Team{
				settings: defaultBwHomeSettings(run.Variant, userMail5Customers), run: run, closing: closing,
				Privacy: newUserVariantPrivacy(t), deviceNames: map[sidecar.Id]string{},
				adjustReceiver: func(name string, settings *sidecar.SidecarSettings) {
					settings.Tls.SelfSignedLifetime = front.CertificateLifetime
				},
			},
			front: front, internet: newUserMail8Internet(), written: map[*bwDelivery][]byte{},
		}
		self.settings.Configure = append(self.settings.Configure, closing.join, bwZones(userMail8Direct, userMail8Strict), func(settings *WorldSettings) {
			settings.DirectMxDial = self.internet.Dial
			settings.DirectMx = mxedgeservice.DefaultMxDirectMxSettings()
			settings.DirectMx.ProbeInterval = front.ProbeInterval
		})
		self.settings.Mail.Receive = func(name string, settings *sidecar.MailReceiveSettings) {
			settings.Session.StatusInterval = front.StatusInterval
			settings.Direct.Listen = self.internet.listenAs(name)
		}
		self.userVariantWorld = newBwWorld(t, self.settings)
		ctx, cancel := self.World.StepContext(t.Context(), 8*time.Minute)
		defer cancel()
		self.Hand = newCasePerson(closing, "ana", nil)
		self.openTeam(ctx, t, len(front.Addresses))
		self.findMailbox(ctx, t)

		// what strict mode refuses at URnetwork's own name, and the one path that carries its label
		self.comeThroughRouters(ctx, t)
		self.turnStrictOn(ctx, t)
		self.comeStrict(ctx, t)

		// 1. her own servers, one down, then both
		self.nameServers(ctx, t)
		self.comeDirect(ctx, t)
		self.Chaos(t)
		self.loseFirst(ctx, t)
		self.loseBoth(ctx, t)

		self.loseAddress(ctx, t)
		self.lapse(ctx, t)
		self.finish(ctx, t)
	})
}

// A run with chaos loses the store of the Team's mail between two letters. The servers deposit the next one once it is
// back.
func (self *userMail8Team) Chaos(t testing.TB) {
	t.Helper()
	if !self.run.Chaos {
		return
	}
	if err := self.World.Restart(WorldBlockEvs); err != nil {
		t.Fatalf("restart evs: %v", err)
	}
	self.run.AddFaults(1)
}

// Waits until Ana's phone knows her address, and keeps its mailbox.
func (self *userMail8Team) findMailbox(ctx context.Context, t testing.TB) {
	t.Helper()
	awaitBw(ctx, t, self.settings.Mail.Timeout, "Ana's address on her phone", func() error {
		aliases, err := self.Ana.Phone.Mail(ctx, t).Aliases(ctx)
		if err != nil {
			return err
		}
		for _, alias := range aliases {
			if alias.Address == self.Ana.Address && alias.Known {
				self.mailboxId = alias.MailboxRepoId
				return nil
			}
		}
		return fmt.Errorf("it is not among %d", len(aliases))
	})
}

// Ana's address at one of her own domains, or at URnetwork's.
func (self *userMail8Team) address(domain string) string {
	return "ana@" + domain
}

// A customer's letter to Ana.
func (self *userMail8Team) letter(t testing.TB, to string, subject string, body string) *bwDelivery {
	t.Helper()
	customers := self.Domains.Get(t, userMail5Customers)
	from := customers.Address("sam")
	self.subjects = append(self.subjects, subject)
	return &bwDelivery{From: from, To: []string{to}, Message: &bwMessage{
		From: from, To: to, Subject: subject, Body: body, MessageId: sidecar.NewId().String() + "@" + userMail5Customers, Signer: customers,
	}}
}

// Holds Ana's phone to one copy of the letter, whole, at the address it was written to, and to what it says of how the
// letter came.
func (self *userMail8Team) arrived(ctx context.Context, t testing.TB, delivery *bwDelivery, strict bool) {
	t.Helper()
	subject := delivery.Message.Subject
	message := self.allRead(ctx, t, self.mailboxId, subject, delivery.From, delivery.Message.Body, self.Ana)
	opened, code := self.Ana.open(t, message.Id)
	if opened == nil {
		t.Fatalf("Ana's phone does not open %q again: %s", subject, code)
	}
	if opened.Address != delivery.To[0] {
		t.Errorf("%q landed at %s, not at %s", subject, opened.Address, delivery.To[0])
	}
	if opened.TlsStatement == "" || strings.Contains(opened.TlsStatement, userMail8StrictWords) != strict {
		t.Errorf("Ana's phone says of %q, strict %t: %s", subject, strict, opened.TlsStatement)
	}
}

// Before any of it, mail comes through URnetwork's routers, with no strict label.
func (self *userMail8Team) comeThroughRouters(ctx context.Context, t testing.TB) {
	t.Helper()
	body := self.Privacy.Canary("a letter through the routers")
	delivery := self.letter(t, self.Ana.Address, "Is the small room free on Monday?", body)
	self.awaitReply(ctx, t, self.Ana.Address, true)
	if err := deliverBwMail(ctx, self.World, self.Dns, self.settings.Sender, delivery); err != nil {
		t.Fatalf("a letter through the routers: %v", err)
	}
	self.mailByteCount += int64(len(body))
	self.arrived(ctx, t, delivery, false)
}

// Ana turns strict mail on from her laptop, and her servers stop taking what an edge splices to them at URnetwork's name.
func (self *userMail8Team) turnStrictOn(ctx context.Context, t testing.TB) {
	t.Helper()
	words := self.askLaptop(ctx, t, nil, true, "admin", "settings", "--mail-strict=on")
	if !strings.Contains(strings.Join(strings.Fields(words), " "), "mail_strict: on") {
		t.Fatalf("ur admin settings --mail-strict=on ends with %q", words)
	}
	for _, receiver := range self.Receivers {
		awaitBw(ctx, t, self.settings.Mail.Timeout, receiver.Name+"'s strict mail", func() error {
			state := receiver.Device.Follower().VerifiedState()
			if state == nil {
				return errors.New("it follows nothing yet")
			}
			if settings, known := state.HeadSettings(); !known || !sidecar.MailStrictSetting(settings) {
				return errors.New("it still reads the settings before it")
			}
			return nil
		})
	}
	self.hear(ctx, t, self.Ana)
	self.requireNoSplice(ctx, t, "handshake failure")
}

// Holds the routers to carrying no session to URnetwork's name for the Team, for a sender with the addresses it had.
func (self *userMail8Team) requireNoSplice(ctx context.Context, t testing.TB, why string) {
	t.Helper()
	mta, err := dialBwMta(ctx, self.World, self.Dns, self.settings.Sender.SourceAddresses[1], self.settings.Sender)
	if err == nil {
		mta.Close()
		t.Fatalf("the routers still carry mail to %s", self.Dns.MxHost)
	}
	if !strings.Contains(err.Error(), "STARTTLS") || !strings.Contains(err.Error(), why) {
		t.Errorf("the routers' session to %s ended with %v, not in the handshake with %q", self.Dns.MxHost, err, why)
	}
}

// Ana's second domain keeps the routers, under an MX and TLSA records she signs: the one path strict mode takes from an
// edge, and the one whose mail carries its label.
func (self *userMail8Team) comeStrict(ctx context.Context, t testing.TB) {
	t.Helper()
	mxHost := "mx." + userMail8Strict
	self.publishDomain(ctx, t, userMail8Strict, mxHost, self.World.settings.LbAddress)
	status, body, err := self.World.T3().Api().Call(ctx, http.MethodPost, "/network/dns/custom-host-add", self.Ana.Member.Root,
		&sidecar.DnsCustomHostAddRequest{Host: mxHost, Owner: dns.CanonicalName(self.Dns.MxHost), Mode: sidecar.DnsCustomHostModeStrong})
	added := &sidecar.DnsCustomHostAnswer{}
	if err != nil || status != http.StatusOK || json.Unmarshal(body, added) != nil || added.CustomHost == nil || added.CustomHost.State != sidecar.DnsCustomHostStateActive {
		t.Fatalf("Ana's MX host at her own domain was answered %d: %v (%s)", status, err, body)
	}
	delivery := self.letter(t, self.address(userMail8Strict), "A private rehearsal", self.Privacy.Canary("a letter in strict mode"))
	self.awaitTaken(ctx, t, userMail8Strict, delivery.To[0])
	if _, err := self.send(ctx, t, userMail8Strict, delivery); err != nil {
		t.Fatalf("a letter to Ana's strict domain: %v", err)
	}
	self.mailByteCount += int64(len(delivery.Message.Body))
	self.arrived(ctx, t, delivery, true)
}

// Signs a domain of Ana's own, its MX one host with addresses and every server's key, and proves it hers to URnetwork.
func (self *userMail8Team) publishDomain(ctx context.Context, t testing.TB, domain string, mxHost string, addresses ...netip.Addr) {
	t.Helper()
	call := func(path string) *model.NetworkDomainState {
		t.Helper()
		status, reply, err := self.World.T3().Api().Call(ctx, http.MethodPost, path, self.Ana.Member.Root, &model.NetworkDomainArgs{Domain: domain})
		result := &model.NetworkDomainResult{}
		if err != nil || status != http.StatusOK || json.Unmarshal(reply, result) != nil || result.Domain == nil || result.Error != nil {
			t.Fatalf("%s for %s was answered %d: %v (%s)", path, domain, status, err, reply)
		}
		return result.Domain
	}
	challenge := call("/network/domain-add")
	if challenge.Verified || challenge.TxtName != model.NetworkDomainChallengeName(domain) || challenge.TxtValue == "" {
		t.Fatalf("%s was added with no TXT challenge: %+v", domain, challenge)
	}
	header := func(name string, rrtype uint16) dns.RR_Header {
		return dns.RR_Header{Name: dns.Fqdn(name), Rrtype: rrtype, Class: dns.ClassINET, Ttl: self.World.dnssec.settings.Ttl}
	}
	records := []dns.RR{
		&dns.TXT{Hdr: header(challenge.TxtName, dns.TypeTXT), Txt: []string{challenge.TxtValue}},
		&dns.MX{Hdr: header(domain, dns.TypeMX), Preference: 10, Mx: dns.Fqdn(mxHost)},
	}
	for _, address := range addresses {
		records = append(records, &dns.A{Hdr: header(mxHost, dns.TypeA), A: net.IP(address.AsSlice())})
	}
	for _, receiver := range self.Receivers {
		records = append(records, &dns.TLSA{
			Hdr: header("_25._tcp."+mxHost, dns.TypeTLSA), Usage: 3, Selector: 1, MatchingType: 1, Certificate: hex.EncodeToString(receiver.SpkiSha256),
		})
	}
	if err := self.World.dnssec.serve(self.World.dnssec.zones[dns.CanonicalName(domain)], records); err != nil {
		t.Fatalf("serve the zone of %s: %v", domain, err)
	}
	model.SetNetworkDomainResolver(&userMail8TxtResolver{dnssec: self.World.dnssec})
	defer model.SetNetworkDomainResolver(nil)
	if verified := call("/network/domain-verify"); !verified.Verified {
		t.Fatalf("%s did not verify: %+v", domain, verified)
	}
}

// The world's DNS where api asks the system's for a domain's proof.
type userMail8TxtResolver struct {
	dnssec *worldDnssec
}

// The TXT records a sender's resolver answers, checked by DNSSEC.
func (self *userMail8TxtResolver) LookupTxt(ctx context.Context, name string) ([]string, error) {
	response, ok := self.dnssec.Forward(ctx, dnsmessage.TypeTXT, name)
	if !ok {
		return nil, fmt.Errorf("the lookup of %s failed", name)
	}
	message := &dns.Msg{}
	if err := message.Unpack(response); err != nil {
		return nil, err
	}
	values := []string{}
	for _, rr := range message.Answer {
		if txt, ok := rr.(*dns.TXT); ok && dns.CanonicalName(txt.Hdr.Name) == dns.CanonicalName(name) {
			values = append(values, strings.Join(txt.Txt, ""))
		}
	}
	return values, nil
}

// What a DANE sender learns of a domain's mail, every answer validated: its one MX host, where it is and its keys.
func (self *userMail8Team) lookUp(ctx context.Context, t testing.TB, domain string) *WorldMailDns {
	t.Helper()
	anchors, err := self.World.dnssec.Anchors()
	if err != nil {
		t.Fatal(err)
	}
	resolver := sidecar.NewSmtpMxDnsResolver(self.World.dnssec, anchors, nil, sidecar.RealClock{})
	mx, err := resolver.LookupMx(ctx, domain)
	if err != nil || mx == nil || !mx.Secure || len(mx.Hosts) != 1 {
		t.Fatalf("a sender's MX lookup of %s: %+v, %v", domain, mx, err)
	}
	found := &WorldMailDns{Domain: domain, MxHost: mx.Hosts[0].Host}
	if found.Addresses, err = resolver.LookupAddresses(ctx, found.MxHost); err != nil || len(found.Addresses) == 0 {
		t.Fatalf("a sender's address lookup of %s: %v, %v", found.MxHost, found.Addresses, err)
	}
	tlsa, err := resolver.LookupTlsa(ctx, found.MxHost)
	if err != nil || tlsa == nil || !tlsa.Secure || len(tlsa.Records) == 0 {
		t.Fatalf("a sender's TLSA lookup of %s: %+v, %v", found.MxHost, tlsa, err)
	}
	for _, record := range tlsa.Records {
		if record.Usage != 3 || record.Selector != 1 || record.MatchingType != 1 {
			t.Fatalf("%s names a key by %d %d %d", found.MxHost, record.Usage, record.Selector, record.MatchingType)
		}
		found.TlsaSpkiSha256s = append(found.TlsaSpkiSha256s, record.Data)
	}
	return found
}

// A sender's session with one address of an MX, up to its EHLO past TLS.
func (self *userMail8Team) dial(ctx context.Context, found *WorldMailDns, address netip.Addr) (*bwMta, error) {
	sender := self.settings.Sender
	var conn net.Conn
	var err error
	if address == self.World.settings.LbAddress {
		conn, err = self.World.DialLb(ctx, netip.AddrPortFrom(sender.SourceAddresses[2], sender.SourcePort), netip.AddrPortFrom(address, worldMailPort))
	} else {
		conn, err = self.internet.Dial(ctx, netip.AddrPortFrom(address, worldMailPort))
	}
	if err != nil {
		return nil, err
	}
	return startBwMta(conn, found, sender)
}

// One try of a sender's queue for a letter: each address of the domain's MX in order until one takes it. The address
// that did, or why none did, which leaves the letter in the queue.
func (self *userMail8Team) send(ctx context.Context, t testing.TB, domain string, delivery *bwDelivery) (netip.Addr, error) {
	t.Helper()
	message := self.written[delivery]
	if message == nil {
		var err error
		if message, err = delivery.Message.Bytes(ctx); err != nil {
			t.Fatalf("write %q: %v", delivery.Message.Subject, err)
		}
		self.written[delivery] = message
	}
	found := self.lookUp(ctx, t, domain)
	errs := []error{}
	for _, address := range found.Addresses {
		mta, err := self.dial(ctx, found, address)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", address, err))
			continue
		}
		defer mta.Close()
		replies, err := mta.Begin(delivery.From, delivery.To...)
		if err != nil || !replies[0].Is(250) {
			return netip.Addr{}, fmt.Errorf("%s's answer to RCPT: %v (%w)", address, replies, err)
		}
		if reply, err := mta.End(message); err != nil || !reply.Is(250) {
			return netip.Addr{}, fmt.Errorf("%s's answer to the letter: %s (%w)", address, reply, err)
		}
		return address, nil
	}
	return netip.Addr{}, fmt.Errorf("%w: %w", errUserMail8NoServer, errors.Join(errs...))
}

var errUserMail8NoServer = errors.New("no server of the domain answered")

// Waits until every server a sender may reach at the domain's MX takes mail for a mailbox, since each hears of a new
// domain at its own next look and refuses none of its mail for good before: behind the routers both of Ana's, and at
// her own addresses each that answers, one at least. Nothing is sent.
func (self *userMail8Team) awaitTaken(ctx context.Context, t testing.TB, domain string, to string) {
	t.Helper()
	found := self.lookUp(ctx, t, domain)
	routed := slices.Contains(found.Addresses, self.World.settings.LbAddress)
	// the servers that took it, by their keys
	taking := map[[sha256.Size]byte]bool{}
	awaitBw(ctx, t, self.settings.Mail.Timeout, "the servers of "+domain+" to take mail for "+to, func() error {
		errs := []error{}
		for _, address := range found.Addresses {
			mta, err := self.dial(ctx, found, address)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", address, err))
				continue
			}
			defer mta.Close()
			replies, err := mta.Begin("sam@"+userMail5Customers, to)
			if err != nil {
				return err
			}
			if replies[0].Code/100 == 5 {
				// a sender bounces the letter: a server that did not hear of the domain yet defers it
				t.Fatalf("%s refuses mail for a domain just verified for good: %s", address, replies[0])
			}
			if !replies[0].Is(250) {
				return fmt.Errorf("%s says %s", address, replies[0])
			}
			taking[mta.Receiver] = true
		}
		if routed && len(taking) < len(self.Receivers) || len(taking) == 0 {
			return fmt.Errorf("%d of Ana's servers took it: %w", len(taking), errors.Join(errs...))
		}
		return nil
	})
}

// Ana names her two servers. Neither counts until the edge reached it, and then senders find the servers alone.
func (self *userMail8Team) nameServers(ctx context.Context, t testing.TB) {
	t.Helper()
	assignments := map[netip.Addr]*userMail5Receiver{}
	for index, address := range self.front.Addresses {
		self.internet.give(address, self.Receivers[index].Device.Name)
		assignments[address] = self.Receivers[index]
	}
	status, answer := self.nameDirect(ctx, t, assignments)
	if status != http.StatusOK || len(answer.Receivers) != len(assignments) {
		t.Fatalf("Ana's direct MX was answered %d with %d servers", status, len(answer.Receivers))
	}
	for _, row := range answer.Receivers {
		if row.State != string(model.MailDirectMxStatePending) || row.VerifyTime != 0 {
			t.Errorf("a server just named is %s", row.State)
		}
	}
	self.awaitServers(ctx, t, map[netip.Addr]model.MailDirectMxState{
		self.front.Addresses[0]: model.MailDirectMxStateVerified, self.front.Addresses[1]: model.MailDirectMxStateVerified,
	})
	self.awaitMxAddresses(ctx, t, self.front.Addresses...)
	self.requireNoRoute(ctx, t)
	awaitBw(ctx, t, self.settings.Mail.Timeout, "ur mail status on Ana's laptop to name the direct MX", func() error {
		words, err := self.Laptop.run(ctx, "mail", "status")
		if err == nil && !strings.Contains(words, "direct MX") {
			err = errors.New("it says " + words)
		}
		return err
	})
	self.publishDomain(ctx, t, userMail8Direct, "mx."+userMail8Direct, self.front.Addresses...)
	self.awaitTaken(ctx, t, userMail8Direct, self.address(userMail8Direct))
}

// The post that names servers, and its answer.
func (self *userMail8Team) nameDirect(ctx context.Context, t testing.TB, servers map[netip.Addr]*userMail5Receiver) (int, *handlers.MailDirectMxResult) {
	t.Helper()
	args := &handlers.MailDirectMxArgs{}
	for _, address := range slices.SortedFunc(maps.Keys(servers), netip.Addr.Compare) {
		args.Receivers = append(args.Receivers, &handlers.MailDirectMxReceiverArgs{
			ReceiverSidecarId: server.Id(servers[address].Device.Sidecar().Identity().SidecarId), Address: address.String(),
		})
	}
	status, body, err := self.World.T3().Api().Call(ctx, http.MethodPost, "/mail/direct-mx", self.Ana.Member.Root, args)
	answer := &handlers.MailDirectMxResult{}
	if err != nil || (status == http.StatusOK && json.Unmarshal(body, answer) != nil) {
		t.Fatalf("Ana's direct MX was answered %d: %v (%s)", status, err, body)
	}
	return status, answer
}

// Waits until the edge's probes left the Team's servers as want has them, and no other.
func (self *userMail8Team) awaitServers(ctx context.Context, t testing.TB, want map[netip.Addr]model.MailDirectMxState) {
	t.Helper()
	awaitBw(ctx, t, self.settings.Mail.Timeout, fmt.Sprintf("the probes' word of the servers, %v", want), func() error {
		held := map[netip.Addr]model.MailDirectMxState{}
		for _, row := range model.ListMailDirectMx(ctx, self.team.NetworkId) {
			held[row.Address] = row.State
		}
		if !maps.Equal(held, want) {
			return fmt.Errorf("they are %v", held)
		}
		return nil
	})
}

// Waits until the Team's MX host in URnetwork's zone answers exactly addresses, signed.
func (self *userMail8Team) awaitMxAddresses(ctx context.Context, t testing.TB, addresses ...netip.Addr) {
	t.Helper()
	if answer, err := self.World.AwaitDnsAnswer(ctx, self.Dns.MxHost, dns.TypeA, func(answer *dns.Msg) bool {
		held := []netip.Addr{}
		for _, rr := range answer.Answer {
			if a, ok := rr.(*dns.A); ok {
				if address, ok := netip.AddrFromSlice(a.A.To4()); ok {
					held = append(held, address)
				}
			}
		}
		slices.SortFunc(held, netip.Addr.Compare)
		return dnsAnswerSigned(answer, dns.TypeA) && slices.Equal(held, addresses)
	}, nil); err != nil {
		t.Fatalf("%s does not answer %v: %v (%v)", self.Dns.MxHost, addresses, err, answer)
	}
}

// Waits until the routers know no way to the Team: its own name goes from them once a server of its counts, and its
// servers' name never was there.
func (self *userMail8Team) requireNoRoute(ctx context.Context, t testing.TB) {
	t.Helper()
	root := self.World.HostsSettings().DnsRoot
	if route, err := model.GetMailRoute(ctx, model.MailRouteName(root, "mx."+userMail8Direct)); err != nil || route != nil {
		t.Errorf("the routers route mx.%s: %+v, %v", userMail8Direct, route, err)
	}
	awaitBw(ctx, t, self.settings.Mail.Timeout, "the end of the routers' way to "+self.Dns.MxHost, func() error {
		route, err := model.GetMailRoute(ctx, model.MailRouteName(root, self.Dns.MxHost))
		if err == nil && route != nil {
			err = errors.New("they still have it")
		}
		return err
	})
}

// Mail for Ana's domain goes to her first server and to no edge.
func (self *userMail8Team) comeDirect(ctx context.Context, t testing.TB) {
	t.Helper()
	delivery := self.letter(t, self.address(userMail8Direct), "Two hours on Thursday", self.Privacy.Canary("a letter to the first server"))
	at, err := self.send(ctx, t, userMail8Direct, delivery)
	if err != nil || at != self.front.Addresses[0] {
		t.Fatalf("a letter with both servers up went to %v: %v", at, err)
	}
	self.arrived(ctx, t, delivery, false)
}

// The first server goes down, and so does URnetwork's own edge: the second takes the mail, so neither was in its way.
// Once the edge is back its probes say what they find and leave the records to the Team.
func (self *userMail8Team) loseFirst(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stop(ctx, t, self.Receivers[0])
	if err := self.World.Stop(WorldBlockMxedge); err != nil {
		t.Fatalf("stop the mail edge: %v", err)
	}
	delivery := self.letter(t, self.address(userMail8Direct), "And on Friday too", self.Privacy.Canary("a letter to the second server"))
	at, err := self.send(ctx, t, userMail8Direct, delivery)
	if err != nil || at != self.front.Addresses[1] {
		t.Fatalf("a letter with the first server and the edge down went to %v: %v", at, err)
	}
	self.arrived(ctx, t, delivery, false)
	if err := self.World.Start(WorldBlockMxedge); err != nil {
		t.Fatalf("start the mail edge again: %v", err)
	}
	self.awaitServers(ctx, t, map[netip.Addr]model.MailDirectMxState{
		self.front.Addresses[0]: model.MailDirectMxStateFailing, self.front.Addresses[1]: model.MailDirectMxStateVerified,
	})
	self.awaitMxAddresses(ctx, t, self.front.Addresses...)
	self.requireNoRoute(ctx, t)
}

// With both servers down the sender keeps its letter: no edge takes it in their place. The second comes back and the
// sender's next try is delivered, once.
func (self *userMail8Team) loseBoth(ctx context.Context, t testing.TB) {
	t.Helper()
	self.stop(ctx, t, self.Receivers[1])
	delivery := self.letter(t, self.address(userMail8Direct), "The drums stay overnight", self.Privacy.Canary("a letter the sender keeps"))
	if at, err := self.send(ctx, t, userMail8Direct, delivery); !errors.Is(err, errUserMail8NoServer) {
		t.Fatalf("a letter with both servers down went to %v: %v", at, err)
	}
	self.awaitServers(ctx, t, map[netip.Addr]model.MailDirectMxState{
		self.front.Addresses[0]: model.MailDirectMxStateFailing, self.front.Addresses[1]: model.MailDirectMxStateFailing,
	})
	self.requireNoRoute(ctx, t)
	self.requireNoSplice(ctx, t, "")
	self.Ana.requireNone(t, delivery.Message.Subject)

	self.start(ctx, t, self.Receivers[1])
	self.awaitTaken(ctx, t, userMail8Direct, delivery.To[0])
	if at, err := self.send(ctx, t, userMail8Direct, delivery); err != nil || at != self.front.Addresses[1] {
		t.Fatalf("the sender's next try went to %v: %v", at, err)
	}
	self.arrived(ctx, t, delivery, false)
}

// Ends a server's daemon.
func (self *userMail8Team) stop(ctx context.Context, t testing.TB, receiver *userMail5Receiver) {
	t.Helper()
	wait, cancel := context.WithTimeout(ctx, self.front.StopTimeout)
	defer cancel()
	if err := receiver.Device.Sidecar().CloseAndWait(wait); err != nil {
		t.Fatalf("stop %s: %v", receiver.Name, err)
	}
}

// Starts a server's daemon again on what it kept, on the key it had.
func (self *userMail8Team) start(ctx context.Context, t testing.TB, receiver *userMail5Receiver) {
	t.Helper()
	before := receiver.SpkiSha256
	if err := receiver.Device.Restart(ctx); err != nil {
		t.Fatalf("start %s again: %v", receiver.Name, err)
	}
	// the new run has no sockets of its own yet
	func() {
		self.World.socketsLock.Lock()
		defer self.World.socketsLock.Unlock()
		delete(self.World.socketsStarted, receiver.Device)
	}()
	self.receive(ctx, t, receiver)
	if !slices.Equal(receiver.SpkiSha256, before) {
		t.Errorf("%s came back with another key", receiver.Name)
	}
}

// Also: the first server is back and verified again. Then its line comes to share its address with others: nothing
// reaches it from the internet, while the server itself runs on. api finds it failing, and the second takes the mail.
// Ana cannot name it where it is; she names the second alone.
func (self *userMail8Team) loseAddress(ctx context.Context, t testing.TB) {
	t.Helper()
	first, second := self.front.Addresses[0], self.front.Addresses[1]
	self.start(ctx, t, self.Receivers[0])
	self.awaitServers(ctx, t, map[netip.Addr]model.MailDirectMxState{first: model.MailDirectMxStateVerified, second: model.MailDirectMxStateVerified})
	self.internet.take(first)
	states := map[netip.Addr]model.MailDirectMxState{first: model.MailDirectMxStateFailing, second: model.MailDirectMxStateVerified}
	self.awaitServers(ctx, t, states)
	delivery := self.letter(t, self.address(userMail8Direct), "The keys are with the neighbour", self.Privacy.Canary("a letter past a lost address"))
	if at, err := self.send(ctx, t, userMail8Direct, delivery); err != nil || at != second {
		t.Fatalf("a letter with the first server's address gone went to %v: %v", at, err)
	}
	self.arrived(ctx, t, delivery, false)
	for _, address := range self.front.PrivateAddresses {
		if status, _ := self.nameDirect(ctx, t, map[netip.Addr]*userMail5Receiver{address: self.Receivers[0]}); status != http.StatusBadRequest {
			t.Errorf("naming a server at %s was answered %d", address, status)
		}
	}
	self.awaitServers(ctx, t, states)

	status, body, err := self.World.T3().Api().Call(ctx, http.MethodDelete, "/mail/direct-mx", self.Ana.Member.Root, nil)
	if err != nil || status != http.StatusOK {
		t.Fatalf("taking the direct MX back was answered %d: %v (%s)", status, err, body)
	}
	self.awaitMxAddresses(ctx, t, self.World.settings.LbAddress)
	if status, _ := self.nameDirect(ctx, t, map[netip.Addr]*userMail5Receiver{second: self.Receivers[1]}); status != http.StatusOK {
		t.Fatalf("naming the second server alone was answered %d", status)
	}
	self.awaitServers(ctx, t, map[netip.Addr]model.MailDirectMxState{second: model.MailDirectMxStateVerified})
	self.awaitMxAddresses(ctx, t, second)
	self.requireNoRoute(ctx, t)
}

// Also: the second server's certificate lapses. It presents a new one on the same key, which is all that senders and the
// edge hold it to, so nothing Ana published changes and mail goes on.
func (self *userMail8Team) lapse(ctx context.Context, t testing.TB) {
	t.Helper()
	second := self.front.Addresses[1]
	self.awaitTaken(ctx, t, userMail8Direct, self.address(userMail8Direct))
	first := self.certificate(ctx, t, second)
	if digest := sha256.Sum256(first.RawSubjectPublicKeyInfo); !slices.Equal(digest[:], self.Receivers[1].SpkiSha256) {
		t.Fatal("the second server presents a key it never published")
	}
	awaitBw(ctx, t, 2*self.front.CertificateLifetime, "the end of the second server's certificate", func() error {
		if left := time.Until(first.NotAfter); 0 < left {
			return fmt.Errorf("it has %s left", left)
		}
		return nil
	})
	next := self.certificate(ctx, t, second)
	if now := time.Now(); !next.NotAfter.After(first.NotAfter) || now.Before(next.NotBefore) || next.NotAfter.Before(now) {
		t.Errorf("past its certificate's end the second server presents one valid %s to %s", next.NotBefore, next.NotAfter)
	}
	if !slices.Equal(next.RawSubjectPublicKeyInfo, first.RawSubjectPublicKeyInfo) {
		t.Error("the second server's new certificate is on another key")
	}
	delivery := self.letter(t, self.address(userMail8Direct), "See you on Thursday", self.Privacy.Canary("a letter past a lapsed certificate"))
	if at, err := self.send(ctx, t, userMail8Direct, delivery); err != nil || at != second {
		t.Fatalf("a letter past the certificate's end went to %v: %v", at, err)
	}
	self.arrived(ctx, t, delivery, false)
	self.awaitServers(ctx, t, map[netip.Addr]model.MailDirectMxState{second: model.MailDirectMxStateVerified})
}

// The certificate a server presents to a sender on the internet.
func (self *userMail8Team) certificate(ctx context.Context, t testing.TB, address netip.Addr) *x509.Certificate {
	t.Helper()
	conn, err := self.internet.Dial(ctx, netip.AddrPortFrom(address, worldMailPort))
	if err != nil {
		t.Fatalf("connect to %s: %v", address, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(self.settings.Sender.ReplyTimeout))
	client, err := smtp.NewClient(conn, "mx."+userMail8Direct)
	if err != nil {
		t.Fatalf("%s's greeting: %v", address, err)
	}
	// only read here: every letter's session holds the key to the domain's TLSA records
	if err := client.StartTLS(&tls.Config{ServerName: "mx." + userMail8Direct, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}); err != nil {
		t.Fatalf("%s's TLS: %v", address, err)
	}
	state, ok := client.TLSConnectionState()
	if !ok || len(state.PeerCertificates) == 0 {
		t.Fatalf("%s presented no certificate", address)
	}
	return state.PeerCertificates[0]
}

// Holds that Ana's inbox has every letter once and nothing else, and closes the case.
func (self *userMail8Team) finish(ctx context.Context, t testing.TB) {
	t.Helper()
	messages, err := self.Ana.inbox(t)
	if err != nil {
		t.Fatalf("Ana's inbox: %v", err)
	}
	held := []string{}
	for _, message := range messages {
		held = append(held, message.Subject)
	}
	slices.Sort(held)
	if want := slices.Sorted(slices.Values(self.subjects)); !slices.Equal(held, want) {
		t.Errorf("Ana's inbox holds %q, not %q", held, want)
	}
	self.Privacy.Check(ctx, t)
	self.closing.expect(&caseNetwork{
		network: self.team.T3Network, client: self.Ana.Computer.Follower().Client(), deviceNames: self.deviceNames,
		// the edge counts what it carried, which is nothing her own servers took
		draws:      map[string]int64{sidecar.QuotaMeterMx: self.mailByteCount, sidecar.QuotaMeterEvs: self.mailByteCount},
		statements: self.statements,
	})
	self.closing.finish(ctx, t)
	if !t.Failed() {
		self.run.Complete()
	}
}

// The internet between the senders, the edge and the Team's servers: which machine holds each address, and where that
// machine's TCP 25 is on this one's loopback. Safe for concurrent use.
type userMail8Internet struct {
	stateLock sync.Mutex
	// the device that holds an address, by its name
	holders map[netip.Addr]string
	// each address its holder listens at
	listeners map[netip.Addr]*userMail8Listener
}

// An internet whose addresses nobody holds yet.
func newUserMail8Internet() *userMail8Internet {
	return &userMail8Internet{holders: map[netip.Addr]string{}, listeners: map[netip.Addr]*userMail8Listener{}}
}

// Routes address to a device's machine.
func (self *userMail8Internet) give(address netip.Addr, deviceName string) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.holders[address] = deviceName
}

// Routes address to nobody. What its machine still has open there hears nothing more.
func (self *userMail8Internet) take(address netip.Addr) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	delete(self.holders, address)
	delete(self.listeners, address)
}

// How a device binds an address: only one its machine holds.
func (self *userMail8Internet) listenAs(deviceName string) func(ctx context.Context, network string, address string) (net.Listener, error) {
	return func(ctx context.Context, network string, address string) (net.Listener, error) {
		endpoint, err := netip.ParseAddrPort(address)
		if err != nil {
			return nil, err
		}
		held := func() bool {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return self.holders[endpoint.Addr()] == deviceName && endpoint.Port() == worldMailPort
		}
		if !held() {
			return nil, &net.OpError{Op: "listen", Net: network, Err: syscall.EADDRNOTAVAIL}
		}
		bound, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
		if err != nil {
			return nil, err
		}
		listener := &userMail8Listener{Listener: bound, internet: self, address: endpoint.Addr()}
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.listeners[endpoint.Addr()] = listener
		return listener, nil
	}
}

// TCP to an address of the internet, as a sender or the edge opens it.
func (self *userMail8Internet) Dial(ctx context.Context, address netip.AddrPort) (net.Conn, error) {
	target, cause := func() (string, error) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if self.holders[address.Addr()] == "" {
			return "", syscall.EHOSTUNREACH
		}
		listener := self.listeners[address.Addr()]
		if listener == nil || address.Port() != worldMailPort {
			return "", syscall.ECONNREFUSED
		}
		return listener.Addr().String(), nil
	}()
	if cause != nil {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Addr: net.TCPAddrFromAddrPort(address), Err: cause}
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp4", target)
}

// A device's TCP 25 at one address, gone from the internet when the device closes it.
type userMail8Listener struct {
	net.Listener
	internet *userMail8Internet
	address  netip.Addr
}

// Frees the address for another to listen on.
func (self *userMail8Listener) Close() error {
	func() {
		self.internet.stateLock.Lock()
		defer self.internet.stateLock.Unlock()
		if self.internet.listeners[self.address] == self {
			delete(self.internet.listeners, self.address)
		}
	}()
	return self.Listener.Close()
}
