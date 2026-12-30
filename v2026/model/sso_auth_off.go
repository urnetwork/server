package model

// A single sign-on provider that is switched off: config sso.yml's optional
// list
//
//	switched_off: [google]
//
// of the providers' names (SsoAuthType). For a provider with a security
// problem, which has to stop signing people in at once, in every version of
// every app. While a provider is on the list, no sign-in, no new network and
// no added sign-in method is taken with it, whatever token it gave, and the
// apps and ur.io are told (GET /auth/sign-in-methods). Accounts keep their
// sign-in with it, and people who are signed in stay signed in.
//
// One more place reads a provider's token and does not ask: a sign-up with X is
// named after its handle first (network_name_x.go). It signs nobody in, and the
// creation of the network is then refused.
//
// The list is read at each use and the resolver keeps an unchanged file, so a
// service follows the config it runs with. No file, no list or an unreadable
// one switches nothing off.

import (
	"fmt"
	"slices"
	"strings"

	"github.com/urnetwork/glog/v2026"

	"github.com/urnetwork/server/v2026"
)

const ssoAuthOffResourceName = "sso.yml"

// The providers' names as a person knows them.
var ssoAuthNames = map[SsoAuthType]string{
	SsoAuthTypeGoogle:    "Google",
	SsoAuthTypeApple:     "Apple",
	SsoAuthTypeMicrosoft: "Microsoft",
	SsoAuthTypeX:         "X",
}

// Whether config switched a provider off.
func SsoAuthOff(authType SsoAuthType) bool {
	resource, err := server.Config.SimpleResource(ssoAuthOffResourceName)
	if err != nil {
		return false
	}
	c, err := resource.ParseE()
	if err != nil {
		glog.Errorf("[auth]%s cannot be read, so it switches no sign-in off\n", ssoAuthOffResourceName)
		return false
	}
	off, ok := c["switched_off"].([]any)
	if !ok {
		// one name without a list, which must not leave the provider on
		off = []any{c["switched_off"]}
	}
	return slices.ContainsFunc(off, func(value any) bool {
		name, _ := value.(string)
		return SsoAuthType(strings.ToLower(strings.TrimSpace(name))) == authType
	})
}

// The refusal of a sign-in with a provider that is off, "" while it is not.
// The apps show it as it is (sdk SignInRefusalText).
func ssoAuthOffMessage(authType AuthType) string {
	name, ok := ssoAuthNames[SsoAuthType(authType)]
	if !ok || !SsoAuthOff(SsoAuthType(authType)) {
		return ""
	}
	return fmt.Sprintf("Sign-in with %s is off right now. Use another sign-in of your account, or write to support@ur.io.", name)
}
