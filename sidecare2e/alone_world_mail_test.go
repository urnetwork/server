//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// alone_world_mail_test.go -- the internet around the mail and the calendar of a person who has one app (alone_world_test.go):
// a shop with a mail server of its own, sender.example, and a list that can be left; the DNS that the released apps ask, at the
// addresses they ask it; a domain that the person bought elsewhere; and a calendar at another company. It brings things to the
// person and shows what reached the others. It approves nothing and lets nothing in.
//
// The apps ask public DNS services by their addresses. In the closed container those addresses stand on its loopback, and only
// there does this file answer for them: on a computer with any other network it doesn't start. The apps are built with this
// world's DNS root in the place of the real one (testdata/alone/root_ds).

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/mail"
	"net/textproto"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	moxdkim "github.com/mjl-/mox/dkim"
	moxdns "github.com/mjl-/mox/dns"
	moxsmtp "github.com/mjl-/mox/smtp"
	"golang.org/x/net/dns/dnsmessage"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The DS of this world's DNS root, which the apps' build takes from here.
const aloneRootDsPath = "testdata/alone/root_ds"

// Where the apps ask DNS: connect's DefaultDohSettings, and the page's own.
var aloneDnsAddresses = []string{"1.1.1.1", "1.0.0.1", "9.9.9.10", "185.222.222.222", "45.11.45.11"}

// The names of those services.
var aloneDnsHosts = []string{"cloudflare-dns.com", "dns10.quad9.net", "doh.dns.sb"}

// The address of the shop's list and of the calendar's company, in no reserved range, as an app asks of a server outside.
const aloneSiteAddress = "11.22.33.44"

const aloneListHost = "lists.sender.example"

// How long the shop's server goes on with one message.
const aloneSendTimeout = 25 * time.Minute

// The world's DNS root. It signs nothing outside a closed container, so its key is no secret.
func aloneRootKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	seed := sha256.Sum256([]byte("the DNS root of the sidecar's one-app journeys"))
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), seed[:])
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// The DS of root_ds is this root's.
func TestAloneWorldRootIsTheAppsRoot(t *testing.T) {
	public, err := aloneRootKey(t).PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	ds := (&dns.DNSKEY{Hdr: dns.RR_Header{Name: ".", Rrtype: dns.TypeDNSKEY, Class: dns.ClassINET}, Flags: dns.ZONE | dns.SEP, Protocol: 3,
		Algorithm: dns.ECDSAP256SHA256, PublicKey: base64.StdEncoding.EncodeToString(public[1:])}).ToDS(dns.SHA256)
	want := fmt.Sprintf("%d %d %d %s\n", ds.KeyTag, ds.Algorithm, ds.DigestType, strings.ToUpper(ds.Digest))
	held, err := os.ReadFile(aloneRootDsPath)
	if err != nil || string(held) != want {
		t.Fatalf("%s holds %q, not %q (%v)", aloneRootDsPath, held, want, err)
	}
}

// The certificate authority of the services outside. The computer's programs read it from a file; a page's own TLS has only the
// authorities that it was built with, so the journeys' page takes this one from here.
const aloneAuthorityPath = "testdata/alone/authority.pem"

// The authority's key, no secret either: only the journeys' programs trust it.
func aloneAuthorityKey(t testing.TB) *ecdsa.PrivateKey {
	t.Helper()
	seed := sha512.Sum384([]byte("the certificate authority of the sidecar's one-app journeys"))
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P384(), seed[:])
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// A certificate of authority's, a PEM, for hosts.
func newAloneCertificate(t testing.TB, authority []byte, hosts map[string]bool) tls.Certificate {
	t.Helper()
	block, _ := pem.Decode(authority)
	if block == nil {
		t.Fatalf("%s holds no certificate", aloneAuthorityPath)
	}
	root, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(platformCertificateTime),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, DNSNames: slices.Sorted(maps.Keys(hosts))}
	signed, err := x509.CreateCertificate(rand.Reader, leaf, root, &key.PublicKey, aloneAuthorityKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{signed, block.Bytes}, PrivateKey: key}
}

