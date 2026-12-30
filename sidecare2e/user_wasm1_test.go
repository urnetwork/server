//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// WASM-1 (INTEGRATION.md 10.10; DESIGN-COMPUTE.md §58.7): Dana writes a Go app on her laptop, `ur go run` builds and runs
// it with no Go installed, and it publishes itself. A visitor's Chromium saves a note through the TLS edge and reads it
// back. The same file goes on on her desktop, the laptop closes, and the visitor reads the note at the same address.
//
// The computers are user_web1_world_test.go's, with a ur that has the compiler inside, as a release's has
// (testdata/go_apps/build.sh). The network's storage is hosted, which answers while a computer is closed. A phone in the
// laptop's place runs the same file in its web view, which only the real apps have.

package sidecare2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
)

// The ur of Dana's computers in the cases that build a Go app.
const userGoCompilerEnv = "UR_WASM1_UR"

const (
	// the Go app is the folder of its source, and publishes itself at the host of the same name
	userWasm1Name = "api"
	// the folder beside it that the visitors' note lies in
	userWasm1Folder = "kept"
)

// The scenario's source. Nothing but its own main sets it up.
const userWasm1Source = `// One note for whoever opens this address, kept in the network's own storage.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"

	ur "github.com/urnetwork/sidecar/ur"
)

const notePath = "/` + userWasm1Folder + `/note"

func main() {
	if _, _, err := ur.ReadFile(notePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Fatal("no storage: ", err)
	}
	listener, err := (&ur.ListenConfig{Audience: ur.AudiencePublic}).ListenTls(context.Background(), "tls/443/` + userWasm1Name + `")
	if err != nil {
		log.Fatal("no address: ", err)
	}
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, "<!doctype html><title>Notes</title><p>` + userWasm1Page + `</p>")
	})
	http.HandleFunc("GET /note", func(w http.ResponseWriter, r *http.Request) {
		note, _, err := ur.ReadFile(notePath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Write(note)
	})
	http.HandleFunc("POST /note", func(w http.ResponseWriter, r *http.Request) {
		note, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		_, version, err := ur.ReadFile(notePath)
		if err == nil || errors.Is(err, fs.ErrNotExist) {
			_, err = ur.WriteFile(notePath, note, version)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusCreated)
	})
	fmt.Println("open at", listener.Url())
	log.Fatal(http.Serve(listener, nil))
}
`

// What the app's page says.
const userWasm1Page = "Leave a note for Dana"

// The line that the program prints once it is published.
var userWasm1OpenLine = regexp.MustCompile(`open at (https://\S+)`)

// The API of DESIGN-COMPUTE.md §58.7 on two computers, with a visitor at a real browser.
func TestE2eUserWasm1(t *testing.T) {
	git := requireUserGoCompiler(t)
	settings := defaultUserWeb1Settings()
	// ur go run has the terminal for as long as the Go app runs
	settings.TerminalTimeout = settings.CaseTimeout
	runUserWebWorld(t, newUserVariantRun(t, "WASM-1", userVariantHosted), settings, func(ctx context.Context, t testing.TB, world *userWeb1World) {
		note := world.privacy.Canary("visitor-note")
		_, folder := world.pushUserGoApp(ctx, t, git, userWasm1Name, userWasm1Source)

		terminal := world.Laptop.Terminal(ctx, t, "go", "run", folder)
		site := world.runUserWasm1(ctx, t, terminal)
		visitor := world.openUserWasm1(ctx, t, site)
		if answer := visitor.fetch(t, http.MethodPost, note); answer.Status != http.StatusCreated {
			t.Fatalf("the visitor's note wasn't saved: %d %s\n%s", answer.Status, answer.Body, terminal.screen())
		}
		visitor.reads(ctx, t, note, world.Laptop)
		world.closing.Screens().Showed(visitor.network.name, "the note", note)
		world.closing.Screens().Says(visitor.network.name, "the note", note)

		desktop := world.AddNative(ctx, t, "desktop")
		world.closing.joined(world, desktop)
		desktop.AwaitConfig(ctx, t, world.Phone.app.Core().ConfigFollower().Client().Pin().GetVersion())
		world.openBridge(ctx, t, desktop)
		world.keepUserWasm1On(ctx, t, site, desktop)

		// the lid of the laptop goes down for good, and with it the Go app that its visitor has open
		world.Laptop.Stop()
		if _, err := terminal.End(); err == nil {
			t.Fatal("ur go run ended well with the daemon that ran the Go app")
		}
		world.userGoAppLeft(ctx, t, world.Laptop)
		if world.run.Chaos {
			// the edge that carried the visitor and the storage of the note go too, and come back
			for _, block := range []string{WorldBlockTlsedge, WorldBlockEvs} {
				if err := world.World.Restart(block); err != nil {
					t.Fatal(err)
				}
			}
			world.run.AddFaults(2)
		}
		visitor.reads(ctx, t, note, desktop)
		visitor.checkEdge(t, note, world.Laptop, desktop)
		moved := *site
		moved.native = desktop
		world.checkCertificate(ctx, t, &moved)

		if output, err := desktop.run(ctx, "go", "stop", userWasm1Name); err != nil {
			t.Fatalf("end the Go app on the desktop: %v\n%s", err, output)
		}
		world.userGoAppLeft(ctx, t, desktop)
		world.namesNobody(ctx, t, site)
	})
}

