//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WEB-3 as the person who runs the machines sees it (INTEGRATION.md section 7), on the variant world: Dana's laptop and
// desktop serve the blog's name with `ur socket listen` to a program of their own, and her phone's app serves it itself
// through the sdk, from articles it reads from evs and keeps until a change of the repo is told. TestE2eUserWeb3 has the
// three servers that all read from evs, with the edge and evs restarted under them; here a machine drains, one crashes,
// and one is away while the writer edits and its lease lapses.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
)

// The blog's host in Dana's network, the name its servers listen on, and its article in the repo.
const (
	userWeb3Host       = "blog"
	userWeb3SocketName = "tls/443/" + userWeb3Host
	userWeb3Article    = "index.html"
)

// How soon after the writer's edit is committed, or a server is back, every visitor sees it (§19.8's head to hint, with
// the room the blogger case gives it).
const userWeb3HintTimeout = 10 * time.Second

// Dana's policy with the blog in it: her devices and apps serve the name to anybody, with no approval each time.
func userWeb3Policy(t testing.TB) func(policy string) string {
	return func(policy string) string {
		const start = `{ "grants": [`
		if strings.Count(policy, start) != 1 {
			t.Fatal("the starting policy has another shape")
		}
		return strings.Replace(policy, start, fmt.Sprintf(`%s { "src": ["autogroup:member", "autogroup:untagged"], "dst": ["dns:%s", "sock:%s"],
			"allow": ["publish", "listen"], "audience": "public", "app_mode": "http", "expires": %q },`,
			start, userWeb3Host, userWeb3SocketName, time.Now().Add(12*time.Hour).UTC().Format(time.RFC3339)), 1)
	}
}

