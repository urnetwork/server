package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/model"
	"github.com/urnetwork/server/v2026/router"
	"github.com/urnetwork/server/v2026/session"
)

// The file the child writes its codes and tokens to, one a line, and the marker
// of the child's run.
const authCodeLogChildEnv = "URNETWORK_TEST_AUTH_CODE_LOG_CHILD"

// A one-time sign-in code, and the token it is redeemed for, are in no log line,
// at the most verbose level either: not when the code is made, redeemed,
// presented again, presented late or cut short, and not when its request cannot
// be read. A sign-in handed from the browser extension to ur.io is such a code,
// so whoever reads a log could otherwise sign in as its account.
func TestAuthCodeIsInNoLogLine(t *testing.T) {
	secretsPath := filepath.Join(t.TempDir(), "secrets")
	command := exec.CommandContext(
		t.Context(),
		os.Args[0],
		"-test.run=^TestAuthCodeLogChild$",
		"-test.count=1",
		"-logtostderr=true",
		"-v=2",
	)
	command.Env = append(os.Environ(), authCodeLogChildEnv+"="+secretsPath)
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("the child failed: %v", err)
	}
	// the log was on and read: the router's lines for both routes
	for _, line := range []string{"[h]request (*model.AuthCodeCreateArgs)", "[h]request (*model.AuthCodeLoginArgs)"} {
		if !bytes.Contains(output, []byte(line)) {
			t.Fatalf("the child's log lacks %q", line)
		}
	}
	secrets, err := os.ReadFile(secretsPath)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Fields(string(secrets))
	if len(lines) != 5 {
		t.Fatalf("the child wrote %d secrets, want 4 codes and a token", len(lines))
	}
	for i, secret := range lines {
		// either end of it is too much
		for _, part := range []string{secret[:32], secret[len(secret)-32:]} {
			if bytes.Contains(output, []byte(part)) {
				t.Errorf("secret %d of the child is in its log", i)
			}
		}
	}
}

// The child process of TestAuthCodeIsInNoLogLine: a process of its own, so that
// the log flags and what is read of the log are only its.
func TestAuthCodeLogChild(t *testing.T) {
	secretsPath := os.Getenv(authCodeLogChildEnv)
	if secretsPath == "" {
		t.Skip("runs in the child process of TestAuthCodeIsInNoLogLine")
	}
	env := server.DefaultTestEnv()
	env.RerunCount = 0
	env.Run(t, func(t testing.TB) {
		defer session.Testing_SetSessionCreationEnabled(true)()
		ctx := t.Context()
		networkId, userId := server.NewId(), server.NewId()
		model.Testing_CreateNetwork(ctx, networkId, "auth-code-log-"+networkId.String(), userId)
		claims := session.NewByJwt(networkId, userId, "auth-code-log", false, false)
		if _, err := session.MintNetworkSession(ctx, claims, "password"); err != nil {
			t.Fatal(err)
		}
		bearer := claims.Testing_Sign()

		apiRouter := router.NewRouter(ctx, []*router.Route{
			router.NewRoute("POST", "/auth/code-create", AuthCodeCreate),
			router.NewRoute("POST", "/auth/code-login", AuthCodeLogin),
		})
		post := func(path string, bearer string, body string) *httptest.ResponseRecorder {
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			r.RemoteAddr = "192.0.2.71:4500"
			if bearer != "" {
				r.Header.Set("Authorization", "Bearer "+bearer)
			}
			w := httptest.NewRecorder()
			apiRouter.ServeHTTP(w, r)
			return w
		}
		secrets := []string{}
		create := func() string {
			result := &model.AuthCodeCreateResult{}
			w := post("/auth/code-create", bearer, `{}`)
			if err := json.Unmarshal(w.Body.Bytes(), result); err != nil || result.AuthCode == "" {
				t.Fatalf("no code was made: %d", w.Code)
			}
			secrets = append(secrets, result.AuthCode)
			return result.AuthCode
		}
		login := func(code string) *model.AuthCodeLoginResult {
			body, err := json.Marshal(map[string]any{"auth_code": code, "request_id": server.NewId()})
			if err != nil {
				t.Fatal(err)
			}
			result := &model.AuthCodeLoginResult{}
			w := post("/auth/code-login", "", string(body))
			if err := json.Unmarshal(w.Body.Bytes(), result); err != nil {
				t.Fatalf("the login was answered %d", w.Code)
			}
			return result
		}
		refused := func(name string, code string) {
			if result := login(code); result.Error == nil || result.ByJwt != "" {
				t.Fatalf("%s code signed in", name)
			}
		}

		used := create()
		signedIn := login(used)
		if signedIn.Error != nil || signedIn.ByJwt == "" {
			t.Fatal("a new code did not sign in")
		}
		secrets = append(secrets, signedIn.ByJwt)
		refused("a used", used)
		expired := create()
		server.Tx(ctx, func(tx server.PgTx) {
			server.RaisePgResult(tx.Exec(ctx, `UPDATE auth_code SET end_time = $2 WHERE auth_code = $1`, expired, server.NowUtc().Add(-time.Minute)))
		})
		refused("an expired", expired)
		refused("a cut", create()[:100])
		// a body that ends early
		if w := post("/auth/code-login", "", `{"auth_code":"`+create()); w.Code != http.StatusBadRequest {
			t.Fatalf("an unreadable login was answered %d", w.Code)
		}

		glog.Flush()
		if err := os.WriteFile(secretsPath, []byte(strings.Join(secrets, "\n")), 0600); err != nil {
			t.Fatal(err)
		}
	})
}