// authority.pem is this authority's, and a client that trusts it takes a certificate of its.
func TestAloneWorldAuthorityIsThePages(t *testing.T) {
	held, err := os.ReadFile(aloneAuthorityPath)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(held) {
		t.Fatalf("%s holds no certificate", aloneAuthorityPath)
	}
	leaf, err := x509.ParseCertificate(newAloneCertificate(t, held, map[string]bool{aloneListHost: true}).Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{DNSName: aloneListHost, Roots: roots}); err != nil {
		t.Fatalf("%s doesn't hold the authority that signs: %v", aloneAuthorityPath, err)
	}
}

// One message of the shop's, and what its server was told.
type aloneSend struct {
	// sending, taken or refused
	State string `json:"state"`
	Code  int    `json:"code"`
	Text  string `json:"text"`
	Tries int    `json:"tries"`
}

// A message as the person's journey asks for it.
type aloneLetter struct {
	// before the @ of the shop's domain
	From     string `json:"from"`
	To       string `json:"to"`
	Subject  string `json:"subject"`
	Text     string `json:"text"`
	FileName string `json:"file_name"`
	FileText string `json:"file_text"`
	// a mailing list of the shop's, "" for none
	List string `json:"list"`
	// tries once, and doesn't come back later
	Once bool `json:"once"`
	// from an address that the shop's domain names nowhere, and changed after it was signed (worldSenderDmarcFail)
	Forged bool `json:"forged"`
}

func (self *aloneLetter) kind() worldSenderKind {
	if self.Forged {
		return worldSenderDmarcFail
	}
	return worldSenderAligned
}

type aloneInternet struct {
	t     testing.TB
	ctx   context.Context
	world *World
	// why nothing outside answers here, "" where it does
	missing  string
	calendar *computetest.FakeCalendarServer
	web      *aloneWeb
	// nil where no compute stands
	search  *aloneSearch
	service *aloneService
	// what each name's A record is, but for the names of the mail's world
	addresses map[string]net.IP

	stateLock sync.Mutex
	sends     map[string]*aloneSend
	// how often each list was left
	left map[string]int
	// the TXT records of the persons' own domains, which the account's domain check reads
	texts map[string][]string
}

