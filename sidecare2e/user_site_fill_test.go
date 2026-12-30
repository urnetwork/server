//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-4's fill: what Sam's browsers get for the shop's page from Burner on his laptop (DESIGN §18.8). He pairs each by
// the number it shows, and unlocks the laptop for every login, code, passkey and new address. The test speaks native
// messaging to the shipped `ur native-host` as the extension does. Its popup and its fields are extension/test's.
//
// The laptop's daemon runs here, with Sam's own unlock as a stand-in that opens for what he has just asked of the page
// and for nothing else. The host is a process of its own below one that is called as a browser is, so the daemon reads
// who asks from the system. UR_SITE4_UR names the `ur`, as for TestE2eUserSite4.
package sidecare2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/protocol"
	"github.com/urnetwork/sidecar/sidecartest"
)

// Sam at his laptop's own unlock. He expects a prompt for what he has just asked of a page, and turns any other down.
type siteFillUnlock struct {
	stateLock sync.Mutex
	expected  []*siteFillPrompt
	// the prompts he had no reason to answer, and the words of each he read
	surprises []string
	read      []string
}

// One prompt that Sam expects.
type siteFillPrompt struct {
	sidecar.PersonUnlockPrompt
	// he turns it down, or leaves it on the screen
	declined bool
	left     bool
	// closed once it is on the screen, and once it is off it
	shown chan struct{}
	gone  chan struct{}
}

