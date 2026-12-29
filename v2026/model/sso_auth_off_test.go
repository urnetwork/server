package model

import (
	"os"
	"strings"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// While a provider is off its sign-in is refused before its token is looked
// at, with words the apps show; every other one goes on, and so does this one
// once the config no longer names it.
func TestSsoAuthOffRefusesTheProvider(t *testing.T) {
	t.Setenv("WARP_CONFIG_HOME", t.TempDir())
	pop := server.Config.PushSimpleResource("sso.yml", []byte("switched_off:\n  - google\n"))
	message := ssoAuthOffMessage(AuthTypeGoogle)
	if !SsoAuthOff(SsoAuthTypeGoogle) || !strings.Contains(message, "Google is off") || !strings.Contains(message, "support@ur.io") {
		t.Fatalf("google off: %q", message)
	}
	for _, authType := range []AuthType{AuthTypeApple, AuthTypeMicrosoft, AuthTypeX, AuthTypeSolana, ""} {
		if message := ssoAuthOffMessage(authType); message != "" {
			t.Fatalf("%q is refused with google off: %q", authType, message)
		}
	}
	pop()

	// one name needs no list
	pop = server.Config.PushSimpleResource("sso.yml", []byte("switched_off: google\n"))
	if !SsoAuthOff(SsoAuthTypeGoogle) || SsoAuthOff(SsoAuthTypeApple) {
		t.Fatal("one name does not switch its provider off")
	}
	pop()

	// no file at all
	if SsoAuthOff(SsoAuthTypeGoogle) {
		t.Fatal("no file switched google off")
	}
	for _, config := range []string{"switched_off: []\n", "switched_off:\n", "{}\n", "switched_off: [\n"} {
		pop := server.Config.PushSimpleResource("sso.yml", []byte(config))
		if SsoAuthOff(SsoAuthTypeGoogle) {
			t.Fatalf("%q switched google off", config)
		}
		pop()
	}
}

// Each way in asks before it reads the token.
func TestSsoAuthOffIsAskedOnEveryWayIn(t *testing.T) {
	for path, before := range map[string]string{
		"auth_model.go":         `parseSsoAuthJwt("login"`,
		"network_model.go":      `parseSsoAuthJwt("network create"`,
		"network_user_model.go": `ParseAuthJwt(*authArgs.AuthJwt`,
	} {
		source := readSsoAuthOffTestSource(t, path)
		asked, parsed := strings.Index(source, "ssoAuthOffMessage("), strings.Index(source, before)
		if asked < 0 || parsed < 0 || parsed < asked {
			t.Errorf("%s reads the token at %d, asks whether the provider is off at %d", path, parsed, asked)
		}
	}
}

func readSsoAuthOffTestSource(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}
