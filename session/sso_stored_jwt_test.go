package session

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"
)

// A stored token as this server writes it, spelled out: the servers released
// before it read the column too, so its form does not change.
// {"alg":"none","typ":"JWT"} . {"email":"synthetic@example.com","sub":"synthetic-subject"} . no signature
const storedSsoJwtExample = "eyJhbGciOiJub25lIiwidHlwIjoiSldUIn0" +
	".eyJlbWFpbCI6InN5bnRoZXRpY0BleGFtcGxlLmNvbSIsInN1YiI6InN5bnRoZXRpYy1zdWJqZWN0In0."

// Pure: the stored form keeps the subject and the email and nothing else of the
// token, it is its own stored form, every provider's reader of the column reads
// the email from it, and no provider's sign-in takes it.
func TestStoredSsoJwtKeepsTheSubjectAndEmail(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	token, err := gojwt.NewWithClaims(gojwt.SigningMethodRS256, gojwt.MapClaims{
		"iss":            "https://accounts.google.com",
		"aud":            "synthetic-client",
		"sub":            "synthetic-subject",
		"email":          "synthetic@example.com",
		"email_verified": true,
		"name":           "Synthetic Person",
		"given_name":     "Synthetic",
		"family_name":    "Person",
		"picture":        "https://example.com/synthetic.png",
		"username":       "synthetic_handle",
		"nonce":          "synthetic-nonce",
		"iat":            time.Now().Unix(),
		"exp":            time.Now().Add(time.Hour).Unix(),
	}).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}

	stored, err := StoredSsoJwt(token)
	if err != nil || stored != storedSsoJwtExample {
		t.Fatalf("stored %q (%v), want %q", stored, err, storedSsoJwtExample)
	}
	if again, err := StoredSsoJwt(stored); err != nil || again != stored {
		t.Fatalf("the stored form of a stored token is %q (%v)", again, err)
	}
	parts := strings.Split(stored, ".")
	claimsJson, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	claims := map[string]any{}
	if err := json.Unmarshal(claimsJson, &claims); err != nil {
		t.Fatal(err)
	}
	if len(parts) != 3 || parts[2] != "" || len(claims) != 2 || claims["sub"] != "synthetic-subject" || claims["email"] != "synthetic@example.com" {
		t.Fatalf("the stored token has %d parts and the claims %v", len(parts), claims)
	}

	readers := map[string]func(string) (userAuth string, userName string, err error){
		"apple": func(stored string) (string, string, error) {
			jwt, err := ParseAppleJwtUnverified(stored)
			if err != nil {
				return "", "", err
			}
			return jwt.UserAuth, jwt.UserName, nil
		},
		"google": func(stored string) (string, string, error) {
			jwt, err := ParseGoogleJwtUnverified(stored)
			if err != nil {
				return "", "", err
			}
			return jwt.UserAuth, jwt.UserName, nil
		},
		"microsoft": func(stored string) (string, string, error) {
			jwt, err := ParseMicrosoftJwtUnverified(stored)
			if err != nil {
				return "", "", err
			}
			return jwt.UserAuth, jwt.UserName, nil
		},
		"x": func(stored string) (string, string, error) {
			jwt, err := ParseXJwtUnverified(stored)
			if err != nil {
				return "", "", err
			}
			return jwt.UserAuth, jwt.UserName + jwt.Username, nil
		},
	}
	for provider, read := range readers {
		if userAuth, userName, err := read(stored); err != nil || userAuth != "synthetic@example.com" || userName != "" {
			t.Errorf("the %s reader reads the email %q and the name %q (%v)", provider, userAuth, userName, err)
		}
	}

	defer Testing_SetSsoJwkKeys([]any{&key.PublicKey})()
	defer Testing_SetSsoClientIds([]string{"synthetic-client"})()
	defer Testing_SetXSignInClient(&XSignInClient{ClientId: "synthetic-client", ClientSecret: "synthetic-secret"})()
	// the token itself signs in here, so the refusals below are of its stored form
	if _, err := ParseGoogleJwt(token); err != nil {
		t.Fatalf("the token was refused: %v", err)
	}
	signIns := map[string]func(string) error{
		"apple":     func(stored string) error { _, err := ParseAppleJwt(stored); return err },
		"google":    func(stored string) error { _, err := ParseGoogleJwt(stored); return err },
		"microsoft": func(stored string) error { _, err := ParseMicrosoftJwt(stored); return err },
		"x":         func(stored string) error { _, err := ParseXJwt(stored); return err },
	}
	for provider, signIn := range signIns {
		if err := signIn(stored); err == nil {
			t.Errorf("the stored token signs in with %s", provider)
		}
	}
}

// Pure: a token without a subject keeps its email, and what is no token, or has
// no email, has no stored form. The refusal quotes nothing of it.
func TestStoredSsoJwtOfOtherTokens(t *testing.T) {
	noSubject, err := NewStoredSsoJwt("", "synthetic@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := StoredSsoJwt(noSubject); err != nil || again != noSubject {
		t.Fatalf("without a subject: %q (%v), want %q", again, err, noSubject)
	}
	noEmail, err := gojwt.NewWithClaims(gojwt.SigningMethodHS256, gojwt.MapClaims{"sub": "synthetic-subject"}).SignedString([]byte("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	for _, unreadable := range []string{"", "synthetic", "synthetic.synthetic.synthetic", noEmail} {
		if stored, err := StoredSsoJwt(unreadable); err == nil || stored != "" || err.Error() != "Malformed jwt." {
			t.Errorf("%q has the stored form %q (%v)", unreadable, stored, err)
		}
	}
}
