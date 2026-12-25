//go:build sidecar_e2e && sidecar_pending && sidecar_localstack

// The outside mail world of Block Wizard's cases (INTEGRATION.md's BW-1 to BW-16): the senders and the servers their
// mail comes from, which every one of the cases scripts itself.
//
//	domains  bwDomains, each a zone the world signs under "example." with an SPF record that passes the senders'
//	         addresses, a DKIM key of its own and a DMARC policy, so a receiver's checks read real verdicts. Mail to a
//	         domain reaches the world's scripted MX. Its subdomains share its key
//	message  bwMessage, one message as its sender signed it: any From, two addresses in one From among them, any list
//	         fields, whichever of them the signature covers, by any domain or none
//	list     bwList, a mailing list of a domain: its List-Id, its fields for leaving and joining, and its bounce address
//	sender   bwMta, one connection to a network's MX whose transactions are held open for as long as a case likes: MAIL
//	         and each RCPT are answered before a byte of the message is sent, and each reply is kept word for word
//	bulk     deliverBwMail, weeks of mail in seconds: many messages over a few connections, each from an address of its
//	         own
//
// A case names its zones before the world is made and serves them right after:
//
//	settings.Configure = append(settings.Configure, bwZones("harbor.example", "orchard.example"))
//	domains := serveBwDomains(t, world, nil, "harbor.example", "orchard.example")

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"

	moxdkim "github.com/mjl-/mox/dkim"
	moxdns "github.com/mjl-/mox/dns"
	moxsmtp "github.com/mjl-/mox/smtp"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// How the outside world of a Block Wizard case sends.
type bwMailSettings struct {
	// The addresses the senders' servers have, all of which each domain's SPF passes. A network takes two sessions at a
	// time from one address, so mail sent in bulk comes from several.
	SourceAddresses []netip.Addr
	// An address no domain's SPF passes: a forger's.
	ForgedAddress netip.Addr
	SourcePort    uint16
	// The name each server gives in its EHLO.
	Helo string
	// The selector each domain's key is published under, and the header fields a signature always covers.
	DkimSelector string
	DkimHeaders  []string
	// DMARC's p= of a domain that names none.
	DmarcPolicy string
	// The records' TTL.
	Ttl uint32
	// The bound on one command and its reply, a message and its reply among them.
	ReplyTimeout time.Duration
	// How often a connection the MX could not take yet is tried again, and for how long.
	RetryInterval time.Duration
	RetryTimeout  time.Duration
}

// A sender that signs and aligns its mail, and keeps trying as a real one does.
func defaultBwMailSettings() *bwMailSettings {
	settings := &bwMailSettings{
		ForgedAddress: netip.MustParseAddr("198.51.100.200"),
		SourcePort:    40025,
		Helo:          "mta.sender.example",
		DkimSelector:  "s1",
		DkimHeaders:   []string{"From", "To", "Subject", "Date", "Message-ID", "MIME-Version", "Content-Type", "List-Id"},
		DmarcPolicy:   "reject",
		Ttl:           3600,
		ReplyTimeout:  45 * time.Second,
		RetryInterval: 250 * time.Millisecond,
		RetryTimeout:  2 * time.Minute,
	}
	for host := range byte(8) {
		settings.SourceAddresses = append(settings.SourceAddresses, netip.AddrFrom4([4]byte{198, 51, 100, 41 + host}))
	}
	return settings
}

// Names the domains whose zones the world is to sign, before it is made.
func bwZones(names ...string) func(settings *WorldSettings) {
	return func(settings *WorldSettings) {
		if settings.Dnssec == nil {
			settings.Dnssec = defaultWorldDnssecSettings()
		}
		for _, name := range names {
			settings.Dnssec.ParentZones = append(settings.Dnssec.ParentZones, dns.CanonicalName(dns.Fqdn(name)))
		}
	}
}

// One domain that sends mail: a list's, a shop's, a spammer's or a mailbox provider's.
type bwDomain struct {
	Name     string
	Policy   string
	key      ed25519.PrivateKey
	settings *bwMailSettings
}

// The domains of a world, by name.
type bwDomains map[string]*bwDomain