// See the file's comment.
func TestE2eUserWeb3Machines(t *testing.T) {
	settings := defaultUserWeb1Settings()
	settings.PhoneComponents = []string{sdk.SidecarComponentSockets, sdk.SidecarComponentTls}
	settings.Policy = userWeb3Policy(t)
	runUserWebWorld(t, newUserVariantRun(t, "WEB-3", userVariantHosted), settings, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		desktop := world.AddNative(ctx, t, "desktop")
		world.closing.joined(world, desktop)
		world.trustIssuer(ctx, t, desktop)
		desktop.AwaitConfig(ctx, t, world.Phone.app.Core().ConfigFollower().Client().Pin().GetVersion())
		world.openBridge(ctx, t, desktop)

		// two machines serve the blog from programs of their own, which end the visitors' TLS
		site := &userWeb1Site{host: userWeb3Host, port: 443}
		canary := world.privacy.Canary("article")
		apps := map[*userVariantNative]*userWeb1App{}
		for _, native := range []*userVariantNative{world.Laptop, desktop} {
			// a machine's first publish gives it the certificate the name's service asks for
			status := world.publish(ctx, t, native, native.Name+"-status", newUserWeb1App(t, native.Name+"'s status", canary, world.run.Seed, 1024).target(), sidecar.TlsPublishAudiencePublic)
			site.serverName = userWeb3Host + strings.TrimPrefix(status.serverName, status.host)
			site.origin = "https://" + site.serverName
			apps[native] = newUserWeb1App(t, "the "+native.Name, canary, world.run.Seed, 1024)
			target := world.endsTls(t, apps[native], site.serverName)
			words, err := native.run(ctx, "socket", "listen", userWeb3SocketName, target)
			if err != nil || !strings.Contains(words, "listen  "+userWeb3SocketName+" to 127.0.0.1:"+target+" (serving)") ||
				!strings.Contains(words, "a standing grant covers it") {
				t.Fatalf("`ur socket listen` on the %s: %s (%v)\n%s", native.Name, words, err, native.recentLogs())
			}
		}

		// the phone's app serves it too, from the repo the writer writes
		server := openUserWeb3AppServer(ctx, t, world, canary)
		writer := newUserWeb3Writer(ctx, t, world, server)
		server.listen(ctx, t, world)
		if expires := server.listener.GetGrantExpiresMillis(); expires != 0 {
			t.Fatalf("a listen under a standing grant ends at %d", expires)
		}
		phoneId := world.Phone.app.Core().Identity().SidecarId

		// new streams reach all three
		visitors, streams := world.visitEach(ctx, t, site, 3)
		if streams[server.pages.name] == nil || streams[apps[desktop].name] == nil || streams[apps[world.Laptop].name] == nil {
			t.Fatalf("the visitors reached %d servers of another name", len(streams))
		}

		// the desktop drains: it takes no new stream and finishes the one it has
		if words, err := desktop.run(ctx, "socket", "drain", userWeb3SocketName); err != nil || !strings.Contains(words, "draining 1:") {
			t.Fatalf("`ur socket drain` on the desktop: %s (%v)", words, err)
		}
		if err := s5Wait(ctx, func() error {
			words, err := world.Laptop.run(ctx, "socket", "listeners", userWeb3SocketName)
			if err != nil {
				return err
			}
			for _, line := range strings.Split(words, "\n") {
				if strings.Contains(line, "sidecar "+desktop.Binding.SidecarId.String()) && strings.Contains(line, "draining") {
					return nil
				}
			}
			return fmt.Errorf("the laptop does not see the desktop drain: %s", words)
		}); err != nil {
			t.Fatal(err)
		}
		world.visitNone(ctx, t, site, apps[desktop].name, 12)
		visitors[apps[desktop].name].says(t, streams[apps[desktop].name], "to the end")
		if !slices.Contains(world.listeners(ctx, t, site.port, site.host), desktop.Binding.SidecarId) {
			t.Fatal("the desktop left the name while its visitor was still there")
		}
		streams[apps[desktop].name].Close()
		world.awaitListeners(ctx, t, site, world.Laptop.Binding.SidecarId, phoneId)

		// the laptop crashes: its own stream goes with it, the app's does not, and new visitors find the app
		if err := syscall.Kill(world.Laptop.daemonPid(t), syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		if err := visitors[apps[world.Laptop].name].tries(streams[apps[world.Laptop].name], "are you there"); err == nil {
			t.Fatal("the crashed laptop still answers")
		}
		visitors[server.pages.name].says(t, streams[server.pages.name], "still here")
		world.visitNone(ctx, t, site, apps[world.Laptop].name, 8)
		world.awaitListeners(ctx, t, site, phoneId)
		visitors[server.pages.name].says(t, streams[server.pages.name], "and after its lease")

		// an edit is on the site within the hint's bound, and what was never published is not
		reader := world.browser(t, "a reader")
		server.shows(ctx, t, reader, site, writer.article)
		if server.cached() == nil {
			t.Fatal("the app keeps no article it served")
		}
		writer.edit(ctx, t, "The reading room opens at noon.")
		server.shows(ctx, t, reader, site, writer.article)
		if draft := reader.get(ctx, t, site.origin+"/draft", userWeb1Typed); draft.Status != http.StatusNotFound || bytes.Contains(draft.Body, []byte(canary)) {
			t.Fatalf("a page nobody published was answered %d", draft.Status)
		}

		// the phone is out of reach past its lease with the article it keeps, and the writer edits meanwhile
		old := server.cached()
		if !bytes.Equal(old, writer.article) {
			t.Fatal("the app does not keep the newest article")
		}
		world.Ingress.SetOffline(userVariantPhone, true)
		world.awaitListeners(ctx, t, site)
		world.namesNobody(ctx, t, site)
		writer.edit(ctx, t, "The reading room opens at ten.")
		if !bytes.Equal(server.cached(), old) {
			t.Fatal("the app heard of an edit while it was out of reach")
		}
		if world.run.Chaos {
			// evs comes back as another process, before the phone does
			if err := world.World.Restart(WorldBlockEvs); err != nil {
				t.Fatal(err)
			}
			world.run.AddFaults(1)
		}
		world.Ingress.SetOffline(userVariantPhone, false)
		// as the phone's system tells the app of a network that came up
		world.Phone.device.NetworkChanged()
		world.awaitListeners(ctx, t, site, phoneId)
		server.shows(ctx, t, reader, site, writer.article)
		if !slices.ContainsFunc(server.heard(), func(change *sdk.SidecarRepoChange) bool {
			return change.Gap || uint64(change.Version) == writer.version
		}) {
			t.Fatal("the app was told neither of the edit it missed nor of a gap")
		}
	})
}

