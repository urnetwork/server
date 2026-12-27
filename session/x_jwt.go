package session

// Sign in with X. X's OAuth 2.0 issues no identity token, so the api's X
// callback (controller auth_x_oauth_controller.go) reads the X account after
// its code exchange and hands the app an identity token of its own: a JWT
// signed with HS256 under a key derived from the X client secret (x.yml
// sign_in_oauth.client_secret), which only this api holds. The app signs in
// with it through /auth/login, signs up with it through /auth/network-create,
// or adds it through /auth/add-auth, and those verify it here.
//
// The token names the X account by its id (`sub`), its handle (`username`,
// without "@"), its display name (`name`) and the email X confirmed
// (`email`), which is the account identity as for the other providers: an X
// account without a confirmed email does not sign in (the callback says so).
// It carries the attempt's `nonce`, which the app checks, and lives
// XSignInTokenTtl. Its audience is the X client id, so a token minted for one
// client never signs in under another.
//
// x.yml (vault):
//
//	sign_in_oauth:
//	  client_id: "<the OAuth 2.0 client id>"
//	  client_secret: "<the OAuth 2.0 client secret>"
//	  # optional; the callback url as registered with X when the public api
//	  # origin is not the one in the request. Default:
//	  # https://<request host>/auth/x/callback
//	  redirect_uri: "https://api.bringyour.com/auth/x/callback"
//	  # optional; default https://ur.io/auth/x/callback
//	  web_return_url: "https://ur.io/auth/x/callback"
//	  # optional; the app's own token at X, with which a claimed account is read again before a name moves. Without it
//	  # nobody can claim a network name with X
//	  lookup_token: "<the app-only bearer token>"
//
// The file is read on every request, so an x.yml delivered after the api
// started is used at once.

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"net/mail"
	"strings"
	"sync/atomic"
	"time"

	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
)

// The issuer of the api's X identity tokens.
const XSignInTokenIssuer = "urnetwork-x-sign-in"

// How long an X identity token signs in: the app uses it at once.
const XSignInTokenTtl = 10 * time.Minute

// The X sign-in client: the OAuth 2.0 client, the registered callback url and
// the web return when pinned.
type XSignInClient struct {
	ClientId     string
	ClientSecret string
	RedirectUri  string
	WebReturnUrl string
	// the app's own token for reading an account by its id: a claim on a network
	// name is read again with it, day by day, with nobody signed in
	// (controller/network_name_x_controller.go). "" claims no name
	LookupToken string
}

var xSignInClientOverride atomic.Pointer[XSignInClient]

// The client of x.yml, read on every call, or the one a test set with
// Testing_SetXSignInClient. False without a client id and secret.
func XSignInClientFromVault() (*XSignInClient, bool) {
	if client := xSignInClientOverride.Load(); client != nil {
		return client, client.ClientId != "" && client.ClientSecret != ""
	}
	resource, err := server.Vault.SimpleResource("x.yml")
	if err != nil {
		return nil, false
	}
	c, err := resource.ParseE()
	if err != nil {
		return nil, false
	}
	section, ok := c["sign_in_oauth"].(map[string]any)
	if !ok {
		return nil, false
	}
	str := func(key string) string {
		value, _ := section[key].(string)
		return strings.TrimSpace(value)
	}
	client := &XSignInClient{
		ClientId:     str("client_id"),
		ClientSecret: str("client_secret"),
		RedirectUri:  str("redirect_uri"),
		WebReturnUrl: str("web_return_url"),
		LookupToken:  str("lookup_token"),
	}
	if client.ClientId == "" || client.ClientSecret == "" {
		return nil, false
	}
	return client, true
}

// Testing_SetXSignInClient uses client in place of x.yml (an empty client
// id or secret is no client). The returned pop restores the previous one.
func Testing_SetXSignInClient(client *XSignInClient) func() {
	if client == nil {
		client = &XSignInClient{}
	}
	previous := xSignInClientOverride.Swap(client)
	return func() {
		xSignInClientOverride.Store(previous)
	}
}

