//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-1's steps in user_web1_world_test.go's world: one publish of Dana's to each audience and who it admits, the raw
// service behind a client certificate, what the laptop refuses to publish, an agent's publish, and the receipts of all
// of them in her record.

package sidecare2e

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
)

// The names Dana gives her services, the raw one's port and its protocol.
const (
	userWeb1AppHost    = "app"
	userWeb1RawHost    = "broker"
	userWeb1RawPort    = 8883
	userWeb1RawAlpn    = "mqtt"
	userWeb1AgentHost  = "notes"
	userWeb1RefuseHost = "panel"
)

// One publish and the visitors its app or service served, in the order Dana ended them: what the receipts must say.
type userWeb1Visited struct {
	serverName string
	// distinct visitors, and the least their streams carried
	peerCount int
	byteCount uint64
}

// To Dana's people. The certificate is the laptop's own and its key never leaves it, the edge passes the visitor's
// bytes on as they are, and a signed-in member uses the app while nobody else gets a page of it. Answers the member's
// browser, still signed in.
func (self *userWeb1World) checkMembers(ctx context.Context, t testing.TB, app *userWeb1App) *userWeb1Browser {
	t.Helper()
	site := self.publish(ctx, t, self.Laptop, userWeb1AppHost, app.target(), sidecar.TlsPublishAudienceMembers)
	leaf := self.checkCertificate(ctx, t, site)

	stranger := self.browser(t, "a stranger")
	stranger.refusedAtSignIn(ctx, t, site, self.stranger, "/")
	if answer := stranger.get(ctx, t, site.origin+"/", userWeb1SameSite); answer.Status != http.StatusUnauthorized {
		t.Fatalf("a script with no session was answered %d", answer.Status)
	}
	if served := app.served(); served != 0 {
		t.Fatalf("the app served %d requests before a member signed in", served)
	}

	member := self.browser(t, "a member")
	member.signIn(ctx, t, site, self.member, "/")
	member.opens(ctx, t, site, app, "/")
	if shown := member.shown(); shown == nil || !shown.Equal(leaf) {
		t.Fatal("the member's browser was shown another certificate than the laptop's own")
	}
	stream := member.talk(ctx, t, site)
	defer stream.Close()
	member.says(t, stream, "the first word")
	member.downloadsThroughEdge(ctx, t, site, app)
	if self.run.Chaos {
		// the edge goes and comes back: the open streams end with it, and her session does not
		if err := self.World.Restart(WorldBlockTlsedge); err != nil {
			t.Fatal(err)
		}
		if err := member.tries(stream, "over the restarted edge"); err == nil {
			t.Fatal("a stream outlived the edge that carried it")
		}
		self.run.AddFaults(1)
		stream = member.reopens(ctx, t, site, app)
		defer stream.Close()
	}

	// another host of the laptop's one certificate, on this connection, is misdirected
	served := app.served()
	other := "other." + strings.TrimPrefix(site.serverName, site.host+".")
	if err := leaf.VerifyHostname(other); err != nil {
		t.Fatalf("the certificate covers no second host to ask for: %v", err)
	}
	asked := map[string]string{"Host": other}
	for name, value := range userWeb1Typed {
		asked[name] = value
	}
	if answer := member.get(ctx, t, site.origin+"/", asked); answer.Status != http.StatusMisdirectedRequest {
		t.Fatalf("another host of the same certificate was answered %d", answer.Status)
	}
	// another site's page asks with her cookies, and is nobody
	if answer := member.get(ctx, t, site.origin+"/", userWeb1OtherSite); answer.Status != http.StatusUnauthorized {
		t.Fatalf("another site's request with a member's cookies was answered %d", answer.Status)
	}
	if app.served() != served {
		t.Fatal("a misdirected or a cross-site request reached the app")
	}

	member.says(t, stream, "the last word")
	self.unpublish(ctx, t, site)
	if err := member.tries(stream, "after the end"); err == nil {
		t.Fatal("the member still talks to an app Dana no longer publishes")
	}
	self.namesNobody(ctx, t, site)
	self.visited = append(self.visited, &userWeb1Visited{serverName: site.serverName, peerCount: 1, byteCount: uint64(self.settings.DownloadByteCount)})
	return member
}