// The world's part with the addresses /mail/, /domain/ and /calendar/. caPath gets the root of the services outside, beside our
// own.
func newAloneInternet(t testing.TB, ctx context.Context, world *World, caPath string, web *aloneWeb, search *aloneSearch, service *aloneService) *aloneInternet {
	t.Helper()
	self := &aloneInternet{t: t, ctx: ctx, world: world, web: web, search: search, service: service, sends: map[string]*aloneSend{}, left: map[string]int{}, texts: map[string][]string{}}
	calendar, err := computetest.NewFakeCalendarServer(&computetest.FakeCalendarServerArgs{Clock: sidecar.RealClock{}, Seed: "alone"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(calendar.Close)
	self.calendar = calendar
	model.SetNetworkDomainResolver(self)
	t.Cleanup(func() { model.SetNetworkDomainResolver(nil) })
	if err := self.listen(caPath); err != nil {
		self.missing = err.Error()
		t.Logf("no journey reaches the internet: %v", err)
	}
	go followAloneRecords(ctx, world)
	web.isClosed = self.missing == ""
	return self
}

// See aloneControlled.
func (self *aloneInternet) control(of func(path string, do func(ctx context.Context, value func(name string) string) (string, error))) {
	for path, do := range map[string]func(ctx context.Context, value func(name string) string) (any, error){
		"/mail/send": self.send, "/mail/sent": self.sent, "/mail/arrived": self.arrived, "/mail/age": self.age, "/mail/paid": self.paid,
		"/mail/left": self.leftCount, "/domain/serve": self.serveDomain, "/calendar/add": self.addCalendar,
		"/calendar/event": self.addCalendarEvent, "/calendar/objects": self.calendarObjects, "/calendar/home": self.serveCalendarAtHome,
	} {
		of(path, func(ctx context.Context, value func(name string) string) (string, error) {
			if self.missing != "" {
				return "", errors.New(self.missing)
			}
			answer, err := do(ctx, value)
			if err != nil {
				return "", err
			}
			encoded, err := json.Marshal(answer)
			return string(encoded), err
		})
	}
}

// Answers for the services outside, where nothing but loopback is.
func (self *aloneInternet) listen(caPath string) error {
	interfaces, err := net.Interfaces()
	if err != nil {
		return err
	}
	if len(interfaces) != 1 || interfaces[0].Flags&net.FlagLoopback == 0 {
		return errors.New("this computer has a network, and the services outside are answered for in a closed container alone")
	}
	hosts := map[string]bool{aloneListHost: true, aloneWebHost: true}
	for _, host := range slices.Concat([]string{computetest.FakeCalendarCaldavHost}, aloneSearchHosts, aloneServiceHosts, aloneDnsHosts) {
		hosts[host] = true
	}
	own, err := os.ReadFile(aloneAuthorityPath)
	if err != nil {
		return err
	}
	certificate := newAloneCertificate(self.t, own, hosts)
	roots, err := os.OpenFile(caPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	_, err = roots.Write(own)
	if err := errors.Join(err, roots.Close()); err != nil {
		return err
	}
	if self.addresses, err = aloneAddresses(); err != nil {
		return err
	}
	handler := self.site()
	for _, address := range append([]string{aloneSiteAddress}, aloneDnsAddresses...) {
		listener, err := net.Listen("tcp4", net.JoinHostPort(address, "443"))
		if err != nil {
			return fmt.Errorf("the container's loopback lacks an address: %w", err)
		}
		site := httptest.NewUnstartedServer(handler)
		site.Listener.Close()
		site.Listener, site.EnableHTTP2 = listener, true
		site.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
		site.StartTLS()
		self.t.Cleanup(site.Close)
	}
	return nil
}

// The addresses of our own server's names, which the container's /etc/hosts has, and of the services outside.
func aloneAddresses() (map[string]net.IP, error) {
	hosts, err := os.ReadFile("/etc/hosts")
	if err != nil {
		return nil, err
	}
	addresses := map[string]net.IP{aloneListHost: net.ParseIP(aloneSiteAddress), aloneWebHost: net.ParseIP(aloneSiteAddress), computetest.FakeCalendarCaldavHost: net.ParseIP(aloneSiteAddress)}
	for _, host := range slices.Concat(aloneSearchHosts, aloneServiceHosts) {
		addresses[host] = net.ParseIP(aloneSiteAddress)
	}
	for line := range strings.Lines(string(hosts)) {
		line, _, _ = strings.Cut(line, "#")
		if fields := strings.Fields(line); 1 < len(fields) && net.ParseIP(fields[0]).To4() != nil {
			for _, name := range fields[1:] {
				addresses[strings.ToLower(name)] = net.ParseIP(fields[0])
			}
		}
	}
	return addresses, nil
}

// Every service outside, by the name it is asked under.
func (self *aloneInternet) site() http.Handler {
	calendar := &httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.Out.URL.Scheme, request.Out.URL.Host, request.Out.Host = "https", request.In.Host, request.In.Host
		},
		Transport: self.calendar.HttpClient().Transport,
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := strings.Cut(r.Host, ":")
		switch {
		case host == aloneListHost:
			body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
			if r.Method != http.MethodPost || !bytes.Contains(body, []byte("One-Click")) {
				http.Error(w, "press Leave to leave this list", http.StatusBadRequest)
				return
			}
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			self.left[strings.TrimPrefix(r.URL.Path, "/leave/")] += 1
		case host == aloneWebHost:
			self.web.ServeHTTP(w, r)
		case host == computetest.FakeCalendarCaldavHost:
			calendar.ServeHTTP(w, r)
		case self.search != nil && slices.Contains(aloneSearchHosts, host):
			self.search.ServeHTTP(w, r)
		case self.service != nil && slices.Contains(aloneServiceHosts, host):
			self.service.ServeHTTP(w, r)
		default:
			// an address stands for the name it is asked by
			self.serveDns(w, r)
		}
	})
}