// Serves app on a loopback port that ends TLS itself, on a certificate of its own that the visitors trust, and answers
// the port.
func (self *userWeb1World) endsTls(t testing.TB, app *userWeb1App, serverName string) string {
	t.Helper()
	certificate := userWeb1OwnCertificate(t, serverName)
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	self.siteRoots.AddCert(leaf)
	server := httptest.NewUnstartedServer(app)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS13, NextProtos: []string{"http/1.1"}}
	server.StartTLS()
	t.Cleanup(server.Close)
	_, port, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// Visitors of networks of their own come until each of count servers holds the stream of one, by the server's name.
func (self *userWeb1World) visitEach(ctx context.Context, t testing.TB, site *userWeb1Site, count int) (map[string]*userWeb1Browser, map[string]*websocket.Conn) {
	t.Helper()
	const visitorMaxCount = 64
	visitors, streams := map[string]*userWeb1Browser{}, map[string]*websocket.Conn{}
	for index := 0; len(streams) < count; index++ {
		if visitorMaxCount <= index {
			t.Fatalf("%d visitors reached %d servers alone: %q", index, len(streams), slices.Sorted(maps.Keys(streams)))
		}
		visitor := self.browserAt(t, fmt.Sprintf("visitor %d", index+1), netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0x03, byte(index), 15: 1}))
		who, stream := visitor.reaches(ctx, t, site)
		if streams[who] == nil {
			visitors[who], streams[who] = visitor, stream
			t.Cleanup(func() { stream.Close() })
		} else {
			stream.Close()
		}
	}
	return visitors, streams
}

// Which server's stream the visitor gets.
func (self *userWeb1Browser) reaches(ctx context.Context, t testing.TB, site *userWeb1Site) (string, *websocket.Conn) {
	t.Helper()
	stream := self.talk(ctx, t, site)
	who, err := self.hears(stream, "hello")
	if err != nil {
		stream.Close()
		t.Fatalf("%s's stream: %v", self.name, err)
	}
	return who, stream
}

// count new visitors each reach a server that is not the one named.
func (self *userWeb1World) visitNone(ctx context.Context, t testing.TB, site *userWeb1Site, name string, count int) {
	t.Helper()
	for index := range count {
		visitor := self.browserAt(t, fmt.Sprintf("late visitor %d", index+1), netip.AddrFrom16([16]byte{0x20, 0x01, 0x0d, 0xb8, 0x04, byte(index), 15: 1}))
		who, stream := visitor.reaches(ctx, t, site)
		stream.Close()
		if who == name {
			t.Fatalf("%s reached %s, which takes no new visitor", visitor.name, name)
		}
	}
}

// Waits until the site's name is served by these devices and no other. Where it is not, the log says which device the
// front took each of the last calls to sockets for, since a device that still renews its lease stays on the name.
func (self *userWeb1World) awaitListeners(ctx context.Context, t testing.TB, site *userWeb1Site, want ...sidecar.Id) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		listeners := self.listeners(ctx, t, site.port, site.host)
		if len(listeners) != len(want) || slices.ContainsFunc(want, func(id sidecar.Id) bool { return !slices.Contains(listeners, id) }) {
			return fmt.Errorf("%s is served by %v, not by %v", site.host, listeners, want)
		}
		return nil
	}); err != nil {
		calls := self.Ingress.Calls("", "sockets", "")
		lines := []string{}
		for _, call := range calls[max(0, len(calls)-20):] {
			lines = append(lines, fmt.Sprintf("%s %s %s %s %d %s", call.At.UTC().Format("15:04:05.000"), call.Device, call.Method, call.Path, call.Status, call.Fault))
		}
		t.Fatalf("%v\nthe last calls to sockets:\n%s", err, strings.Join(lines, "\n"))
	}
}

