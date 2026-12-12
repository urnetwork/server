package model

// A new account signing in with X is named after its X handle
// (network_name_x.go): a free handle as is, a taken one with the smallest free
// suffix, an invalid one normalized; an existing account keeps its name. All
// handles, names and emails are synthetic.

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/urnetwork/server/v2026"
	"github.com/urnetwork/server/v2026/session"
)

func xNameTestTaken(names ...string) func(networkName string) bool {
	taken := map[string]bool{}
	for _, name := range names {
		taken[name] = true
	}
	return func(networkName string) bool {
		return taken[networkName]
	}
}

func TestXHandleNetworkNameOfAFreeHandleIsTheHandle(t *testing.T) {
	if got := xHandleNetworkName("CryptoAlice", xNameTestTaken()); got != "cryptoalice" {
		t.Fatalf("free handle: %q, want cryptoalice", got)
	}
}

func TestXHandleNetworkNameOfATakenHandleGetsTheSmallestFreeSuffix(t *testing.T) {
	if got := xHandleNetworkName("alice_b", xNameTestTaken("alice-b")); got != "alice-b-1" {
		t.Fatalf("taken handle: %q, want alice-b-1", got)
	}
	if got := xHandleNetworkName("alice_b", xNameTestTaken("alice-b", "alice-b-1", "alice-b-2")); got != "alice-b-3" {
		t.Fatalf("taken handle and suffixes: %q, want alice-b-3", got)
	}
}

func TestXHandleNetworkNameOfAnInvalidHandleIsNormalized(t *testing.T) {
	for handle, want := range map[string]string{
		// uppercase and underscores
		"@Alice_B_Smith": "alice-b-smith",
		// too short for the apps' 6 characters: the smallest suffix that
		// makes it long enough
		"bob":   "bob-10",
		"ab":    "ab-100",
		"alice": "alice-1",
		// nothing usable
		"___": "x-user",
		// runs of separators and edge dashes
		"__Max__Power__": "max-power",
	} {
		got := xHandleNetworkName(handle, xNameTestTaken())
		if got != want {
			t.Errorf("handle %q: %q, want %q", handle, got, want)
		}
		if _, err := ValidateNetworkName(got); err != nil || len(got) < 6 {
			t.Errorf("handle %q: %q is not a valid network name of 6 characters or more: %v", handle, got, err)
		}
	}
}

func TestIsXHandleNetworkName(t *testing.T) {
	for networkName, want := range map[string]bool{
		"alice-b":    true,
		"Alice-B":    true,
		"alice-b-2":  true,
		"alice-b-02": false,
		"alice-b-x":  false,
		"alice-bob":  false,
		"other-name": false,
	} {
		if got := isXHandleNetworkName("Alice_B", networkName); got != want {
			t.Errorf("%q: %t, want %t", networkName, got, want)
		}
	}
}

