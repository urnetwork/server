package session

import (
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"testing"
	"time"

	"github.com/urnetwork/connect"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
)

func testingSsoKey(t testing.TB) *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	connect.AssertEqual(t, err, nil)
	return key
}

func testingSsoSignJwt(t testing.TB, method gojwt.SigningMethod, key any, claims gojwt.MapClaims) string {
	jwtSigned, err := gojwt.NewWithClaims(method, claims).SignedString(key)
	connect.AssertEqual(t, err, nil)
	return jwtSigned
}

// example claims from the doc comments in google_jwt.go / apple_jwt.go,
// with a live expiration
func testingGoogleClaims() gojwt.MapClaims {
	return gojwt.MapClaims{
		"iss":            "https://accounts.google.com",
		"aud":            "338638865390-cg4m0t700mq9073smhn9do81mr640ig1.apps.googleusercontent.com",
		"sub":            "100000000000000000001",
		"email":          "sample.person@example.com",
		"email_verified": true,
		"name":           "Sample Person",
		"iat":            time.Now().Add(-time.Hour).Unix(),
		"exp":            time.Now().Add(time.Hour).Unix(),
	}
}

func testingAppleClaims() gojwt.MapClaims {
	return gojwt.MapClaims{
		"iss":            "https://appleid.apple.com",
		"aud":            "com.bringyour.network",
		"sub":            "000001.00000000000000000000000000000001.0001",
		"email":          "sample.person@example.com",
		"email_verified": "true",
		"iat":            time.Now().Add(-time.Hour).Unix(),
		"exp":            time.Now().Add(time.Hour).Unix(),
	}
}

func TestValidateSsoClaimsAudienceAllowList(t *testing.T) {
	issuer := "https://issuer.example"
	allowedClientIds := []string{"web-client", "android-client", "ios-client"}

	tests := []struct {
		name    string
		claims  gojwt.MapClaims
		wantErr bool
	}{
		{
			name:   "first configured audience",
			claims: gojwt.MapClaims{"iss": issuer, "aud": "web-client"},
		},
		{
			name:   "middle configured audience",
			claims: gojwt.MapClaims{"iss": issuer, "aud": "android-client"},
		},
		{
			name:   "last configured audience",
			claims: gojwt.MapClaims{"iss": issuer, "aud": "ios-client"},
		},
		{
			name:   "one token audience matches",
			claims: gojwt.MapClaims{"iss": issuer, "aud": []any{"unrelated-client", "ios-client"}},
		},
		{
			name:    "single audience does not match",
			claims:  gojwt.MapClaims{"iss": issuer, "aud": "unrelated-client"},
			wantErr: true,
		},
		{
			name:    "no token audience matches",
			claims:  gojwt.MapClaims{"iss": issuer, "aud": []any{"unrelated-client", "other-client"}},
			wantErr: true,
		},
		{
			name:    "missing audience",
			claims:  gojwt.MapClaims{"iss": issuer},
			wantErr: true,
		},
		{
			name:    "malformed audience",
			claims:  gojwt.MapClaims{"iss": issuer, "aud": 42},
			wantErr: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validateSsoClaims(test.claims, []string{issuer}, allowedClientIds)
			if gotErr := err != nil; gotErr != test.wantErr {
				t.Fatalf("validateSsoClaims() error = %v, wantErr %v", err, test.wantErr)
			}
		})
	}
}

