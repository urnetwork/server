//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// ur.io's page on a stack (INTEGRATION.md 10.8's Node leg): a browser of the person's under Node, whose tabs run the
// page's own client, the key origin's frame and its Worker with the page's Go build (testdata/page). It reaches the
// variant world's services through the world's front as a device of its own name, and the key origin through ur.io's own
// Nginx rules. A test does what the person does and reads what the page shows:
//
//	page := newSitePage(ctx, t, world, DefaultSitePageSettings())
//	page.SignIn(ctx, address, password)
//	page.Open(ctx, "tab")
//	page.Enroll(ctx, "tab")
//	page.ApproveOn(ctx, "tab", world.Laptop)
//
// The run needs UR_E2E_PAGE (container/README.md).

package sidecare2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The folder of the page's inputs: sidecar.ur.io, sidecar.wasm on the sidecar_page leg, wasm_exec.js, fake_indexeddb.mjs,
// and ur.io's nginx.conf.j2 and mime.types.
const sitePageInputEnv = "UR_E2E_PAGE"

// The origins a protected page runs on, which its client and its passkeys name.
const (
	sitePageOrigin    = "https://ur.io"
	sitePageKeyOrigin = "https://sidecar.ur.io"
)

// What a case sets of the browser that opens ur.io's page.
type sitePageSettings struct {
	// The browser's name as a device, in the front's log and faults.
	Name string
	// Where ur.io's Nginx serves the key origin.
	Address string
	// A folder with the key origin's four files to serve in place of the ones staged here, such as a promotion's.
	KeyOrigin string
	// The script the page's local model answers by, in the build that asks the test for it (testdata/page/testbuild), and the
	// authorities that build trusts beyond the exits. Nil opens the page as a release builds it.
	Model *computetest.ScriptedModel
	Roots []byte
	// The release that build stands for, whose policy and featured skills it reads; nil for one that carries neither.
	Release *sitePageRelease
	// In that build, the room the browser keeps files' names in, in place of its 32 MiB. Zero leaves it.
	NamesByteCount int64
	// How long one request may take, a tab's opening among them: it compiles the page's whole build.
	ReplyTimeout time.Duration
	// How long a state the page polls for may take, and how often it asks, as MemberProvider does while it waits.
	StateTimeout  time.Duration
	StateInterval time.Duration
	// The last lines of the browser's console a failure shows.
	ConsoleMaxCount int
}

// The values the page runs with.
func DefaultSitePageSettings() *sitePageSettings {
	return &sitePageSettings{Name: "browser", Address: "127.0.0.31:8081", ReplyTimeout: 90 * time.Second, StateTimeout: 90 * time.Second,
		StateInterval: 250 * time.Millisecond, ConsoleMaxCount: 80}
}

// An answer of the page Worker to the page, whatever its outcome.
type sitePageReply struct {
	Ok        bool               `json:"ok"`
	Code      string             `json:"code"`
	Message   string             `json:"message"`
	Admission *sitePageAdmission `json:"admission"`
	SignOut   *sitePageSignOut   `json:"sign_out"`
	// How the key origin's own sheet ended, which is all the page hears of it.
	Sheet *struct {
		Outcome string `json:"outcome"`
	} `json:"sheet"`
	// Of a Press, and no part of what the page was told: what stood in front of the person at each press, and how often
	// they touched the browser's passkey.
	Shown   []*sitePageSheet `json:"shown"`
	Touches int              `json:"touches"`

	raw json.RawMessage
}

// What stands on the key origin's sheet over the page, or in a window of its own, with no field's value.
type sitePageSheet struct {
	Words  string `json:"words"`
	Fields []struct {
		Type     string `json:"type"`
		Masked   bool   `json:"masked"`
		Filled   bool   `json:"filled"`
		Checked  bool   `json:"checked"`
		Disabled bool   `json:"disabled"`
	} `json:"fields"`
	Buttons []string `json:"buttons"`
}

// What the person read, of all the sheets that came.
func (self *sitePageReply) read() string {
	words := []string{}
	for _, sheet := range self.Shown {
		words = append(words, sheet.Words)
	}
	return strings.Join(words, "\n")
}

// Reads the reply's other fields into value.
func (self *sitePageReply) into(t testing.TB, value any) {
	t.Helper()
	if err := json.Unmarshal(self.raw, value); err != nil {
		t.Fatalf("the page's reply %s: %v", self.raw, err)
	}
}

// The device a sign-out took out of the network.
type sitePageSignOut struct {
	SidecarId string `json:"sidecar_id"`
}

// What the page shows of its own admission.
type sitePageAdmission struct {
	State         string `json:"state"`
	SidecarId     string `json:"sidecar_id"`
	SafetyNumber  string `json:"safety_number"`
	VaultId       string `json:"vault_id"`
	RequestedMode string `json:"requested_mode"`
	Mode          string `json:"mode"`
	// Whether the network was started, while the browser waits: "absent" until somebody did.
	NetworkStart string `json:"network_start"`
	// The stores of its Community network a waiting browser may join.
	Stores []*sitePageStore `json:"stores"`
}

