package controller

// The sign-in methods the api lists (auth_sign_in_methods_controller.go): the
// apps show a provider's button only when the api lists it, so a provider
// without its server configuration shows none. All ids and secrets are
// synthetic.

import (
	"slices"
	"testing"

	"github.com/urnetwork/server/v2026"
)

// Google and Apple always, Microsoft only while microsoft.yml has its sign-in
// client and an audience, in the stack's order.
func TestSignInMethodsListMicrosoftOnlyWhenConfigured(t *testing.T) {
	withSignInMethodsTestVault(t)
	methods := func() []string {
		result, err := SignInMethods(nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.Methods
	}

	if got := methods(); !slices.Equal(got, []string{"google", "apple"}) {
		t.Fatalf("without microsoft.yml: %v, want [google apple]", got)
	}

	// the sign-in client without an audience cannot sign in with its token
	popClientOnly := server.Vault.PushSimpleResource("microsoft.yml", []byte(`sign_in_oauth:
  client_id: "synthetic-microsoft-client"
  client_secret: "synthetic-microsoft-secret"
`))
	if got := methods(); !slices.Equal(got, []string{"google", "apple"}) {
		t.Fatalf("without an audience: %v, want [google apple]", got)
	}
	popClientOnly()

	// an audience without the secret cannot exchange the code
	popNoSecret := server.Vault.PushSimpleResource("microsoft.yml", []byte(`client_id: "synthetic-microsoft-client"
sign_in_oauth:
  client_id: "synthetic-microsoft-client"
`))
	if got := methods(); !slices.Equal(got, []string{"google", "apple"}) {
		t.Fatalf("without a secret: %v, want [google apple]", got)
	}
	popNoSecret()

	pop := server.Vault.PushSimpleResource("microsoft.yml", []byte(signInMethodsTestMicrosoftYml))
	if got := methods(); !slices.Equal(got, []string{"google", "apple", "microsoft"}) {
		t.Fatalf("configured: %v, want [google apple microsoft]", got)
	}
	pop()

	if got := methods(); !slices.Equal(got, []string{"google", "apple"}) {
		t.Fatalf("after microsoft.yml was removed: %v, want [google apple]", got)
	}
}

// X is listed, last, only while x.yml has its client.
func TestSignInMethodsListXOnlyWhenConfigured(t *testing.T) {
	withSignInMethodsTestVault(t)
	methods := func() []string {
		result, err := SignInMethods(nil)
		if err != nil {
			t.Fatal(err)
		}
		return result.Methods
	}
	if got := methods(); !slices.Equal(got, []string{"google", "apple"}) {
		t.Fatalf("without x.yml: %v, want [google apple]", got)
	}
	popX := server.Vault.PushSimpleResource("x.yml", []byte(`sign_in_oauth:
  client_id: "synthetic-x-client"
  client_secret: "synthetic-x-secret"
`))
	defer popX()
	if got := methods(); !slices.Equal(got, []string{"google", "apple", "x"}) {
		t.Fatalf("with x.yml: %v, want [google apple x]", got)
	}
	popMicrosoft := server.Vault.PushSimpleResource("microsoft.yml", []byte(signInMethodsTestMicrosoftYml))
	defer popMicrosoft()
	if got := methods(); !slices.Equal(got, []string{"google", "apple", "microsoft", "x"}) {
		t.Fatalf("with both: %v, want [google apple microsoft x]", got)
	}
}