func TestParseGoogleJwt(t *testing.T) {
	key := testingSsoKey(t)
	keys := []any{&key.PublicKey}
	clientId := "338638865390-cg4m0t700mq9073smhn9do81mr640ig1.apps.googleusercontent.com"

	sign := func(claims gojwt.MapClaims) string {
		return testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, claims)
	}

	// valid token with the configured audience
	googleJwt, err := parseGoogleJwtWithKeys(sign(testingGoogleClaims()), keys, []string{clientId})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, googleJwt.UserAuth, "sample.person@example.com")
	connect.AssertEqual(t, googleJwt.UserName, "Sample Person")

	// `name` is optional in google id tokens (it is only present with the
	// profile scope and when the account has a display name). A token
	// without it must still authenticate, with an empty name like apple.
	claims := testingGoogleClaims()
	delete(claims, "name")
	googleJwt, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, googleJwt.UserAuth, "sample.person@example.com")
	connect.AssertEqual(t, googleJwt.UserName, "")

	// the stored token re-read path accepts the same nameless token
	claims = testingGoogleClaims()
	delete(claims, "name")
	googleJwt, err = ParseGoogleJwtUnverified(sign(claims))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, googleJwt.UserAuth, "sample.person@example.com")
	connect.AssertEqual(t, googleJwt.UserName, "")

	// a present but non-string name is ignored, not fatal
	claims = testingGoogleClaims()
	claims["name"] = 42
	googleJwt, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, googleJwt.UserName, "")

	// alternate issuer form
	claims = testingGoogleClaims()
	claims["iss"] = "accounts.google.com"
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertEqual(t, err, nil)

	// a valid token minted for another app must be rejected (token substitution)
	claims = testingGoogleClaims()
	claims["aud"] = "attacker-app.apps.googleusercontent.com"
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// audience list form: allowed if any audience matches
	claims = testingGoogleClaims()
	claims["aud"] = []any{"other", clientId}
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertEqual(t, err, nil)

	// multiple configured client ids (ios/android/web)
	googleClientIds := []string{
		clientId,
		"338638865390-sqtpdk41i165gu9sqa8mt7fs4sjtci59.apps.googleusercontent.com",
		"338638865390-tdgpupo59durdck5es80iukafh0or4uq.apps.googleusercontent.com",
	}
	for _, configuredClientId := range googleClientIds {
		claims = testingGoogleClaims()
		claims["aud"] = configuredClientId
		_, err = parseGoogleJwtWithKeys(sign(claims), keys, googleClientIds)
		connect.AssertEqual(t, err, nil)
	}

	// no configured client id: every token is refused
	claims = testingGoogleClaims()
	claims["aud"] = "attacker-app.apps.googleusercontent.com"
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, nil)
	connect.AssertNotEqual(t, err, nil)

	// wrong issuer
	claims = testingGoogleClaims()
	claims["iss"] = "https://accounts.evil.example"
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// expired
	claims = testingGoogleClaims()
	claims["exp"] = time.Now().Add(-time.Hour).Unix()
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// missing exp
	claims = testingGoogleClaims()
	delete(claims, "exp")
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// unverified email
	claims = testingGoogleClaims()
	claims["email_verified"] = false
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// missing email_verified
	claims = testingGoogleClaims()
	delete(claims, "email_verified")
	_, err = parseGoogleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// signed by a different key
	otherKey := testingSsoKey(t)
	_, err = parseGoogleJwtWithKeys(
		testingSsoSignJwt(t, gojwt.SigningMethodRS256, otherKey, testingGoogleClaims()),
		keys,
		[]string{clientId},
	)
	connect.AssertNotEqual(t, err, nil)

	// algorithm confusion: an hmac token must never validate against the
	// rsa public keys
	_, err = parseGoogleJwtWithKeys(
		testingSsoSignJwt(t, gojwt.SigningMethodHS256, []byte("attacker-secret"), testingGoogleClaims()),
		keys,
		[]string{clientId},
	)
	connect.AssertNotEqual(t, err, nil)
}

func TestParseAppleJwt(t *testing.T) {
	key := testingSsoKey(t)
	keys := []any{&key.PublicKey}
	clientId := "com.bringyour.network"

	sign := func(claims gojwt.MapClaims) string {
		return testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, claims)
	}

	// valid token with the configured audience.
	// apple emits email_verified as the string "true"
	appleJwt, err := parseAppleJwtWithKeys(sign(testingAppleClaims()), keys, []string{clientId})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, appleJwt.UserAuth, "sample.person@example.com")

	// bool email_verified also accepted
	claims := testingAppleClaims()
	claims["email_verified"] = true
	_, err = parseAppleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertEqual(t, err, nil)

	// a valid token minted for another app must be rejected (token substitution)
	claims = testingAppleClaims()
	claims["aud"] = "com.attacker.app"
	_, err = parseAppleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// multiple configured client ids (native and web, current and legacy)
	appleClientIds := []string{"network.ur", "network.ur.service", "com.bringyour.network", "com.bringyour.service"}
	for _, configuredClientId := range appleClientIds {
		claims = testingAppleClaims()
		claims["aud"] = configuredClientId
		_, err = parseAppleJwtWithKeys(sign(claims), keys, appleClientIds)
		connect.AssertEqual(t, err, nil)
	}

	// no configured client id: every token is refused
	claims = testingAppleClaims()
	claims["aud"] = "com.attacker.app"
	_, err = parseAppleJwtWithKeys(sign(claims), keys, nil)
	connect.AssertNotEqual(t, err, nil)

	// wrong issuer
	claims = testingAppleClaims()
	claims["iss"] = "https://appleid.evil.example"
	_, err = parseAppleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// expired
	claims = testingAppleClaims()
	claims["exp"] = time.Now().Add(-time.Hour).Unix()
	_, err = parseAppleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// unverified email (apple string form)
	claims = testingAppleClaims()
	claims["email_verified"] = "false"
	_, err = parseAppleJwtWithKeys(sign(claims), keys, []string{clientId})
	connect.AssertNotEqual(t, err, nil)

	// algorithm confusion: an hmac token must never validate against the
	// rsa public keys
	_, err = parseAppleJwtWithKeys(
		testingSsoSignJwt(t, gojwt.SigningMethodHS256, []byte("attacker-secret"), testingAppleClaims()),
		keys,
		[]string{clientId},
	)
	connect.AssertNotEqual(t, err, nil)
}