// The person who writes the blog, at the network's first device.
type userWeb3Writer struct {
	repo *sidecar.EvsRepo
	// the article as last committed, and the ref version it landed at
	canary  string
	article []byte
	version uint64
}

// The writer of the blog, on a device of Dana's that holds the repo's key.
func newUserWeb3Writer(ctx context.Context, t testing.TB, world *userWeb1World, server *userWeb3AppServer) *userWeb3Writer {
	t.Helper()
	evs, err := world.Owner.EvsClient()
	if err != nil {
		t.Fatal(err)
	}
	repoId, err := sidecar.ParseId(server.repoId.String())
	if err != nil {
		t.Fatal(err)
	}
	writer := &userWeb3Writer{repo: evs.Repo(repoId), canary: server.canary}
	// the repo's key reaches the writer's device once its log says so
	if err := s5Wait(ctx, func() error {
		_, err := writer.repo.ReadHead(ctx, &sidecar.EvsReadArgs{Path: userWeb3Article, Fresh: true}, &bytes.Buffer{})
		return err
	}); err != nil {
		t.Fatalf("the writer opens the blog's repo: %v", err)
	}
	writer.edit(ctx, t, "The reading room opens at nine.")
	return writer
}

// Commits the article with these words.
func (self *userWeb3Writer) edit(ctx context.Context, t testing.TB, words string) {
	t.Helper()
	article := []byte("<!doctype html><title>Dana's blog</title><p>" + words + " " + self.canary + "</p>")
	written, err := self.repo.Write(ctx, &sidecar.EvsWriteArgs{Path: userWeb3Article, Content: bytes.NewReader(article), Size: int64(len(article))})
	if err != nil {
		t.Fatalf("the writer saves the article: %v", err)
	}
	self.article, self.version = article, written.Version
}

// The blog as an app serves it with the sdk: it listens on the name, reads the article from evs at the first visit, and
// keeps it until the repo's change listener is told of anything.
type userWeb3AppServer struct {
	app    *sdk.Sidecar
	repoId *sdk.Id
	canary string
	// what the app serves beside the article
	pages    *userWeb1App
	listener *sdk.SidecarSocketListener
	// how long one visit's read may take
	readTimeout time.Duration

	stateLock  sync.Mutex
	kept       []byte
	generation int
	changes    []*sdk.SidecarRepoChange
}

// Makes the blog's repo on the phone, with a first article the writer then replaces, and listens for its changes.
func openUserWeb3AppServer(ctx context.Context, t testing.TB, world *userWeb1World, canary string) *userWeb3AppServer {
	t.Helper()
	app := world.Phone.app
	self := &userWeb3AppServer{
		app: app, canary: canary, pages: newUserWeb1App(t, "the app", canary, world.run.Seed, 1024), readTimeout: world.settings.VisitTimeout,
	}
	repoId, err := sdk.ParseId(userVariantResult(ctx, t, "make the blog's repo", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().CreateRepo("general", userWeb3Host, false, callback)
	}))
	if err != nil {
		t.Fatal(err)
	}
	self.repoId = repoId
	world.closing.statements = append(world.closing.statements, "repo_create by phone")
	userVariantResult(ctx, t, "write the blog's first page", func(callback sdk.SidecarResultCallback) {
		app.GetEvs().Write(repoId, userWeb3Article, []byte("<!doctype html><title>Dana's blog</title>"), "", callback)
	})
	changes := app.GetEvs().AddRepoChangeListener(repoId, self)
	t.Cleanup(changes.Close)
	installUserWeb3Gate(ctx, t, app)
	return self
}