// The issued certificate is on the laptop's own key: its request is signed with it, the laptop's identity attests it,
// the laptop alone listens on it, and the certificate service holds no private key of any name.
func (self *userWeb1World) checkCertificate(ctx context.Context, t testing.TB, site *userWeb1Site) *x509.Certificate {
	t.Helper()
	row, err := self.certificate(ctx, site.native.Name, site.native.Binding.SidecarId)
	if err != nil {
		t.Fatal(err)
	}
	return checkUserWeb1Publisher(t, ctx, site.native.Binding, row.CertId, strings.TrimPrefix(site.serverName, site.host+"."), site.serverName, site.host, self.stack.Pebble.Roots)
}

// To the devices of Dana's people: the account alone stops at the device's step, an earlier member's session is worth
// nothing here, and Dana's own phone signs her browser in.
func (self *userWeb1World) checkMembersDevice(ctx context.Context, t testing.TB, app *userWeb1App, member *userWeb1Browser) {
	t.Helper()
	site := self.publish(ctx, t, self.Laptop, userWeb1AppHost, app.target(), sidecar.TlsPublishAudienceMembersDevice)
	served := app.served()
	callback := userWebAuthorize(ctx, t, member.client, self.issuer, site.origin, member.sentToSignIn(ctx, t, site, "/"), self.member, true)
	answer, err := member.send(ctx, http.MethodGet, callback.String(), userWeb1Returned, nil)
	if err != nil || answer.Status != http.StatusFound || answer.Location != userWeb1DevicePath {
		t.Fatalf("a signed-in member with no device did not stop at its step: %+v (%v)", answer, err)
	}
	if answer := member.get(ctx, t, site.origin+"/", userWeb1SameSite); answer.Status != http.StatusUnauthorized {
		t.Fatalf("a member who proved no device was answered %d", answer.Status)
	}

	dana := self.browser(t, "Dana")
	owner := self.owner(ctx, t)
	callback = userWebAuthorize(ctx, t, dana.client, self.issuer, site.origin, dana.sentToSignIn(ctx, t, site, "/"), owner, true)
	finishUserWeb1DeviceLogin(t, ctx, dana.client, self.Phone.app, self.Phone.app.Core().Identity(), site.origin, "/", callback)
	if app.served() != served {
		t.Fatal("the app served a request before a device signed in")
	}
	dana.opens(ctx, t, site, app, "/")
	self.unpublish(ctx, t, site)
	self.namesNobody(ctx, t, site)
	self.visited = append(self.visited, &userWeb1Visited{serverName: site.serverName, peerCount: 1})
}

// By a signed link: whoever holds it opens the app, as often as they like, and a member without it does not.
func (self *userWeb1World) checkGuestLink(ctx context.Context, t testing.TB, app *userWeb1App, member *userWeb1Browser) {
	t.Helper()
	site := self.publish(ctx, t, self.Laptop, userWeb1AppHost, app.target(), sidecar.TlsPublishAudienceLink)
	link, err := url.Parse(site.guestLink)
	if err != nil || link.Scheme+"://"+link.Host != site.origin || len(link.Query().Get("t")) < 32 {
		t.Fatal("the publish shows no link of its own to send a guest")
	}
	token := link.Query().Get("t")
	self.privacy.Capture.Forbid("Dana's guest link", []byte(token))

	served := app.served()
	refused := func(browser *userWeb1Browser, address string) {
		t.Helper()
		if answer := browser.get(ctx, t, address, userWeb1Typed); answer.Status != http.StatusForbidden {
			t.Fatalf("%s got in without Dana's link: status %d", browser.name, answer.Status)
		}
	}
	refused(member, site.origin+"/")
	guesser := self.browser(t, "a guesser")
	refused(guesser, site.origin+"/")
	changed := []byte(token)
	middle := len(changed) / 2
	if changed[middle] == 'A' {
		changed[middle] = 'B'
	} else {
		changed[middle] = 'A'
	}
	forged := *link
	forged.RawQuery = url.Values{"t": {string(changed)}}.Encode()
	refused(guesser, forged.String())
	refused(guesser, site.origin+"/")
	if app.served() != served {
		t.Fatal("the app served somebody without the link")
	}

	for _, name := range []string{"a guest", "the guest's friend"} {
		guest := self.browser(t, name)
		answer := guest.get(ctx, t, site.guestLink, userWeb1Returned)
		if answer.Status != http.StatusFound || answer.Location != "/" || !slices.ContainsFunc(answer.Cookies, func(cookie *http.Cookie) bool {
			return strings.HasPrefix(cookie.Name, "__Host-ur-link") && cookie.Value != "" && cookie.Secure && cookie.HttpOnly && cookie.Domain == ""
		}) {
			t.Fatalf("Dana's link did not let %s in: status %d", name, answer.Status)
		}
		guest.opens(ctx, t, site, app, "/")
	}
	self.unpublish(ctx, t, site)
	self.namesNobody(ctx, t, site)
	self.visited = append(self.visited, &userWeb1Visited{serverName: site.serverName, peerCount: 2})
}