// The key of the api's X identity tokens: derived from the client secret, so
// it rotates with the secret and is never the secret itself.
func xSignInTokenKey(client *XSignInClient) []byte {
	mac := hmac.New(sha256.New, []byte(client.ClientSecret))
	mac.Write([]byte("urnetwork x sign-in token v1"))
	return mac.Sum(nil)
}

// The X account an identity token names.
type XJwt struct {
	// X's user id
	UserId string
	// the email X confirmed, the account identity
	UserAuth string
	// the display name, else the handle
	UserName string
	// the handle, without "@"
	Username string
}

// The X account and the attempt's nonce, for MintXSignInToken.
type XSignInClaims struct {
	UserId   string
	Username string
	Name     string
	Email    string
	Nonce    string
}

// The api's identity token for an X account, signed for the configured client.
func MintXSignInToken(claims XSignInClaims, now time.Time) (string, error) {
	client, ok := XSignInClientFromVault()
	if !ok {
		return "", errors.New("not_configured")
	}
	if strings.TrimSpace(claims.UserId) == "" || strings.TrimSpace(claims.Email) == "" {
		return "", errors.New("An X identity token needs the account id and email.")
	}
	mapClaims := gojwt.MapClaims{
		"iss":      XSignInTokenIssuer,
		"aud":      client.ClientId,
		"sub":      claims.UserId,
		"email":    claims.Email,
		"username": claims.Username,
		"iat":      now.Unix(),
		"exp":      now.Add(XSignInTokenTtl).Unix(),
	}
	if claims.Name != "" {
		mapClaims["name"] = claims.Name
	}
	if claims.Nonce != "" {
		mapClaims["nonce"] = claims.Nonce
	}
	return gojwt.NewWithClaims(gojwt.SigningMethodHS256, mapClaims).SignedString(xSignInTokenKey(client))
}

// Verifies an X identity token: HS256 under this api's key, its issuer, the
// configured client as its audience, an expiry, and an account id and email.
func ParseXJwt(jwtSigned string) (*XJwt, error) {
	client, ok := XSignInClientFromVault()
	if !ok {
		return nil, errors.New("Sign in with X is not configured.")
	}
	token, err := gojwt.Parse(
		jwtSigned,
		func(token *gojwt.Token) (any, error) {
			return xSignInTokenKey(client), nil
		},
		// only the api's own hmac; never a key the token names
		gojwt.WithValidMethods([]string{"HS256"}),
		gojwt.WithExpirationRequired(),
		gojwt.WithIssuer(XSignInTokenIssuer),
		gojwt.WithAudience(client.ClientId),
	)
	if err != nil {
		return nil, errors.New("Could not verify signed token.")
	}
	claims, ok := token.Claims.(gojwt.MapClaims)
	if !ok {
		return nil, errors.New("Malformed jwt.")
	}
	return xJwtFromClaims(claims)
}

// ParseXJwtUnverified does not verify the signature or claims. It must only
// be used to re-read a token that ParseXJwt verified when it was first
// presented, never on untrusted input.
func ParseXJwtUnverified(jwtStr string) (*XJwt, error) {
	token, _, err := gojwt.NewParser().ParseUnverified(jwtStr, gojwt.MapClaims{})
	if err != nil {
		return nil, err
	}
	claims, ok := token.Claims.(gojwt.MapClaims)
	if !ok {
		return nil, errors.New("Malformed jwt.")
	}
	return xJwtFromClaims(claims)
}

func xJwtFromClaims(claims gojwt.MapClaims) (*XJwt, error) {
	userId, _ := claims["sub"].(string)
	email, _ := claims["email"].(string)
	userId = strings.TrimSpace(userId)
	email = strings.TrimSpace(email)
	if userId == "" || email == "" {
		return nil, errors.New("Malformed jwt.")
	}
	if _, err := mail.ParseAddress(email); err != nil {
		return nil, errors.New("Malformed jwt.")
	}
	username, _ := claims["username"].(string)
	username = strings.TrimPrefix(strings.TrimSpace(username), "@")
	name, _ := claims["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		name = username
	}
	return &XJwt{
		UserId:   userId,
		UserAuth: email,
		UserName: name,
		Username: username,
	}, nil
}

// Whether the api completes an X sign-in: x.yml has its client.
func XSignInConfigured() bool {
	_, ok := XSignInClientFromVault()
	return ok
}
