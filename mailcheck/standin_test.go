// The stand-ins of this package's tests: a mail server with the three providers' mailboxes, `ur` and the edge's
// addresses. Nothing here leaves the test process and its own child.
package mailcheck

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapserver"
	"github.com/emersion/go-imap/v2/imapserver/imapmemserver"
	"github.com/emersion/go-sasl"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/dnsservice"

	"github.com/urnetwork/server/monitor"
)

const (
	testDomain   = "check.ur.example"
	testPassword = "abcdabcdabcdabcd"
	testToken    = "private-access-token"
)

// The test mailbox at provider.
func testMailbox(provider string) string {
	return "private-box@" + provider + ".example"
}

// One server with a mailbox for each provider, over TLS as the real ones are.
type testMailServer struct {
	users map[string]*imapmemserver.User
	// marks this folder as spam in the folder list; "" marks none, as a server without SPECIAL-USE
	marked string

	stateLock sync.Mutex
	// the folders that were opened, "read " before one opened read-only
	opened []string
	// answers each sign-in, nil for the right password or token
	refusal *imap.Error
}

// One connection. The embedded session is nil until it signs in.
type testMailSession struct {
	*imapmemserver.UserSession
	server *testMailServer
}

var _ imapserver.SessionSASL = (*testMailSession)(nil)

func (self *testMailSession) signIn(address string, right bool) error {
	self.server.stateLock.Lock()
	refusal := self.server.refusal
	self.server.stateLock.Unlock()
	if refusal != nil {
		return refusal
	}
	user := self.server.users[address]
	if user == nil || !right {
		return &imap.Error{Type: imap.StatusResponseTypeNo, Code: imap.ResponseCodeAuthenticationFailed, Text: "private words about " + address}
	}
	self.UserSession = imapmemserver.NewUserSession(user)
	return nil
}

func (self *testMailSession) Login(address string, password string) error {
	return self.signIn(address, password == testPassword)
}

func (self *testMailSession) AuthenticateMechanisms() []string {
	return []string{"XOAUTH2"}
}

func (self *testMailSession) Authenticate(mechanism string) (sasl.Server, error) {
	if mechanism != "XOAUTH2" {
		return nil, errors.New("another mechanism")
	}
	return &testXoauth2Server{session: self}, nil
}

// Microsoft's side of XOAUTH2: a refusal is told in a challenge first.
type testXoauth2Server struct {
	session *testMailSession
	failed  error
}

func (self *testXoauth2Server) Next(response []byte) ([]byte, bool, error) {
	if self.failed != nil {
		return nil, false, self.failed
	}
	address := strings.TrimPrefix(strings.SplitN(string(response), "\x01", 2)[0], "user=")
	if err := self.session.signIn(address, string(response) == "user="+address+"\x01auth=Bearer "+testToken+"\x01\x01"); err != nil {
		self.failed = err
		return []byte(`{"status":"400"}`), false, nil
	}
	return nil, true, nil
}

func (self *testMailSession) Select(name string, options *imap.SelectOptions) (*imap.SelectData, error) {
	opened := name
	if options != nil && options.ReadOnly {
		opened = "read " + name
	}
	self.server.stateLock.Lock()
	self.server.opened = append(self.server.opened, opened)
	self.server.stateLock.Unlock()
	return self.UserSession.Select(name, options)
}

func (self *testMailSession) List(writer *imapserver.ListWriter, ref string, patterns []string, options *imap.ListOptions) error {
	if self.server.marked == "" {
		return self.UserSession.List(writer, ref, patterns, options)
	}
	return writer.WriteList(&imap.ListData{Mailbox: self.server.marked, Delim: '/', Attrs: []imap.MailboxAttr{imap.MailboxAttrJunk}})
}

// A test's certificate for 127.0.0.1, and who trusts it.
func testCertificate(t *testing.T) (*tls.Config, *tls.Config) {
	t.Helper()
	server := httptest.NewTLSServer(http.NotFoundHandler())
	defer server.Close()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	return &tls.Config{Certificates: server.TLS.Certificates}, &tls.Config{RootCAs: roots}
}

