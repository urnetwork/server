package controller

import (
	"crypto/rand"
	"crypto/rsa"
	"slices"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	gojwt "github.com/golang-jwt/jwt/v5"

	"github.com/urnetwork/server"
	"github.com/urnetwork/server/model"
)

// The groups that a stand-in provider's ID token says: none where it leaves the claim out, and nothing where it says that
// they are too many for it.
func TestVerifyNetworkOidcIdTokenReadsGroups(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	idp := &model.NetworkIdp{IdpId: server.NewId(), NetworkId: server.NewId(), Issuer: "https://idp.example", ClientId: "client", ClientAuth: model.NetworkIdpClientAuthClientSecret}
	flow := &model.NetworkSsoFlow{Nonce: "nonce"}
	keySet := &jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k", Use: "sig", Algorithm: "RS256"}}}
	for name, test := range map[string]struct {
		claims gojwt.MapClaims
		// nil where the token says nothing of them
		groups []string
	}{
		"a list":         {claims: gojwt.MapClaims{"groups": []string{"ops", "design"}}, groups: []string{"design", "ops"}},
		"one name":       {claims: gojwt.MapClaims{"groups": "ops"}, groups: []string{"ops"}},
		"an empty list":  {claims: gojwt.MapClaims{"groups": []string{}}, groups: []string{}},
		"no claim":       {claims: gojwt.MapClaims{}, groups: []string{}},
		"too many, one":  {claims: gojwt.MapClaims{"_claim_names": map[string]any{"groups": "src1"}}},
		"too many, two":  {claims: gojwt.MapClaims{"hasgroups": true}},
		"another form":   {claims: gojwt.MapClaims{"groups": map[string]any{"ops": true}}},
		"names no names": {claims: gojwt.MapClaims{"groups": []any{"ops", 7}}},
	} {
		t.Run(name, func(t *testing.T) {
			claims := gojwt.MapClaims{"iss": idp.Issuer, "aud": idp.ClientId, "sub": "person", "email": "person@team.example", "email_verified": true, "nonce": flow.Nonce,
				"iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
			for claim, value := range test.claims {
				claims[claim] = value
			}
			token := gojwt.NewWithClaims(gojwt.SigningMethodRS256, claims)
			token.Header["kid"] = "k"
			signed, err := token.SignedString(key)
			if err != nil {
				t.Fatal(err)
			}
			identity, err := VerifyNetworkOidcIdToken(signed, keySet, idp, flow, now)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(identity.Groups, test.groups) || (identity.Groups == nil) != (test.groups == nil) {
				t.Fatalf("groups %#v, want %#v", identity.Groups, test.groups)
			}
		})
	}
}