// Installs §5.4's outward-action gate on the app's core, as `ur daemon` does on its own. The sdk installs none and has
// no call for an app to do so, so its GetSockets().Listen of a tls/ name is refused on every phone (ErrSidecarGateDenied):
// this stands in for the missing piece, and only what follows the gate is the app's own.
func installUserWeb3Gate(ctx context.Context, t testing.TB, app *sdk.Sidecar) {
	t.Helper()
	follower := app.Core().ConfigFollower()
	if follower == nil || follower.Client() == nil || follower.AclEngine() == nil {
		t.Fatal("the app's configuration does not stand")
	}
	client := follower.Client()
	gate, remove, err := app.Core().InstallApprovalGateIfAbsent(&sidecar.ApprovalGateSources{
		Grants: follower.AclEngine(),
		States: func() (sidecar.ApprovalStates, error) {
			return follower.ApprovalStates(client)
		},
	})
	if err != nil {
		t.Fatalf("the app's gate: %v", err)
	}
	if gate == nil {
		t.Fatal("the sdk installs a gate of its own now: this stand-in is to go")
	}
	userVariantCleanup(t, remove)
	if _, err := gate.Reconcile(ctx); err != nil {
		t.Fatalf("the app's gate: %v", err)
	}
}

// sdk.SidecarRepoChangeListener.
func (self *userWeb3AppServer) RepoChanged(change *sdk.SidecarRepoChange) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.kept = nil
	self.generation++
	self.changes = append(self.changes, change)
}

// The article the app keeps, nil for none.
func (self *userWeb3AppServer) cached() []byte {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return self.kept
}

// Every change the app was told of.
func (self *userWeb3AppServer) heard() []*sdk.SidecarRepoChange {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.changes)
}

// Listens on the blog's name and serves what Accept answers. The first listen orders the phone's certificate, which the
// certs worker is moved to.
func (self *userWeb3AppServer) listen(ctx context.Context, t testing.TB, world *userWeb1World) {
	t.Helper()
	ended := make(chan struct{})
	var listenErr error
	go func() {
		defer close(ended)
		// a listen that outlasts its bound leaves the order running, and the next one finds it
		listenErr = s5Wait(ctx, func() error {
			var err error
			self.listener, err = self.app.GetSockets().Listen(userWeb3SocketName, 0)
			return err
		})
	}()
	world.awaitCertificate(ctx, t, "phone", self.app.Core().Identity().SidecarId, ended, func() string { return "the phone's app listens" })
	<-ended
	if listenErr != nil {
		t.Fatalf("the app listens on the blog's name: %v\n%s", listenErr, world.stack.DescribeCerts())
	}
	server := &http.Server{Handler: self}
	var serving sync.WaitGroup
	serving.Go(func() { server.Serve(&userWeb3SdkListener{listener: self.listener}) })
	userVariantCleanup(t, func() {
		server.Close()
		serving.Wait()
	})
}