// A store another device holds, as the page shows it: the number the person compares, and whether they said it is the
// same.
type sitePageStore struct {
	Number    string `json:"number"`
	Confirmed bool   `json:"confirmed"`
}

// What a tab shows once its frame answered.
type sitePageHello struct {
	NetworkId           string `json:"network_id"`
	Persisted           bool   `json:"persisted"`
	MayStart            bool   `json:"may_start"`
	State               string `json:"state"`
	MemberDevice        bool   `json:"member_device"`
	BrowserStorageClear bool   `json:"browser_storage_may_clear"`
}

// One event of the page's own Harness, as a tab hears it.
type sitePageEvent struct {
	Tab   string
	Agent string
	Type  string
	Raw   json.RawMessage
}

// What the browser keeps for the key origin.
type sitePageStorage struct {
	Databases []struct {
		Name   string
		Stores []struct {
			Name    string
			Records []struct {
				Key         string
				Kind        string
				Extractable bool
			}
		}
	}
}

// ur.io's page in a real browser, which a script on its standard input and output drives.
type sitePage struct {
	settings *sitePageSettings
	world    *userVariantWorld
	// ur.io's Nginx, which serves the key origin
	site *siteServer
	// The origins of the services it may reach, staged in the key origin's loader.
	Config struct {
		Origins    []string          `json:"origins"`
		Urls       map[string]string `json:"urls"`
		WasmSha256 string            `json:"wasm_sha256"`
	}
	// The session ur.io's page signed in with.
	Session string
	// The browser's folder: its key origin's private file system in files/, and what the person picks or saves beside it.
	work string

	stdin io.WriteCloser
	done  chan struct{}
	// one line to the browser at a time. The browser reads no further while its output waits to be read, and its reader
	// takes stateLock, so nothing writes while it holds that
	writeLock sync.Mutex

	stateLock sync.Mutex
	asked     int
	waiting   map[int]chan *sitePageLine
	changed   chan struct{}
	events    []*sitePageEvent
	// each message the key origin sent the page, and what the browser refused
	shown   [][]byte
	refused []string
	console []string
	// what the browser sent the services to show who it is, which the page may never see
	credentials map[string]bool
	exit        error
	// the model's calls under way, each by its Worker and its number there
	calls map[[2]int]context.CancelFunc
}

// One line the browser prints.
type sitePageLine struct {
	Id     int
	Reply  json.RawMessage
	Error  string
	Ready  bool
	Config json.RawMessage
	Event  *struct {
		Tab   string
		Value json.RawMessage
	}
	Wire *struct {
		Tab  string
		To   string
		Data json.RawMessage
	}
	Model   *sitePageModelAsk
	Refused string
	Console string
}

// What a page Worker's local model asks its script: one call, that the call was left, or that the Worker is gone.
type sitePageModelAsk struct {
	Worker  int
	Call    int
	Request json.RawMessage
	Left    bool
	Gone    bool
}

// A bearer or DPoP proof in a request's head.
var sitePageCredentialHeader = regexp.MustCompile(`(?mi)^(?:Authorization|DPoP): (?:Bearer |DPoP )?(\S+)`)