// RFC 8484's GET and POST, for a page of any origin, as those services answer.
func (self *aloneInternet) serveDns(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Access-Control-Allow-Origin", "*")
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	packed, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
	if r.Method == http.MethodPost {
		packed, err = io.ReadAll(io.LimitReader(r.Body, 64<<10))
	}
	question := &dns.Msg{}
	if err != nil || question.Unpack(packed) != nil || len(question.Question) != 1 {
		http.Error(w, "no question", http.StatusBadRequest)
		return
	}
	answer := self.resolve(r.Context(), question)
	packed, err = answer.Pack()
	if err != nil {
		http.Error(w, "no answer", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/dns-message")
	w.Write(packed)
}

func (self *aloneInternet) resolve(ctx context.Context, question *dns.Msg) *dns.Msg {
	asked := question.Question[0]
	name := strings.TrimSuffix(dns.CanonicalName(asked.Name), ".")
	if address, ok := self.addresses[name]; ok {
		answer := (&dns.Msg{}).SetReply(question)
		answer.RecursionAvailable = true
		if asked.Qtype == dns.TypeA {
			answer.Answer = []dns.RR{&dns.A{Hdr: dns.RR_Header{Name: asked.Name, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 60}, A: address}}
		}
		return answer
	}
	ask := self.world.dnssec.Forward
	if option := question.IsEdns0(); option != nil && option.Do() {
		ask = self.world.dnssec.ForwardDnssec
	}
	answer := &dns.Msg{}
	packed, usable := ask(ctx, dnsmessage.Type(asked.Qtype), name)
	if !usable || answer.Unpack(packed) != nil {
		return (&dns.Msg{}).SetRcode(question, dns.RcodeServerFailure)
	}
	answer.Id, answer.Question = question.Id, question.Question
	return answer
}

func (self *aloneInternet) send(_ context.Context, value func(name string) string) (any, error) {
	letter := &aloneLetter{}
	if err := json.Unmarshal([]byte(value("letter")), letter); err != nil {
		return nil, err
	}
	message, err := self.message(letter)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	id := strconv.Itoa(len(self.sends) + 1)
	send := &aloneSend{State: "sending"}
	self.sends[id] = send
	self.stateLock.Unlock()
	go self.deliver(letter, message, send)
	return id, nil
}

func (self *aloneInternet) sent(_ context.Context, value func(name string) string) (any, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	send := self.sends[value("id")]
	if send == nil {
		return nil, errors.New("the shop sent no such message")
	}
	copied := *send
	return &copied, nil
}

// The message as the shop's server sends it, signed with its key.
func (self *aloneInternet) message(letter *aloneLetter) ([]byte, error) {
	shop := self.world.dnssec.sender
	id := strconv.FormatInt(time.Now().UnixNano(), 10)
	lines := []string{"From: <" + shop.Address(letter.From) + ">", "To: <" + letter.To + ">", "Subject: " + letter.Subject,
		"Date: " + time.Now().UTC().Format(time.RFC1123Z), "Message-ID: <" + id + "@" + shop.Domain() + ">", "MIME-Version: 1.0"}
	headers := slices.Clone(shop.settings.DkimHeaders)
	if letter.List != "" {
		lines = append(lines, "List-ID: <"+letter.List+"."+shop.Domain()+">", "List-Unsubscribe: <https://"+aloneListHost+"/leave/"+letter.List+">",
			"List-Unsubscribe-Post: List-Unsubscribe=One-Click")
		headers = append(headers, "List-ID", "List-Unsubscribe", "List-Unsubscribe-Post")
	}
	if letter.FileName == "" {
		lines = append(lines, "Content-Type: text/plain; charset=utf-8", "", letter.Text, "")
	} else {
		boundary := "letter-" + id
		lines = append(lines, `Content-Type: multipart/mixed; boundary="`+boundary+`"`, "", "--"+boundary, "Content-Type: text/plain; charset=utf-8", "", letter.Text,
			"--"+boundary, "Content-Type: application/octet-stream", `Content-Disposition: attachment; filename="`+letter.FileName+`"`, "Content-Transfer-Encoding: base64", "",
			base64.StdEncoding.EncodeToString([]byte(letter.FileText)), "--"+boundary+"--", "")
	}
	message := []byte(strings.Join(lines, "\r\n"))
	domain, err := moxdns.ParseDomain(shop.Domain())
	if err != nil {
		return nil, err
	}
	selector, err := moxdns.ParseDomain(shop.settings.DkimSelector)
	if err != nil {
		return nil, err
	}
	signature, err := moxdkim.Sign(self.ctx, slog.New(slog.DiscardHandler), moxsmtp.Localpart(letter.From), domain, []moxdkim.Selector{{
		Hash: "sha256", HeaderRelaxed: true, BodyRelaxed: true, Headers: headers, PrivateKey: shop.dkimKey, Domain: selector,
	}}, false, bytes.NewReader(message))
	if err != nil {
		return nil, err
	}
	signed := append([]byte(signature), message...)
	if shop.changesBody(letter.kind()) {
		signed = append(signed, []byte(shop.settings.ChangedBodyLine+"\r\n")...)
	}
	return signed, nil
}

// The shop's server tries as mail servers do: again after a no for now, until a yes or a no for good.
func (self *aloneInternet) deliver(letter *aloneLetter, message []byte, send *aloneSend) {
	ctx, cancel := context.WithTimeout(self.ctx, aloneSendTimeout)
	defer cancel()
	shop := self.world.dnssec.sender
	settings := *DefaultWorldMailSettings()
	settings.SenderAddress, settings.SenderHelo = shop.Source(letter.kind()), shop.settings.MtaHost
	_, domain, _ := strings.Cut(letter.To, "@")
	for {
		found, err := self.route(ctx, domain)
		if err == nil {
			err = self.world.DeliverMail(ctx, &WorldMailDelivery{Dns: found, From: shop.Address(letter.From), To: []string{letter.To}, Message: message}, &settings)
		}
		now := aloneSend{State: "sending", Code: 250}
		var reply *textproto.Error
		switch {
		case err == nil:
			now.State = "taken"
		case errors.As(err, &reply) && 500 <= reply.Code && reply.Code < 600:
			now.State, now.Code, now.Text = "refused", reply.Code, reply.Msg
		default:
			now.Code, now.Text = 0, err.Error()
			if reply != nil {
				now.Code = reply.Code
			}
			if letter.Once || ctx.Err() != nil {
				now.State = "refused"
			}
		}
		self.stateLock.Lock()
		now.Tries = send.Tries + 1
		*send = now
		self.stateLock.Unlock()
		if now.State != "sending" {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
}

// Where domain's mail goes, as the shop's server finds it: through the MX of a domain of a person's own, whose names lie in
// their network's zone.
func (self *aloneInternet) route(ctx context.Context, domain string) (*WorldMailDns, error) {
	settings := DefaultWorldDnsSettings()
	settings.Timeout = 10 * time.Second
	if !self.world.dnssec.atSender(domain + ".") {
		return self.world.AwaitMailDns(ctx, domain, nil, settings)
	}
	packed, usable := self.world.dnssec.Forward(ctx, dnsmessage.TypeMX, domain)
	answer := &dns.Msg{}
	if !usable || answer.Unpack(packed) != nil {
		return nil, fmt.Errorf("%s has no MX", domain)
	}
	for _, rr := range answer.Answer {
		if mx, ok := rr.(*dns.MX); ok {
			host := strings.TrimSuffix(dns.CanonicalName(mx.Mx), ".")
			_, zone, _ := strings.Cut(host, ".")
			found, err := self.world.AwaitMailDns(ctx, zone, nil, settings)
			if err != nil {
				return nil, err
			}
			if found.MxHost != host {
				return nil, fmt.Errorf("%s's MX is %s, not %s", domain, host, found.MxHost)
			}
			found.Domain = domain
			return found, nil
		}
	}
	return nil, fmt.Errorf("%s has no MX", domain)
}

// A message that reached the shop.
type aloneArrival struct {
	To      []string `json:"to"`
	Secure  bool     `json:"secure"`
	Subject string   `json:"subject"`
	// the whole message, as its server holds it
	Message string `json:"message"`
}

// What the shop has from the address from.
func (self *aloneInternet) arrived(_ context.Context, value func(name string) string) (any, error) {
	list := []*aloneArrival{}
	for _, transaction := range self.world.dnssec.sender.Mx().Transactions() {
		message, err := mail.ReadMessage(bytes.NewReader(transaction.Message))
		if err != nil {
			return nil, err
		}
		from, err := mail.ParseAddress(message.Header.Get("From"))
		if err != nil || from.Address != value("from") {
			continue
		}
		to := []string{}
		for _, recipient := range transaction.Recipients {
			to = append(to, strings.Trim(recipient, "<>"))
		}
		list = append(list, &aloneArrival{To: to, Secure: transaction.Secure, Subject: message.Header.Get("Subject"), Message: string(transaction.Message)})
	}
	return list, nil
}

// Days pass since the person turned mail on.
func (self *aloneInternet) age(ctx context.Context, value func(name string) string) (any, error) {
	networkId, err := server.ParseId(value("network_id"))
	if err != nil {
		return nil, err
	}
	days, err := strconv.Atoi(value("days"))
	if err != nil {
		return nil, err
	}
	return true, worldAgeMailEnable(ctx, networkId, time.Duration(days)*24*time.Hour)
}

// The person bought data once, and stays on Community.
func (self *aloneInternet) paid(ctx context.Context, value func(name string) string) (any, error) {
	networkId, err := server.ParseId(value("network_id"))
	if err != nil {
		return nil, err
	}
	settings := DefaultWorldTlsSettings()
	return true, worldVerifyNetwork(ctx, networkId, false, settings.VerifiedByteCount, settings.VerifiedNetRevenueNanoCents, settings.VerifiedDuration)
}

// How often the list was left.
func (self *aloneInternet) leftCount(_ context.Context, value func(name string) string) (any, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.left[value("list")], nil
}

// One record as the person copies it from the app into their DNS provider's form.
type aloneRecord struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Value string `json:"value"`
}

// The person's provider serves their domain with these records and no others.
func (self *aloneInternet) serveDomain(_ context.Context, value func(name string) string) (any, error) {
	domain := strings.TrimSuffix(strings.ToLower(value("domain")), ".")
	records := []*aloneRecord{}
	if err := json.Unmarshal([]byte(value("records")), &records); err != nil {
		return nil, err
	}
	rrs, texts := []dns.RR{}, map[string][]string{}
	for _, record := range records {
		name := strings.TrimSuffix(strings.ToLower(record.Name), ".")
		value := record.Value
		if record.Type == "TXT" {
			texts[name] = append(texts[name], value)
			value = strconv.Quote(value)
		}
		rr, err := dns.NewRR(fmt.Sprintf("%s. 60 IN %s %s", name, record.Type, value))
		if err != nil || rr == nil {
			return nil, fmt.Errorf("no provider takes the record %+v (%v)", record, err)
		}
		rrs = append(rrs, rr)
	}
	if err := self.world.dnssec.ServeDomain(domain, rrs); err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	for name := range self.texts {
		if name == domain || strings.HasSuffix(name, "."+domain) {
			delete(self.texts, name)
		}
	}
	for name, values := range texts {
		self.texts[name] = values
	}
	return true, nil
}

// See model.NetworkDomainResolver.
func (self *aloneInternet) LookupTxt(_ context.Context, name string) ([]string, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	values := self.texts[strings.TrimSuffix(strings.ToLower(name), ".")]
	if len(values) == 0 {
		return nil, &net.DNSError{Err: "no such host", Name: name, IsNotFound: true}
	}
	return slices.Clone(values), nil
}

const aloneCalendarId = "home"

// The person's calendar at another company: an account with a password for apps.
func (self *aloneInternet) addCalendar(_ context.Context, value func(name string) string) (any, error) {
	name, password := value("name"), value("password")
	if err := self.calendar.AddAccount(&computetest.FakeCalendarAccountArgs{Protocol: computetest.FakeCalendarCaldav, Name: name, Password: password}); err != nil {
		return nil, err
	}
	if _, err := self.calendar.AddCalendar(name, &computetest.FakeCalendarArgs{Id: aloneCalendarId, Name: "Home"}); err != nil {
		return nil, err
	}
	at, err := self.calendar.CaldavUrl(name)
	return map[string]string{"url": at, "calendar": at + "dav/" + name + "/calendars/" + aloneCalendarId + "/"}, err
}

// The person entered an hour's event there, in another program of theirs.
func (self *aloneInternet) addCalendarEvent(_ context.Context, value func(name string) string) (any, error) {
	start, err := time.Parse(time.RFC3339, value("start"))
	if err != nil {
		return nil, err
	}
	const at = "20060102T150405Z"
	uid := sidecar.NewId().String()
	event := strings.Join([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//another program//EN", "BEGIN:VEVENT", "UID:" + uid,
		"DTSTAMP:" + start.UTC().Format(at), "DTSTART:" + start.UTC().Format(at), "DTEND:" + start.Add(time.Hour).UTC().Format(at),
		"SUMMARY:" + value("title"), "END:VEVENT", "END:VCALENDAR", ""}, "\r\n")
	_, err = self.calendar.PutCaldavObject(value("name"), aloneCalendarId, uid+".ics", event)
	return uid, err
}

// Every event in that calendar, as it is there.
func (self *aloneInternet) calendarObjects(_ context.Context, value func(name string) string) (any, error) {
	objects, err := self.calendar.CaldavObjects(value("name"), aloneCalendarId)
	if err != nil {
		return nil, err
	}
	list := []string{}
	for _, object := range objects {
		list = append(list, object.Ics)
	}
	return list, nil
}