// Sam expects prompt next.
func (self *siteFillUnlock) expect(prompt sidecar.PersonUnlockPrompt, answer func(*siteFillPrompt)) *siteFillPrompt {
	expected := &siteFillPrompt{PersonUnlockPrompt: prompt, shown: make(chan struct{}), gone: make(chan struct{})}
	if answer != nil {
		answer(expected)
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	self.expected = append(self.expected, expected)
	return expected
}

// See sidecar.PersonUnlock.
func (self *siteFillUnlock) Unlock(ctx context.Context, prompt *sidecar.PersonUnlockPrompt) error {
	expected := func() *siteFillPrompt {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.read = append(self.read, prompt.Words())
		shown := *prompt
		if shown.Purpose == sidecar.PersonUnlockBrowserPair && shown.Network != "" {
			// it names Sam's network, by the name that he gave it
			shown.Network = ""
		}
		if len(self.expected) == 0 || self.expected[0].PersonUnlockPrompt != shown {
			self.surprises = append(self.surprises, fmt.Sprintf("%+v", *prompt))
			return nil
		}
		next := self.expected[0]
		self.expected = self.expected[1:]
		return next
	}()
	if expected == nil {
		return &sidecar.PersonUnlockRefusal{Reason: sidecar.PersonUnlockDeclined}
	}
	close(expected.shown)
	defer close(expected.gone)
	if expected.left {
		<-ctx.Done()
		return ctx.Err()
	}
	if expected.declined {
		return &sidecar.PersonUnlockRefusal{Reason: sidecar.PersonUnlockDeclined}
	}
	return nil
}

// Holds that Sam was asked for exactly what he did so far.
func (self *siteFillUnlock) requireAsked(t testing.TB, what string) {
	t.Helper()
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	if len(self.surprises) != 0 {
		t.Fatalf("%s, the laptop asked Sam to unlock it for %q", what, self.surprises)
	}
	if len(self.expected) != 0 {
		t.Fatalf("%s, the laptop did not ask Sam to unlock it for %s", what, self.expected[0].Purpose)
	}
}

// Sam's laptop as his browsers and his app reach it: its daemon, which can stop and come back.
type siteFillDesk struct {
	core      *sidecar.Sidecar
	binary    string
	directory string
	socket    string
	unlock    *siteFillUnlock
	scope     sidecar.MemberReviewScope
	// ends the daemon that runs
	stop func()
}

func openSiteFillDesk(ctx context.Context, t testing.TB, core *sidecar.Sidecar, binary string) *siteFillDesk {
	t.Helper()
	// short: a socket's path has about 100 bytes
	directory, err := os.MkdirTemp("", "fill-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(directory) })
	memberId, ok := core.OwnMemberId()
	if !ok {
		t.Fatal("the laptop is nobody's yet")
	}
	identity := core.Identity()
	self := &siteFillDesk{
		core: core, directory: directory, socket: filepath.Join(directory, "ur", "fill.sock"), unlock: &siteFillUnlock{},
		scope: sidecar.MemberReviewScope{Network: identity.NetworkId.String(), SidecarId: identity.SidecarId, Generation: identity.Generation, MemberId: memberId},
	}
	for _, path := range []string{filepath.Dir(self.socket), self.state(), filepath.Join(directory, "bin")} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// It runs under the name that a release's has, whatever file the case was given: the daemon passes `ur` over as it looks
	// for the browser that started the host, and would take a program of any other name for the browser.
	self.binary = filepath.Join(directory, "bin", "ur")
	if err := os.Symlink(binary, self.binary); err != nil {
		t.Fatal(err)
	}
	self.start(ctx, t)
	t.Cleanup(func() { self.stop() })
	return self
}

// The daemon's state directory.
func (self *siteFillDesk) state() string { return filepath.Join(self.directory, "state", "ur", "fill") }

// Runs the daemon that `ur daemon` runs for the laptop, with what a browser and the person's app ask about its browsers.
func (self *siteFillDesk) start(ctx context.Context, t testing.TB) {
	t.Helper()
	daemon, err := sidecar.NewDaemon(ctx, &sidecar.DaemonSettings{
		Instance: "fill", Home: self.directory, StateDirectory: self.state(), Version: sidecar.Version, SocketPath: self.socket,
		Local: sidecar.DefaultSidecarSettings().LocalSettings,
	})
	if err != nil {
		t.Fatal(err)
	}
	daemon.SetPersonUnlock(self.unlock)
	networkId := self.core.Identity().NetworkId
	if err := daemon.AddSidecar(networkId, self.core); err != nil {
		t.Fatal(err)
	}
	for _, method := range daemon.MailBrowserMethods() {
		if err := daemon.RegisterMethod(method); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- daemon.Run() }()
	self.stop = sync.OnceFunc(func() {
		daemon.RemoveSidecar(networkId)
		daemon.Close()
		if err := <-done; err != nil {
			t.Errorf("stop the laptop's daemon: %v", err)
		}
	})
}

// What Sam's own app reads and does about his browsers.
func (self *siteFillDesk) browsers(ctx context.Context, t testing.TB, method string, id string) *sidecar.DaemonMailBrowsersReply {
	t.Helper()
	client, err := sidecar.DialDaemon(ctx, self.socket, &sidecar.DaemonHello{
		UrLocal: 1, Version: sidecar.Version, Mode: sidecar.DaemonModeControl, Pid: int64(os.Getpid()), Cwd: self.directory,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	reply := &sidecar.DaemonMailBrowsersReply{}
	if err := client.Call(ctx, method, &sidecar.DaemonMailBrowsersParams{MemberReviewScope: self.scope, Id: id}, true, reply); err != nil {
		t.Fatalf("%s in Sam's app: %v", method, err)
	}
	return reply
}

// One of Sam's browsers.
type siteFillBrowser struct {
	*siteExtension
	desk    *siteFillDesk
	program string
	name    string
	caller  []string
	// what the pairing gave the extension to go by
	id string
	// every host that it started
	hosts []*siteExtension
}

// Starts a browser whose program is called program and which people know as name, with URnetwork's extension in it.
func (self *siteFillDesk) openBrowser(ctx context.Context, t testing.TB, program string, name string, caller ...string) *siteFillBrowser {
	t.Helper()
	browser := &siteFillBrowser{desk: self, program: program, name: name, caller: caller}
	browser.siteExtension = browser.open(ctx, t)
	return browser
}

// Starts one more native host in the browser, as the extension does for what waits on the person.
func (self *siteFillBrowser) open(ctx context.Context, t testing.TB) *siteExtension {
	t.Helper()
	program := filepath.Join(self.desk.directory, "bin", self.program)
	if err := os.Symlink("/bin/sh", program); err != nil && !os.IsExist(err) {
		t.Fatal(err)
	}
	command := exec.CommandContext(ctx, program)
	// a shell that waits for the host, so the host's parent is the process of this name
	command.Args = slices.Concat([]string{"sh", "-c", `"$@"; exit $?`, self.program, self.desk.binary, "native-host"}, self.caller)
	command.Dir = self.desk.directory
	command.Env = []string{
		"HOME=" + self.desk.directory, "XDG_RUNTIME_DIR=" + self.desk.directory, "XDG_STATE_HOME=" + filepath.Join(self.desk.directory, "state"),
		"XDG_CONFIG_HOME=" + self.desk.directory, "UR_INSTANCE=fill", "TERM=dumb",
	}
	host := startSiteExtension(t, command)
	self.hosts = append(self.hosts, host)
	return host
}

// Asks method for the page at origin with params, and reads the answer into reply.
func (self *siteFillBrowser) askPage(method string, origin string, params map[string]any, reply any) {
	self.t.Helper()
	answer := self.ask(method, self.request(origin, params))
	if answer.Error != nil {
		self.t.Fatalf("%s answered %s with %+v", self.name, method, answer.Error)
	}
	if err := json.Unmarshal(answer.Result, reply); err != nil {
		self.t.Fatalf("%s answered %s with %s: %v", self.name, method, answer.Result, err)
	}
}

// The params of a request of the browser's for the page at origin, "" for none.
func (self *siteFillBrowser) request(origin string, params map[string]any) map[string]any {
	request := map[string]any{}
	for name, value := range params {
		request[name] = value
	}
	if _, ok := request["browser_id"]; !ok && self.id != "" {
		request["browser_id"] = self.id
	}
	if origin != "" {
		request["origin"] = origin
	}
	return request
}

// What the extension's popup shows.
func (self *siteFillBrowser) popup(method string) *sidecar.MailBrowserState {
	self.t.Helper()
	state := &sidecar.MailBrowserState{}
	self.askPage(method, "", nil, state)
	return state
}

// One login's field for the page at origin.
func (self *siteFillBrowser) fill(origin string, entryId sidecar.Id, field sidecar.MailBrowserField) *sidecar.MailBrowserFill {
	self.t.Helper()
	filled := &sidecar.MailBrowserFill{}
	self.askPage(sidecar.DaemonMethodMailBrowserFill, origin, map[string]any{"entry_id": entryId, "field": field}, filled)
	return filled
}

// Holds that the page at origin gets nothing of the login entryId, for reason, and that Sam is asked nothing.
func (self *siteFillBrowser) requireRefused(origin string, entryId sidecar.Id, reasons ...string) {
	self.t.Helper()
	for _, field := range []sidecar.MailBrowserField{sidecar.MailBrowserPassword, sidecar.MailBrowserCode} {
		if filled := self.fill(origin, entryId, field); !slices.Contains(reasons, filled.Refused) || filled.Username != "" || len(filled.Password) != 0 || len(filled.Code) != 0 {
			self.t.Errorf("%s got the login's %s for %s as %q, with %d and %d bytes", self.name, field, origin, filled.Refused, len(filled.Password), len(filled.Code))
		}
	}
	signed := &sidecar.MailBrowserPasskey{}
	self.askPage(sidecar.DaemonMethodMailBrowserPasskeyGet, origin, map[string]any{"entry_id": entryId, "rp_id": userSite4RpId, "challenge": []byte("a challenge of another page")}, signed)
	if signed.Refused == "" || len(signed.Signature) != 0 {
		self.t.Errorf("%s got a signature of the shop's passkey for %s", self.name, origin)
	}
	self.desk.unlock.requireAsked(self.t, "for "+origin)
}

// Sam pairs the browser by the number that it and his app show.
func (self *siteFillBrowser) pair(ctx context.Context) {
	self.t.Helper()
	asked := self.popup(sidecar.DaemonMethodMailBrowserPair)
	first, second, _ := strings.Cut(asked.Code, " ")
	if asked.State != sidecar.MailBrowserWaiting || asked.BrowserId == "" || len(first) != 3 || len(second) != 3 || strings.Trim(first+second, "0123456789") != "" {
		self.t.Fatalf("%s asks to be paired with %+v", self.name, asked)
	}
	self.id = asked.BrowserId
	waiting := self.desk.browsers(ctx, self.t, sidecar.DaemonMethodMailBrowsers, "").Waiting
	if len(waiting) != 1 || waiting[0].Id != self.id || waiting[0].Name != self.name || waiting[0].Code != asked.Code {
		shown := []string{}
		for _, browser := range waiting {
			shown = append(shown, fmt.Sprintf("%q with its number %t and its id %t", browser.Name, browser.Code == asked.Code, browser.Id == self.id))
		}
		self.t.Fatalf("Sam's app does not show the number of %s, but %d ask: %s", self.name, len(waiting), strings.Join(shown, ", "))
	}
	self.desk.unlock.expect(sidecar.PersonUnlockPrompt{Purpose: sidecar.PersonUnlockBrowserPair, Browser: self.name, Code: asked.Code}, nil)
	allowed := self.desk.browsers(ctx, self.t, sidecar.DaemonMethodMailBrowsersAllow, self.id)
	if allowed.Refused != "" || len(allowed.Waiting) != 0 || !slices.ContainsFunc(allowed.Browsers, func(browser *sidecar.DaemonMailBrowser) bool {
		return browser.Id == self.id && browser.Name == self.name
	}) {
		self.t.Fatalf("Sam paired %s, and his app shows %+v", self.name, allowed)
	}
	if paired := self.popup(sidecar.DaemonMethodMailBrowserState); paired.State != sidecar.MailBrowserPaired || !paired.Offers {
		self.t.Fatalf("%s is paired as %+v", self.name, paired)
	}
	self.desk.unlock.requireAsked(self.t, "once Sam paired "+self.name)
}

// See the file's comment, and INTEGRATION.md's SITE-4.
func TestE2eUserSite4Fill(t *testing.T) {
	run := newUserVariantRun(t, "SITE-4", "fixture")
	binary := os.Getenv(userSite4BinaryEnv)
	if binary == "" {
		t.Skipf("not run: requires a ur built with the test's extension ids via %s (testdata/native_host/build.sh)", userSite4BinaryEnv)
	}
	requireUserSdkFixture(t)
	closing := newCaseClose(t, "SITE-4", nil)
	// The case holds that each was used: each browser hears its own once.
	closing.settings.Privacy.UnshownKindReasons["a site's password"] = "it is filled into the page's field, and the unlock's prompt names the site and the account alone"
	e2eTestEnv().Run(t, func(t testing.TB) { runUserSite4Fill(t, run, closing, binary) })
	run.Complete()
}

func runUserSite4Fill(t testing.TB, run *userVariantRun, closing *caseClose, binary string) {
	world, space := newUserMailSdkWorld(t, closing, nil)
	defer world.Close()
	defer space.Close()
	ctx, cancel := world.StepContext(t.Context(), 8*time.Minute)
	defer cancel()
	// taskworker's part, which the world does not run: a removal ends the removed device's sign-in
	defer worldRunConfigLogEffects(world.T3().Context())()
	cut := &userMailCut{run: run, world: world, points: 3, blocks: []string{WorldBlockEvs, WorldBlockSockets}}
	home := openUserMailHome(ctx, t, world, space, "sam-shop-fill", &userMailHomeSettings{Receives: true})
	phone, closePhone := home.openPhone(ctx, t, sdk.SidecarComponentEvs, sdk.SidecarComponentMail)
	defer closePhone()
	capture, core := world.T3().Net().Capture(), home.laptop.Sidecar()

	// Sam's logins at the shop, with a code, and at another site.
	save := func(update *sidecar.MailVaultEntryUpdate) {
		t.Helper()
		if _, err := home.mail.UpdateVaultEntry(ctx, update); err != nil {
			t.Fatal(err)
		}
	}
	makeLogin := func(host string, totp *protocol.VaultTotp) (*sidecar.MailBurnerCreated, string) {
		t.Helper()
		made, err := home.mail.CreateBurner(ctx, &sidecar.MailBurnerCreateArgs{Site: host})
		if err != nil || made.EntryId == (sidecar.Id{}) {
			t.Fatalf("Sam's address at %s: %+v: %v", host, made, err)
		}
		password := "a synthetic password " + sidecar.NewId().String()
		save(&sidecar.MailVaultEntryUpdate{EntryId: made.EntryId, Username: &made.Address, Password: &password, Urls: &[]string{"https://" + host}, Totp: totp})
		closing.Plant(capture, "a site's password", password)
		return made, password
	}
	totp := &protocol.VaultTotp{Secret: []byte("12345678901234567890"), Algorithm: protocol.VaultTotpAlgorithm_VAULT_TOTP_SHA1, Digits: 6, Period: 30}
	capture.Forbid("the shop's code secret", totp.Secret)
	shop, password := makeLogin(userSite4RpId, totp)
	books, _ := makeLogin("books.example", nil)

	desk := openSiteFillDesk(ctx, t, core, binary)
	firefox := desk.openBrowser(ctx, t, "firefox", "Firefox", filepath.Join(desk.directory, "network.ur.ur.json"), userSite4Firefox)
	chrome := desk.openBrowser(ctx, t, "chrome", "Google Chrome", "chrome-extension://"+userSite4Chrome+"/")
	prompt := func(purpose sidecar.PersonUnlockPurpose, browser *siteFillBrowser, site string, account string) sidecar.PersonUnlockPrompt {
		return sidecar.PersonUnlockPrompt{Purpose: purpose, Browser: browser.name, Site: site, Account: account}
	}

	// A browser that Sam has not paired gets nothing, and neither does one he turned down. He then pairs both.
	if fresh := firefox.popup(sidecar.DaemonMethodMailBrowserState); fresh.State != sidecar.MailBrowserUnpaired || fresh.Offers {
		t.Errorf("a new browser stands as %+v", fresh)
	}
	firefox.requireRefused(userSite4Origin, shop.EntryId, sidecar.MailBrowserRefusedUnpaired)
	chrome.id = chrome.popup(sidecar.DaemonMethodMailBrowserPair).BrowserId
	chrome.requireRefused(userSite4Origin, shop.EntryId, sidecar.MailBrowserRefusedUnpaired)
	if turned := desk.browsers(ctx, t, sidecar.DaemonMethodMailBrowsersRefuse, chrome.id); len(turned.Waiting) != 0 || len(turned.Browsers) != 0 {
		t.Errorf("once Sam turned a browser down his app shows %+v", turned)
	}
	if after := chrome.popup(sidecar.DaemonMethodMailBrowserState); after.State != sidecar.MailBrowserUnpaired {
		t.Errorf("a browser that Sam turned down stands as %+v", after)
	}
	chrome.id = ""
	firefox.pair(ctx)
	chrome.pair(ctx)
	if firefox.id == chrome.id {
		t.Fatal("both browsers go by one id")
	}

	// 1. The page's logins come with no secret and no unlock. Each secret takes one of its own.
	logins := func(browser *siteFillBrowser, origin string, params map[string]any) *sidecar.MailBrowserLogins {
		t.Helper()
		listed := &sidecar.MailBrowserLogins{}
		browser.askPage(sidecar.DaemonMethodMailBrowserLogins, origin, params, listed)
		return listed
	}
	for _, browser := range []*siteFillBrowser{firefox, chrome} {
		listed := logins(browser, userSite4Origin, nil)
		if len(listed.Logins) != 1 || listed.Logins[0].EntryId != shop.EntryId || listed.Logins[0].Username != shop.Address ||
			!listed.Logins[0].Password || !listed.Logins[0].Code || listed.Logins[0].Passkey || !listed.MakesAddress {
			t.Fatalf("%s offers at the shop %+v", browser.name, listed.Logins)
		}
	}
	desk.unlock.requireAsked(t, "for a list of logins")
	desk.unlock.expect(prompt(sidecar.PersonUnlockFillPassword, firefox, userSite4RpId, shop.Address), nil)
	if filled := firefox.fill(userSite4Origin, shop.EntryId, sidecar.MailBrowserPassword); string(filled.Password) != password || filled.Username != shop.Address || filled.Refused != "" {
		t.Fatalf("Sam's password was filled as %q, %d bytes for %q", filled.Refused, len(filled.Password), filled.Username)
	}
	desk.unlock.expect(prompt(sidecar.PersonUnlockFillCode, chrome, userSite4RpId, shop.Address), nil)
	filled := chrome.fill(userSite4Origin, shop.EntryId, sidecar.MailBrowserCode)
	code, _, err := sidecar.MailTotpCode(totp, time.UnixMilli(filled.UntilMs).Add(-time.Second))
	if err != nil || filled.Refused != "" || string(filled.Code) != code || len(filled.Password) != 0 {
		t.Fatalf("Sam's code was filled as %q, %d bytes until %d: %v", filled.Refused, len(filled.Code), filled.UntilMs, err)
	}
	desk.unlock.expect(prompt(sidecar.PersonUnlockFillPassword, chrome, userSite4RpId, shop.Address), func(asked *siteFillPrompt) { asked.declined = true })
	if filled := chrome.fill(userSite4Origin, shop.EntryId, sidecar.MailBrowserPassword); filled.Refused != string(sidecar.PersonUnlockDeclined) || len(filled.Password) != 0 {
		t.Errorf("once Sam turned the unlock down the page got %q and %d bytes", filled.Refused, len(filled.Password))
	}

	// Another page gets its own logins alone, whatever it names, and no browser passes for another.
	for _, origin := range []string{"https://shop.example.look-alike.example", "https://my-shop.example", "https://books.example"} {
		for _, login := range logins(firefox, origin, nil).Logins {
			if login.EntryId == shop.EntryId || origin != "https://books.example" || login.EntryId != books.EntryId {
				t.Errorf("%s offers the login of %q at %s", firefox.name, login.Title, origin)
			}
		}
		firefox.requireRefused(origin, shop.EntryId, sidecar.MailBrowserRefusedLogin)
	}
	for _, origin := range []string{"http://" + userSite4RpId, "null", ""} {
		firefox.requireRefused(origin, shop.EntryId, sidecar.MailBrowserRefusedPage)
	}
	borrowed := &sidecar.MailBrowserFill{}
	chrome.askPage(sidecar.DaemonMethodMailBrowserFill, userSite4Origin, map[string]any{
		"browser_id": firefox.id, "extension": userSite4Firefox, "entry_id": shop.EntryId, "field": sidecar.MailBrowserPassword}, borrowed)
	if borrowed.Refused != sidecar.MailBrowserRefusedUnpaired || len(borrowed.Password) != 0 {
		t.Errorf("a browser that names itself as another got %q and %d bytes", borrowed.Refused, len(borrowed.Password))
	}
	desk.unlock.requireAsked(t, "for a browser that names itself as another")

	// Also: the browser ends the host while the prompt stands. The prompt goes, and the answer to nobody.
	left := desk.unlock.expect(prompt(sidecar.PersonUnlockFillPassword, firefox, userSite4RpId, shop.Address), func(asked *siteFillPrompt) { asked.left = true })
	host := firefox.open(ctx, t)
	host.send(sidecar.DaemonMethodMailBrowserFill, firefox.request(userSite4Origin, map[string]any{"entry_id": shop.EntryId, "field": sidecar.MailBrowserPassword}), nil)
	awaitSiteFill(ctx, t, left.shown, "the prompt for the page")
	if err := host.close(); err != nil {
		t.Errorf("the native host of a page that is gone ended with %v: %s", err, host.stderr.String())
	}
	awaitSiteFill(ctx, t, left.gone, "the prompt of a page that is gone to go")
	desk.unlock.requireAsked(t, "once the page was gone")
	cut.point(t)

	// 2. The laptop's daemon stops, and both browsers say so. It comes back, and they are paired still.
	desk.stop()
	if away := firefox.popup(sidecar.DaemonMethodMailBrowserState); away.State != sidecar.MailBrowserNotReady || away.Text != sidecar.MailBrowserTextUrStopped || away.Offers {
		t.Errorf("with the daemon stopped Firefox's popup shows %+v", away)
	}
	if away := chrome.fill(userSite4Origin, shop.EntryId, sidecar.MailBrowserPassword); away.Refused != sidecar.MailBrowserRefusedNotReady || away.Text != sidecar.MailBrowserTextUrStopped || len(away.Password) != 0 {
		t.Errorf("with the daemon stopped Chrome's page got %q, %q and %d bytes", away.Refused, away.Text, len(away.Password))
	}
	desk.start(ctx, t)
	for _, browser := range []*siteFillBrowser{firefox, chrome} {
		if back := browser.popup(sidecar.DaemonMethodMailBrowserState); back.State != sidecar.MailBrowserPaired || !back.Offers {
			t.Fatalf("with the daemon back %s stands as %+v", browser.name, back)
		}
	}

	// The shop registers a passkey in Firefox and signs Sam in with it in Chrome, as his other passkeys on either.
	made := &sidecar.MailBrowserPasskey{}
	register := map[string]any{"rp_id": userSite4RpId, "challenge": []byte("a synthetic registration"), "user_handle": []byte("sam"), "user_name": shop.Address, "algorithms": []int64{-7}}
	desk.unlock.expect(prompt(sidecar.PersonUnlockFillPasskeyNew, firefox, userSite4RpId, shop.Address), nil)
	firefox.askPage(sidecar.DaemonMethodMailBrowserPasskeyCreate, userSite4Origin, register, made)
	parsed, err := x509.ParsePKIXPublicKey(made.PublicKey)
	key, ok := parsed.(*ecdsa.PublicKey)
	if err != nil || !ok || made.Refused != "" || made.PublicKeyAlgorithm != -7 || len(made.CredentialId) == 0 || len(made.AttestationObject) == 0 {
		t.Fatalf("the shop's new passkey is %q with a %T: %v", made.Refused, parsed, err)
	}
	register["credential_ids"] = [][]byte{made.CredentialId}
	again := &sidecar.MailBrowserPasskey{}
	if firefox.askPage(sidecar.DaemonMethodMailBrowserPasskeyCreate, userSite4Origin, register, again); again.Refused != sidecar.MailBrowserRefusedHeld || len(again.CredentialId) != 0 {
		t.Errorf("the shop's second passkey for one login came to %q", again.Refused)
	}
	if listed := logins(chrome, userSite4Origin, map[string]any{"rp_id": userSite4RpId, "credential_ids": [][]byte{made.CredentialId}}); len(listed.Logins) != 1 || listed.Logins[0].EntryId != shop.EntryId || !listed.Logins[0].Passkey {
		t.Fatalf("Chrome offers %d passkeys at the shop", len(listed.Logins))
	}
	desk.unlock.requireAsked(t, "for what the shop has already")
	signed := &sidecar.MailBrowserPasskey{}
	desk.unlock.expect(prompt(sidecar.PersonUnlockFillPasskey, chrome, userSite4RpId, shop.Address), nil)
	chrome.askPage(sidecar.DaemonMethodMailBrowserPasskeyGet, userSite4Origin, map[string]any{
		"entry_id": shop.EntryId, "rp_id": userSite4RpId, "challenge": []byte("a synthetic sign-in"), "credential_ids": [][]byte{made.CredentialId}}, signed)
	client := &struct {
		Type      string `json:"type"`
		Challenge string `json:"challenge"`
		Origin    string `json:"origin"`
	}{}
	if signed.Refused != "" || !bytes.Equal(signed.CredentialId, made.CredentialId) || json.Unmarshal(signed.ClientDataJson, client) != nil ||
		client.Type != "webauthn.get" || client.Origin != userSite4Origin || client.Challenge != base64.RawURLEncoding.EncodeToString([]byte("a synthetic sign-in")) ||
		!siteTakesPasskey(key, signed.AuthenticatorData, signed.ClientDataJson, signed.Signature) {
		t.Fatalf("the shop does not take Sam's passkey: %q for %+v", signed.Refused, client)
	}
	firefox.requireRefused("https://shop.example.look-alike.example", shop.EntryId, sidecar.MailBrowserRefusedLogin)

	// A form of a site that he is new at gets an address and a password, which his phone holds as a login.
	const club = "club.example"
	address := &sidecar.MailBrowserFill{}
	desk.unlock.expect(prompt(sidecar.PersonUnlockFillAddress, firefox, club, ""), nil)
	firefox.askPage(sidecar.DaemonMethodMailBrowserAddress, "https://"+club, nil, address)
	listed := logins(chrome, "https://"+club, nil).Logins
	if address.Refused != "" || address.Username == "" || len(address.Password) == 0 || len(listed) != 1 || listed[0].Username != address.Username {
		t.Fatalf("the club's form got %q, %q and %d bytes, and offers %d logins", address.Refused, address.Username, len(address.Password), len(listed))
	}
	closing.Plant(capture, "a site's password", string(address.Password))
	desk.unlock.requireAsked(t, "for a new address")
	cut.point(t)
	for _, held := range []struct {
		id       sidecar.Id
		address  string
		password string
		passkey  bool
	}{{shop.EntryId, shop.Address, password, true}, {listed[0].EntryId, address.Username, string(address.Password), false}} {
		userRecoveryWait(ctx, t, "the browsers' work on Sam's phone", func() (bool, error) {
			entry, err := siteVaultEntry(ctx, phone.app, held.id.String())
			if err != nil || entry == nil {
				return false, err
			}
			return entry.Address == held.address && entry.Password == held.password && entry.HasPasskey == held.passkey, fmt.Errorf("it holds another login of %s", held.address)
		})
	}
	const madeAddresses = "address made for a site"
	labels := []string{}
	for _, made := range []string{shop.Address, books.Address, address.Username} {
		_, domain, _ := strings.Cut(made, "@")
		label, _, _ := strings.Cut(domain, ".")
		labels = append(labels, label)
		closing.Effects().Did(madeAddresses, label)
	}
	// The phone's list follows the laptop's work as its logins do. The limit is well below the half minute after which a
	// list that lost its place in the network's changes would ask again by itself.
	userRecoveryWaitWithin(ctx, t, 10*time.Second, "the addresses that the laptop made on Sam's phone", func() (bool, error) {
		listed, err := siteBurners(ctx, phone.app)
		if err != nil {
			return false, err
		}
		missing := slices.DeleteFunc(slices.Clone(labels), func(label string) bool { return slices.Contains(listed, label) })
		return len(missing) == 0, fmt.Errorf("it lists %d addresses, and %d of the laptop's %d are missing", len(listed), len(missing), len(labels))
	})
	closing.Effects().Read(madeAddresses, func(ctx context.Context) ([]string, error) { return siteBurners(ctx, phone.app) })

	// 3. Sam loses the laptop and takes it out on his phone. Its browsers get nothing from then on, and he is asked nothing.
	cut.point(t)
	takeSiteDeviceOut(ctx, t, phone.app, core.Identity().SidecarId)
	awaitPassiveVaultEveryT3(t, ctx, session.AuthorizationLeaseDuration+35*time.Second, 250*time.Millisecond, "the browsers to hear that the laptop was taken out", func(context.Context) (bool, error) {
		return !firefox.popup(sidecar.DaemonMethodMailBrowserState).Offers, nil
	})
	for _, browser := range []*siteFillBrowser{firefox, chrome} {
		browser.requireRefused(userSite4Origin, shop.EntryId, sidecar.MailBrowserRefusedNotReady, sidecar.MailBrowserRefusedUnpaired, sidecar.MailBrowserRefusedFailed)
		refused := &sidecar.MailBrowserFill{}
		if browser.askPage(sidecar.DaemonMethodMailBrowserAddress, "https://"+club, nil, refused); refused.Refused == "" || refused.Username != "" {
			t.Errorf("a laptop that was taken out makes %q for a page", refused.Username)
		}
		if err := browser.close(); err != nil {
			t.Errorf("the native host of %s ended with %v: %s", browser.name, err, browser.stderr.String())
		}
	}
	desk.unlock.requireAsked(t, "on a laptop that was taken out")

	// The browsers heard each secret the one time Sam unlocked for it, and nothing else of his.
	heard := [][]byte{}
	for _, browser := range []*siteFillBrowser{firefox, chrome} {
		for _, host := range browser.hosts {
			heard = append(heard, append(slices.Clone(host.heard), host.stderr.Bytes())...)
		}
	}
	for name, secret := range map[string]struct {
		text  string
		count int
	}{
		"the shop's password": {base64.StdEncoding.EncodeToString([]byte(password)), 1}, "the club's password": {base64.StdEncoding.EncodeToString(address.Password), 1},
		"the shop's password in the clear": {password, 0}, "the shop's code secret": {base64.StdEncoding.EncodeToString(totp.Secret), 0},
		"the shop's code secret as hex": {hex.EncodeToString(totp.Secret), 0}, "a private key": {"PRIVATE KEY", 0},
	} {
		if count := bytes.Count(bytes.Join(heard, []byte("\n")), []byte(secret.text)); count != secret.count {
			t.Errorf("the browsers heard %s %d times, not %d", name, count, secret.count)
		}
	}
	closing.Screens().Showed("Sam's laptop", "the unlock's prompts", strings.Join(desk.unlock.read, "\n"))
	closing.Screens().Says("Sam's laptop", "the unlock's prompts", userSite4RpId, shop.Address, firefox.name, chrome.name)
	closing.leaveOut("the case reads the logins on the phone in the step that made them, and the laptop's removal in what its browsers get", sidecartest.CaseCheckRecord)
	closing.leaveOut("the logins are a few hundred bytes each; TIER-3 holds the store's draw to its ledger", sidecartest.CaseCheckMoney)
	home.finish(ctx, t, closing)
}

// Waits until done closes.
func awaitSiteFill(ctx context.Context, t testing.TB, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(35 * time.Second):
		t.Fatalf("no sign of %s", what)
	case <-ctx.Done():
		t.Fatalf("no sign of %s: %v", what, ctx.Err())
	}
}
