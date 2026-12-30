//go:build linux && sidecar_e2e && sidecar_pending && sidecar_localstack && sidecar_testhooks && sidecar_native_s5

package sidecare2e

// A person whose computer has no browser joins it with `ur login --device` and answers on ur.io's page
// (/authorize/device) in Chromium: the real ur, the built page and the real server.
//
//	no         ends ur's wait at once, and nothing joins
//	yes        joins the computer, which founds the account's network, once the person signed in again
//	a used code is a code that nothing waits for
//
// The page and the person at it are the site's own script, ur.io/astro/scripts/device-page-walk.mjs of the site's repo.

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/oauth"
	"github.com/urnetwork/sidecar"
)

const (
	// the walk's script, and the node that runs it
	userDevicePageWalkEnv = "UR_E2E_DEVICE_PAGE_WALK"
	userDevicePageNodeEnv = "UR_E2E_DEVICE_PAGE_NODE"
)

// What the person does at the page: device-page-walk.mjs's line.
type userDevicePageVisit struct {
	Api         string `json:"api"`
	Jwt         string `json:"jwt"`
	UserAuth    string `json:"user_auth"`
	Password    string `json:"password"`
	UserCode    string `json:"user_code"`
	ConsentCode string `json:"consent_code"`
	Approve     bool   `json:"approve"`
}

// What the page showed.
type userDevicePageView struct {
	Ready bool   `json:"ready"`
	Card  string `json:"card"`
	Said  string `json:"said"`
	Error string `json:"error"`
	// It asked for a new sign-in before it sent the answer.
	SignedInAgain bool `json:"signed_in_again"`
}

// The built page in a browser, and the person at it.
type userDevicePage struct {
	api     string
	login   string
	session string
	visits  *json.Encoder
	views   *json.Decoder
}

func startUserDevicePage(t testing.TB, ctx context.Context, world *World, network *WorldNetwork) *userDevicePage {
	t.Helper()
	// The page's api is api.bringyour.com. The browser's requests to it come here, and go to the world's api as they are.
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "the request was cut", http.StatusBadRequest)
			return
		}
		var sent any
		if 0 < len(body) {
			sent = json.RawMessage(body)
		}
		status, answer, err := world.T3().Api().Call(r.Context(), r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), sent)
		if err != nil {
			http.Error(w, "the api gave no answer", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write(answer)
	}))
	t.Cleanup(api.Close)

	command := exec.CommandContext(ctx, os.Getenv(userDevicePageNodeEnv), os.Getenv(userDevicePageWalkEnv))
	command.WaitDelay = 10 * time.Second
	command.Stderr = os.Stderr
	visits, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	views, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		visits.Close()
		command.Wait()
	})
	page := &userDevicePage{api: api.URL, login: userTerminalLogin(t, ctx, network), session: signInUserTerminalAccount(t, ctx, world, network),
		visits: json.NewEncoder(visits), views: json.NewDecoder(bufio.NewReader(views))}
	built := &userDevicePageView{}
	if err := page.views.Decode(built); err != nil || !built.Ready {
		t.Fatalf("the page was not built: %v", err)
	}
	return page
}

func (self *userDevicePage) visit(t testing.TB, prompt []string, approve bool) *userDevicePageView {
	t.Helper()
	if err := self.visits.Encode(&userDevicePageVisit{Api: self.api, Jwt: self.session, UserAuth: self.login, Password: userTerminalPassword,
		UserCode: prompt[2], ConsentCode: prompt[3], Approve: approve}); err != nil {
		t.Fatal(err)
	}
	view := &userDevicePageView{}
	if err := self.views.Decode(view); err != nil || view.Error != "" {
		t.Fatalf("the walk at the page failed: %v: %s", err, view.Error)
	}
	return view
}

