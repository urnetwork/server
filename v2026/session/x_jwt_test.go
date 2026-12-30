package session

// The api's X identity tokens (x_jwt.go): minted for the configured client
// and verified only with this api's key, issuer and audience, HS256 only, with
// an expiry, an account id and an email. All ids and secrets are synthetic.

import (
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

func withXTestClient(t *testing.T, clientId string, clientSecret string) {
	t.Helper()
	pop := Testing_SetXSignInClient(&XSignInClient{ClientId: clientId, ClientSecret: clientSecret})
	t.Cleanup(pop)
}

func xTestClaims() XSignInClaims {
	return XSignInClaims{
		UserId:   "1234567890",
		Username: "Synthetic_Handle",
		Name:     "Synthetic Person",
		Email:    "person@example.com",
		Nonce:    "synthetic-nonce-0123456789",
	}
}

func TestXSignInTokenRoundTrip(t *testing.T) {
	withXTestClient(t, "synthetic-x-client", "synthetic-x-secret")
	token, err := MintXSignInToken(xTestClaims(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	xJwt, err := ParseXJwt(token)
	if err != nil {
		t.Fatal(err)
	}
	if xJwt.UserId != "1234567890" || xJwt.UserAuth != "person@example.com" || xJwt.UserName != "Synthetic Person" || xJwt.Username != "Synthetic_Handle" {
		t.Fatalf("parsed %+v", xJwt)
	}
	// the app reads the nonce claim without verifying
	parsed, _, err := gojwt.NewParser().ParseUnverified(token, gojwt.MapClaims{})
	if err != nil {
		t.Fatal(err)
	}
	if nonce := parsed.Claims.(gojwt.MapClaims)["nonce"]; nonce != "synthetic-nonce-0123456789" {
		t.Fatalf("nonce %v", nonce)
	}
	unverified, err := ParseXJwtUnverified(token)
	if err != nil || unverified.UserAuth != "person@example.com" || unverified.Username != "Synthetic_Handle" {
		t.Fatalf("unverified %+v, %v", unverified, err)
	}
}

// Another secret, another client, an expired token, another issuer, another
// algorithm and a token without an email never sign in.
func TestXSignInTokenRefusals(t *testing.T) {
	withXTestClient(t, "synthetic-x-client", "synthetic-x-secret")
	now := time.Now()
	valid, err := MintXSignInToken(xTestClaims(), now)
	if err != nil {
		t.Fatal(err)
	}
	expired, err := MintXSignInToken(xTestClaims(), now.Add(-XSignInTokenTtl-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	sign := func(method gojwt.SigningMethod, key any, claims gojwt.MapClaims) string {
		token, err := gojwt.NewWithClaims(method, claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	key := xSignInTokenKey(&XSignInClient{ClientId: "synthetic-x-client", ClientSecret: "synthetic-x-secret"})
	baseClaims := func() gojwt.MapClaims {
		return gojwt.MapClaims{
			"iss":   XSignInTokenIssuer,
			"aud":   "synthetic-x-client",
			"sub":   "1234567890",
			"email": "person@example.com",
			"exp":   now.Add(time.Minute).Unix(),
		}
	}
	otherIssuer := baseClaims()
	otherIssuer["iss"] = "https://accounts.google.com"
	noEmail := baseClaims()
	delete(noEmail, "email")
	noExpiry := baseClaims()
	delete(noExpiry, "exp")
	for name, token := range map[string]string{
		"expired":      expired,
		"other issuer": sign(gojwt.SigningMethodHS256, key, otherIssuer),
		"no email":     sign(gojwt.SigningMethodHS256, key, noEmail),
		"no expiry":    sign(gojwt.SigningMethodHS256, key, noExpiry),
		"hs384":        sign(gojwt.SigningMethodHS384, key, baseClaims()),
		"the secret":   sign(gojwt.SigningMethodHS256, []byte("synthetic-x-secret"), baseClaims()),
		"unsigned":     strings.TrimSuffix(valid, valid[strings.LastIndex(valid, ".")+1:]),
	} {
		if _, err := ParseXJwt(token); err == nil {
			t.Errorf("%s: parsed", name)
		}
	}

	// the same token under another secret or another client
	withXTestClient(t, "synthetic-x-client", "another-secret")
	if _, err := ParseXJwt(valid); err == nil {
		t.Error("another secret: parsed")
	}
	withXTestClient(t, "another-x-client", "synthetic-x-secret")
	if _, err := ParseXJwt(valid); err == nil {
		t.Error("another client: parsed")
	}

	// without a client nothing is minted or parsed
	withXTestClient(t, "", "")
	if _, err := MintXSignInToken(xTestClaims(), now); err == nil {
		t.Error("minted without a client")
	}
	if _, err := ParseXJwt(valid); err == nil {
		t.Error("parsed without a client")
	}
	if XSignInConfigured() {
		t.Error("configured without a client")
	}
}