// Serves the zones bwZones named, each with subdomains of its own where the name of one is given after it, as
// "spring.offers.example" after "offers.example". Called right after the world is made, before anything asks its DNS.
func serveBwDomains(t testing.TB, world *World, settings *bwMailSettings, names ...string) bwDomains {
	t.Helper()
	if settings == nil {
		settings = defaultBwMailSettings()
	}
	domains := bwDomains{}
	subdomains := map[string][]string{}
	for _, name := range names {
		if _, parent, ok := strings.Cut(name, "."); ok && domains[parent] != nil {
			subdomains[parent] = append(subdomains[parent], name)
			continue
		}
		_, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		domains[name] = &bwDomain{Name: name, Policy: settings.DmarcPolicy, key: key, settings: settings}
	}
	for name, domain := range domains {
		zone := world.dnssec.zones[dns.CanonicalName(dns.Fqdn(name))]
		if zone == nil {
			t.Fatalf("the world signs no zone for %s: name it with bwZones", name)
		}
		if zone.records != nil {
			t.Fatalf("the zone of %s is already served", name)
		}
		records, err := domain.records(world.dnssec.settings.Sender.MxHost, subdomains[name])
		if err != nil {
			t.Fatal(err)
		}
		if err := world.dnssec.serve(zone, records); err != nil {
			t.Fatalf("serve the zone of %s: %v", name, err)
		}
	}
	for parent, children := range subdomains {
		for _, name := range children {
			// its mail is signed with the domain's key, under the domain's policy
			domains[name] = &bwDomain{Name: name, Policy: domains[parent].Policy, key: domains[parent].key, settings: settings}
		}
	}
	return domains
}

// The domain called name, which the case must have served.
func (self bwDomains) Get(t testing.TB, name string) *bwDomain {
	t.Helper()
	domain := self[name]
	if domain == nil {
		t.Fatalf("no such sending domain: %s", name)
	}
	return domain
}

// What the zone answers: for the domain and each subdomain its SPF, its MX and its DKIM key, and one DMARC policy.
func (self *bwDomain) records(mxHost string, subdomains []string) ([]dns.RR, error) {
	header := func(name string, rrtype uint16) dns.RR_Header {
		return dns.RR_Header{Name: dns.CanonicalName(dns.Fqdn(name)), Rrtype: rrtype, Class: dns.ClassINET, Ttl: self.settings.Ttl}
	}
	dkimRecord := &moxdkim.Record{Version: "DKIM1", Key: "ed25519", Pubkey: []byte(self.key.Public().(ed25519.PublicKey))}
	dkimText, err := dkimRecord.Record()
	if err != nil {
		return nil, err
	}
	spf := "v=spf1"
	for _, address := range self.settings.SourceAddresses {
		spf += " ip4:" + address.String()
	}
	spf += " -all"
	records := []dns.RR{&dns.TXT{Hdr: header("_dmarc."+self.Name, dns.TypeTXT), Txt: []string{"v=DMARC1; p=" + self.Policy}}}
	for _, name := range append([]string{self.Name}, subdomains...) {
		records = append(records,
			&dns.TXT{Hdr: header(name, dns.TypeTXT), Txt: []string{spf}},
			&dns.MX{Hdr: header(name, dns.TypeMX), Preference: 10, Mx: dns.CanonicalName(dns.Fqdn(mxHost))},
			&dns.TXT{Hdr: header(self.settings.DkimSelector+"._domainkey."+name, dns.TypeTXT), Txt: []string{dkimText}},
		)
	}
	return records, nil
}

// An address of the domain's.
func (self *bwDomain) Address(localPart string) string {
	return localPart + "@" + self.Name
}

// One message as its sender wrote and signed it.
type bwMessage struct {
	// The From field as written: an address, a name and an address, or several of them.
	From    string
	To      string
	Subject string
	Body    string
	// Drawn afresh where empty.
	MessageId string
	// Whole header fields after the common ones, as "List-Id: Harbor news <news.harbor.example>".
	Fields []string
	// The domain that signs, none where nil, and the names among Fields its signature covers beside the common ones.
	Signer  *bwDomain
	Covered []string
	// Adds a line to the body after the signature, so DKIM fails.
	Changed bool
}