func xNameTestToken(t *testing.T, handle string, email string) string {
	t.Helper()
	pop := session.Testing_SetXSignInClient(&session.XSignInClient{ClientId: "synthetic-x-client", ClientSecret: "synthetic-x-secret"})
	t.Cleanup(pop)
	token, err := session.MintXSignInToken(session.XSignInClaims{
		UserId:   "1234567890",
		Username: handle,
		Name:     "Synthetic Person",
		Email:    email,
		Nonce:    "synthetic-nonce-0123456789",
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// The sign-up's name: the handle's free name when it asks for none or for
// the handle's own name (also when that was taken in between), else the name
// the person typed.
func TestXSignUpNetworkName(t *testing.T) {
	ctx := context.Background()
	token := xNameTestToken(t, "Alice_B", "alice@example.com")
	takenNames := map[string]bool{}
	taken := func(ctx context.Context, networkName string) bool {
		return takenNames[networkName]
	}
	suggest := func(ctx context.Context, handle string) string {
		return xHandleNetworkName(handle, func(networkName string) bool {
			return takenNames[networkName]
		})
	}

	if got := xSignUpNetworkName(ctx, "", token, taken, suggest); got != "alice-b" {
		t.Fatalf("no name asked: %q, want alice-b", got)
	}
	if got := xSignUpNetworkName(ctx, "alice-b", token, taken, suggest); got != "alice-b" {
		t.Fatalf("the handle's name, free: %q, want alice-b", got)
	}
	// taken between the login's suggestion and the sign-up
	takenNames["alice-b"] = true
	if got := xSignUpNetworkName(ctx, "alice-b", token, taken, suggest); got != "alice-b-1" {
		t.Fatalf("the handle's name, taken since: %q, want alice-b-1", got)
	}
	// a name the person typed is theirs to keep or fix
	if got := xSignUpNetworkName(ctx, "my-own-name", token, taken, suggest); got != "my-own-name" {
		t.Fatalf("a typed name: %q, want my-own-name", got)
	}
	// not an X token: the name is untouched
	if got := xSignUpNetworkName(ctx, "", "not-a-token", taken, suggest); got != "" {
		t.Fatalf("not an X token: %q", got)
	}
}

// A new account signing in with X gets the handle's free name to start its
// sign-up with.
func TestXSignInOfANewAccountSuggestsTheHandle(t *testing.T) {
	fake := newSsoLoginFakeStore()
	store := fake.store()
	suggested := []string{}
	store.suggestXNetworkName = func(ctx context.Context, handle string) string {
		suggested = append(suggested, handle)
		return xHandleNetworkName(handle, xNameTestTaken("alice-b"))
	}
	args := ssoLoginTestArgs(AuthTypeX, "alice@example.com")
	args.AuthJwt.UserName = "Alice B"
	args.AuthJwt.XUsername = "Alice_B"
	result, err := handleLoginParsedAuthJwtWithStore(args, context.Background(), store)
	if err != nil || result.Network != nil {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if result.NetworkName == nil || *result.NetworkName != "alice-b-1" || len(suggested) != 1 || suggested[0] != "Alice_B" {
		t.Fatalf("network name %v, suggested for %v", result.NetworkName, suggested)
	}
	if result.UserName == nil || *result.UserName != "Alice B" {
		t.Fatalf("user name %v", result.UserName)
	}

	// another provider's new account gets no name
	other, err := handleLoginParsedAuthJwtWithStore(ssoLoginTestArgs(AuthTypeMicrosoft, "new@example.com"), context.Background(), store)
	if err != nil || other.NetworkName != nil {
		t.Fatalf("microsoft sign-up: %+v, %v", other, err)
	}
}

// An existing account signing in with X keeps its network name, and its first
// X sign-in links X there.
func TestXSignInOfAnExistingAccountKeepsItsName(t *testing.T) {
	ctx := context.Background()
	fake := newSsoLoginFakeStore()
	store := fake.store()
	store.suggestXNetworkName = func(ctx context.Context, handle string) string {
		t.Fatalf("an existing account was named after %q", handle)
		return ""
	}
	userId := server.NewId()
	fake.passwordAuths["alice@example.com"] = userId
	fake.addNetwork(userId, "existing-name")

	args := ssoLoginTestArgs(AuthTypeX, "Alice@Example.com")
	args.AuthJwt.XUsername = "Alice_B"
	result, err := handleLoginParsedAuthJwtWithStore(args, ctx, store)
	if err != nil || result.Network == nil || result.NetworkName != nil {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
	if len(fake.signed) != 1 || !strings.Contains(fake.signed[0], "name=existing-name") {
		t.Fatalf("signed %v, want the existing name", fake.signed)
	}
	if len(fake.addedSso) != 1 || fake.addedSso[0].AuthJwtType != SsoAuthTypeX || fake.addedSso[0].UserId != userId {
		t.Fatalf("linked %+v", fake.addedSso)
	}
}

// X is an SSO provider, and ParseAuthJwt routes its token.
func TestXIsAnSsoAuthType(t *testing.T) {
	if !isSsoAuthType(AuthTypeX) {
		t.Fatal("x is not an SSO auth type")
	}
	token := xNameTestToken(t, "Alice_B", "alice@example.com")
	parsed, err := ParseAuthJwt(token, AuthTypeX)
	if err != nil || parsed.AuthType != AuthTypeX || parsed.UserAuth != "alice@example.com" || parsed.XUsername != "Alice_B" {
		t.Fatalf("parsed %+v, %v", parsed, err)
	}
	if _, err := ParseAuthJwt("not-a-token", AuthTypeX); err == nil {
		t.Fatal("a malformed X token parsed")
	}
	if shapeError := networkCreateAuthShapeError(NetworkCreateArgs{AuthJwt: &token, AuthJwtType: func() *string { s := "x"; return &s }()}); shapeError != nil {
		t.Fatalf("an X sign-up is refused by its shape: %v", shapeError.Message)
	}
}
