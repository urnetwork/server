//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

// SITE-1 (INTEGRATION.md 10.10): ur.io's own pages, its key origin and its release, as a person meets them. The pages are
// the built site behind mmm's Nginx rules, visited by a real browser; the page that signs in is ur.io's client with the
// key origin's released files in the browser's stand-in (user_site_page_test.go); and the terminal is a computer that
// runs the command the page shows.

package sidecare2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/sdk"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/sidecart3"
	"github.com/urnetwork/sidecar"
	"github.com/urnetwork/sidecar/sidecartest"
	"github.com/urnetwork/sidecar/sidecartest/computetest"
)

// The addresses the web app and its pages had, which the visitor (testdata/page/visit.mjs) opens on a computer and a
// phone.
var siteOldAddresses = []string{"https://recurd.dev/", "https://ur.network/", "https://ur.io/recurd"}

// A key origin's files, as the release's sums list them: what the site's build copies, and the program a browser runs
// while its storage moves to a plan, which every release has (DESIGN §18.8).
var siteKeyOriginFiles = append(slices.Clone(releaseKitPageFiles), "sidecar-whole.wasm")

// A page a visitor's browser ended on.
type siteVisited struct {
	Status int
	At     string
	// Its Content-Security-Policy.
	Policy string
	// What it asked of other hosts than ur.io, and what its policy refused.
	Outside []siteOutside
	Refused []string
	// The redirects before it.
	Hops []siteHop
	// What a computer's browser was shown of its desktop app before the web app.
	Suggested string
}

// One answer on the way to a page: its status, and where it sent the browser.
type siteHop struct {
	Status int
	To     string
}

// One request the page made of another site.
type siteOutside struct {
	Url  string
	Type string
}

// One link of a page.
type siteLink struct {
	Href string
	Text string
}

// What the browser's script says of ur.io's old addresses and of the page for the app.
type siteVisit struct {
	// by the address asked for, then by computer or phone
	Old map[string]map[string]*siteVisited
	App *struct {
		siteVisited
		Text    string
		Codes   []string
		Links   []siteLink
		Scripts []string
		Dialog  string
		// What the page signs in with after Sign in with Apple, and what it asked Apple's page for.
		Apple struct {
			Type  string
			Token string
			Asked []map[string]string
		}
		// The policy of the page a step out of the web app loads.
		Left string
	}
	// The first page of the web app, by who asks for it (requireSiteSuggestion).
	Suggestion map[string]string
	// The page for a phone, by the phone.
	Phones map[string]*struct {
		siteVisited
		Text   string
		Links  []siteLink
		SignIn int
	}
	// The landing page's first screen, by computer or phone.
	Home map[string]*struct {
		Heading string
		Button  string
		Between []string
	}
	Install *struct {
		siteVisited
		Audit []siteLink
	}
}