// The message as it goes over SMTP. An empty MessageId is given one of its own.
func (self *bwMessage) Bytes(ctx context.Context) ([]byte, error) {
	messageId := self.MessageId
	if messageId == "" {
		messageId = sidecar.NewId().String() + "@mta.sender.example"
	}
	lines := []string{
		"From: " + self.From,
		"To: " + self.To,
		"Subject: " + self.Subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z),
		"Message-ID: <" + messageId + ">",
		"MIME-Version: 1.0",
		"Content-Type: text/plain; charset=utf-8",
	}
	lines = append(lines, self.Fields...)
	message := []byte(strings.Join(append(lines, "", self.Body, ""), "\r\n"))
	if self.Signer == nil {
		return message, nil
	}
	domain, err := moxdns.ParseDomain(self.Signer.Name)
	if err != nil {
		return nil, err
	}
	selector, err := moxdns.ParseDomain(self.Signer.settings.DkimSelector)
	if err != nil {
		return nil, err
	}
	signature, err := moxdkim.Sign(ctx, slog.New(slog.DiscardHandler), moxsmtp.Localpart("mta"), domain, []moxdkim.Selector{{
		Hash:          "sha256",
		HeaderRelaxed: true,
		BodyRelaxed:   true,
		Headers:       slices.Concat(self.Signer.settings.DkimHeaders, self.Covered),
		PrivateKey:    self.Signer.key,
		Domain:        selector,
	}}, false, bytes.NewReader(message))
	if err != nil {
		return nil, fmt.Errorf("sign %q for %s: %w", self.Subject, self.Signer.Name, err)
	}
	signed := append([]byte(signature), message...)
	if self.Changed {
		signed = append(signed, "Changed after its signature.\r\n"...)
	}
	return signed, nil
}

// One mailing list.
type bwList struct {
	Domain *bwDomain
	// The List-Id's phrase, which is also the From field's name, and its identifier.
	Name string
	Id   string
	// The From address and the envelope sender, which takes the list's bounces.
	From   string
	Bounce string
	// The List-Unsubscribe field's value as written, as "<https://lists.harbor.example/u/1>", none where empty, and
	// whether the list says one click is enough.
	Unsubscribe string
	OneClick    bool
	// The List-Subscribe field's value, none where empty.
	Subscribe string
	// Leaves the two unsubscribe fields out of the signature.
	Uncovered bool
}

// A list of domain's under localPart, whose identifier, From address and bounce address follow from it, with no way to
// leave until the case names one.
func newBwList(domain *bwDomain, name string, localPart string) *bwList {
	return &bwList{
		Domain: domain, Name: name, Id: localPart + "." + domain.Name,
		From: domain.Address(localPart), Bounce: domain.Address(localPart + "-bounces"),
	}
}

// One message of the list's to one reader, signed by its domain.
func (self *bwList) Message(to string, subject string, body string) *bwMessage {
	message := &bwMessage{
		From: fmt.Sprintf("%q <%s>", self.Name, self.From), To: to, Subject: subject, Body: body,
		Fields: []string{fmt.Sprintf("List-Id: %s <%s>", self.Name, self.Id)}, Signer: self.Domain,
	}
	if self.Unsubscribe != "" {
		message.Fields = append(message.Fields, "List-Unsubscribe: "+self.Unsubscribe)
		if !self.Uncovered {
			message.Covered = append(message.Covered, "List-Unsubscribe")
		}
	}
	if self.OneClick {
		message.Fields = append(message.Fields, "List-Unsubscribe-Post: List-Unsubscribe=One-Click")
		if !self.Uncovered {
			message.Covered = append(message.Covered, "List-Unsubscribe-Post")
		}
	}
	if self.Subscribe != "" {
		message.Fields = append(message.Fields, "List-Subscribe: "+self.Subscribe)
	}
	return message
}

// The one reply a block may give (§15.9.2, D-BW-2), and the one that has a sender try a recipient again by itself.
const (
	bwReplyBlocked = "550 5.7.1 Delivery not authorized, message refused"
	bwReplySplit   = "452 4.5.3"
)