// Stages the key origin for the world's services, serves it, and starts the person's browser with no tab open.
func newSitePage(ctx context.Context, t testing.TB, world *userVariantWorld, settings *sitePageSettings) *sitePage {
	t.Helper()
	inputs := os.Getenv(sitePageInputEnv)
	if inputs == "" {
		t.Skipf("not run: requires the page's build and scripts via %s (container/README.md)", sitePageInputEnv)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("not run: node, the browser's stand-in, is not on this machine: %v", err)
	}
	recipe, err := filepath.Abs(filepath.Join("testdata", "page"))
	if err != nil {
		t.Fatal(err)
	}
	work, err := os.MkdirTemp("", "ur-page-")
	if err != nil {
		t.Fatal(err)
	}
	userVariantCleanup(t, func() { os.RemoveAll(work) })
	keyOrigin := settings.KeyOrigin
	if keyOrigin == "" {
		keyOrigin = filepath.Join(work, "v1")
		stageSitePage(ctx, t, inputs, settings.wasm(inputs), keyOrigin)
	}
	site := &siteServer{Rules: inputs, Address: settings.Address, KeyOrigin: keyOrigin}
	site.serve(t)

	self := &sitePage{settings: settings, world: world, site: site, work: work, done: make(chan struct{}), waiting: map[int]chan *sitePageLine{}, changed: make(chan struct{}),
		credentials: map[string]bool{}, calls: map[[2]int]context.CancelFunc{}}
	host := map[string]any{"page_origin": sitePageOrigin, "key_origin": sitePageKeyOrigin, "address": settings.Address, "work": work,
		"client": filepath.Join(inputs, "sidecar.ur.io", "client", "sidecar-client.js"), "indexed_db": filepath.Join(inputs, "fake_indexeddb.mjs"),
		"files": filepath.Join(inputs, "files")}
	if settings.Model != nil {
		device, err := settings.Model.Capabilities(ctx)
		if err != nil {
			t.Fatal(err)
		}
		test := map[string]any{"device": device, "roots": string(settings.Roots), "names": settings.NamesByteCount}
		if settings.Release != nil {
			test["release"] = settings.Release
		}
		host["test"] = test
	}
	chosen, err := json.Marshal(host)
	if err != nil {
		t.Fatal(err)
	}
	// V8's optimizer gives up on the page build's largest function under Node, and takes the process with it
	command := exec.CommandContext(context.WithoutCancel(t.Context()), node, "--liftoff-only", filepath.Join(recipe, "host.mjs"), string(chosen))
	command.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + work, "TMPDIR=" + work, "NODE_USE_ENV_PROXY=1",
		"HTTPS_PROXY=" + world.Ingress.proxyFor(t, settings.Name), "NODE_EXTRA_CA_CERTS=" + world.Ingress.RootPath}
	if self.stdin, err = command.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	stderr := &bytes.Buffer{}
	command.Stderr = stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan *sitePageLine, 1)
	go func() {
		defer close(self.done)
		self.read(stdout, ready)
		err := command.Wait()
		self.stateLock.Lock()
		self.exit = errors.Join(err, errors.New(stderr.String()))
		self.stateLock.Unlock()
	}()
	userVariantCleanup(t, func() {
		_ = self.write([]byte(`{"end":true}`))
		self.stdin.Close()
		select {
		case <-self.done:
		case <-time.After(settings.ReplyTimeout):
			command.Process.Kill()
			<-self.done
			t.Errorf("the browser did not end by itself")
		}
		if t.Failed() {
			t.Logf("the browser:\n%s", self.diagnosis())
		}
	})
	if caseCloseRunning.Load() != nil {
		// what the person's browser shows on its console is no place for their words either
		world.World.T3().Net().Capture().AddSource(func() []*sidecartest.PrivacyItem {
			self.stateLock.Lock()
			defer self.stateLock.Unlock()
			return []*sidecartest.PrivacyItem{{Class: sidecartest.PrivacyClassLog, Name: "the browser's console", Body: []byte(strings.Join(self.console, "\n"))}}
		})
	}
	select {
	case line := <-ready:
		if err := json.Unmarshal(line.Config, &self.Config); err != nil {
			t.Fatal(err)
		}
	case <-self.done:
		t.Fatalf("the browser did not start: %s", self.diagnosis())
	case <-ctx.Done():
		t.Fatalf("the browser did not start: %v", ctx.Err())
	}
	return self
}

// Publishes a signed policy in ur.io's tree, from which the key origin serves it to the page's Worker. A device that finds
// a policy asks for its signature next, so the signature goes first.
func (self *sitePage) PublishPolicy(t testing.TB, signed *computetest.FakeSignedPolicy) {
	t.Helper()
	const place = "compute/policy/v1/"
	self.site.publish(t, place+sidecar.ComputePolicySignatureFileName(signed.Version), signed.Signature)
	self.site.publish(t, place+sidecar.ComputePolicyFileName(signed.Version), signed.Document)
}

// The page's Go build: the release's, or the one that asks the test for its model.
func (self *sitePageSettings) wasm(inputs string) string {
	if self.Model != nil {
		return filepath.Join(inputs, "test", "sidecar.wasm")
	}
	return filepath.Join(inputs, "sidecar.wasm")
}