func TestE2eTerminalDevicePage(t *testing.T) {
	binary := os.Getenv(nativePublicTlsBinaryEnv)
	for _, name := range []string{nativePublicTlsBinaryEnv, userDevicePageWalkEnv, userDevicePageNodeEnv} {
		if path := os.Getenv(name); path == "" {
			t.Skip("set " + name + ", with a ur built with this fixture's host table, the site's scripts/device-page-walk.mjs, and node")
		} else if !filepath.IsAbs(path) {
			t.Fatal(name + " must be an absolute path")
		}
	}
	requireLoopbackOnly(t, "a real ur at its own addresses")
	e2eTestEnv().Run(t, func(t testing.TB) {
		ctx, cancel := context.WithTimeout(t.Context(), 12*time.Minute)
		defer cancel()
		world, client, listener := newUserTerminalWorld(t, &userTerminalSettings{})
		t.Cleanup(installSite1DeviceGrant(t))
		account, err := world.T3().AddNetwork(ctx, "dana")
		if err != nil {
			t.Fatal(err)
		}
		network := &WorldNetwork{T3Network: account}
		terminal := newUserTerminalOn(t, ctx, world, network, startS5NativeUrDaemon(t, ctx, binary, world, client, listener, nil), "")
		userVariantCleanup(t, terminal.ur.close)
		page := startUserDevicePage(t, ctx, world, network)

		if !terminal.step(t, ctx, "say no", func(t testing.TB, ctx context.Context) {
			login := terminal.startSignIn(t, ctx, "login", "--device")
			defer login.stop()
			if login.prompt[1] != oauth.DeviceVerificationUri() || !strings.HasSuffix(login.prompt[1], "/authorize/device") {
				t.Fatalf("ur names another page: %s", login.prompt[1])
			}
			view := page.visit(t, login.prompt, false)
			if !strings.Contains(view.Card, login.prompt[3]) || !strings.HasPrefix(view.Said, "Not allowed") {
				t.Fatalf("the page after a no: %q after %q", view.Said, view.Card)
			}
			if printed, err := login.end(t); err == nil || strings.Contains(printed, "enrolled") {
				t.Fatalf("ur login after a no: %v: %q", err, printed)
			}
		}) {
			return
		}
		terminal.step(t, ctx, "say yes", func(t testing.TB, ctx context.Context) {
			login := terminal.startSignIn(t, ctx, "login", "--device")
			defer login.stop()
			view := page.visit(t, login.prompt, true)
			for _, want := range []string{login.prompt[3], "POST " + site1LoginKeyPath, "max_uses: 1", "duration_seconds: 300"} {
				if !strings.Contains(view.Card, want) {
					t.Fatalf("the card lacks %q: %q", want, view.Card)
				}
			}
			if !strings.HasPrefix(view.Said, "Allowed") {
				t.Fatalf("the page after a yes: %q", view.Said)
			}
			// the browser keeps a limited sign-in alone, and a device asks for a new one (owner decision 1356)
			if !view.SignedInAgain {
				t.Fatal("the page let a device join with no new sign-in")
			}
			printed, err := login.end(t)
			if err != nil || !userTerminalEnrolled(printed, sidecar.Id(network.NetworkId)) {
				t.Fatalf("ur login after a yes: %v: %q", err, printed)
			}
			// the account's first device is in at once, and its person has no recovery code
			if asked := login.wordsOffered.Load(); asked != 1 || !strings.Contains(printed, "you have no 12 words yet: ur keychain recovery-rotate makes them") {
				t.Fatalf("ur login offers the 12 words %d times, want once and how to get them later: %q", asked, printed)
			}
			// base 1 is what the first device writes to found its network
			if err := s5Wait(ctx, func() error { return terminal.ur.status(ctx, 1) }); err != nil {
				t.Fatalf("ur did not found the network: %v", err)
			}
			if again := page.visit(t, login.prompt, true); again.Card != "" || !strings.Contains(again.Said, "Nothing is waiting for this code") {
				t.Fatalf("a used code: %q after %q", again.Said, again.Card)
			}
		})
	})
}