// To everyone: a stranger opens the app with no account.
func (self *userWeb1World) checkPublic(ctx context.Context, t testing.TB, app *userWeb1App) {
	t.Helper()
	site := self.publish(ctx, t, self.Laptop, userWeb1AppHost, app.target(), sidecar.TlsPublishAudiencePublic)
	for _, name := range []string{"a passer-by", "another passer-by"} {
		self.browser(t, name).opensPublic(ctx, t, site, app, "/")
	}
	self.unpublish(ctx, t, site)
	self.namesNobody(ctx, t, site)
	self.visited = append(self.visited, &userWeb1Visited{serverName: site.serverName, peerCount: 2})
}

// Dana's message broker, a program that is no web server: it answers each line a client says.
type userWeb1Broker struct {
	listener net.Listener

	stateLock sync.Mutex
	lines     []string
}

// Opens a broker on a port of its own, which serves each client until the test ends.
func newUserWeb1Broker(t testing.TB) *userWeb1Broker {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	broker := &userWeb1Broker{listener: listener}
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			serving.Go(func() { broker.serve(conn) })
		}
	})
	t.Cleanup(func() {
		listener.Close()
		serving.Wait()
	})
	return broker
}

// Answers each line one client publishes until it goes.
func (self *userWeb1Broker) serve(conn net.Conn) {
	defer conn.Close()
	// the publish's own look at the port says nothing a client would, and a client says its word at once
	if err := conn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		return
	}
	reader := bufio.NewReader(conn)
	for {
		line, err := reader.ReadString('\n')
		word, ok := strings.CutPrefix(line, "PUBLISH ")
		if err != nil || !ok {
			return
		}
		self.stateLock.Lock()
		self.lines = append(self.lines, strings.TrimSpace(word))
		self.stateLock.Unlock()
		if _, err := conn.Write([]byte("TAKEN " + word)); err != nil {
			return
		}
	}
}

// The lines so far.
func (self *userWeb1Broker) heard() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.lines)
}

// A client of the broker's: one line said, and the answer.
func (self *userWeb1Browser) tells(ctx context.Context, site *userWeb1Site, certificates []tls.Certificate, word string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, self.world.settings.VisitTimeout)
	defer cancel()
	client, conn, err := self.handshake(ctx, site.serverName, site.port, &tls.Config{Certificates: certificates, NextProtos: []string{userWeb1RawAlpn}})
	if err != nil {
		return "", err
	}
	defer conn.Close()
	if protocol := client.ConnectionState().NegotiatedProtocol; protocol != userWeb1RawAlpn {
		return "", fmt.Errorf("the service speaks %q", protocol)
	}
	// under TLS 1.3 a refused certificate is told only after the client's own handshake
	if _, err := client.Write([]byte("PUBLISH " + word + "\n")); err != nil {
		return "", err
	}
	return bufio.NewReader(client).ReadString('\n')
}