// One sender's connection to a network's MX, past STARTTLS. A transaction opened on it stays open until the case ends
// it, so the receiver's state may change under it. One goroutine at a time.
type bwMta struct {
	*sidecartest.ScriptedMta
	// the SPKI digest of the receiver behind the MX that took the connection, which says which of several it is
	Receiver [sha256.Size]byte
	settings *bwMailSettings
}

// A connection from source to the MX dnsAnswer names, its TLS on a key the MX's TLSA records name. One try.
func dialBwMta(ctx context.Context, world *World, dnsAnswer *WorldMailDns, source netip.Addr, settings *bwMailSettings) (*bwMta, error) {
	if settings == nil {
		settings = defaultBwMailSettings()
	}
	conn, err := world.DialLb(ctx, netip.AddrPortFrom(source, settings.SourcePort), netip.AddrPortFrom(world.settings.LbAddress, worldMailPort))
	if err != nil {
		return nil, err
	}
	return startBwMta(conn, dnsAnswer, settings)
}

// A sender's dialog on conn, which it takes, up to its EHLO past STARTTLS.
func startBwMta(conn net.Conn, dnsAnswer *WorldMailDns, settings *bwMailSettings) (*bwMta, error) {
	mta := &bwMta{ScriptedMta: sidecartest.NewScriptedMta(conn), settings: settings}
	ready := false
	defer func() {
		if !ready {
			mta.Close()
		}
	}()
	mta.bound()
	for _, step := range []struct {
		name string
		take func() (*sidecartest.MailReply, error)
		code int
	}{
		{name: "banner", take: mta.Banner, code: 220},
		{name: "EHLO", take: func() (*sidecartest.MailReply, error) { return mta.Ehlo(settings.Helo) }, code: 250},
	} {
		if reply, err := step.take(); err != nil || !reply.Is(step.code) {
			return nil, fmt.Errorf("the MX's %s: %s (%v)", step.name, reply, err)
		}
	}
	if _, err := mta.StartTls(&tls.Config{
		ServerName: dnsAnswer.MxHost, MinVersion: tls.VersionTLS12,
		// DANE-EE authenticates the leaf's key alone (RFC 7672 §3.1.1), checked below, never a chain
		InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 {
				return errors.New("no certificate")
			}
			spki, err := x509.MarshalPKIXPublicKey(state.PeerCertificates[0].PublicKey)
			if err != nil {
				return err
			}
			digest := sha256.Sum256(spki)
			if !slices.ContainsFunc(dnsAnswer.TlsaSpkiSha256s, func(want []byte) bool { return bytes.Equal(want, digest[:]) }) {
				return errors.New("the leaf's key matches no TLSA record")
			}
			mta.Receiver = digest
			return nil
		},
	}); err != nil {
		return nil, fmt.Errorf("STARTTLS: %w", err)
	}
	mta.bound()
	if reply, err := mta.Ehlo(settings.Helo); err != nil || !reply.Is(250) {
		return nil, fmt.Errorf("the receiver's EHLO: %s (%v)", reply, err)
	}
	ready = true
	return mta, nil
}

// dialBwMta until the MX takes the connection: a receiver's registration reaches mxedge with no hook a test reads.
func openBwMta(ctx context.Context, world *World, dnsAnswer *WorldMailDns, source netip.Addr, settings *bwMailSettings) (*bwMta, error) {
	if settings == nil {
		settings = defaultBwMailSettings()
	}
	ctx, cancel := context.WithTimeout(ctx, settings.RetryTimeout)
	defer cancel()
	for {
		mta, err := dialBwMta(ctx, world, dnsAnswer, source, settings)
		if err == nil {
			return mta, nil
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("no receiver behind %s took a connection: %w (%w)", dnsAnswer.MxHost, err, ctx.Err())
		case <-time.After(settings.RetryInterval):
		}
	}
}

// Bounds the next command and its reply.
func (self *bwMta) bound() {
	self.Conn().SetDeadline(time.Now().Add(self.settings.ReplyTimeout))
}