// the vault `client_id` field accepts a single value or a list, and a missing
// file or empty value leaves no accepted audience
func TestSsoAllowedClientIds(t *testing.T) {
	(&server.TestEnv{ApplyDbMigrations: false}).Run(t, func(t testing.TB) {
		// missing resource
		connect.AssertEqual(t, len(ssoAllowedClientIds("does_not_exist.yml")), 0)

		pop := server.Vault.PushSimpleResource("test_sso.yml", []byte(`client_id: "a.example"`))
		connect.AssertEqual(t, ssoAllowedClientIds("test_sso.yml"), []string{"a.example"})
		pop()

		pop = server.Vault.PushSimpleResource("test_sso.yml", []byte(`client_id:
  - "a.example"
  - "b.example"
`))
		connect.AssertEqual(t, ssoAllowedClientIds("test_sso.yml"), []string{"a.example", "b.example"})
		pop()

		// list entries are normalized and empty entries cannot accidentally
		// become accepted audiences
		pop = server.Vault.PushSimpleResource("test_sso.yml", []byte(`client_id:
  - "  web.example  "
  - ""
  - "mobile.example"
`))
		connect.AssertEqual(t, ssoAllowedClientIds("test_sso.yml"), []string{"web.example", "mobile.example"})
		pop()

		pop = server.Vault.PushSimpleResource("test_sso.yml", []byte(`client_id: ""`))
		connect.AssertEqual(t, len(ssoAllowedClientIds("test_sso.yml")), 0)
		pop()
	})
}

// Tests in other packages sign in through the real parsers for an audience
// they set, without the vault's client ids, which are read once per process.
// The override never reads those lists, so a later test can still set them
// through the vault (TestSetSsoJwkKeysVerifiesWithoutTheLiveKeySets).
func TestSetSsoClientIdsSetsTheAudience(t *testing.T) {
	googleClientId := "synthetic-google-client.example"
	appleClientId := "synthetic-apple-client.example"
	synthetic := func(claims gojwt.MapClaims, audience string) gojwt.MapClaims {
		claims["aud"] = audience
		claims["sub"] = "synthetic-subject"
		claims["email"] = "sso-audience@example.com"
		delete(claims, "name")
		return claims
	}

	key := testingSsoKey(t)
	defer Testing_SetSsoJwkKeys([]any{&key.PublicKey})()

	pop := Testing_SetSsoClientIds([]string{googleClientId, appleClientId})
	googleJwt, err := ParseGoogleJwt(testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, synthetic(testingGoogleClaims(), googleClientId)))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, googleJwt.UserAuth, "sso-audience@example.com")
	appleJwt, err := ParseAppleJwt(testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, synthetic(testingAppleClaims(), appleClientId)))
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, appleJwt.UserAuth, "sso-audience@example.com")

	// an audience the override does not list is refused as with the vault's
	_, err = ParseGoogleJwt(testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, synthetic(testingGoogleClaims(), "other-client.example")))
	connect.AssertEqual(t, err.Error(), "Invalid audience.")
	_, err = ParseAppleJwt(testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, synthetic(testingAppleClaims(), "other-client.example")))
	connect.AssertEqual(t, err.Error(), "Invalid audience.")

	// nested overrides restore in order
	popEmpty := Testing_SetSsoClientIds([]string{})
	_, err = ParseGoogleJwt(testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, synthetic(testingGoogleClaims(), googleClientId)))
	connect.AssertEqual(t, err.Error(), "Invalid audience.")
	popEmpty()
	connect.AssertEqual(t, *ssoClientIdsOverride.Load(), []string{googleClientId, appleClientId})
	pop()
	connect.AssertEqual(t, ssoClientIdsOverride.Load() == nil, true)
}