// The same for a raw service on port 8883: whoever has the certificate file `ur` made speaks to it, and nobody else.
func (self *userWeb1World) checkClientCertificate(ctx context.Context, t testing.TB) {
	t.Helper()
	broker := newUserWeb1Broker(t)
	_, target, _ := net.SplitHostPort(broker.listener.Addr().String())
	site := self.publish(ctx, t, self.Laptop, userWeb1RawHost, target, sidecar.TlsPublishAudienceLink,
		"--tcp", "--port="+strconv.Itoa(userWeb1RawPort), "--alpn="+userWeb1RawAlpn)
	info, err := os.Stat(site.clientCertificateFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("the client certificate's file is not Dana's alone: %v (%v)", info, err)
	}
	file, err := os.ReadFile(site.clientCertificateFile)
	if err != nil {
		t.Fatal(err)
	}
	given, err := tls.X509KeyPair(file, file)
	if err != nil {
		t.Fatalf("read the certificate and key `ur` made for a client: %v", err)
	}
	key, ok := given.PrivateKey.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P384() {
		t.Fatalf("the client's key is a %T, not one on P-384", given.PrivateKey)
	}
	secret, err := key.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	self.privacy.Capture.Forbid("the client certificate's key", secret)

	sensor := self.browser(t, "a sensor")
	if err := s5Wait(ctx, func() error {
		answer, err := sensor.tells(ctx, site, []tls.Certificate{given}, "21 degrees")
		if err == nil && answer != "TAKEN 21 degrees\n" {
			err = fmt.Errorf("the broker answered %q", answer)
		}
		return err
	}); err != nil {
		t.Fatalf("the client with Dana's certificate: %v\n%s", err, self.Laptop.recentLogs())
	}
	for name, certificates := range map[string][]tls.Certificate{"none": nil, "one of its own": {userWeb1OwnCertificate(t, site.serverName)}} {
		answer, err := self.browser(t, "an intruder").tells(ctx, site, certificates, "let me in")
		if err == nil {
			t.Fatalf("a client with %s was answered %q", name, answer)
		}
	}
	if heard := broker.heard(); !slices.Equal(heard, []string{"21 degrees"}) {
		t.Fatalf("the broker heard %q", heard)
	}
	self.unpublish(ctx, t, site)
	self.namesNobody(ctx, t, site)
	if _, err := os.Stat(site.clientCertificateFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the ended publish left its client's key on the disk: %v", err)
	}
	self.visited = append(self.visited, &userWeb1Visited{serverName: site.serverName, peerCount: 1})
}

// A certificate somebody made for themselves in the site's name.
func userWeb1OwnCertificate(t testing.TB, name string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), cryptorand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// The command ends with no publish: the name has no listener.
func (self *userWeb1World) publishesNothing(ctx context.Context, t testing.TB, terminal *userVariantTerminal, host string) string {
	t.Helper()
	if words, err := terminal.End(); err == nil {
		t.Fatalf("`ur` published %s: %s", host, words)
	}
	screen := terminal.screen()
	if strings.Contains(screen, "published  ") {
		t.Fatalf("a refused publish of %s shows an address: %s", host, screen)
	}
	if listeners := self.listeners(ctx, t, 443, host); len(listeners) != 0 {
		t.Fatalf("a refused publish of %s left %d listeners", host, len(listeners))
	}
	return screen
}

// What Dana cannot publish: an agent's control page, which anyone who reached it would run her agent by, and a name for
// longer than her policy's 7 days, which on Community no policy lengthens.
func (self *userWeb1World) checkRefusedPublishes(ctx context.Context, t testing.TB) {
	t.Helper()
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.Write([]byte("<!doctype html><title>MCP Inspector</title>"))
	}))
	defer panel.Close()
	_, target, _ := net.SplitHostPort(panel.Listener.Addr().String())
	asking := self.ask(ctx, t, self.Laptop, userWeb1RefuseHost, target, sidecar.TlsPublishAudienceMembers, "--expires=1h")
	self.approves(ctx, t, userWeb1RefuseHost, sidecar.TlsPublishAudienceMembers)
	// the device spends her yes before it looks at the target, so the same publish of a mended one asks her nothing
	self.closing.published(self.Laptop.Name)
	if screen := self.publishesNothing(ctx, t, asking, userWeb1RefuseHost); !strings.Contains(screen, "the target is refused") {
		t.Fatalf("the refusal of an agent's control page does not say why: %s", screen)
	}

	long := self.Laptop.Terminal(ctx, t, "bridge", "public-tls", userWeb1RefuseHost+":"+target, "--audience=members", "--expires=192h")
	if screen := self.publishesNothing(ctx, t, long, userWeb1RefuseHost); strings.Contains(screen, "approval pending") {
		t.Fatalf("a publish for eight days was filed for Dana's yes: %s", screen)
	}
	// another publish of the name ends the grant that the refused one left, before it is looked at (DESIGN.md 13.10)
	self.closing.withdrew(self.Laptop.Name)
	if self.run.Variant == userVariantHosted {
		return
	}
	policy := userVariantCommunityPolicy(t, string(sidecar.AclImplicitPolicySource()))
	longer := strings.ReplaceAll(policy, `"maxExpiry": "7d"`, `"maxExpiry": "8d"`)
	if longer == policy {
		t.Fatal("the starting policy's publish rule has another shape")
	}
	path := filepath.Join(self.Nas.dir, "longer.hujson")
	if err := os.WriteFile(path, []byte(longer), 0o600); err != nil {
		t.Fatal(err)
	}
	pushing := self.Nas.Terminal(ctx, t, "acl", "push", path)
	if words, err := pushing.End(); err == nil {
		t.Fatalf("Community took a policy that publishes for eight days: %s", words)
	}
	if screen := pushing.screen(); !strings.Contains(screen, "maxExpiry") {
		t.Fatalf("the refused policy does not say what is too long: %s", screen)
	}
}