// Sends the visitor to the site at address.
func visitSite(t *testing.T, site string, address string) *siteVisit {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("not run: node, the visitor, is not on this machine: %v", err)
	}
	recipe, err := filepath.Abs(filepath.Join("testdata", "page", "visit.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	asked, err := json.Marshal(map[string]any{"old": siteOldAddresses})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	command := exec.CommandContext(ctx, node, recipe, address, filepath.Join(site, "node_modules", "playwright", "index.mjs"), site1Input(t, "SIDECAR_CHROMIUM"))
	command.Stdin = bytes.NewReader(asked)
	said := &bytes.Buffer{}
	command.Stderr = said
	output, err := command.Output()
	if err != nil {
		t.Fatalf("the visitor: %v\n%s", err, said)
	}
	visit := &siteVisit{}
	if err := json.Unmarshal(output, visit); err != nil || visit.App == nil || visit.Install == nil {
		t.Fatalf("the visitor said %v: %.2000s", err, output)
	}
	return visit
}

// The sources one directive of a policy names.
func sitePolicySources(policy string, directive string) []string {
	for _, part := range strings.Split(policy, ";") {
		if fields := strings.Fields(part); 0 < len(fields) && fields[0] == directive {
			return fields[1:]
		}
	}
	return nil
}

// Holds a page that may frame the key origin to no third party's script: none asked for, and none its headers allow.
func requireSiteOwnScripts(t testing.TB, name string, visited *siteVisited) {
	t.Helper()
	scripts := sitePolicySources(visited.Policy, "script-src")
	if len(scripts) == 0 {
		t.Errorf("%s: its headers name no script source: %q", name, visited.Policy)
	}
	for _, source := range scripts {
		if source != "'self'" && source != "'wasm-unsafe-eval'" && !strings.HasPrefix(source, "'sha256-") {
			t.Errorf("%s may frame the key origin and its headers allow scripts of %s", name, source)
		}
	}
	for _, asked := range visited.Outside {
		if asked.Type == "script" {
			t.Errorf("%s may frame the key origin and asks for the script %s", name, asked.Url)
		}
	}
	for _, directive := range visited.Refused {
		t.Errorf("%s breaks its own policy: %s", name, directive)
	}
}

// Holds a computer's browser to the page before the web app, which suggests the system's desktop app and leaves the web app one
// press away (owner decision 1138). The visitor's machine is a Linux one.
func requireSiteDesktopSuggested(t testing.TB, name string, visited *siteVisited) {
	t.Helper()
	for _, words := range []string{"URnetwork for Linux", "Remember my choice", "Get the Linux app", "Use the web app"} {
		if !strings.Contains(visited.Suggested, words) {
			t.Errorf("%s does not say %q of the desktop app before the web app: %q", name, words, visited.Suggested)
		}
	}
}

// Holds the page that suggests the desktop app to whom it comes and to whom it doesn't (owner decision 1138; D-UI-106, D-UI-114).
func requireSiteSuggestion(t testing.TB, seen map[string]string) {
	t.Helper()
	const suggested, webApp, phone = "app-desktop-choice", "app-signed-out", "app-phone"
	for _, asked := range []struct {
		who  string
		says string
		want string
	}{
		{who: "again", says: "a new visit after an answer that isn't remembered", want: suggested},
		{who: "remembered", says: "a new visit after an answer that is", want: webApp},
		{who: "narrow", says: "a computer's narrow window", want: suggested},
		{who: "tablet", says: "an iPad that asks for desktop pages", want: phone},
		{who: "signIn", says: "the way back from a sign-in", want: webApp},
		{who: "invitation", says: "an invitation's link", want: webApp},
		{who: "blocked", says: "the web app in a browser that refuses the site its storage", want: webApp},
	} {
		if seen[asked.who] != asked.want {
			t.Errorf("%s gets the page %q, want %q", asked.says, seen[asked.who], asked.want)
		}
	}
}

// What a computer's browser and a phone's see before anyone signs in.
func requireSiteVisit(t testing.TB, visit *siteVisit) {
	t.Helper()
	for _, address := range siteOldAddresses {
		for _, device := range []string{"computer", "phone"} {
			visited := visit.Old[address][device]
			if visited == nil || visited.Status != http.StatusOK || visited.At != "https://ur.io/app" || len(visited.Hops) == 0 ||
				slices.ContainsFunc(visited.Hops, func(hop siteHop) bool { return hop.Status != http.StatusMovedPermanently }) {
				t.Errorf("%s on a %s does not lead to ur.io/app: %+v", address, device, visited)
			}
			if visited != nil && device == "computer" {
				requireSiteDesktopSuggested(t, address, visited)
			}
		}
	}

	app := visit.App
	requireSiteDesktopSuggested(t, "ur.io/app", &app.siteVisited)
	for _, words := range []string{"Sign in or create an account to use URnetwork in your browser.", "Install the ur command line"} {
		if !strings.Contains(app.Text, words) {
			t.Errorf("the web app does not say %q: %s", words, app.Text)
		}
	}
	if want := []string{"curl -fsSL https://ur.io/app/install.sh | sh"}; !slices.Equal(app.Codes, want) {
		t.Errorf("the web app shows %q, want the install command %q", app.Codes, want)
	}
	if !strings.Contains(app.Dialog, "Email or phone number") {
		t.Errorf("signing in opens %q", app.Dialog)
	}
	requireSiteApple(t, app.Apple.Type, app.Apple.Token, app.Apple.Asked)

	requireSiteSuggestion(t, visit.Suggestion)

	// each phone's own store, by the system the phone names (DESIGN-UI.md, D-UI-106)
	for name, want := range map[string]string{"iphone": "apps.apple.com", "android": "play.google.com"} {
		phone := visit.Phones[name]
		if phone == nil {
			t.Errorf("the visitor saw no page for the phone %s", name)
			continue
		}
		stores := []string{}
		for _, link := range phone.Links {
			if parsed, err := url.Parse(link.Href); err == nil && slices.Contains([]string{"apps.apple.com", "play.google.com"}, parsed.Host) {
				stores = append(stores, parsed.Host)
			}
		}
		if !slices.Equal(stores, []string{want}) || phone.SignIn != 0 || !strings.Contains(phone.Text, "Already have it? Open URnetwork") {
			t.Errorf("an %s is sent to %q with %d sign-in screens, want its own store %q and none: %s", name, stores, phone.SignIn, want, phone.Text)
		}
	}

	for _, device := range []string{"computer", "phone"} {
		if hero := visit.Home[device]; hero == nil || hero.Heading == "" || hero.Button != "Get Connected" || len(hero.Between) != 0 {
			t.Errorf("a %s's landing page holds something between its headline and its button: %+v", device, hero)
		}
	}
	if !slices.ContainsFunc(visit.Install.Audit, func(link siteLink) bool { return link.Text == "Independently Audited" }) {
		t.Errorf("the install page does not hold the audit note: %+v", visit.Install.Audit)
	}

	// decision 794: the web app may frame the key origin; another page that may is held to the same
	if !slices.Contains(sitePolicySources(app.Policy, "frame-src"), sitePageKeyOrigin) {
		t.Errorf("the web app's headers do not let it frame the key origin: %q", app.Policy)
	}
	if app.Left != visit.Install.Policy {
		t.Errorf("a step from the web app to the install page keeps the headers %q, not that page's %q", app.Left, visit.Install.Policy)
	}
	pages := map[string]*siteVisited{"the web app": &app.siteVisited, "the install page": &visit.Install.siteVisited}
	for name, phone := range visit.Phones {
		pages["the web app on an "+name] = &phone.siteVisited
	}
	for name, visited := range pages {
		if slices.Contains(sitePolicySources(visited.Policy, "frame-src"), sitePageKeyOrigin) {
			requireSiteOwnScripts(t, name, visited)
		}
	}
}

// The web app opened Apple's own page once, for a token that comes back through the api, and signs in with that token.
func requireSiteApple(t testing.TB, kind string, token string, asked []map[string]string) {
	t.Helper()
	if len(asked) != 1 {
		t.Errorf("Sign in with Apple opened Apple's page %d times: %v", len(asked), asked)
		return
	}
	opened := asked[0]
	back, err := url.Parse(opened["redirect_uri"])
	if err != nil || back.Scheme != "https" || back.Host != "api.bringyour.com" || back.Path != "/auth/apple/callback" || opened["response_mode"] != "form_post" ||
		opened["response_type"] != "code id_token" || opened["client_id"] == "" || opened["state"] == "" || opened["nonce"] == "" {
		t.Errorf("Sign in with Apple asks Apple's page for %v", opened)
	}
	claims := struct {
		Sub   string
		Nonce string
	}{}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Errorf("Sign in with Apple handed the web app %q, %q", kind, token)
		return
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(payload, &claims) != nil || kind != "apple" || claims.Sub != "synthetic.apple.person" || claims.Nonce != opened["nonce"] {
		t.Errorf("Sign in with Apple handed the web app %q, %q for the nonce %q", kind, payload, opened["nonce"])
	}
}

// What a server of the site answers for one of its hosts and paths.
func getSite(ctx context.Context, t testing.TB, address string, host string, path string) (*http.Response, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Host = host
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body := &bytes.Buffer{}
	if _, err := body.ReadFrom(response.Body); err != nil {
		t.Fatal(err)
	}
	return response, body.Bytes()
}

// Sam opens the web app from its old addresses on a computer and a phone and signs in on the computer, in two tabs whose
// session ends in one of them; Dana installs ur from the page's command and signs in with it.
func TestE2eUserSite1(t *testing.T) {
	run := newUserVariantRun(t, "SITE-1", "node")
	site, inputs := site1Input(t, "UR_SITE1_SITE"), site1Input(t, sitePageInputEnv)
	requireLoopbackOnly(t, "SITE-1")
	closing := newCaseClose(t, "SITE-1", nil)
	closing.settings.Privacy.NoCanaryReason = "nobody writes anything: Sam and Dana sign in, and every byte of the page and the release is public"
	kit := newReleaseKit(t, 121)
	staged := filepath.Join(t.TempDir(), "v1")
	stageSitePage(t.Context(), t, inputs, filepath.Join(inputs, "sidecar.wasm"), staged)
	release := kit.promote(t, kit.release(t, releaseKitFirst, func(args *computetest.FakeReleaseArgs) {
		for _, name := range siteKeyOriginFiles {
			data, err := os.ReadFile(filepath.Join(staged, name))
			if err != nil {
				t.Fatal(err)
			}
			args.Files[name] = data
		}
	}))
	// the release holds them now, and the worker's disk is small
	if err := os.RemoveAll(staged); err != nil {
		t.Fatal(err)
	}
	const address = "127.0.0.122:8080"
	builder := newSiteBuilder(t, kit, inputs)
	built, statement := builder.stage(t, "app")
	// taken from the builder and not copied: the page's programs are 550 MB, and the worker's disk has 3 GB
	keyOrigin := filepath.Join(t.TempDir(), "v1")
	if err := os.Rename(built, keyOrigin); err != nil {
		t.Fatal(err)
	}
	releaseKitDiscard(t, builder.FakeReleaseComputer)
	(&siteServer{Rules: site, Address: address, Pages: filepath.Join(site, "dist"), KeyOrigin: keyOrigin, Files: map[string][]byte{
		"app/release-key.pub": []byte(release.Pair.PublicLine() + "\n"), "app/ur/latest.json": statement,
	}}).serve(t)

	visit := visitSite(t, site, address)
	requireSiteVisit(t, visit)
	served := map[string][]byte{}
	for _, name := range siteKeyOriginFiles {
		// the page itself is served at its folder's address alone, and the one a cloud's sign-in returns to without .html
		path := strings.TrimSuffix(strings.TrimPrefix(name, "index.html"), ".html")
		response, body := getSite(t.Context(), t, address, "sidecar.ur.io", "/v1/"+path)
		if served[name] = body; response.StatusCode != http.StatusOK || !bytes.Equal(body, release.Files[name]) {
			t.Errorf("the key origin answers %d and other bytes than the signed %s", response.StatusCode, name)
		}
	}
	if len(visit.App.Codes) != 1 {
		t.FailNow()
	}

	outer := t
	e2eTestEnv().Run(t, func(t testing.TB) {
		runSite1Sessions(t, run, closing, &userOffWorld{kit: kit, release: release, t: outer}, visit, keyOrigin, address, served)
	})
}

// The part of SITE-1 with the services: Sam's page in two tabs until its session ends, and Dana's terminal. off names
// the release and its hosts.
func runSite1Sessions(t testing.TB, run *userVariantRun, closing *caseClose, off *userOffWorld, visit *siteVisit, keyOrigin string, address string, served map[string][]byte) {
	t.Helper()
	settings := DefaultUserVariantSettings(userVariantHosted)
	settings.Configure = append(settings.Configure, closing.join)
	pageSettings := DefaultSitePageSettings()
	pageSettings.KeyOrigin = keyOrigin
	keep := pageSettings.keepCredentials(settings)
	sam := newUserVariantWorld(t, settings)
	t.Cleanup(installSite1DeviceGrant(t))
	ctx, cancel := sam.World.StepContext(t.Context(), 8*time.Minute)
	defer cancel()

	page := newSitePage(ctx, t, sam, pageSettings)
	page.SignIn(ctx, t, sam.mailbox.address, sam.mailbox.password)
	if hello := page.Open(ctx, t, "first"); hello.State == "relay" {
		t.Errorf("a new browser's first tab opens %+v", hello)
	}
	// the browser's log is refused once, or its answer lost, while it waits for Sam's yes
	undisturb := run.DisturbDevice(t, sam, 0, 1, userVariantFault{Device: pageSettings.Name, Service: "evs"})
	page.Enroll(ctx, t, "first")
	admitted := page.ApproveOn(ctx, t, "first", sam.Laptop)
	browserId, err := sidecar.ParseId(admitted.SidecarId)
	if err != nil {
		t.Fatalf("the page's device: %v", err)
	}
	undisturb()
	if hello := page.Open(ctx, t, "second"); hello.State != "relay" {
		t.Errorf("a second tab opens %+v beside the first", hello)
	}
	if second := page.AwaitAdmission(ctx, t, "second", "admitted"); second.SidecarId != admitted.SidecarId {
		t.Errorf("the second tab is another device: %+v and %+v", admitted, second)
	}
	devices := casePersonDevices(sam.Phone.app)
	awaitDevice := func(state string) {
		t.Helper()
		line, shown := casePersonDeviceLine(browserId.String(), state, false), ""
		if err := s5Wait(ctx, func() (err error) {
			if shown, err = devices(); err == nil && !strings.Contains(shown, line) {
				err = errSiteNotShown
			}
			return err
		}); err != nil {
			t.Fatalf("Sam's phone does not show that %s: %v\n%s", line, err, shown)
		}
		closing.Screens().Showed("phone", "devices", shown)
		closing.Screens().Says("phone", "devices", line)
	}
	awaitDevice(sdk.SidecarDeviceLive)
	keep(page)
	page.RequireNoKey(ctx, t)

	// the session ends in one tab, and the other has none either
	ended := page.Call(ctx, t, "second", "signOut")
	if !ended.Ok || ended.SignOut == nil || ended.SignOut.SidecarId != admitted.SidecarId {
		t.Fatalf("the second tab's sign-out: %+v", ended)
	}
	for _, tab := range []string{"first", "second"} {
		if reply := page.Call(ctx, t, tab, "admissionStatus"); reply.Ok || reply.Code != "signed_out" {
			t.Errorf("after the sign-out the %s tab is told %s", tab, reply.raw)
		}
		if reply := page.Request(ctx, t, tab, "app_storage", nil); reply.Ok {
			t.Errorf("after the sign-out the %s tab still reads the network's files: %s", tab, reply.raw)
		}
	}
	awaitDevice(sdk.SidecarDeviceRevoked)
	for _, tab := range []string{"first", "second"} {
		page.Close(ctx, t, tab, false)
	}
	page.Open(ctx, t, "third")
	if again := page.AwaitAdmission(ctx, t, "third", "unenrolled"); again.SidecarId != "" {
		t.Errorf("the signed-out browser still is a device: %+v", again)
	}

	// Dana has a network of her own
	danas, err := sam.World.AddNetwork(ctx, "dana", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, userAuth, ok := model.GetNetworkAdminUserAuth(ctx, danas.NetworkId)
	if !ok {
		t.Fatal("Dana's network has no owner")
	}
	var signIn model.AuthLoginWithPasswordResult
	site1LoginCall(t, ctx, sam.World.T3().Api(), http.MethodPost, "/auth/login-with-password", "", &model.AuthLoginWithPasswordArgs{
		UserAuth: userAuth, Password: "password", // the world's own for an account it makes
	}, &signIn)
	if signIn.Error != nil || signIn.Network == nil || signIn.Network.ByJwt == nil {
		t.Fatalf("Dana cannot sign in in her browser: %+v", signIn.Error)
	}
	dana := *sam
	dana.Network, dana.Credential, dana.Owner, dana.Phone, dana.Laptop = danas.T3Network, *signIn.Network.ByJwt, danas.Owner(), nil, nil
	off.userVariantWorld = &dana
	terminal := runSiteInstall(ctx, t, off, visit.App.Codes[0], address, served)
	terminal.AwaitListed(ctx, t, true)

	run.Complete()
	closing.Screens().Showed("computer", "ur.io/app", visit.App.Text)
	closing.Screens().Says("computer", "ur.io/app", visit.App.Codes...)
	finishSite1(ctx, t, closing, map[*sidecart3.T3Device]map[sidecar.Id]string{
		sam.Owner: {sam.Owner.Sidecar().Identity().SidecarId: "first device", sam.Laptop.Binding.SidecarId: "laptop",
			sam.Phone.app.Core().Identity().SidecarId: "phone", browserId: "browser"},
		danas.Owner(): {danas.Owner().Sidecar().Identity().SidecarId: "first device", terminal.Binding.SidecarId: "terminal"},
	}, map[*sidecart3.T3Device]*sidecart3.T3Network{sam.Owner: sam.Network, danas.Owner(): danas.T3Network}, sam.Owner)
}

// The most a network's devices may draw of the store's meter while nobody keeps a file there. The meter charges about 7 KB
// a request, most of it for the request itself, so this is some 300 requests. SITE-1's devices make 110 to 180, about 25
// of them for each entry of the config repo, which every device reads.
const siteQuietByteCount = 2 * 1024 * 1024

var errSiteNotShown = errors.New("it is not on the screen")

// Holds a network at the case's end to one admission of each named device, by the person's yes and nobody else's, and
// answers its log's record, for what else the person signed there.
func holdSiteNetwork(closing *caseClose, network *sidecart3.T3Network, config *sidecar.ConfigClient, names map[sidecar.Id]string) *sidecartest.CaseRecord {
	what, effects := "admission to "+network.Name, closing.Effects()
	for _, name := range names {
		effects.Did(what, name)
	}
	effects.Read(what, func(ctx context.Context) ([]string, error) {
		if err := config.CatchUp(ctx); err != nil {
			return nil, err
		}
		keys := []string{}
		for _, id := range config.State().SidecarIds() {
			keys = append(keys, cmp.Or(names[id], id.String()))
		}
		return keys, nil
	})
	return closing.authorityRecord(network.Name, config, names)
}

// Holds the transfer ledger of networks where nobody keeps a file to what their devices say to each other.
func holdSiteLedger(closing *caseClose, networks ...*sidecart3.T3Network) {
	ledger := closing.transferLedger(networks...)
	for _, network := range networks {
		ledger.DrawsAtMost(sidecar.QuotaMeterEvs+" "+network.Name, network.Name, siteQuietByteCount)
		ledger.DrawsAtMost(sidecar.QuotaMeterRelay+" "+network.Name, network.Name, closing.settings.RelayMostByteCount)
	}
}

// The case's end, network by network. The browser's own sign-out is the last thing Sam's log holds.
func finishSite1(ctx context.Context, t testing.TB, closing *caseClose, named map[*sidecart3.T3Device]map[sidecar.Id]string, networks map[*sidecart3.T3Device]*sidecart3.T3Network, sam *sidecart3.T3Device) {
	t.Helper()
	t3Networks := []*sidecart3.T3Network{}
	for owner, names := range named {
		t3Networks = append(t3Networks, networks[owner])
		record := holdSiteNetwork(closing, networks[owner], owner.Follower().Client(), names)
		record.Holds("sidecar_admit", "by first device")
		if owner == sam {
			record.Holds("sidecar_admit", "by first device")
			record.Holds("sidecar_admit", "by laptop")
			record.Holds("owner_confirm", "by laptop")
			record.Holds("sidecar_revoke", "by browser")
		}
		record.MayHold("repo_create(vault)", "the first device to need the network's vault makes it, in its own time")
	}
	holdSiteLedger(closing, t3Networks...)
	closing.finish(ctx, t)
}
