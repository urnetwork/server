package controller

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// A provider config switched off leaves the list for `off`, Google and Apple
// too, and comes back with the config. Google and Apple were always listed, so
// neither could be taken off the apps' sign-in screens.
func TestSignInMethodsOffIsListedApart(t *testing.T) {
	withSignInMethodsTestVault(t)
	list := func() *SignInMethodsResult {
		result, err := SignInMethods(nil)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	pop := server.Config.PushSimpleResource("sso.yml", []byte("switched_off: [Google, microsoft]\n"))
	// microsoft has no configuration here, so it is not there to be off
	if got := list(); !slices.Equal(got.Methods, []string{"apple"}) || !slices.Equal(got.Off, []string{"google"}) {
		t.Fatalf("google off: %+v", got)
	}
	pop()

	pop = server.Config.PushSimpleResource("sso.yml", []byte("web_connect:\n  redirect_url: \"https://example.com\"\n"))
	defer pop()
	got := list()
	if !slices.Equal(got.Methods, []string{"google", "apple"}) || len(got.Off) != 0 {
		t.Fatalf("nothing off: %+v", got)
	}
	// the answer an app had before is the same
	content, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != `{"methods":["google","apple"]}` {
		t.Fatalf("the answer: %s", content)
	}
}