// What the agent's tools answer of a publish.
type userWeb1AgentPublish struct {
	Status   string `json:"status"`
	Url      string `json:"url"`
	Audience string `json:"audience"`
}

// Dana's agent on the laptop publishes for her: tls_publish waits for the same yes on her phone, and tls_unpublish ends
// it.
func (self *userWeb1World) checkAgentPublish(ctx context.Context, t testing.TB, app *userWeb1App) {
	t.Helper()
	session, closeSession := openUserBot3LaptopMcp(ctx, t, self.Laptop.s5NativeUr)
	defer closeSession()
	port, err := strconv.Atoi(app.target())
	if err != nil {
		t.Fatal(err)
	}
	asked := map[string]any{
		"host": userWeb1AgentHost, "local_port": port, "audience": sidecar.TlsPublishAudienceMembers,
		"expires": self.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	}
	var published userWeb1AgentPublish
	readUserRecordMcp(ctx, t, session, "tls_publish", asked, &published)
	if published.Status != "approval_pending" || published.Url != "" || len(self.listeners(ctx, t, 443, userWeb1AgentHost)) != 0 {
		t.Fatalf("the agent's publish did not wait for Dana: %+v", published)
	}
	self.approves(ctx, t, userWeb1AgentHost, sidecar.TlsPublishAudienceMembers)
	if err := s5Wait(ctx, func() error {
		readUserRecordMcp(ctx, t, session, "tls_publish", asked, &published)
		if published.Status == "approval_pending" {
			return errors.New("the laptop has not read Dana's yes")
		}
		return nil
	}); err != nil {
		t.Fatalf("%v\n%s", err, self.Laptop.recentLogs())
	}
	site := &userWeb1Site{native: self.Laptop, host: userWeb1AgentHost, port: 443, origin: published.Url, serverName: strings.TrimPrefix(published.Url, "https://")}
	if published.Status != "published" || published.Audience != sidecar.TlsPublishAudienceMembers || !strings.HasPrefix(site.serverName, userWeb1AgentHost+".") {
		t.Fatalf("the agent's publish: %+v", published)
	}
	self.closing.published(self.Laptop.Name)
	reader := self.browser(t, "a reader")
	reader.signIn(ctx, t, site, self.member, "/")
	reader.opens(ctx, t, site, app, "/")
	for _, want := range []string{"unpublished", "not_published"} {
		var ended userWeb1AgentPublish
		readUserRecordMcp(ctx, t, session, "tls_unpublish", map[string]any{"host": userWeb1AgentHost}, &ended)
		if ended.Status != want {
			t.Fatalf("the agent's end of its publish answered %q, not %q", ended.Status, want)
		}
	}
	self.closing.withdrew(self.Laptop.Name)
	self.namesNobody(ctx, t, site)
	self.visited = append(self.visited, &userWeb1Visited{serverName: site.serverName, peerCount: 1})
}