// Serves the article the app keeps, one it reads from evs where it keeps none, and its other pages.
func (self *userWeb3AppServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := userWeb3Article
	switch r.URL.Path {
	case "/":
	case "/draft":
		path = "draft.html"
	default:
		self.pages.ServeHTTP(w, r)
		return
	}
	article, generation := func() ([]byte, int) {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		if path != userWeb3Article {
			return nil, self.generation
		}
		return self.kept, self.generation
	}()
	if article == nil {
		answers := make(chan *sdk.SidecarBytes, 1)
		self.app.GetEvs().ReadHead(self.repoId, path, userFindBytesCallback(func(file *sdk.SidecarBytes, err error) {
			if err != nil {
				file = &sdk.SidecarBytes{Message: err.Error()}
			}
			answers <- file
		}))
		timeout := time.NewTimer(self.readTimeout)
		defer timeout.Stop()
		select {
		case file := <-answers:
			if !file.Ok {
				http.Error(w, "no such page", http.StatusNotFound)
				return
			}
			article = file.Data
		case <-timeout.C:
			http.Error(w, "the article did not come", http.StatusServiceUnavailable)
			return
		}
		if path == userWeb3Article {
			func() {
				self.stateLock.Lock()
				defer self.stateLock.Unlock()
				// a change told of while the read ran leaves nothing kept
				if self.generation == generation {
					self.kept = article
				}
			}()
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(article)
}

// The reader gets article within the hint's bound, and no other after it.
func (self *userWeb3AppServer) shows(ctx context.Context, t testing.TB, reader *userWeb1Browser, site *userWeb1Site, article []byte) {
	t.Helper()
	page := func() ([]byte, error) {
		answer, err := reader.send(ctx, http.MethodGet, site.origin+"/", userWeb1Typed, nil)
		if err != nil {
			return nil, err
		}
		if answer.Status != http.StatusOK {
			return nil, fmt.Errorf("the blog answered %d", answer.Status)
		}
		return answer.Body, nil
	}
	hintCtx, cancel := context.WithTimeout(ctx, userWeb3HintTimeout)
	defer cancel()
	if err := s5Wait(hintCtx, func() error {
		shown, err := page()
		if err == nil && !bytes.Equal(shown, article) {
			err = errors.New("the blog shows another article than the newest")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if shown, err := page(); err != nil || !bytes.Equal(shown, article) {
			t.Fatalf("the blog went back from the newest article (%v)", err)
		}
	}
	const view = "Dana's blog"
	reader.world.closing.Screens().Showed(reader.name, view, string(article))
	reader.world.closing.Screens().Says(reader.name, view, self.canary)
}

// The app's listener as net/http serves one: each Accept is the sdk's.
type userWeb3SdkListener struct {
	listener *sdk.SidecarSocketListener
}

// See net.Listener.
func (self *userWeb3SdkListener) Accept() (net.Conn, error) {
	socket, err := self.listener.Accept(0)
	if err != nil {
		return nil, err
	}
	return &userWeb3SdkConn{socket: socket}, nil
}

// See net.Listener.
func (self *userWeb3SdkListener) Close() error {
	return self.listener.Close()
}

// See net.Listener.
func (self *userWeb3SdkListener) Addr() net.Addr {
	return userWeb3SdkAddr(self.listener.GetAddr())
}

// An address as the sdk words it.
type userWeb3SdkAddr string

// See net.Addr.
func (self userWeb3SdkAddr) Network() string { return "ur" }

// See net.Addr.
func (self userWeb3SdkAddr) String() string { return string(self) }

// One accepted socket of the sdk's as net/http reads and writes a connection.
type userWeb3SdkConn struct {
	socket *sdk.Socket
}

// See net.Conn.
func (self *userWeb3SdkConn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	read, err := self.socket.Read(min(len(b), 65535))
	if read == nil {
		return 0, err
	}
	if err == nil && read.Eof && len(read.Data) == 0 {
		return 0, io.EOF
	}
	return copy(b, read.Data), err
}

// See net.Conn.
func (self *userWeb3SdkConn) Write(b []byte) (int, error) { return self.socket.Write(b) }

// See net.Conn.
func (self *userWeb3SdkConn) Close() error { return self.socket.Close() }

// See net.Conn.
func (self *userWeb3SdkConn) LocalAddr() net.Addr { return userWeb3SdkAddr(self.socket.GetLocalAddr()) }

// See net.Conn.
func (self *userWeb3SdkConn) RemoteAddr() net.Addr {
	return userWeb3SdkAddr(self.socket.GetRemoteAddr())
}

// A deadline in the sdk's milliseconds, 0 for none.
func userWeb3Millis(deadline time.Time) int64 {
	if deadline.IsZero() {
		return 0
	}
	return max(deadline.UnixMilli(), 1)
}

// See net.Conn.
func (self *userWeb3SdkConn) SetDeadline(deadline time.Time) error {
	return self.socket.SetDeadlineMillis(userWeb3Millis(deadline))
}

// See net.Conn.
func (self *userWeb3SdkConn) SetReadDeadline(deadline time.Time) error {
	return self.socket.SetReadDeadlineMillis(userWeb3Millis(deadline))
}

// See net.Conn.
func (self *userWeb3SdkConn) SetWriteDeadline(deadline time.Time) error {
	return self.socket.SetWriteDeadlineMillis(userWeb3Millis(deadline))
}
