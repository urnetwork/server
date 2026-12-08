package model

// The blocked email domains (email_domain_block.go) through what the routes
// call: NetworkCreate (/auth/network-create), AuthVerifyCreateCode
// (/auth/verify-send, and the sign-up and password sign-in that send a code),
// AuthPasswordResetCreateCode (/auth/password-reset) and AuthLoginWithPassword.
// The domain is listed in the vault resource, as an operator lists one without
// a deploy. TestEmailDomainBlockRefusesSignUpAndCodes uses only what the code
// before the block has, and fails there: a listed domain took sign-ups and was
// sent codes like any other.

import (
	"context"
	"strings"
	"testing"

	"github.com/urnetwork/connect"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/session"
)

// An email sign-in with a password at userAuth for the user, verified.
func addVerifiedUserAuth(t testing.TB, ctx context.Context, userId server.Id, userAuth string, password string) {
	passwordSalt := createPasswordSalt()
	err := addUserAuth(
		&AddUserAuthArgs{
			UserId:       userId,
			UserAuth:     &userAuth,
			PasswordHash: computePasswordHashV1([]byte(password), passwordSalt),
			PasswordSalt: passwordSalt,
			Verified:     true,
		},
		ctx,
	)
	connect.AssertEqual(t, err, nil)
}

// err is the 400 refusal of a code to a blocked domain, which names the other
// ways to sign in.
func requireEmailDomainCodeRefusal(t testing.TB, err error, what string) {
	t.Helper()
	if err == nil || !strings.HasPrefix(err.Error(), "400 ") || !strings.Contains(err.Error(), "Google, Apple") {
		t.Fatalf("%s: err = %v, want the 400 refusal of the blocked domain", what, err)
	}
}

// A domain listed in the vault takes no email sign-up and is sent no code, at
// the domain or a subdomain of it: the sign-up is refused with the code
// email_domain_blocked and a message in the caller's language that names
// Google, Apple and a seed phrase, and creates no network; a verification
// code to an account's unverified address there and a password reset code to
// a verified one are refused with a 400. The verified account still signs in
// with its password. Another domain is unchanged. Before, all were admitted.
func TestEmailDomainBlockRefusesSignUpAndCodes(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		ctx := context.Background()
		defer server.Vault.PushSimpleResource("email_domain_block.yml", []byte("blocked_domains:\n  - farm.example\n"))()

		// a sign-up at the listed domain
		networkCount := CountNetworks(ctx)
		signUp := regressionSession(ctx, "198.51.100.30:41000")
		defer signUp.Cancel()
		signUp.Header["Accept-Language"] = []string{"es-MX,es;q=0.9,en;q=0.5"}
		userAuth := "new-" + emailClaimTestId() + "@farm.example"
		password := "SomeValidPassword123!"
		result, err := NetworkCreate(NetworkCreateArgs{
			UserAuth:    &userAuth,
			Password:    &password,
			NetworkName: emailClaimTestName("blocked"),
			Terms:       true,
		}, signUp)
		if err != nil || result == nil || result.Error == nil || result.Network != nil || result.VerificationRequired != nil {
			t.Fatalf("a sign-up at the listed domain: result=%+v err=%v, want a refusal", result, err)
		}
		if result.Error.Code != "email_domain_blocked" {
			t.Fatalf("the sign-up refusal has code %q, want email_domain_blocked", result.Error.Code)
		}
		if !strings.Contains(result.Error.Message, "Google, Apple o una frase semilla") {
			t.Fatalf("the sign-up refusal for a Spanish reader says %q", result.Error.Message)
		}
		if !strings.HasPrefix(result.Error.Error(), "400 ") {
			t.Fatalf("the sign-up refusal is %q, want a 400", result.Error.Error())
		}
		if count := CountNetworks(ctx); count != networkCount {
			t.Fatalf("the refused sign-up created %d networks", count-networkCount)
		}

		// an unverified address at a subdomain of the listed domain, and a
		// verified one at the domain, of accounts that hold them
		unverifiedUserId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "test", unverifiedUserId)
		unverified := "early-" + emailClaimTestId() + "@mail.farm.example"
		addUnverifiedUserAuth(t, ctx, unverifiedUserId, unverified)
		_, err = AuthVerifyCreateCode(AuthVerifyCreateCodeArgs{UserAuth: unverified}, regressionSession(ctx, "198.51.100.31:41001"))
		requireEmailDomainCodeRefusal(t, err, "a verification code to the subdomain")

		verifiedUserId := server.NewId()
		Testing_CreateNetwork(ctx, server.NewId(), "test", verifiedUserId)
		verified := "member-" + emailClaimTestId() + "@farm.example"
		addVerifiedUserAuth(t, ctx, verifiedUserId, verified, "member-password-123")
		_, err = AuthPasswordResetCreateCode(AuthPasswordResetCreateCodeArgs{UserAuth: verified}, regressionSession(ctx, "198.51.100.32:41002"))
		requireEmailDomainCodeRefusal(t, err, "a password reset code to the domain")
		signIn := emailClaimPasswordSignIn(t, regressionSession(ctx, "198.51.100.33:41003"), verified, "member-password-123")
		if signIn.Network == nil || signIn.Network.ByJwt == nil {
			t.Fatalf("the verified account at the listed domain did not sign in: %+v", signIn)
		}

		// another domain is unchanged
		other := "new-" + emailClaimTestId() + "@other.example"
		otherResult, err := NetworkCreate(NetworkCreateArgs{
			UserAuth:    &other,
			Password:    &password,
			NetworkName: emailClaimTestName("unblocked"),
			Terms:       true,
		}, regressionSession(ctx, "203.0.113.130:41004"))
		if err != nil || otherResult.Error != nil || otherResult.VerificationRequired == nil {
			t.Fatalf("a sign-up at another domain: result=%+v err=%v", otherResult, err)
		}
		if _, err := verifyCodeTestSend(regressionSession(ctx, "203.0.113.131:41005"), other, VerifyCodeNumeric, nil); err != nil {
			t.Fatalf("a code to another domain was refused: %v", err)
		}
	})
}