// The key origin's four files for the world's host table, as a release stages them.
func stageSitePage(ctx context.Context, t testing.TB, inputs string, wasm string, output string) {
	t.Helper()
	build, err := os.ReadFile(wasm)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkSitePageBuild(build); err != nil {
		t.Fatalf("%s: %v", wasm, err)
	}
	recipe, err := filepath.Abs(filepath.Join("testdata", "page", "stage.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	table, err := filepath.Abs(filepath.Join("testdata", "store5", "api_hosts_v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if output, err := exec.CommandContext(ctx, "node", recipe, inputs, wasm, table, output).CombinedOutput(); err != nil {
		t.Fatalf("stage the key origin: %v\n%s", err, output)
	}
}

// Has the front keep what this browser sends to show who it is. Give it to the world's settings before the world.
func (self *sitePageSettings) keepCredentials(settings *userVariantSettings) func(page *sitePage) {
	kept := &sync.Map{}
	settings.Ingress.Tee = func(device string, head []byte, _ []byte) {
		if device != self.Name {
			return
		}
		for _, found := range sitePageCredentialHeader.FindAllSubmatch(head, -1) {
			kept.Store(string(found[1]), true)
		}
	}
	return func(page *sitePage) {
		kept.Range(func(credential any, _ any) bool {
			page.credentials[credential.(string)] = true
			return true
		})
	}
}

// Reads the browser's lines until its output ends: answers to who asked, and its console and its calls for a model
// besides.
func (self *sitePage) read(stdout io.Reader, ready chan<- *sitePageLine) {
	lines := bufio.NewReader(stdout)
	for {
		text, err := lines.ReadBytes('\n')
		if err != nil {
			return
		}
		line := &sitePageLine{}
		if err := json.Unmarshal(text, line); err != nil {
			line = &sitePageLine{Console: string(text)}
		}
		self.stateLock.Lock()
		switch {
		case line.Ready:
			ready <- line
		case line.Id != 0:
			if waiting := self.waiting[line.Id]; waiting != nil {
				delete(self.waiting, line.Id)
				waiting <- line
			}
		case line.Event != nil:
			event := &sitePageEvent{Tab: line.Event.Tab, Raw: line.Event.Value}
			_ = json.Unmarshal(line.Event.Value, event)
			self.events = append(self.events, event)
		case line.Wire != nil:
			if line.Wire.To == "page" {
				self.shown = append(self.shown, line.Wire.Data)
			}
		case line.Model != nil:
			self.askModelWithLock(line.Model)
		case line.Refused != "":
			self.refused = append(self.refused, line.Refused)
		default:
			self.console = append(self.console, line.Console)
		}
		close(self.changed)
		self.changed = make(chan struct{})
		self.stateLock.Unlock()
	}
}

// Answers one call of a page Worker's local model from the script, or ends the calls a Worker left.
func (self *sitePage) askModelWithLock(asked *sitePageModelAsk) {
	if asked.Left || asked.Gone {
		for key, cancel := range self.calls {
			if key[0] == asked.Worker && (asked.Gone || key[1] == asked.Call) {
				cancel()
				delete(self.calls, key)
			}
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	self.calls[[2]int{asked.Worker, asked.Call}] = cancel
	send := func(line map[string]any) {
		encoded, err := json.Marshal(line)
		if err != nil {
			encoded = []byte(`{"error":{"code":"engine_failed","message":"the script's answer does not encode"}}`)
		}
		text, _ := json.Marshal(map[string]any{"model": map[string]any{"worker": asked.Worker, "call": asked.Call, "line": string(encoded)}})
		// the browser may have ended, which its reader tells
		_ = self.write(text)
	}
	go func() {
		call := &sidecar.InferCall{}
		if err := json.Unmarshal(asked.Request, call); err != nil {
			send(map[string]any{"error": &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: err.Error()}})
			return
		}
		err := self.settings.Model.Generate(ctx, call, func(event *sidecar.InferEvent) { send(map[string]any{"event": event}) })
		if err == nil {
			send(map[string]any{"end": true})
			return
		}
		refused := &sidecar.InferError{}
		if !errors.As(err, &refused) {
			refused = &sidecar.InferError{Code: sidecar.InferErrorEngineFailed, Message: err.Error()}
		}
		send(map[string]any{"error": refused})
	}()
}

// The end of what the browser said, for a failure.
func (self *sitePage) diagnosis() string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	console := self.console[max(0, len(self.console)-self.settings.ConsoleMaxCount):]
	shown := []string{}
	for _, message := range self.shown[max(0, len(self.shown)-12):] {
		shown = append(shown, fmt.Sprintf("%.600s", message))
	}
	events := []string{}
	for _, event := range self.events[max(0, len(self.events)-12):] {
		events = append(events, fmt.Sprintf("%s %.600s", event.Tab, event.Raw))
	}
	return fmt.Sprintf("refused: %q\nconsole:\n%s\nthe bot's model read:\n%s\nlast events:\n%s\nlast shown:\n%s\nended: %v\ncalls:\n%s", self.refused, strings.Join(console, "\n"),
		self.told(4), strings.Join(events, "\n"), strings.Join(shown, "\n"), self.exit, self.world.recentCalls(self.settings.Name))
}

// Writes the browser one line. The caller holds no lock.
func (self *sitePage) write(line []byte) error {
	self.writeLock.Lock()
	defer self.writeLock.Unlock()
	_, err := self.stdin.Write(append(line, '\n'))
	return err
}

// Sends the browser one request and answers its reply.
func (self *sitePage) ask(ctx context.Context, request map[string]any) (json.RawMessage, error) {
	answer := make(chan *sitePageLine, 1)
	func() {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.asked += 1
		request["id"] = self.asked
		request["sign_in"] = self.Session
		self.waiting[self.asked] = answer
	}()
	text, err := json.Marshal(request)
	if err == nil {
		err = self.write(text)
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, self.settings.ReplyTimeout)
	defer cancel()
	select {
	case line := <-answer:
		if line.Error != "" {
			return nil, errors.New(line.Error)
		}
		return line.Reply, nil
	case <-self.done:
		return nil, errors.New("the browser ended")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Asks the page, which must answer.
func (self *sitePage) mustAsk(ctx context.Context, t testing.TB, what string, request map[string]any) json.RawMessage {
	t.Helper()
	reply, err := self.ask(ctx, request)
	if err != nil {
		t.Fatalf("%s in the browser: %v\n%s", what, err, self.diagnosis())
	}
	return reply
}

// Opens ur.io/app in a tab, whose page frames the key origin for the person who is signed in: the frame takes the page's
// session at its hello and asks api whose it is (loader.js's signedInPerson).
func (self *sitePage) Open(ctx context.Context, t testing.TB, tab string) *sitePageHello {
	t.Helper()
	opened := struct {
		Ok    bool
		Code  string
		Hello *sitePageHello
		Frame string
	}{}
	reply := self.mustAsk(ctx, t, "open "+tab, map[string]any{"tab": tab, "open": self.world.NetworkId().String()})
	if err := json.Unmarshal(reply, &opened); err != nil || !opened.Ok || opened.Hello == nil {
		t.Fatalf("%s did not open: %s (%v)\n%s", tab, reply, err, self.diagnosis())
	}
	if opened.Frame != sitePageKeyOrigin+"/v1/" || opened.Hello.NetworkId != self.world.NetworkId().String() {
		t.Fatalf("%s frames %q for the network %s", tab, opened.Frame, opened.Hello.NetworkId)
	}
	return opened.Hello
}

// Closes a tab, or with crash ends it with no word to its page or Worker.
func (self *sitePage) Close(ctx context.Context, t testing.TB, tab string, crash bool) {
	t.Helper()
	how := "close"
	if crash {
		how = "crash"
	}
	self.mustAsk(ctx, t, how+" "+tab, map[string]any{"tab": tab, "close": how})
}

// The key origin's next release is out: a Worker made from here on carries its policy, and one that runs keeps its own.
func (self *sitePage) Promote(ctx context.Context, t testing.TB, release *sitePageRelease) {
	t.Helper()
	self.mustAsk(ctx, t, "the next release", map[string]any{"release": release})
}

// One operation of the page Worker, as the page's views ask for it.
func (self *sitePage) Request(ctx context.Context, t testing.TB, tab string, operation string, fields map[string]any) *sitePageReply {
	t.Helper()
	return self.reply(t, operation, self.mustAsk(ctx, t, operation, map[string]any{"tab": tab, "op": operation, "fields": fields}))
}

// One method of the page's client.
func (self *sitePage) Call(ctx context.Context, t testing.TB, tab string, method string, arguments ...any) *sitePageReply {
	t.Helper()
	return self.reply(t, method, self.mustAsk(ctx, t, method, map[string]any{"tab": tab, "call": method, "args": arguments}))
}

// One method of the page's client that has the key origin ask the person in its own sheets (DESIGN.md §18.8, owner decision
// 1441). They press each of presses in its turn once they have read what stands there, and the last again where a sheet asks
// for it again. A request that is refused before anybody is asked shows no sheet.
func (self *sitePage) Press(ctx context.Context, t testing.TB, tab string, method string, presses []string, arguments ...any) *sitePageReply {
	t.Helper()
	return self.reply(t, method, self.mustAsk(ctx, t, method, map[string]any{"tab": tab, "call": method, "args": arguments, "presses": presses}))
}

// One request of the page's client that has the key origin ask the person in its own sheets, as Press.
func (self *sitePage) PressRequest(ctx context.Context, t testing.TB, tab string, operation string, fields map[string]any, presses []string) *sitePageReply {
	t.Helper()
	return self.reply(t, operation, self.mustAsk(ctx, t, operation, map[string]any{"tab": tab, "op": operation, "fields": fields, "presses": presses}))
}

// The person presses on the key origin's sheet that something they did on a screen brings: an act of a view is answered before
// its sheet comes, so no request waits for one as PressRequest's does. The answer is what they read there.
func (self *sitePage) PressSheet(ctx context.Context, t testing.TB, tab string, press string) *sitePageSheet {
	t.Helper()
	return self.sheet(ctx, t, tab, map[string]any{"press": press})
}

// What stands on the key origin's sheet over tab, with no words where none lies there.
func (self *sitePage) Sheet(ctx context.Context, t testing.TB, tab string) *sitePageSheet {
	t.Helper()
	return self.sheet(ctx, t, tab, map[string]any{})
}

func (self *sitePage) sheet(ctx context.Context, t testing.TB, tab string, act map[string]any) *sitePageSheet {
	t.Helper()
	reply := self.reply(t, "the sheet", self.mustAsk(ctx, t, "the sheet", map[string]any{"tab": tab, "sheet": act}))
	if len(reply.Shown) != 1 || reply.Shown[0] == nil {
		t.Fatalf("%s shows no sheet to press on: %s\n%s", tab, reply.raw, self.diagnosis())
	}
	return reply.Shown[0]
}

// The person says that the store of number is the one that the device which holds it shows. They say so in the key origin's
// sheet, which has the number and the device from the Worker. A yes of the page's own is refused.
func (self *sitePage) MatchStore(ctx context.Context, t testing.TB, tab string, number string, holder sidecar.Id) {
	t.Helper()
	if reply := self.Request(ctx, t, tab, "store_join", map[string]any{"safety_number": number, "decision": "same"}); reply.Ok {
		t.Fatalf("%s takes a store on the page's own word: %s", tab, reply.raw)
	}
	said := self.Press(ctx, t, tab, "askStore", []string{"Numbers match"}, map[string]any{"number": number, "language": "en", "theme": "dark"})
	if !said.Ok || said.Sheet == nil || said.Sheet.Outcome != "same" || len(said.Shown) != 1 {
		t.Fatalf("%s does not take the person's word on the store: %s\n%s", tab, said.raw, self.diagnosis())
	}
	if shown := said.read(); !strings.Contains(sitePageDigits(shown), sitePageDigits(number)) || !strings.Contains(shown, holder.String()) {
		t.Fatalf("the sheet asks about another store than %s on %s:\n%s", number, holder, shown)
	}
}

// A number as every screen has it, whatever stands between its groups.
func sitePageDigits(text string) string {
	return strings.Map(func(letter rune) rune {
		if letter < '0' || '9' < letter {
			return -1
		}
		return letter
	}, text)
}

// Puts tab behind another one, or in front again.
func (self *sitePage) Behind(ctx context.Context, t testing.TB, tab string, isBehind bool) {
	t.Helper()
	self.mustAsk(ctx, t, "another tab in front of "+tab, map[string]any{"tab": tab, "behind": isBehind})
}

// Reads the page's answer to what.
func (self *sitePage) reply(t testing.TB, what string, raw json.RawMessage) *sitePageReply {
	t.Helper()
	reply := &sitePageReply{raw: raw}
	if err := json.Unmarshal(raw, reply); err != nil {
		t.Fatalf("%s answered %s: %v", what, raw, err)
	}
	return reply
}

// A Request the page must not be refused, its answer read into view.
func (self *sitePage) Do(ctx context.Context, t testing.TB, tab string, operation string, fields map[string]any, view any) {
	t.Helper()
	reply := self.Request(ctx, t, tab, operation, fields)
	if !reply.Ok {
		t.Fatalf("%s on the page: %s\n%s", operation, reply.raw, self.diagnosis())
	}
	if view != nil {
		reply.into(t, view)
	}
}

// A call of the page's own scripts to api, with the session where there is one.
func (self *sitePage) api(ctx context.Context, t testing.TB, path string, body any, answer any) {
	t.Helper()
	text, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{"Content-Type": "application/json"}
	if self.Session != "" {
		headers["Authorization"] = "Bearer " + self.Session
	}
	reply := struct {
		Status int
		Body   string
	}{}
	raw := self.mustAsk(ctx, t, path, map[string]any{"fetch": map[string]any{"url": self.Config.Urls["api"] + path, "method": http.MethodPost, "headers": headers, "body": string(text)}})
	if err := json.Unmarshal(raw, &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Status != http.StatusOK {
		t.Fatalf("ur.io's page got %d from %s: %.400s", reply.Status, path, reply.Body)
	}
	if err := json.Unmarshal([]byte(reply.Body), answer); err != nil {
		t.Fatalf("ur.io's page got no answer it reads from %s: %v", path, err)
	}
}

// Signs in on ur.io's page with an address and its password.
func (self *sitePage) SignIn(ctx context.Context, t testing.TB, address string, password string) {
	t.Helper()
	answer := struct {
		Network *struct {
			ByJwt string `json:"by_jwt"`
		}
		Error *struct{ Message string }
	}{}
	self.api(ctx, t, "/auth/login-with-password", map[string]any{"user_auth": address, "password": password}, &answer)
	if answer.Error != nil || answer.Network == nil || answer.Network.ByJwt == "" {
		t.Fatalf("ur.io did not sign the person in: %+v", answer.Error)
	}
	self.Session = answer.Network.ByJwt
}

// The person's tap on "use this browser": the page gives its Worker a code of one use for the session, and the Worker
// makes this browser's keys and enrolls it.
func (self *sitePage) Enroll(ctx context.Context, t testing.TB, tab string) *sitePageAdmission {
	t.Helper()
	code := struct {
		AuthCode string `json:"auth_code"`
	}{}
	self.api(ctx, t, "/auth/code-create", map[string]any{"uses": 1, "duration_minutes": 1}, &code)
	if code.AuthCode == "" {
		t.Fatal("ur.io's page got no code for its Worker")
	}
	reply := self.Call(ctx, t, tab, "enroll", code.AuthCode)
	if !reply.Ok || reply.Admission == nil {
		t.Fatalf("the browser did not enroll: %s\n%s", reply.raw, self.diagnosis())
	}
	return reply.Admission
}

// The person sets their network up in this browser, which keeps its storage itself: ur.io says what clearing the site's data
// takes, and their tap in the key origin's sheet starts it (§18.8's Islands). mayStart is what the tab's hello said of it.
func (self *sitePage) StartOwnStore(ctx context.Context, t testing.TB, tab string, mayStart bool) {
	t.Helper()
	opened := struct {
		View struct {
			Id string `json:"id"`
		} `json:"view"`
	}{}
	reply := self.Request(ctx, t, tab, "view_open", map[string]any{"controller": "setUp", "args": map[string]any{"may_start": mayStart}})
	if !reply.Ok {
		t.Fatalf("%s opens no set-up page: %s\n%s", tab, reply.raw, self.diagnosis())
	}
	reply.into(t, &opened)
	view := map[string]any{"view": opened.View.Id}
	shown := struct {
		View struct {
			Snapshot *sdk.SidecarSetUpSnapshot `json:"snapshot"`
		} `json:"view"`
	}{}
	await := func(state string) *sdk.SidecarSetUpSnapshot {
		if err := self.await(ctx, func() bool {
			reply = self.Request(ctx, t, tab, "view_read", view)
			if !reply.Ok {
				return false
			}
			shown.View.Snapshot = nil
			reply.into(t, &shown)
			return shown.View.Snapshot != nil && shown.View.Snapshot.StateId == state
		}); err != nil {
			t.Fatalf("%s's set-up page never shows %s: %v %s\n%s", tab, state, err, reply.raw, self.diagnosis())
		}
		return shown.View.Snapshot
	}
	if intro := await(sdk.SidecarSetUpIntro); !intro.OwnStore || intro.ErrorId != "" {
		t.Fatalf("%s sets up another storage than its own: %s", tab, reply.raw)
	}
	said := self.Press(ctx, t, tab, "showWords", []string{"Set up"}, map[string]any{"view": opened.View.Id, "purpose": "start_store", "language": "en", "theme": "dark"})
	if !said.Ok || said.Sheet == nil || said.Sheet.Outcome != "started" {
		t.Fatalf("%s does not take the person's word to set up: %s\n%s", tab, said.raw, self.diagnosis())
	}
	if read := said.read(); !strings.Contains(read, "If you lose this device or clear this site’s data, they’re lost.") {
		t.Errorf("the sheet that sets up a browser's own storage doesn't say what clearing the site's data takes:\n%s", read)
	}
	await(sdk.SidecarSetUpDone)
	if reply := self.Request(ctx, t, tab, "view_close", view); !reply.Ok {
		t.Errorf("%s does not close its set-up page: %s", tab, reply.raw)
	}
}

// Waits until tab shows the browser's admission in one of states.
func (self *sitePage) AwaitAdmission(ctx context.Context, t testing.TB, tab string, states ...string) *sitePageAdmission {
	t.Helper()
	var last *sitePageReply
	if err := self.await(ctx, func() bool {
		last = self.Call(ctx, t, tab, "admissionStatus")
		return last.Ok && last.Admission != nil && slices.Contains(states, last.Admission.State)
	}); err != nil {
		t.Fatalf("%s shows no %s admission: %v %s\n%s", tab, strings.Join(states, " or "), err, last.raw, self.diagnosis())
	}
	return last.Admission
}

// The end of what the page's scripted model was sent in its last count calls, with the refusal of one no turn matched;
// empty where the page answers by no script.
func (self *sitePage) told(count int) string {
	if self.settings.Model == nil {
		return ""
	}
	calls, lines := self.settings.Model.Calls(), []string{}
	for index := max(0, len(calls)-count); index < len(calls); index += 1 {
		call := calls[index]
		lines = append(lines, fmt.Sprintf("call %d, turn %d: %v", index+1, call.Turn, call.Err))
		for _, message := range call.Request.Messages[max(0, len(call.Request.Messages)-3):] {
			lines = append(lines, fmt.Sprintf("  %s %s: %.900s", message.Role, message.ToolCallId, message.Text()))
		}
	}
	return strings.Join(lines, "\n")
}

// Every message the page was given, for a scan of what it may not hold.
func (self *sitePage) Shown() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	texts := []string{}
	for _, message := range self.shown {
		texts = append(texts, string(message))
	}
	return texts
}

// Asks again until found is true, as a page that polls.
func (self *sitePage) await(ctx context.Context, found func() bool) error {
	return self.awaitWithin(ctx, self.settings.StateTimeout, found)
}

// await for a state that a term of the product's own holds back.
func (self *sitePage) awaitWithin(ctx context.Context, timeout time.Duration, found func() bool) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(self.settings.StateInterval)
	defer ticker.Stop()
	for !found() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-self.done:
			return errors.New("the browser ended")
		case <-ticker.C:
		}
	}
	return nil
}

// The person admits the browser on a computer of theirs: `ur approve browser` with the id the page shows, the same
// number on both screens, and their yes. The page then shows itself admitted.
func (self *sitePage) ApproveOn(ctx context.Context, t testing.TB, tab string, native *userVariantNative) *sitePageAdmission {
	t.Helper()
	// the number follows once the browser has read the network's log
	var waiting *sitePageAdmission
	if err := self.await(ctx, func() bool {
		waiting = self.AwaitAdmission(ctx, t, tab, "waiting")
		return waiting.SidecarId != "" && waiting.SafetyNumber != ""
	}); err != nil {
		t.Fatalf("the page names no device or number to compare: %v %+v\n%s", err, waiting, self.diagnosis())
	}
	approving := native.Terminal(ctx, t, "approve", "browser", waiting.SidecarId, "--member-device")
	screen := approving.Await("[y/N] ")
	if number := userVariantNumber(t, screen); sidecar.FormatSafetyNumber(number) != waiting.SafetyNumber && number != waiting.SafetyNumber {
		t.Fatalf("the page shows %q and the %s %s", waiting.SafetyNumber, native.Name, number)
	}
	for _, words := range []string{"full member device", "The browser may clear this device's keys."} {
		if !strings.Contains(screen, words) {
			t.Errorf("the %s does not say %q before the person admits a browser: %q", native.Name, words, screen)
		}
	}
	approving.Answer("yes")
	approving.Finish()
	return self.AwaitAdmission(ctx, t, tab, "admitted")
}

// The first event since the browser started that match takes, once it came.
func (self *sitePage) AwaitEvent(ctx context.Context, t testing.TB, what string, match func(event *sitePageEvent) bool) *sitePageEvent {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, self.settings.StateTimeout)
	defer cancel()
	for {
		self.stateLock.Lock()
		index, changed := slices.IndexFunc(self.events, match), self.changed
		var event *sitePageEvent
		if 0 <= index {
			event = self.events[index]
		}
		self.stateLock.Unlock()
		if event != nil {
			return event
		}
		select {
		case <-changed:
		case <-self.done:
			t.Fatalf("the browser ended before %s: %s", what, self.diagnosis())
		case <-ctx.Done():
			t.Fatalf("the page did not show %s: %v\n%s", what, ctx.Err(), self.diagnosis())
		}
	}
}