// Gives the case's computers the ur that has the compiler, and answers the computer's git. A machine that has neither
// reports the case as not run.
func requireUserGoCompiler(t *testing.T) string {
	t.Helper()
	binary := os.Getenv(userGoCompilerEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur with the Go compiler inside, built by testdata/go_apps/build.sh, via %s", userGoCompilerEnv)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("not run: requires stock git")
	}
	t.Setenv(nativePublicTlsBinaryEnv, binary)
	return git
}

// Dana makes a repository on her laptop, writes the Go app name into a folder of its clone and pushes it. Answers the
// repository, for clones on her other computers, and the folder.
func (self *userWeb1World) pushUserGoApp(ctx context.Context, t testing.TB, git string, name string, source string) (*userStore1Journey, string) {
	t.Helper()
	made := &sidecar.GitRepositoryView{}
	output, err := self.Laptop.run(ctx, "repo", "create", "Go apps", "--json")
	if err != nil {
		t.Fatalf("make a repository on the laptop: %v\n%s", err, output)
	}
	if err := json.Unmarshal([]byte(output), made); err != nil {
		t.Fatalf("ur repo create answered %q: %v", output, err)
	}
	// the member's list of private names, which the laptop makes with the first repo of one
	self.closing.statements = append(self.closing.statements, "repo_create(secret) by "+self.Laptop.Name, "repo_create by "+self.Laptop.Name)
	repoId, err := sdk.ParseId(made.RepoId.String())
	if err != nil {
		t.Fatal(err)
	}
	journey := &userStore1Journey{world: self.userVariantWorld, run: self.run, git: git, tools: userStore1Tools(t, self.binary), author: "Dana", repoId: repoId}
	journey.awaitRepo(ctx, t, self.Laptop)
	clone := journey.clone(ctx, t, self.Laptop)
	folder := filepath.Join(clone.dir, name)
	if err := os.Mkdir(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for file, content := range map[string]string{"main.go": source, "go.mod": "module app.example/" + name + "\n\ngo 1.27\n"} {
		if err := os.WriteFile(filepath.Join(folder, file), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	clone.run(ctx, t, "add", "--", name)
	clone.run(ctx, t, "commit", "--quiet", "-m", "A note for whoever comes")
	clone.run(ctx, t, "push", "--quiet", "origin", "HEAD:refs/heads/main")
	return journey, folder
}

// Dana answers what `ur go run` asks: that the file may run, that it may use its folder, and who may open its address,
// which her phone approves as any publish. Answers the site once the program says that it is open.
func (self *userWeb1World) runUserWasm1(ctx context.Context, t testing.TB, terminal *userVariantTerminal) *userWeb1Site {
	t.Helper()
	review := terminal.Await("Run it? [y/N] ")
	for _, words := range []string{"publish web addresses", "read and write files in your network's storage"} {
		if !strings.Contains(review, words) {
			t.Fatalf("the review doesn't say that the file can ask to %s: %s", words, review)
		}
	}
	terminal.Answer("yes")
	const answers = ", or Enter to stop] "
	if question := terminal.Await(answers); !strings.Contains(question, userWasm1Name+" wants to use the folder /"+userWasm1Folder+".") {
		t.Fatalf("the Go app asks for something else than its folder: %s", question)
	}
	terminal.Answer("Read and write")
	if question := terminal.Await(answers); !strings.Contains(question, userWasm1Name+" wants to publish "+userWasm1Name+".") {
		t.Fatalf("the Go app asks for something else than its address: %s", question)
	}
	if listeners := self.listeners(ctx, t, 443, userWasm1Name); len(listeners) != 0 {
		t.Fatalf("%v listen at the address before Dana said who may open it", listeners)
	}
	terminal.Answer("Anybody")
	terminal.Await("waits for your approval of ")
	self.approves(ctx, t, userWasm1Name, sidecar.TlsPublishAudiencePublic)
	self.awaitCertificate(ctx, t, self.Laptop.Name, self.Laptop.Binding.SidecarId, terminal.done, func() string {
		return terminal.screen() + "\n" + self.Laptop.recentLogs()
	})
	terminal.Await("open at https://")
	origin := ""
	if err := s5Wait(ctx, func() error {
		named := userWasm1OpenLine.FindStringSubmatch(terminal.screen())
		if named == nil {
			return errors.New("the program's line isn't whole yet")
		}
		origin = named[1]
		return nil
	}); err != nil {
		t.Fatalf("%v\n%s", err, terminal.screen())
	}
	published, err := url.Parse(origin)
	if err != nil || !strings.HasPrefix(published.Host, userWasm1Name+".") || !strings.HasSuffix(published.Host, "."+self.World.HostsSettings().TlsEdgeRoot) {
		t.Fatalf("the Go app was published at %q (%v)", origin, err)
	}
	self.userGoAppJoined(ctx, t, self.Laptop)
	self.closing.published(self.Laptop.Name)
	return &userWeb1Site{native: self.Laptop, host: userWasm1Name, port: 443, serverName: published.Host, origin: origin, words: terminal.screen()}
}

// "Keep running on" at the laptop's terminal: the same file starts on the other computer and publishes the same name
// from there, by the one yes to its start.
func (self *userWeb1World) keepUserWasm1On(ctx context.Context, t testing.TB, site *userWeb1Site, native *userVariantNative) {
	t.Helper()
	deviceId := native.Binding.SidecarId
	if err := s5Wait(ctx, func() error {
		places, err := self.Laptop.run(ctx, "go", "run-on", userWasm1Name)
		if err != nil {
			return err
		}
		for _, line := range strings.Split(places, "\n") {
			if strings.Contains(line, deviceId.String()) && strings.HasSuffix(strings.TrimSpace(line), "online") {
				return nil
			}
		}
		return fmt.Errorf("the %s isn't among the computers that can run it: %s", native.Name, places)
	}); err != nil {
		t.Fatal(err)
	}
	terminal := self.Laptop.Terminal(ctx, t, "go", "run-on", userWasm1Name, deviceId.String())
	if question := terminal.Await("[y/N] "); !strings.Contains(question, "This also lets it publish "+site.serverName+" from there.") {
		t.Fatalf("the question doesn't say that the %s publishes the address: %s", native.Name, question)
	}
	terminal.Answer("yes")
	self.awaitCertificate(ctx, t, native.Name, deviceId, terminal.done, func() string {
		return terminal.screen() + "\n" + native.recentLogs()
	})
	if words := terminal.Finish(); !strings.Contains(words, userWasm1Name+" runs on ") {
		t.Fatalf("ur go run-on doesn't say that it runs: %s", words)
	}
	if err := s5Wait(ctx, func() error {
		for _, listener := range self.listeners(ctx, t, site.port, site.host) {
			if listener == deviceId {
				return nil
			}
		}
		return fmt.Errorf("the %s doesn't listen at %s", native.Name, site.serverName)
	}); err != nil {
		t.Fatalf("%v\n%s", err, native.recentLogs())
	}
	self.userGoAppJoined(ctx, t, native)
	self.closing.published(native.Name)
}

// The Go app that runs on native is a sidecar of its own in Dana's network (DESIGN-COMPUTE.md §58.6): native signed a key for
// it, let it into its repo, and it joined by that key. The close knows it by its computer's name from here on.
func (self *userWeb1World) userGoAppJoined(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	self.userGoAppJoinedAs(ctx, t, native, userGoAppOn(native))
	joined := len(self.closing.statements) - 1
	self.closing.statements = slices.Insert(self.closing.statements, joined, "delegation by "+native.Name, "repo_grant by "+native.Name)
}

// The same for a Go app that native starts once more, by the key and with the repo that it has already: a new sidecar, which
// the close knows as name.
func (self *userWeb1World) userGoAppJoinedAs(ctx context.Context, t testing.TB, native *userVariantNative, name string) {
	t.Helper()
	phone := self.Phone.app.Core()
	client := phone.ConfigFollower().Client()
	if err := client.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	known := []sidecar.Id{phone.Identity().SidecarId, self.Laptop.Binding.SidecarId, self.Owner.Sidecar().Identity().SidecarId}
	joined := []sidecar.Id{}
	for _, id := range client.State().SidecarIds() {
		if self.closing.deviceNames[id] == "" && !slices.Contains(known, id) {
			joined = append(joined, id)
		}
	}
	if len(joined) != 1 {
		t.Fatalf("the Go app on the %s joined as %v", native.Name, joined)
	}
	self.closing.deviceNames[joined[0]] = name
	self.closing.statements = append(self.closing.statements, "sidecar_admit by "+caseDelegationSigner)
}

// The end of the Go app on native ends its sidecar too, which says so itself. A device that had begun to talk to it hears
// no more of it.
func (self *userWeb1World) userGoAppLeft(ctx context.Context, t testing.TB, native *userVariantNative) {
	t.Helper()
	self.userGoAppLeftAs(ctx, t, native, userGoAppOn(native))
}

// The same for the Go app that the close knows as name.
func (self *userWeb1World) userGoAppLeftAs(ctx context.Context, t testing.TB, native *userVariantNative, name string) {
	t.Helper()
	client := self.Phone.app.Core().ConfigFollower().Client()
	sidecarId := sidecar.Id{}
	if err := s5Wait(ctx, func() error {
		if err := client.CatchUp(ctx); err != nil {
			return err
		}
		for id, each := range self.closing.deviceNames {
			if each != name {
				continue
			}
			if client.State().SidecarRow(id).GetRevokedAt() == 0 {
				return fmt.Errorf("%s is still in the network", name)
			}
			sidecarId = id
			return nil
		}
		return fmt.Errorf("%s never joined", name)
	}); err != nil {
		t.Fatalf("%v\n%s", err, native.recentLogs())
	}
	self.closing.statements = append(self.closing.statements, "sidecar_revoke by "+name)
	var clientId server.Id
	server.Db(ctx, func(conn server.PgConn) {
		server.Raise(conn.QueryRow(ctx, `SELECT client_id FROM sidecar_identity_binding WHERE sidecar_id = $1`, server.Id(sidecarId)).Scan(&clientId))
	})
	for _, end := range [][2]string{
		{"a device was still opening a session with " + name, `\[tls\]` + caseRedisId + ` client c=false ` + clientId.String() + caseHandshakeUnanswered},
		{"a device still had something to send " + name, `\[s\]` + caseRedisId + `->\[\]\.\.\.` + clientId.String() + ` s\([0-9a-f-]+\) exit could not create contract\.$`},
	} {
		// the phone, the first device and the other computer, at most twice each
		if err := self.closing.Surprises().Expect(end[0], sidecartest.CaseSurpriseError, end[1], 0, 6); err != nil {
			t.Fatal(err)
		}
	}
}

// What the close calls the sidecar of the Go app on native.
func userGoAppOn(native *userVariantNative) string {
	return "the Go app on the " + native.Name
}

// A visitor of the Go app at a real browser, whose connections the case holds to what the edge carried.
type userWasm1Visitor struct {
	world     *userWeb1World
	site      *userWeb1Site
	network   *userWeb1Browser
	chromium  *siteBrowser
	sessionId string

	stateLock sync.Mutex
	conns     []*userWeb1Conn
}

// Opens the site's page in Chromium, which reaches the edge by the world's lb and nothing else.
func (self *userWeb1World) openUserWasm1(ctx context.Context, t testing.TB, site *userWeb1Site) *userWasm1Visitor {
	t.Helper()
	visitor := &userWasm1Visitor{world: self, site: site, network: self.browser(t, "the visitor")}
	// Chromium is to take what the world's authority issues, so the second computer's certificate too
	var issuer *x509.Certificate
	if err := s5Wait(ctx, func() error {
		conn, _, err := visitor.network.handshake(ctx, site.serverName, site.port, &tls.Config{NextProtos: []string{"http/1.1"}})
		if err != nil {
			return err
		}
		defer conn.Close()
		issuer = conn.ConnectionState().VerifiedChains[0][1]
		return nil
	}); err != nil {
		t.Fatalf("the visitor reaches no site: %v\n%s", err, self.Laptop.recentLogs())
	}
	if leaf := self.checkCertificate(ctx, t, site); !leaf.Equal(visitor.network.shown()) {
		t.Fatal("the visitor was shown another certificate than the laptop's own")
	}
	visitor.chromium = startSiteBrowserOver(t, func(string) (net.Conn, error) {
		conn, err := visitor.network.dial(ctx, site.port)
		if err != nil {
			return nil, err
		}
		visitor.stateLock.Lock()
		defer visitor.stateLock.Unlock()
		visitor.conns = append(visitor.conns, conn)
		return conn, nil
	}, issuer, self.settings.CaseTimeout, net.JoinHostPort(site.serverName, strconv.Itoa(site.port)))
	var target struct{ TargetId string }
	visitor.chromium.call(t, "", "Target.createTarget", map[string]string{"url": "about:blank"}, &target)
	var session struct{ SessionId string }
	visitor.chromium.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetId, "flatten": true}, &session)
	visitor.sessionId = session.SessionId
	var navigation struct{ ErrorText string }
	visitor.chromium.call(t, visitor.sessionId, "Page.navigate", map[string]string{"url": site.origin + "/"}, &navigation)
	if navigation.ErrorText != "" {
		t.Fatalf("Chromium didn't open the site: %s\n%s", navigation.ErrorText, self.Laptop.recentLogs())
	}
	shown := ""
	// the navigation answers with the page's first bytes, before its body is read
	visitor.evaluate(t, `(async () => {
		while (document.readyState !== "complete") await new Promise((resolve) => setTimeout(resolve, 20));
		return document.body.innerText;
	})()`, &shown)
	if strings.TrimSpace(shown) != userWasm1Page {
		t.Fatalf("Chromium shows %q, not the Go app's page\n%s", shown, self.Laptop.recentLogs())
	}
	return visitor
}

// Runs a script in the page and takes its answer.
func (self *userWasm1Visitor) evaluate(t testing.TB, expression string, result any) {
	t.Helper()
	var reply struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails json.RawMessage
	}
	self.chromium.call(t, self.sessionId, "Runtime.evaluate", map[string]any{"expression": expression, "awaitPromise": true, "returnByValue": true}, &reply)
	if len(reply.ExceptionDetails) != 0 {
		t.Fatalf("the visitor's page: %s", reply.ExceptionDetails)
	}
	if err := json.Unmarshal(reply.Result.Value, result); err != nil {
		t.Fatalf("the visitor's page answered %s: %v", reply.Result.Value, err)
	}
}