// The vault list is read on every call, so a domain added or removed there
// takes effect at the next call; a list with a malformed entry, or that is not
// a list, blocks nothing it names, so a typo cannot block every address.
func TestEmailDomainBlockVaultListIsReadPerCallAndFailsClosed(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		push := func(resource string) func() {
			return server.Vault.PushSimpleResource("email_domain_block.yml", []byte(resource))
		}
		require := func(userAuth string, want bool, what string) {
			t.Helper()
			if got := EmailDomainBlocked(userAuth); got != want {
				t.Fatalf("%s: EmailDomainBlocked(%q) = %t, want %t", what, userAuth, got, want)
			}
		}

		pop := push("blocked_domains: []\n")
		require("a@farm.example", false, "an empty list")
		pop()

		pop = push("blocked_domains:\n  - farm.example\n")
		require("a@farm.example", true, "the listed domain")
		require("b@x.y.farm.example", true, "a subdomain of the listed domain")
		require("c@other.example", false, "another domain")
		require("+16095550100", false, "a phone number")
		pop()

		for _, malformed := range []string{
			// a public suffix would block every address under it
			"blocked_domains:\n  - farm.example\n  - example\n",
			"blocked_domains:\n  - farm.example\n  - com\n",
			"blocked_domains:\n  - farm.example\n  - \"*.example\"\n",
			"blocked_domains:\n  - farm.example\n  - user@farm.example\n",
			"blocked_domains: farm.example\n",
			"blocked_domains: [farm.example\n",
		} {
			pop = push(malformed)
			require("a@farm.example", false, "a malformed list "+strings.ReplaceAll(malformed, "\n", " "))
			require("b@other.example", false, "a malformed list "+strings.ReplaceAll(malformed, "\n", " "))
			pop()
		}

		// an update takes effect without a restart
		pop = push("blocked_domains:\n  - other.example\n")
		require("a@farm.example", false, "before the update")
		require("b@other.example", true, "before the update")
		pop()
		pop = push("blocked_domains:\n  - farm.example\n")
		defer pop()
		require("a@farm.example", true, "after the update")
		require("b@other.example", false, "after the update")
	})
}

// Privacy forwarding and alias services reach a real inbox, so no committed
// list blocks them (owner, 2026-12-08): each domain of
// privacy_forwarding_domains.conf takes sign-ups and codes, whatever the
// disposable list says, and the farm's list names none of them.
func TestPrivacyForwardingDomainsAreNotBlocked(t *testing.T) {
	server.DefaultTestEnv().Run(t, func(t testing.TB) {
		defer server.Vault.PushSimpleResource("email_domain_block.yml", []byte("blocked_domains: []\n"))()
		domains := emailDomainBlockConfEntries(privacyForwardingDomainsConf)
		if len(domains) < 30 {
			t.Fatalf("privacy_forwarding_domains.conf holds %d domains, want the 30 services", len(domains))
		}
		farm := committedEmailDomainBlockSet(farmEmailDomainsConf)
		for _, domain := range domains {
			if EmailDomainBlocked("someone@" + domain) {
				t.Errorf("the privacy forwarding domain %s is blocked", domain)
			}
			if farm[domain] {
				t.Errorf("the farm's list names the privacy forwarding domain %s", domain)
			}
		}
	})
}

// The refusal reaches the client through a session: a session with no
// Accept-Language is answered in English.
func TestEmailDomainBlockedCodeMessageDefaultsToEnglish(t *testing.T) {
	clientSession := session.Testing_CreateClientSession(context.Background(), nil)
	if message := EmailDomainBlockedCodeMessage(clientSession); !strings.HasPrefix(message, "We can't send codes") {
		t.Fatalf("the code refusal without a language is %q", message)
	}
	if message := EmailDomainBlockedCodeMessage(nil); !strings.HasPrefix(message, "We can't send codes") {
		t.Fatalf("the code refusal without a session is %q", message)
	}
}