// Starts the mail server and gives the settings of a program that reads it.
func newTestMail(t *testing.T, caps ...imap.Cap) (*testMailServer, *Settings) {
	t.Helper()
	serverTls, clientTls := testCertificate(t)
	folder, err := os.MkdirTemp("", "mc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(folder) })
	if folder, err = filepath.EvalSymlinks(folder); err != nil {
		t.Fatal(err)
	}
	settings := DefaultSettings()
	settings.Tls = clientTls
	settings.StateFolder, settings.ProfileFolder = filepath.Join(folder, "state"), filepath.Join(folder, "ur")
	settings.Address = "ur@" + testDomain
	settings.Bridge = monitor.DefaultDnsCanarySettings()
	settings.Bridge.Dns = dnsservice.DefaultDnsSettings()
	settings.Bridge.Dns.Roots = []string{"ur.example."}
	if err := settings.Bridge.Dns.SetSendingAddresses([]dnsservice.DnsSendingAddress{
		{Address: netip.MustParseAddr("192.0.2.1"), Name: "first.example."},
		{Address: netip.MustParseAddr("192.0.2.2"), Name: "second.example."},
	}); err != nil {
		t.Fatal(err)
	}
	settings.Bridge.MailAuth = &monitor.MailAuthSettings{
		Socket: filepath.Join(folder, "s"), NetworkDomain: testDomain,
		Gmail: "mx.google.com", Outlook: "mx.microsoft.com", Yahoo: "yahoo.com",
	}

	server := &testMailServer{users: map[string]*imapmemserver.User{}}
	capSet := imap.CapSet{imap.CapIMAP4rev1: {}}
	for _, name := range caps {
		capSet[name] = struct{}{}
	}
	imapServer := imapserver.New(&imapserver.Options{
		Caps: capSet, Logger: log.New(io.Discard, "", 0),
		NewSession: func(*imapserver.Conn) (imapserver.Session, *imapserver.GreetingData, error) {
			return &testMailSession{server: server}, nil, nil
		},
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go imapServer.Serve(tls.NewListener(listener, serverTls))
	t.Cleanup(func() { imapServer.Close() })
	for provider, mailbox := range settings.Mailboxes {
		mailbox.Server, mailbox.Address, mailbox.AppPassword = listener.Addr().String(), testMailbox(provider), testPassword
		user := imapmemserver.NewUser(mailbox.Address, testPassword)
		for _, name := range []string{"INBOX", mailbox.SpamFolder, mailbox.TrashFolder, "Private"} {
			if err := user.Create(name, nil); err != nil {
				t.Fatal(err)
			}
		}
		server.users[mailbox.Address] = user
	}
	return server, settings
}

// Puts a message with messageId and fields above it into folder of provider's mailbox.
func (self *testMailServer) deliver(t *testing.T, provider string, folder string, messageId string, fields ...string) {
	t.Helper()
	message := strings.Join(append(fields, "Message-ID: <"+messageId+">", "From: ur@"+testDomain, "Subject: a private subject", "", "text", ""), "\r\n")
	if _, err := self.users[testMailbox(provider)].Append(folder, bytes.NewReader([]byte(message)), &imap.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
}

// Answers each sign-in with refusal from now on, nil for the right password or token.
func (self *testMailServer) refuse(refusal *imap.Error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.refusal = refusal
}

// How many messages folder of provider's mailbox holds.
func (self *testMailServer) count(t *testing.T, provider string, folder string) int {
	t.Helper()
	status, err := self.users[testMailbox(provider)].Status(folder, &imap.StatusOptions{NumMessages: true})
	if err != nil || status.NumMessages == nil {
		t.Fatal(err)
	}
	return int(*status.NumMessages)
}

// Every folder that was opened, each once.
func (self *testMailServer) openedFolders() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Compact(slices.Sorted(slices.Values(self.opened)))
}

// Stands for `ur`: takes each mail as outcome says and hands what goes to arrive.
type testSender struct {
	stateLock sync.Mutex
	outcome   sendOutcome
	to        []string
	texts     []string
	arrive    func(provider string, messageId string)
}

func (self *testSender) Send(ctx context.Context, to string, subject string, text string) (string, sendOutcome) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.to, self.texts = append(self.to, to), append(self.texts, text)
	if self.outcome != sendQueued {
		return "", self.outcome
	}
	messageId := sidecar.MailOutboxMessageId(sidecar.NewId(), testDomain)
	if self.arrive != nil {
		_, domain, _ := strings.Cut(to, "@")
		self.arrive(strings.TrimSuffix(domain, ".example"), messageId)
	}
	return messageId, sendQueued
}

func (self *testSender) sentCount() int {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return len(self.to)
}

// Stands for the edge: takes the address it is told, or taken where one is set.
type testAddresses struct {
	stateLock sync.Mutex
	named     map[string]netip.Addr
	taken     *netip.Addr
}

func (self *testAddresses) Name(ctx context.Context, messageId string, address netip.Addr) error {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.named == nil {
		self.named = map[string]netip.Addr{}
	}
	self.named[messageId] = address
	return nil
}

func (self *testAddresses) Taken(ctx context.Context, messageId string) (netip.Addr, error) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if self.taken != nil {
		return *self.taken, nil
	}
	return self.named[messageId], nil
}

// A checker over the stand-ins, with settings' journal, which the test closes to restart it. Outlook.com is signed in.
func newTestChecker(t *testing.T, settings *Settings, sender *testSender, addresses *testAddresses) (*Checker, *Journal) {
	t.Helper()
	journal, err := OpenJournal(settings.StateFolder)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(journal.Close)
	return newChecker(settings, journal, sender, testMailboxes(settings), addresses), journal
}

// The mailboxes, with a token for Outlook.com that needs no renewal.
func testMailboxes(settings *Settings) *imapMailboxes {
	signIn := newOutlookSignIn(settings)
	signIn.access = testAccess()
	return newImapMailboxes(settings, signIn)
}