// MAIL FROM, then each RCPT TO in order, each answered and none sent on: the transaction is left open. The replies to
// RCPT are answered whatever they are; MAIL itself must be taken.
func (self *bwMta) Begin(from string, to ...string) ([]*sidecartest.MailReply, error) {
	self.bound()
	reply, err := self.MailFrom(from)
	if err != nil || !reply.Is(250) {
		return nil, fmt.Errorf("MAIL FROM:<%s>: %s (%w)", from, reply, errors.Join(err, errBwMailRefused))
	}
	replies := []*sidecartest.MailReply{}
	for _, address := range to {
		self.bound()
		reply, err := self.RcptTo(address)
		if err != nil {
			return replies, fmt.Errorf("RCPT TO:<%s>: %w", address, err)
		}
		replies = append(replies, reply)
	}
	return replies, nil
}

// A MAIL the MX did not take.
var errBwMailRefused = errors.New("MAIL was not taken")

// The message's bytes by DATA, and the reply to its last.
func (self *bwMta) End(message []byte) (*sidecartest.MailReply, error) {
	self.bound()
	return self.Data(message)
}

// The message's bytes by BDAT in chunks, and the reply to the last.
func (self *bwMta) EndChunks(message []byte, chunkByteCount int) (*sidecartest.MailReply, error) {
	self.bound()
	return self.Bdat(message, chunkByteCount)
}

// Drops the open transaction, as a sender that thought better of it does.
func (self *bwMta) Abandon() error {
	self.bound()
	reply, err := self.Command("RSET")
	if err != nil || !reply.Is(250) {
		return fmt.Errorf("RSET: %s (%v)", reply, err)
	}
	return nil
}

// One message on its way to a network, and the envelope it goes in.
type bwDelivery struct {
	From    string
	To      []string
	Message *bwMessage
	// The address its server has: one of the settings' own where not valid.
	Source netip.Addr
}

// Sends every delivery, each to be taken by every recipient and at its end, in its order among those of one source: a
// delivery that names no source is dealt to the sources in turn. Every refusal is answered, none retried.
func deliverBwMail(ctx context.Context, world *World, dnsAnswer *WorldMailDns, settings *bwMailSettings, deliveries ...*bwDelivery) error {
	if settings == nil {
		settings = defaultBwMailSettings()
	}
	bySource := map[netip.Addr][]*bwDelivery{}
	for index, delivery := range deliveries {
		source := delivery.Source
		if !source.IsValid() {
			source = settings.SourceAddresses[index%len(settings.SourceAddresses)]
		}
		bySource[source] = append(bySource[source], delivery)
	}
	var stateLock sync.Mutex
	errs := []error{}
	var group sync.WaitGroup
	for source, queue := range bySource {
		group.Go(func() {
			if err := deliverBwQueue(ctx, world, dnsAnswer, source, settings, queue); err != nil {
				stateLock.Lock()
				defer stateLock.Unlock()
				errs = append(errs, fmt.Errorf("mail from %s: %w", source, err))
			}
		})
	}
	group.Wait()
	return errors.Join(errs...)
}

// One server's queue over one connection.
func deliverBwQueue(ctx context.Context, world *World, dnsAnswer *WorldMailDns, source netip.Addr, settings *bwMailSettings, queue []*bwDelivery) error {
	mta, err := openBwMta(ctx, world, dnsAnswer, source, settings)
	if err != nil {
		return err
	}
	defer mta.Close()
	for _, delivery := range queue {
		if err := ctx.Err(); err != nil {
			return err
		}
		message, err := delivery.Message.Bytes(ctx)
		if err != nil {
			return err
		}
		replies, err := mta.Begin(delivery.From, delivery.To...)
		if err != nil {
			return fmt.Errorf("%q: %w", delivery.Message.Subject, err)
		}
		for index, reply := range replies {
			if !reply.Is(250) {
				return fmt.Errorf("%q: RCPT TO:<%s> was answered %s", delivery.Message.Subject, delivery.To[index], reply)
			}
		}
		if reply, err := mta.End(message); err != nil || !reply.Is(250) {
			return fmt.Errorf("%q: the message's end was answered %s (%v)", delivery.Message.Subject, reply, err)
		}
	}
	// the last 250 stands whatever QUIT is answered
	mta.bound()
	mta.Quit()
	return nil
}