// What the API answered the page. Status is 0 where no answer came.
type userWasm1Answer struct {
	Status int
	Body   string
}

// Asks the API for the note, or saves one, from the page that the visitor has open.
func (self *userWasm1Visitor) fetch(t testing.TB, method string, note string) *userWasm1Answer {
	t.Helper()
	options := map[string]string{"method": method, "cache": "no-store"}
	if method == http.MethodPost {
		options["body"] = note
	}
	words, err := json.Marshal(options)
	if err != nil {
		t.Fatal(err)
	}
	answer := &userWasm1Answer{}
	self.evaluate(t, `fetch('/note', `+string(words)+`).then(
		async answer => ({Status: answer.status, Body: await answer.text()}),
		failure => ({Status: 0, Body: String(failure)}))`, answer)
	return answer
}

// Reads the note at the site's address, from native once the devices before it are gone.
func (self *userWasm1Visitor) reads(ctx context.Context, t testing.TB, note string, native *userVariantNative) {
	t.Helper()
	if err := s5Wait(ctx, func() error {
		if answer := self.fetch(t, http.MethodGet, ""); answer.Status != http.StatusOK || answer.Body != note {
			return fmt.Errorf("the visitor read %d %q", answer.Status, answer.Body)
		}
		return nil
	}); err != nil {
		t.Fatalf("the note from the %s: %v\n%s", native.Name, err, native.recentLogs())
	}
}

// Each of the visitor's connections was one stream of the edge's to one of natives, which each had one: the edge passed
// its bytes on as they came, and could read neither the note nor any HTTP in them.
func (self *userWasm1Visitor) checkEdge(t testing.TB, note string, natives ...*userVariantNative) {
	t.Helper()
	self.stateLock.Lock()
	conns := append([]*userWeb1Conn(nil), self.conns...)
	self.stateLock.Unlock()
	clientIdServed := map[sidecar.Id]bool{}
	for _, conn := range conns {
		up, _ := conn.wire.both()
		if wire := self.world.edge.find(up); wire != nil {
			clientIdServed[wire.listener] = true
		}
	}
	for _, native := range natives {
		if !clientIdServed[native.Binding.ClientId] {
			t.Errorf("none of the visitor's %d connections went to the %s", len(conns), native.Name)
		}
	}
	for _, wire := range self.world.edge.all() {
		up, down := wire.both()
		for _, readable := range []string{note, "HTTP/1.1", "/note", userWasm1Page} {
			if bytes.Contains(up, []byte(readable)) || bytes.Contains(down, []byte(readable)) {
				t.Errorf("the edge could read %q", readable)
			}
		}
	}
}
