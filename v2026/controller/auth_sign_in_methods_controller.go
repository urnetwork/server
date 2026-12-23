package controller

// The sign-in providers this api completes, for the apps' and ur.io's sign-in
// stack (GET /auth/sign-in-methods). Every app shows a provider's button only
// when the api lists it (sdk sso_sign_in_methods.go), so a provider whose
// server configuration is missing never shows a button that fails: Microsoft
// was listed on 2026-12-06 with no microsoft.yml on Main, and every attempt
// ended in not_configured.
//
// The list is in the stack's order: Google, Apple, Microsoft, X. Google and
// Apple are listed always: every api has signed them in, with the apps' own
// native flows or the browser callbacks. Microsoft is listed once
// microsoft.yml has its sign-in client and an audience
// (MicrosoftSignInConfigured), X once x.yml has its client
// (XSignInConfigured). An api without this route (before 2026-12-06) is
// answered by the sdk with Google and Apple only.

import (
	"github.com/urnetwork/server/v2026/session"
)

const (
	SignInMethodGoogle    = "google"
	SignInMethodApple     = "apple"
	SignInMethodMicrosoft = "microsoft"
	SignInMethodX         = "x"
)

type SignInMethodsResult struct {
	// in the stack's order
	Methods []string `json:"methods"`
}

// signInMethodConfigured answers whether a provider's server configuration is
// complete; tests replace it.
var signInMethodConfigured = func(method string) bool {
	switch method {
	case SignInMethodGoogle, SignInMethodApple:
		return true
	case SignInMethodMicrosoft:
		return MicrosoftSignInConfigured()
	case SignInMethodX:
		return XSignInConfigured()
	default:
		return false
	}
}

// the stack's order
var signInMethodOrder = []string{
	SignInMethodGoogle,
	SignInMethodApple,
	SignInMethodMicrosoft,
	SignInMethodX,
}

func SignInMethods(clientSession *session.ClientSession) (*SignInMethodsResult, error) {
	methods := []string{}
	for _, method := range signInMethodOrder {
		if signInMethodConfigured(method) {
			methods = append(methods, method)
		}
	}
	return &SignInMethodsResult{
		Methods: methods,
	}, nil
}