// Dana reads on her phone who visited: a receipt for each publish and visitor, the laptop's, naming the site they asked
// for and what was carried, and no visitor's address.
func (self *userWeb1World) checkReceipts(ctx context.Context, t testing.TB) {
	t.Helper()
	record, err := self.Phone.app.Core().Record()
	if err != nil {
		t.Fatal(err)
	}
	// a Team's machine files its receipts in the Team's record alone (RECORD.md 6.3): it deposits them there, at once as
	// Dana quits its daemon and else within 5 minutes (5.3), and the first device, which administers that record, takes
	// them in (5.4), as its daemon would
	logId, ingest := self.vaultId, func() error { return nil }
	if self.team != nil {
		logId = self.team.RecordId()
		self.Laptop.Stop()
		first, _ := userDayTeamRecord(ctx, t, self.Owner)
		ingest = func() error { return errors.Join(first.Ingester().Ingest(ctx, logId), flushCaseRecord(ctx, first)) }
	}
	if err := s5Wait(ctx, func() error {
		if err := ingest(); err != nil {
			return err
		}
		if err := record.Reader().Sync(ctx, logId); err != nil {
			return err
		}
		reaches := func(entry *sidecar.RecordReadEntry) bool { return entry.Kind() == sidecar.RecordKindReach }
		if _, err := record.Reader().FetchBodies(ctx, logId, reaches); err != nil {
			return err
		}
		// one publish's receipts share its grant, and are written at its end; what a connection carried past that end
		// comes in a receipt of its own, which counts no stream again
		grants, names := []string{}, map[string]string{}
		peers := map[string]map[string]*protocol.ReachReceipt{}
		for _, entry := range record.Reader().Entries(logId) {
			if !reaches(entry) {
				continue
			}
			if entry.State != sidecar.RecordEntryLive || entry.BodyInvalid || len(entry.Body) == 0 {
				return fmt.Errorf("a receipt's body is not read yet: %v, invalid %t, %d bytes", entry.State, entry.BodyInvalid, len(entry.Body))
			}
			receipt := &protocol.ReachReceipt{}
			if err := proto.Unmarshal(entry.Body, receipt); err != nil {
				t.Fatal(err)
			}
			grant := string(receipt.GetGrantId())
			if len(receipt.GetPeers()) != 1 || len(receipt.GetPeers()[0]) != 16 || receipt.GetStreamCount() == 0 && receipt.GetByteCount() == 0 ||
				receipt.GetKind() != uint32(sidecar.RecordReachKindPublish) || string(receipt.GetOwner()) != string(self.Laptop.Binding.SidecarId.Bytes()) {
				t.Fatalf("a receipt does not say one visitor of the laptop's: %+v", receipt)
			}
			if peers[grant] == nil {
				grants, peers[grant], names[grant] = append(grants, grant), map[string]*protocol.ReachReceipt{}, receipt.GetServerName()
			}
			if names[grant] != receipt.GetServerName() {
				t.Fatalf("one publish has receipts for %s and %s", names[grant], receipt.GetServerName())
			}
			peer := string(receipt.GetPeers()[0])
			if peers[grant][peer] == nil {
				peers[grant][peer] = &protocol.ReachReceipt{}
			}
			peers[grant][peer].StreamCount += receipt.GetStreamCount()
			peers[grant][peer].ByteCount += receipt.GetByteCount()
		}
		if len(grants) < len(self.visited) {
			return fmt.Errorf("the record holds the receipts of %d publishes, not of %d", len(grants), len(self.visited))
		}
		if len(grants) != len(self.visited) {
			t.Fatalf("the record holds receipts of %d publishes, and %d were visited", len(grants), len(self.visited))
		}
		for index, visited := range self.visited {
			grant := grants[index]
			if names[grant] != visited.serverName || len(peers[grant]) != visited.peerCount {
				t.Fatalf("publish %d's receipts are for %s with %d visitors, and %d visited %s",
					index+1, names[grant], len(peers[grant]), visited.peerCount, visited.serverName)
			}
			byteCount := uint64(0)
			for _, visitor := range peers[grant] {
				if visitor.GetStreamCount() == 0 || visitor.GetByteCount() == 0 {
					return fmt.Errorf("publish %d's receipts give a visitor %d streams and %d bytes", index+1, visitor.GetStreamCount(), visitor.GetByteCount())
				}
				byteCount += visitor.GetByteCount()
			}
			if byteCount < visited.byteCount {
				return fmt.Errorf("publish %d's receipts say %d bytes, and its visitors took at least %d", index+1, byteCount, visited.byteCount)
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("Dana's phone: %v\n%s", err, self.Laptop.recentLogs())
	}
}
