package session

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"math/big"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

// A verified token is known by its signed part: the same signature written in
// another way still verifies and is the same token, and any other claim makes
// another one.
func TestSignInTokenIsKnownByItsSignedPart(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	clientIds := []string{"338638865390-cg4m0t700mq9073smhn9do81mr640ig1.apps.googleusercontent.com"}
	claims := testingGoogleClaims()
	claims["nonce"] = "synthetic-nonce"
	signed := testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, claims)
	read := func(jwt string) *SignInToken {
		t.Helper()
		if _, err := parseGoogleJwtWithKeys(jwt, []any{&key.PublicKey}, clientIds); err != nil {
			t.Fatalf("the token does not verify: %v", err)
		}
		token, err := ReadSignInToken(jwt)
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	first := read(signed)
	if first.Nonce != "synthetic-nonce" || first.ExpireTime.Unix() != claims["exp"].(int64) {
		t.Fatalf("read %+v", first)
	}

	// 256 bytes leave four unused bits in the last character
	last := strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", signed[len(signed)-1])
	respelled := signed[:len(signed)-1] + string("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"[last|1])
	if respelled == signed {
		t.Fatal("the signature has no other spelling")
	}
	if again := read(respelled); again.Hash != first.Hash {
		t.Fatal("a respelled signature makes another token")
	}

	claims["jti"] = "another"
	if other := read(testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, claims)); other.Hash == first.Hash {
		t.Fatal("two tokens have one hash")
	}
}

func TestSignInTokenReadsOnlyWhatIsThere(t *testing.T) {
	encode := func(payload string) string {
		return "e30." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".x"
	}
	expireTime := time.Now().Add(time.Hour).Unix()
	exp := big.NewInt(expireTime).String()
	for name, jwt := range map[string]string{
		"two parts":     "e30.e30",
		"four parts":    encode(`{"exp":`+exp+`}`) + ".x",
		"no payload":    "e30.%.x",
		"no json":       encode(`{`),
		"no expiry":     encode(`{"nonce":"n"}`),
		"expiry a text": encode(`{"exp":"` + exp + `"}`),
	} {
		if token, err := ReadSignInToken(jwt); err == nil {
			t.Errorf("%s: read %+v", name, token)
		}
	}
	for nonce, want := range map[string]string{
		`"exp":` + exp:                 "",
		`"nonce":7,"exp":` + exp:       "",
		`"Nonce":"other","exp":` + exp: "",
		`"nonce":"n","exp":` + exp:     "n",
	} {
		token, err := ReadSignInToken(encode("{" + nonce + "}"))
		if err != nil || token.Nonce != want || token.ExpireTime.Unix() != expireTime {
			t.Errorf("%s: read %+v, %v", nonce, token, err)
		}
	}
}

// The clients compute the same nonce (sdk sign_in_secret_test.go has the pair).
func TestSignInNonceNamesItsSecret(t *testing.T) {
	const secret = "synthetic-sign-in-secret"
	nonce := SignInNonce(secret)
	if want := "ur1-MqZ0ZgUDplE3rK33iRrJyysd7BpbZptJKOb2E6h1kuE"; nonce != want {
		t.Errorf("nonce %q, want %q", nonce, want)
	}
	if nonce == SignInNonce(secret+"x") {
		t.Error("two secrets have one nonce")
	}
	for value, want := range map[string]bool{
		nonce:                 true,
		"":                    false,
		nonce[:len(nonce)-1]:  false,
		nonce[4:]:             false,
		"synthetic-nonce":     false,
		"UR1-" + nonce[4:]:    false,
		"ur1-synthetic-nonce": false,
		"xxx-" + nonce[4:]:    false,
		nonce + "x":           false,
	} {
		if got := (&SignInToken{Nonce: value}).NonceNamesSecret(); got != want {
			t.Errorf("%q names a secret: %t, want %t", value, got, want)
		}
	}
}
