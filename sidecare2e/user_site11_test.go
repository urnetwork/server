//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks

package sidecare2e

// SITE-11: ur.io keeps somebody signed in, and asks for the sign-in again when it matters (owner decisions 1356 and 1358,
// session/AUTH.md section 4). The page is the site's own build with the sdk's program beside it, in Chromium, and its API is
// the world's.

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/controller"
	"github.com/urnetwork/server/model"
	"github.com/urnetwork/server/session"
	"github.com/urnetwork/sidecar/sidecartest"
)

const (
	// the sdk's program for a page (sdk/js), which the account's pages load
	userSite11SdkEnv   = "UR_SITE11_SDK"
	userSite11KeyName  = "Laptop"
	userSite11NewEmail = "dana.next@sidecar-fixture.test"
	// what the page's buttons and fields are called
	userSite11WebApp      = "Use the web app"
	userSite11MakeKey     = "Create API key"
	userSite11ChangeEmail = "Change email"
	userSite11SendCodes   = "Send codes"
	userSite11DeleteTeam  = "Delete Team"
	userSite11TypeName    = "Type the exact Team name to confirm"
)

//go:embed testdata/tier/sign_in_again.js
var userSite11Script string

var userSite11JwtPattern = regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)

// The way from the page to the world's API. It keeps every full sign-in that the page was given, and loses one answer when
// it is told to.
type userSite11Wire struct {
	next http.RoundTripper

	stateLock sync.Mutex
	full      []string
	// the next answer with a limited copy of a sign-in just made doesn't arrive
	loses bool
	lost  int
}

// See http.RoundTripper.
func (self *userSite11Wire) RoundTrip(request *http.Request) (*http.Response, error) {
	response, err := self.next.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	switch request.URL.Path {
	case "/auth/login-with-password", "/auth/network-switch":
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		response.Body = io.NopCloser(strings.NewReader(string(body)))
		self.full = append(self.full, userSite11JwtPattern.FindAllString(string(body), -1)...)
	case "/auth/network-refresh":
		if self.loses && 0 < len(self.full) {
			self.loses, self.lost = false, self.lost+1
			response.Body.Close()
			return nil, errors.New("the answer was lost")
		}
	}
	return response, nil
}

// The full sign-ins that the page was given so far, and the answers that it didn't get.
func (self *userSite11Wire) state() (full []string, lost int) {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Clone(self.full), self.lost
}

// The mail with the codes of a change of the address, by who got it. Other account mail goes nowhere.
type userSite11Mailbox struct {
	stateLock  sync.Mutex
	recipients []string
}

// See controller.MessageSender.
func (self *userSite11Mailbox) SendAccountMessageTemplate(userAuth string, template controller.Template, _ ...any) error {
	if _, ok := template.(*controller.AuthEmailChangeCodeTemplate); ok {
		self.stateLock.Lock()
		defer self.stateLock.Unlock()
		self.recipients = append(self.recipients, userAuth)
	}
	return nil
}

func (self *userSite11Mailbox) sorted() []string {
	self.stateLock.Lock()
	defer self.stateLock.Unlock()
	return slices.Sorted(slices.Values(self.recipients))
}

// Dana's browser on ur.io.
type userSite11Page struct {
	*tierPage
	t    testing.TB
	wire *userSite11Wire
}

// Opens a tab on ur.io with yesterday's sign-in in the browser's storage.
func openUserSite11Page(t testing.TB, site *tierSite, wire *userSite11Wire, kept string) *userSite11Page {
	t.Helper()
	var target struct{ TargetId string }
	site.browser.call(t, "", "Target.createTarget", map[string]string{"url": "about:blank"}, &target)
	var attached struct{ SessionId string }
	site.browser.call(t, "", "Target.attachToTarget", map[string]any{"targetId": target.TargetId, "flatten": true}, &attached)
	self := &userSite11Page{tierPage: &tierPage{site: site, targetId: target.TargetId, sessionId: attached.SessionId}, t: t, wire: wire}
	self.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
	self.call("Page.enable", nil, nil)
	// the container has no network but its own, where Chromium calls itself offline
	self.call("Page.addScriptToEvaluateOnNewDocument", map[string]string{
		"source": `Object.defineProperty(Navigator.prototype, "onLine", { get: () => true, configurable: true });` + "\n" + userSite11Script}, nil)
	self.open("/products")
	self.does(`localStorage.setItem("byJwt", ` + userSite11Word(t, kept) + `)`)
	return self
}