// What the browser's storage holds.
func (self *sitePage) Storage(ctx context.Context, t testing.TB) *sitePageStorage {
	t.Helper()
	storage := &sitePageStorage{}
	if err := json.Unmarshal(self.mustAsk(ctx, t, "read the browser's storage", map[string]any{"storage": true}), storage); err != nil {
		t.Fatal(err)
	}
	return storage
}

// A device's host name in its private network, as the Bridge's rows give it, or none: the one field of a view that begins as
// a private key's would. With anything else in it, it counts as one.
var sitePagePrivateName = regexp.MustCompile(`"private_name":"(?:[a-z0-9-]{1,63}(?:\.[a-z0-9-]{1,63})+)?"`)

// Holds the page to nothing of its Worker's: no credential the browser showed a service, no key and no wrapped secret
// was in any message to it, and the browser kept to the origins its policy names. It answers how many messages it read.
func (self *sitePage) RequireNoKey(ctx context.Context, t testing.TB) int {
	t.Helper()
	keys := 0
	for _, database := range self.Storage(ctx, t).Databases {
		for _, store := range database.Stores {
			for _, record := range store.Records {
				if record.Kind != "CryptoKey" {
					continue
				}
				keys += 1
				if record.Extractable {
					t.Errorf("the key origin keeps %s/%s as a key a script could read out", store.Name, record.Key)
				}
			}
		}
	}
	if keys == 0 {
		t.Error("the key origin keeps no key")
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.credentials) == 0 {
		t.Error("the front kept no credential of the browser's to look for")
	}
	for _, message := range self.shown {
		for credential := range self.credentials {
			if credential != self.Session && bytes.Contains(message, []byte(credential)) {
				t.Errorf("the key origin gave the page a credential of its Worker's: %.300s", message)
			}
		}
		named := sitePagePrivateName.ReplaceAll(message, nil)
		for _, form := range []string{"PRIVATE KEY", "by_client_jwt", "\"private", "\"wrapped"} {
			if bytes.Contains(named, []byte(form)) {
				t.Errorf("the key origin gave the page %q: %.300s", form, message)
			}
		}
	}
	if len(self.refused) != 0 {
		t.Errorf("the browser refused the page: %q", self.refused)
	}
	return len(self.shown)
}