// A verified token carries the provider's subject, which a sign-in row keeps;
// a token re-read unverified never does, so a stored token binds nothing.
func TestSsoJwtSubjectOnlyFromVerifiedTokens(t *testing.T) {
	key := testingSsoKey(t)

	googleClaims := testingGoogleClaims()
	googleSigned := testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, googleClaims)
	google, err := parseGoogleJwtWithKeys(googleSigned, []any{&key.PublicKey}, []string{googleClaims["aud"].(string)})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, google.Subject, googleClaims["sub"].(string))
	googleUnverified, err := ParseGoogleJwtUnverified(googleSigned)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, googleUnverified.Subject, "")

	appleClaims := testingAppleClaims()
	appleSigned := testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, appleClaims)
	apple, err := parseAppleJwtWithKeys(appleSigned, []any{&key.PublicKey}, []string{appleClaims["aud"].(string)})
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, apple.Subject, appleClaims["sub"].(string))
	appleUnverified, err := ParseAppleJwtUnverified(appleSigned)
	connect.AssertEqual(t, err, nil)
	connect.AssertEqual(t, appleUnverified.Subject, "")
}

// An Apple token signs in for an hour after its issue, though it lasts a day: a
// browser keeps the address one came back in. A stored token is read at any age.
func TestAppleJwtSignsInForAnHour(t *testing.T) {
	key := testingSsoKey(t)
	keys := []any{&key.PublicKey}
	clientIds := []string{testingAppleClaims()["aud"].(string)}
	now := time.Now()
	for _, c := range []struct {
		name     string
		issuedAt any
		expires  time.Time
		refused  bool
		tooOld   bool
	}{
		{"new", now.Unix(), now.Add(24 * time.Hour), false, false},
		{"59 minutes old", now.Add(-59 * time.Minute).Unix(), now.Add(23 * time.Hour), false, false},
		{"61 minutes old", now.Add(-61 * time.Minute).Unix(), now.Add(23 * time.Hour), true, true},
		{"past Apple's own end", now.Add(-25 * time.Hour).Unix(), now.Add(-time.Hour), true, true},
		{"no issue time", nil, now.Add(24 * time.Hour), true, false},
		{"an issue time that is no number", "today", now.Add(24 * time.Hour), true, false},
		{"a clock 20 seconds ahead", now.Add(20 * time.Second).Unix(), now.Add(24 * time.Hour), false, false},
		{"issued in five minutes", now.Add(5 * time.Minute).Unix(), now.Add(24 * time.Hour), true, false},
	} {
		claims := testingAppleClaims()
		claims["exp"] = c.expires.Unix()
		if c.issuedAt == nil {
			delete(claims, "iat")
		} else {
			claims["iat"] = c.issuedAt
		}
		signed := testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, claims)
		parsed, err := parseAppleJwtWithKeys(signed, keys, clientIds)
		if (err != nil) != c.refused || (parsed == nil) != c.refused || errors.Is(err, ErrAppleTokenTooOld) != c.tooOld {
			t.Errorf("%s: %v, %v", c.name, parsed, err)
		}
		if stored, err := ParseAppleJwtUnverified(signed); err != nil || stored.UserAuth != claims["email"] {
			t.Errorf("%s: stored, it reads as %v, %v", c.name, stored, err)
		}
	}

	// only a token that Apple signed for us is called too old
	old := testingAppleClaims()
	old["iat"], old["exp"] = now.Add(-25*time.Hour).Unix(), now.Add(-time.Hour).Unix()
	if _, err := parseAppleJwtWithKeys(testingSsoSignJwt(t, gojwt.SigningMethodRS256, testingSsoKey(t), old), keys, clientIds); err == nil || errors.Is(err, ErrAppleTokenTooOld) {
		t.Errorf("another key's old token: %v", err)
	}
	old["iat"], old["exp"], old["aud"] = now.Add(-2*time.Hour).Unix(), now.Add(time.Hour).Unix(), "com.other.app"
	if _, err := parseAppleJwtWithKeys(testingSsoSignJwt(t, gojwt.SigningMethodRS256, key, old), keys, clientIds); err == nil || errors.Is(err, ErrAppleTokenTooOld) {
		t.Errorf("another app's old token: %v", err)
	}
}