// word as the page's script writes it.
func userSite11Word(t testing.TB, word string) string {
	t.Helper()
	encoded, err := json.Marshal(word)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// Loads path anew, which ends all that the page held in its memory.
func (self *userSite11Page) open(path string) {
	self.t.Helper()
	var navigated struct{ ErrorText string }
	self.call("Page.navigate", map[string]string{"url": "https://" + tierSiteHost + path}, &navigated)
	if navigated.ErrorText != "" {
		self.t.Fatalf("%s: %s", path, navigated.ErrorText)
	}
	self.does(`(async () => { while (document.readyState !== "complete") await new Promise((resolve) => setTimeout(resolve, 20)); })()`)
}

// Runs expression to its end.
func (self *userSite11Page) does(expression string) {
	self.t.Helper()
	self.evaluate(expression, nil)
}

// Has the person do one of the things in testdata/tier/sign_in_again.js, with words.
func (self *userSite11Page) person(name string, result any, words ...string) {
	self.t.Helper()
	encoded := []string{}
	for _, word := range words {
		encoded = append(encoded, userSite11Word(self.t, word))
	}
	self.evaluate("site11."+name+"("+strings.Join(encoded, ", ")+")", result)
}

// Whether the page asks for the sign-in now.
func (self *userSite11Page) asks() bool {
	self.t.Helper()
	asks := false
	self.person("asks", &asks)
	return asks
}

// Waits for words on the page.
func (self *userSite11Page) reads(selector string, words ...string) string {
	self.t.Helper()
	shown := ""
	self.person("reads", &shown, append([]string{selector}, words...)...)
	return shown
}

// The browser keeps nothing that the API takes for a full sign-in: of all that the page was given, it holds the limited
// copies alone.
func (self *userSite11Page) requireLimitedAlone(ctx context.Context) {
	self.t.Helper()
	stored := ""
	self.person("stored", &stored)
	full, _ := self.wire.state()
	for _, jwt := range full {
		if strings.Contains(stored, jwt) {
			self.t.Fatal("the browser's storage holds a full sign-in")
		}
	}
	for _, jwt := range userSite11JwtPattern.FindAllString(stored, -1) {
		if claims, err := session.ParseByJwtUnverified(ctx, jwt); err != nil || !claims.Limited {
			self.t.Fatalf("the browser's storage holds a sign-in that isn't a limited one (%v)", err)
		}
	}
}

// Waits until the page has signed Dana out and left the app for the site, which ends its document, and requires that the
// browser has no sign-in any more.
func (self *userSite11Page) leavesTheApp(ctx context.Context) {
	self.t.Helper()
	userRecoveryWait(ctx, self.t, "the end of Dana's sign-in on the page", func() (bool, error) {
		var target struct{ TargetInfo struct{ Url string } }
		self.site.browser.call(self.t, "", "Target.getTargetInfo", map[string]string{"targetId": self.targetId}, &target)
		return !strings.HasPrefix(target.TargetInfo.Url, "https://"+tierSiteHost+"/app"), nil
	})
	self.open("/products")
	signedOut := false
	if self.evaluate(`localStorage.getItem("byJwt") === null`, &signedOut); !signedOut {
		self.t.Fatal("the browser still has a sign-in after its Team was deleted")
	}
}

// One call of the API with root, whose answer goes into result.
func callUserSite11(ctx context.Context, t testing.TB, world *World, method string, path string, root string, body any, result any) {
	t.Helper()
	status, answer, err := world.T3().Api().Call(ctx, method, path, root, body)
	if err != nil || status != http.StatusOK || json.Unmarshal(answer, result) != nil {
		t.Fatalf("%s %s answered HTTP %d, %v", method, path, status, err)
	}
}

// Dana's sign-in with her password, and the sign-in to the Team where the password opens another network of hers.
func signInUserSite11(ctx context.Context, t testing.TB, world *World, owner *WorldTeamMember, networkId server.Id) string {
	t.Helper()
	signedIn := &model.AuthLoginWithPasswordResult{}
	callUserSite11(ctx, t, world, http.MethodPost, "/auth/login-with-password", "",
		&model.AuthLoginWithPasswordArgs{UserAuth: owner.Email, Password: userTerminalPassword}, signedIn)
	if signedIn.Error != nil || signedIn.Network == nil || signedIn.Network.ByJwt == nil {
		t.Fatalf("Dana's sign-in: %+v", signedIn.Error)
	}
	jwt := *signedIn.Network.ByJwt
	if claims, err := session.ParseByJwtUnverified(ctx, jwt); err != nil {
		t.Fatal(err)
	} else if claims.NetworkId == networkId {
		return jwt
	}
	switched := &controller.NetworkSwitchResult{}
	callUserSite11(ctx, t, world, http.MethodPost, "/auth/network-switch", "Bearer "+jwt, &controller.NetworkSwitchArgs{NetworkId: networkId}, switched)
	if switched.Error != nil || switched.ByJwt == "" {
		t.Fatalf("Dana's sign-in to her Team: %+v", switched.Error)
	}
	return switched.ByJwt
}

// SITE-11. Dana signed in yesterday, and her browser is no device of her Team's. Its pages open and nothing asks her. The
// first act that matters asks for her sign-in, once: with it she makes a key, sends the codes for another address, and could
// delete the Team. The page loaded anew asks once more, and she deletes the Team with its name typed. With the stored
// sign-in, or with one from before the rule, the API refuses each of those acts, whoever sends them, and the browser never
// stores the full one. With chaos the API's answer to the page's first new sign-in is lost, and the page asks for it again.
func TestE2eUserSite11(t *testing.T) {
	requireTierSite(t)
	program := os.Getenv(userSite11SdkEnv)
	if program == "" {
		t.Skipf("SITE-11 requires a program built for a page: %s names none", userSite11SdkEnv)
	}
	qualification := readTierQualification(t, "SITE-11", "headless", 1)
	closing := newCaseClose(t, "SITE-11", nil)
	closing.leaveOut("nothing here is bought, and no file is written", sidecartest.CaseCheckMoney)
	closing.leaveOut("the Team's own log ends with the Team", sidecartest.CaseCheckRecord)
	closing.leaveOut("the case counts the keys, the mails with codes and the Team's end after each act that could make them", sidecartest.CaseCheckOnce)
	closing.settings.Privacy.NoCanaryReason = "all that Dana types is the API's own to read; the case looks through what her browser keeps instead"
	e2eTestEnv().Run(t, func(t testing.TB) {
		// the site's plans and the app's ask for both prices, each time that the page is loaded
		if err := closing.Surprises().Expect("the private environment has no price list, so api offers no plan for sale", sidecartest.CaseSurpriseError,
			`\[sub\]refusing to quote (monthly|yearly): no price is configured`, 0, 64); err != nil {
			t.Fatal(err)
		}
		worldSettings := DefaultWorldSettings()
		worldSettings.CaseClose = closing
		ruleTime := server.NowUtc().Add(-time.Hour)
		worldSettings.SidecarYamlLines = append(slices.Clone(worldSettings.SidecarYamlLines), "  full_sign_ins_since: "+ruleTime.Format(time.RFC3339))
		world := NewWorld(t, worldSettings)
		defer world.Close()
		ctx, cancel := world.StepContext(t.Context(), tierSiteTimeout)
		defer cancel()
		mailbox, previous := &userSite11Mailbox{}, controller.GetAWSMessageSender()
		controller.SetMessageSender(mailbox)
		defer controller.SetMessageSender(previous)
		teamSettings := DefaultWorldTeamSettings()
		teamSettings.Name, teamSettings.OwnerDeviceCount, teamSettings.Tags = "harbor", 1, nil
		team, err := world.AddTeamNetwork(ctx, teamSettings)
		if err != nil {
			t.Fatal(err)
		}
		dana := team.Owner

		renewed := struct {
			ByJwt string `json:"by_jwt"`
		}{}
		callUserSite11(ctx, t, world, http.MethodPost, "/auth/network-refresh", "Bearer "+signInUserSite11(ctx, t, world, dana, team.NetworkId),
			&controller.NetworkRefreshTokenArgs{Limited: true}, &renewed)
		kept := renewed.ByJwt
		if claims, err := session.ParseByJwtUnverified(ctx, kept); err != nil || !claims.Limited || claims.NetworkId != team.NetworkId {
			t.Fatalf("what the browser may keep of Dana's sign-in is no limited one of her Team (%v)", err)
		}
		// a sign-in from before the rule, which no claim marks
		before := session.NewByJwtWithCreateTime(team.NetworkId, dana.UserId, team.networkName, ruleTime.Add(-time.Hour), false, false)
		memberId := server.Id(dana.MemberId)
		before.MemberId = &memberId
		keys := func() []string {
			held := struct {
				ApiKeys []struct {
					Name string `json:"name"`
				} `json:"api_keys"`
			}{}
			callUserSite11(ctx, t, world, http.MethodGet, "/account/api-keys", "Bearer "+kept, nil, &held)
			names := []string{}
			for _, key := range held.ApiKeys {
				names = append(names, key.Name)
			}
			return names
		}
		for name, root := range map[string]string{"yesterday's sign-in": "Bearer " + kept, "a sign-in from before the rule": "Bearer " + before.Testing_Sign()} {
			networks := struct {
				Networks []struct {
					NetworkId server.Id `json:"network_id"`
				} `json:"networks"`
			}{}
			callUserSite11(ctx, t, world, http.MethodGet, "/account/networks", root, nil, &networks)
			if len(networks.Networks) == 0 {
				t.Fatalf("%s reads no network", name)
			}
			for path, body := range map[string]any{
				"/device/add":            map[string]any{},
				"/account/api-key":       map[string]any{"name": userSite11KeyName},
				"/auth/email-change":     &controller.AuthEmailChangeArgs{NewEmail: userSite11NewEmail},
				"/auth/add-auth":         map[string]any{},
				"/account/payout-wallet": map[string]any{"wallet_id": server.NewId()},
				"/auth/network-delete":   map[string]any{},
				"/network/team-delete":   &model.DeleteNetworkTeamArgs{NetworkId: team.NetworkId, NetworkName: team.networkName, MemberId: memberId},
			} {
				refusal := struct {
					Code string `json:"code"`
				}{}
				status, answer, err := world.T3().Api().Call(ctx, http.MethodPost, path, root, body)
				if err != nil || status != http.StatusForbidden || json.Unmarshal(answer, &refusal) != nil || refusal.Code != session.SignInAgainCode {
					t.Fatalf("POST %s with %s answered HTTP %d %s, %v", path, name, status, answer, err)
				}
			}
		}
		if made := keys(); len(made) != 0 || len(mailbox.sorted()) != 0 || model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Fatalf("the refused acts made keys %q and mail to %q", made, mailbox.sorted())
		}

		wire := &userSite11Wire{next: world.T3().Api().Transport(), loses: qualification.chaos}
		site := openTierSite(t, world.apiOrigin(), wire)
		site.files["/wasm/sdk.wasm"], site.files["/wasm/wasm_exec.js"] = readUserSite11Sdk(ctx, t, program)
		page := openUserSite11Page(t, site, wire, kept)
		page.open("/app")
		// Linux's app is offered first, and Dana stays with the web app
		page.person("press", nil, userSite11WebApp)
		for _, path := range []string{"/app/account", "/app/account/sessions", "/app/account/settings", "/app/account/profile", "/app/account/api-keys"} {
			page.person("go", nil, path)
			page.reads(`[data-acceptance="app-main"]`, "")
			if page.asks() {
				t.Fatalf("%s asks Dana for her sign-in", path)
			}
		}

		const browser, keyShown = "Dana's browser", "the key she made"
		screens := closing.Screens()
		page.person("type", nil, "Key name", userSite11KeyName)
		page.person("press", nil, userSite11MakeKey)
		asked := ""
		page.person("asked", &asked)
		screens.Showed(browser, "the question for her sign-in", asked)
		screens.Says(browser, "the question for her sign-in", "Sign in again")
		page.person("closeAsk", nil)
		if made := keys(); len(made) != 0 {
			t.Fatalf("a question that Dana closed made the keys %q", made)
		}
		page.person("press", nil, userSite11MakeKey)
		page.person("signIn", nil, dana.Email, userTerminalPassword)
		shown := page.reads(`[data-acceptance="api-key-created"]`, "Done")
		if made := keys(); !slices.Equal(made, []string{userSite11KeyName}) {
			t.Fatalf("Dana's new key: the API holds %q", made)
		}
		title, _, _ := strings.Cut(shown, "\n")
		screens.Showed(browser, keyShown, title)
		screens.Says(browser, keyShown, "Your new API key")
		page.requireLimitedAlone(ctx)
		page.person("press", nil, "Done")
		_, lost := wire.state()
		qualification.faults += lost

		// the same opening of the page asks for nothing more
		page.person("go", nil, "/app/account/profile")
		page.person("press", nil, userSite11ChangeEmail)
		page.person("type", nil, "New email", userSite11NewEmail)
		page.person("press", nil, userSite11SendCodes)
		page.reads(`[data-acceptance="email-change-codes"]`, "")
		addresses := []string{dana.Email, userSite11NewEmail}
		slices.Sort(addresses)
		if sent := mailbox.sorted(); !slices.Equal(sent, addresses) {
			t.Fatalf("the codes for Dana's new address went to %q", sent)
		}
		full, _ := wire.state()
		page.requireLimitedAlone(ctx)

		// loaded anew, the page has the stored one alone and asks before a name is typed
		page.open("/app/account/settings")
		page.person("press", nil, userSite11DeleteTeam)
		page.person("asked", &asked)
		typable := true
		if page.person("typable", &typable, userSite11TypeName); typable {
			t.Fatal("the page took a Team's name before the sign-in")
		}
		page.person("signIn", nil, dana.Email, userTerminalPassword)
		if again, _ := wire.state(); len(again) <= len(full) {
			t.Fatalf("the page asked for %d sign-ins, and %d after it was loaded anew", len(full), len(again))
		}
		page.person("type", nil, userSite11TypeName, team.networkName+"s")
		pressable := true
		if page.person("pressable", &pressable, userSite11DeleteTeam); pressable {
			t.Fatal("another name than the Team's lets it be deleted")
		}
		page.requireLimitedAlone(ctx)
		page.person("type", nil, userSite11TypeName, team.networkName)
		if model.IsNetworkDeleted(ctx, team.NetworkId) {
			t.Fatal("the Team went before Dana said so")
		}
		stands := &merge6World{computeLedgerWorld: &computeLedgerWorld{World: world}}
		restore := stands.answerNoSubscription(t, &merge6Team{WorldTeam: team})
		defer restore()
		page.person("press", nil, userSite11DeleteTeam)
		page.leavesTheApp(ctx)
		if !model.IsNetworkDeleted(ctx, team.NetworkId) || model.GetNetworkUser(ctx, dana.UserId) == nil {
			t.Fatal("Dana's deletion left the Team, or took her account with it")
		}
		page.requireLimitedAlone(ctx)
		// she signs in as before, to a network of her own
		signedIn := &model.AuthLoginWithPasswordResult{}
		callUserSite11(ctx, t, world, http.MethodPost, "/auth/login-with-password", "",
			&model.AuthLoginWithPasswordArgs{UserAuth: dana.Email, Password: userTerminalPassword}, signedIn)
		if signedIn.Error != nil || signedIn.Network == nil || signedIn.Network.ByJwt == nil {
			t.Fatalf("Dana's sign-in after her Team is gone: %+v", signedIn.Error)
		}
		if claims, err := session.ParseByJwtUnverified(ctx, *signedIn.Network.ByJwt); err != nil || claims.NetworkId == team.NetworkId {
			t.Fatalf("Dana's sign-in after her Team is gone opens the Team (%v)", err)
		}
		closing.finish(ctx, t)
	})
	qualification.finish(t)
}

// The sdk's program for a page, and Go's script that starts it, which belongs to the toolchain that built it.
func readUserSite11Sdk(ctx context.Context, t testing.TB, path string) (program []byte, starter []byte) {
	t.Helper()
	root, err := exec.CommandContext(ctx, "go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("the toolchain's folder: %v", err)
	}
	if program, err = os.ReadFile(path); err != nil {
		t.Fatal(err)
	}
	if starter, err = os.ReadFile(filepath.Join(strings.TrimSpace(string(root)), "lib/wasm/wasm_exec.js")); err != nil {
		t.Fatal(err)
	}
	return program, starter
}