// A front's address for a service of the page's config, whose host the front serves.
func (self *sitePage) service(t testing.TB, name string) string {
	t.Helper()
	parsed, err := url.Parse(self.Config.Urls[name])
	if err != nil || parsed.Host == "" {
		t.Fatalf("the page's config names no %s", name)
	}
	return parsed.Host
}

// A page enrolls, is admitted on the laptop as one of the person's devices, and shows itself in both of its tabs.
func TestE2eSitePageBecomesADevice(t *testing.T) {
	e2eTestEnv().Run(t, func(t testing.TB) {
		settings := DefaultUserVariantSettings(userVariantHosted)
		settings.Phone = false
		pageSettings := DefaultSitePageSettings()
		keep := pageSettings.keepCredentials(settings)
		world := newUserVariantWorld(t, settings)
		ctx, cancel := world.World.StepContext(t.Context(), 4*time.Minute)
		defer cancel()
		page := newSitePage(ctx, t, world, pageSettings)
		page.SignIn(ctx, t, world.mailbox.address, world.mailbox.password)
		if hello := page.Open(ctx, t, "first"); hello.State != "locked" && hello.State != "unenrolled" {
			t.Errorf("a new browser opens %+v", hello)
		}
		page.Enroll(ctx, t, "first")
		admitted := page.ApproveOn(ctx, t, "first", world.Laptop)
		if hello := page.Open(ctx, t, "second"); hello.State != "relay" {
			t.Errorf("a second tab opens %+v", hello)
		}
		if second := page.AwaitAdmission(ctx, t, "second", "admitted"); second.SidecarId != admitted.SidecarId {
			t.Errorf("the second tab is another device: %+v and %+v", admitted, second)
		}
		keep(page)
		page.RequireNoKey(ctx, t)
	})
}
