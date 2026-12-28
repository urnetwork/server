package model

import (
	"errors"
	"strings"
	"testing"

	"github.com/urnetwork/server/session"
)

// What a request may do with a token, by what the token was used for and what the
// request brings. No database: the rule alone.
func TestSignInTokenUseDecides(t *testing.T) {
	const secret = "synthetic-sign-in-secret"
	token := session.SignInToken{Hash: [32]byte{1}, Nonce: "synthetic-nonce"}
	noNonce := session.SignInToken{Hash: [32]byte{2}}
	bound := session.SignInToken{Hash: [32]byte{3}, Nonce: session.SignInNonce(secret)}

	request := func(kind signInTokenUseKind, secret string, by string) *signInTokenUse {
		return &signInTokenUse{token: token, provider: AuthTypeApple, kind: kind, secret: secret, by: by}
	}
	at := func(use *signInTokenUse, token session.SignInToken, provider AuthType) *signInTokenUse {
		use.token, use.provider = token, provider
		return use
	}
	const login, create, link = signInTokenUseLogin, signInTokenUseCreate, signInTokenUseLink

	for _, c := range []struct {
		name string
		use  *signInTokenUse
		// the token's first secret, "" for none, and what it was used for by whom
		firstSecret string
		usedFor     signInTokenUseKind
		usedBy      string
		checked     bool
		checkedBy   string
		googleOnce  bool
		want        signInTokenResult
	}{
		{name: "a new token", use: request(login, "", ""), want: signInTokenUsed},
		{name: "a new token's account", use: request(create, secret, ""), firstSecret: secret, want: signInTokenUsed},
		{name: "a new token's link", use: request(link, secret, "account"), firstSecret: secret, want: signInTokenUsed},
		{name: "another secret", use: request(login, "other", ""), firstSecret: secret, want: signInTokenRefusedSecret},
		{name: "no secret", use: request(create, "", ""), firstSecret: secret, want: signInTokenRefusedSecret},
		{name: "a secret too long for any client", use: request(login, strings.Repeat("s", 257), ""), want: signInTokenRefusedSecret},
		{name: "a secret that comes late, on a token not used", use: request(create, secret, ""), want: signInTokenUsed},
		{name: "a secret that comes late, on a used token", use: request(login, secret, "key"), usedFor: login, usedBy: "other", want: signInTokenRefusedUsed},

		{name: "the sign-in again without a key", use: request(login, secret, ""), firstSecret: secret, usedFor: login, usedBy: "key", want: signInTokenRefusedUsed},
		{name: "the sign-in again after one without a key", use: request(login, "", ""), usedFor: login, want: signInTokenRefusedUsed},
		{name: "the same sign-in request again", use: request(login, secret, "key"), firstSecret: secret, usedFor: login, usedBy: "key", want: signInTokenRepeated},
		{name: "the same key without the secret", use: request(login, "", "key"), firstSecret: secret, usedFor: login, usedBy: "key", want: signInTokenRefusedSecret},
		{name: "an account after a sign-in", use: request(create, secret, ""), firstSecret: secret, usedFor: login, usedBy: "key", want: signInTokenRefusedUsed},
		{name: "a link after a sign-in", use: request(link, secret, "account"), firstSecret: secret, usedFor: login, usedBy: "key", want: signInTokenRefusedUsed},

		{name: "a second account", use: request(create, secret, ""), firstSecret: secret, usedFor: create, want: signInTokenRefusedUsed},
		{name: "the look for the account", use: request(login, secret, "key"), firstSecret: secret, usedFor: create, want: signInTokenChecked},
		{name: "the look for the account without a secret", use: request(login, "", "key"), usedFor: create, want: signInTokenRefusedUsed},
		{name: "a secret first sent with the look", use: request(login, secret, "key"), usedFor: create, want: signInTokenRefusedUsed},
		{name: "the same look again", use: request(login, secret, "key"), firstSecret: secret, usedFor: create, checked: true, checkedBy: "key", want: signInTokenRepeated},
		{name: "a second look", use: request(login, secret, "other"), firstSecret: secret, usedFor: create, checked: true, checkedBy: "key", want: signInTokenRefusedUsed},
		{name: "a second look, neither with a key", use: request(login, secret, ""), firstSecret: secret, usedFor: create, checked: true, want: signInTokenRefusedUsed},
		{name: "a link after an account", use: request(link, secret, "account"), firstSecret: secret, usedFor: create, want: signInTokenRefusedUsed},

		{name: "the same account's link again", use: request(link, "", "account"), usedFor: link, usedBy: "account", want: signInTokenRepeated},
		{name: "another account's link", use: request(link, "", "other"), usedFor: link, usedBy: "account", want: signInTokenRefusedUsed},
		{name: "a sign-in after a link", use: request(login, "", "account"), usedFor: link, usedBy: "account", want: signInTokenRefusedUsed},

		{name: "Google without a nonce, again", use: at(request(login, "", ""), noNonce, AuthTypeGoogle), usedFor: login, want: signInTokenAgainWithoutNonce},
		{name: "Google without a nonce, again with a new secret", use: at(request(login, "other", ""), noNonce, AuthTypeGoogle), firstSecret: secret, usedFor: login, want: signInTokenAgainWithoutNonce},
		{name: "Google without a nonce, after its account", use: at(request(login, "", ""), noNonce, AuthTypeGoogle), usedFor: create, want: signInTokenAgainWithoutNonce},
		{name: "Google without a nonce, the first time", use: at(request(login, "", ""), noNonce, AuthTypeGoogle), want: signInTokenUsed},
		{name: "Google without a nonce, again, once the setting is on", use: at(request(login, "", ""), noNonce, AuthTypeGoogle), usedFor: login, googleOnce: true, want: signInTokenRefusedUsed},
		{name: "Google without a nonce, its secret, once the setting is on", use: at(request(login, "other", ""), noNonce, AuthTypeGoogle), firstSecret: secret, googleOnce: true, want: signInTokenRefusedSecret},
		{name: "Google with a nonce, again", use: at(request(login, "", ""), token, AuthTypeGoogle), usedFor: login, want: signInTokenRefusedUsed},
		{name: "Apple without a nonce, again", use: at(request(login, "", ""), noNonce, AuthTypeApple), usedFor: login, want: signInTokenRefusedUsed},

		{name: "a nonce made from the secret", use: at(request(login, secret, ""), bound, AuthTypeGoogle), firstSecret: secret, want: signInTokenUsed},
		{name: "a nonce made from the secret, first shown without it", use: at(request(login, "", ""), bound, AuthTypeGoogle), want: signInTokenRefusedSecret},
		{name: "a nonce made from the secret, first shown with another", use: at(request(login, "other", ""), bound, AuthTypeGoogle), want: signInTokenRefusedSecret},
		// a stranger who shows it first binds nothing but its own refusal
		{name: "a nonce made from the secret, after a stranger showed it", use: at(request(login, secret, ""), bound, AuthTypeGoogle), want: signInTokenUsed},
		{name: "a nonce made from the secret, the look for the account after a stranger showed it", use: at(request(login, secret, ""), bound, AuthTypeGoogle), usedFor: create, want: signInTokenChecked},
	} {
		func() {
			previous := signInGoogleWithoutNonceOnceOverride.Swap(&c.googleOnce)
			defer signInGoogleWithoutNonceOnceOverride.Store(previous)
			row := &signInTokenRow{
				secretHash:  c.use.hash("secret", c.firstSecret),
				usedFor:     c.usedFor,
				usedByHash:  c.use.hash("request", c.usedBy),
				checked:     c.checked,
				checkByHash: c.use.hash("request", c.checkedBy),
			}
			got, err := c.use.decide(row)
			if got != c.want {
				t.Errorf("%s: %s, want %s", c.name, got, c.want)
			}
			var refused *signInTokenRefusedError
			wantRefused := c.want == signInTokenRefusedUsed || c.want == signInTokenRefusedSecret
			if errors.As(err, &refused) != wantRefused || (refused != nil && refused.usedFor != c.usedFor) {
				t.Errorf("%s: the refusal is %v", c.name, err)
			}
		}()
	}
}

// Each provider's refusal names it, and none says more than to sign in again.
func TestSignInAgainNamesTheProvider(t *testing.T) {
	for provider, name := range map[AuthType]string{
		AuthTypeGoogle:    "Google",
		AuthTypeApple:     "Apple",
		AuthTypeMicrosoft: "Microsoft",
		AuthTypeX:         "X",
	} {
		if got, want := signInAgainMessage(provider), "Your sign-in with "+name+" has expired. Please sign in with "+name+" again."; got != want {
			t.Errorf("%s: %q, want %q", provider, got, want)
		}
	}
}
